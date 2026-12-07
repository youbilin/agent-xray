package store

import (
	"encoding/json"
	"strings"
)

// ParseUsageFromSSE scans an SSE body for the provider usage events. Anthropic
// sends input/cache counters in `message_start` and the final output count in
// `message_delta`; OpenAI sends a single `usage` object before `[DONE]`.
func ParseUsageFromSSE(body string) Usage {
	var u Usage
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" || payload[0] != '{' {
			continue
		}
		mergeUsageJSON(payload, &u)
	}
	return u
}

// ParseUsageFromJSON reads usage out of a non-streaming response body.
func ParseUsageFromJSON(body []byte) Usage {
	var u Usage
	mergeUsageJSON(string(body), &u)
	return u
}

func mergeUsageJSON(payload string, u *Usage) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(payload), &top); err != nil {
		return
	}
	// Anthropic: {"type":"message_start","message":{"usage":{...}}}
	if raw, ok := top["message"]; ok {
		var msg map[string]json.RawMessage
		if json.Unmarshal(raw, &msg) == nil {
			if usage, ok := msg["usage"]; ok {
				applyAnthropicUsage(usage, u)
			}
		}
	}
	if raw, ok := top["usage"]; ok {
		applyAnyUsage(raw, u)
	}
}

func applyAnthropicUsage(raw json.RawMessage, u *Usage) {
	var usage map[string]json.RawMessage
	if json.Unmarshal(raw, &usage) != nil {
		return
	}
	if v, ok := intFrom(usage["input_tokens"]); ok {
		u.InputTokens = v
		u.Reported = true
	}
	if v, ok := intFrom(usage["output_tokens"]); ok {
		u.OutputTokens = v
		u.Reported = true
	}
	if v, ok := intFrom(usage["cache_creation_input_tokens"]); ok {
		u.CacheWriteTokens = v
		u.Reported = true
	}
	if v, ok := intFrom(usage["cache_read_input_tokens"]); ok {
		u.CacheReadTokens = v
		u.Reported = true
	}
}

func applyAnyUsage(raw json.RawMessage, u *Usage) {
	var usage map[string]json.RawMessage
	if json.Unmarshal(raw, &usage) != nil {
		return
	}
	if v, ok := intFrom(usage["input_tokens"]); ok {
		u.InputTokens = v
		u.Reported = true
	}
	if v, ok := intFrom(usage["output_tokens"]); ok {
		u.OutputTokens = v
		u.Reported = true
	}
	// OpenAI chat / responses shapes.
	if v, ok := intFrom(usage["prompt_tokens"]); ok {
		u.InputTokens = v
		u.Reported = true
	}
	if v, ok := intFrom(usage["completion_tokens"]); ok {
		u.OutputTokens = v
		u.Reported = true
	}
	if v, ok := intFrom(usage["cache_read_input_tokens"]); ok {
		u.CacheReadTokens = v
	}
	if v, ok := intFrom(usage["cache_creation_input_tokens"]); ok {
		u.CacheWriteTokens = v
	}
	if raw, ok := usage["prompt_tokens_details"]; ok {
		var details map[string]json.RawMessage
		if json.Unmarshal(raw, &details) == nil {
			if v, ok := intFrom(details["cached_tokens"]); ok {
				u.CacheReadTokens = v
			}
		}
	}
	if raw, ok := usage["input_tokens_details"]; ok {
		var details map[string]json.RawMessage
		if json.Unmarshal(raw, &details) == nil {
			if v, ok := intFrom(details["cached_tokens"]); ok {
				u.CacheReadTokens = v
			}
		}
	}
	if raw, ok := usage["completion_tokens_details"]; ok {
		var details map[string]json.RawMessage
		if json.Unmarshal(raw, &details) == nil {
			if v, ok := intFrom(details["reasoning_tokens"]); ok {
				u.ReasoningTokens = v
			}
		}
	}
	if raw, ok := usage["output_tokens_details"]; ok {
		var details map[string]json.RawMessage
		if json.Unmarshal(raw, &details) == nil {
			if v, ok := intFrom(details["reasoning_tokens"]); ok {
				u.ReasoningTokens = v
			}
		}
	}
}

// ParseModel extracts the model id from a request body.
func ParseModel(body []byte) string {
	var top struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &top) != nil {
		return ""
	}
	return top.Model
}

// ConversationID derives a stable key for pairing consecutive turns. Agents send
// a fresh request that is a superset of the previous one, so the first user
// message identifies the conversation.
//
// The system prompt is deliberately excluded: an injected timestamp there is one
// of the cache killers this tool exists to catch, and folding it into the key
// would make the broken turn look like the start of a new conversation instead
// of a break in the existing one.
func ConversationID(body []byte) string {
	var top struct {
		Model    string            `json:"model"`
		Messages []json.RawMessage `json:"messages"`
		Input    json.RawMessage   `json:"input"`
	}
	if json.Unmarshal(body, &top) != nil {
		return ""
	}
	sig := ""
	switch {
	case len(top.Messages) > 0:
		sig = firstUserMessage(top.Messages)
	case len(top.Input) > 0 && string(top.Input)[0] == '[':
		var items []json.RawMessage
		if json.Unmarshal(top.Input, &items) == nil && len(items) > 0 {
			sig = firstUserMessage(items)
		} else {
			sig = string(top.Input)
		}
	case len(top.Input) > 0:
		sig = string(top.Input)
	}
	if sig == "" {
		return ""
	}
	return hash(top.Model + "|" + sig)
}

// firstUserMessage returns the first message that carries user intent, skipping
// providers' system-role entries that some clients put inside messages.
func firstUserMessage(messages []json.RawMessage) string {
	fallback := string(messages[0])
	for _, raw := range messages {
		var m struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		if m.Role == "" || m.Role == "user" {
			return string(raw)
		}
	}
	return fallback
}

func hash(s string) string {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	const hexdigits = "0123456789abcdef"
	buf := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		buf[i] = hexdigits[h&0xf]
		h >>= 4
	}
	return string(buf)
}

func intFrom(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err != nil {
		return 0, false
	}
	return int64(f), true
}
