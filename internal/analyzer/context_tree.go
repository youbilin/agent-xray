package analyzer

import (
	"encoding/json"
	"sort"
	"strings"
)

// Segment kinds emitted by the analyzer. The UI groups the treemap by Kind and
// colours by Group.
const (
	KindSystem       = "system"
	KindToolSchema   = "tool_schema"
	KindHistory      = "history"
	KindToolResult   = "tool_result"
	KindThinking     = "thinking"
	KindImage        = "image"
	KindInstructions = "instructions"
	KindInput        = "input"
)

// Segment is one cell of the context treemap: a contiguous piece of the prompt
// that the caller (or the provider) can cache, grow, or drop independently.
type Segment struct {
	Name   string  `json:"name"`
	Kind   string  `json:"kind"`
	Group  string  `json:"group,omitempty"`
	Bytes  int64   `json:"bytes"`
	Tokens int64   `json:"tokens"`
	Share  float64 `json:"share"`
	Items  int     `json:"items,omitempty"`
	Cached bool    `json:"cached,omitempty"`
}

// ToolGroup aggregates all tool schemas belonging to one provider, usually one
// MCP server (Claude Code names them mcp__<server>__<tool>).
type ToolGroup struct {
	Group        string   `json:"group"`
	Bytes        int64    `json:"bytes"`
	Tokens       int64    `json:"tokens"`
	Count        int      `json:"count"`
	Tools        []string `json:"tools"`
	Largest      string   `json:"largest"`
	LargestBytes int64    `json:"largest_bytes"`
}

// ContextBreakdown captures byte sizes of major prompt components for treemap visualization.
type ContextBreakdown struct {
	SystemBytes     int64 `json:"system_bytes"`
	McpSchemaBytes  int64 `json:"mcp_schema_bytes"`
	HistoryBytes    int64 `json:"history_bytes"`
	ToolResultBytes int64 `json:"tool_result_bytes"`
	ThinkingBytes   int64 `json:"thinking_bytes"`
	TotalBytes      int64 `json:"total_bytes"`

	SystemTokens     int64 `json:"system_tokens"`
	McpSchemaTokens  int64 `json:"mcp_schema_tokens"`
	HistoryTokens    int64 `json:"history_tokens"`
	ToolResultTokens int64 `json:"tool_result_tokens"`
	ThinkingTokens   int64 `json:"thinking_tokens"`
	TotalTokens      int64 `json:"total_tokens"`

	Segments      []Segment   `json:"segments"`
	ToolGroups    []ToolGroup `json:"tool_groups"`
	CacheMarkers  int         `json:"cache_control_markers"`
	Model         string      `json:"model"`
	MessageCount  int         `json:"message_count"`
	ToolCount     int         `json:"tool_count"`
	SystemPresent bool        `json:"system_present"`
	// PrefixBytes is the cacheable region: everything up to and including the last
	// cache_control marker, or the whole payload when no explicit breakpoints exist.
	PrefixBytes  int64  `json:"prefix_bytes"`
	PrefixTokens int64  `json:"prefix_tokens"`
	Protocol     string `json:"protocol"`
}

// AnalyzePayload attributes top-level Anthropic/OpenAI JSON fields to context categories.
func AnalyzePayload(rawJSON []byte) (ContextBreakdown, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawJSON, &top); err != nil {
		return ContextBreakdown{}, err
	}

	result := ContextBreakdown{TotalBytes: int64(len(rawJSON)), Protocol: detectProtocol(top)}
	if raw, ok := top["model"]; ok {
		_ = json.Unmarshal(raw, &result.Model)
	}

	// --- system prompt / instructions -------------------------------------
	sysSrc := rawOr(top, "system")
	if len(sysSrc) == 0 {
		sysSrc = rawOr(top, "instructions")
	}
	if len(sysSrc) > 0 {
		result.SystemPresent = true
		seg, markers := systemSegment(sysSrc)
		result.SystemBytes = seg.Bytes
		result.SystemTokens = seg.Tokens
		result.CacheMarkers += markers
		if seg.Bytes > 0 {
			result.Segments = append(result.Segments, seg)
		}
	}

	// --- tool schemas, grouped by MCP server ------------------------------
	if raw, ok := top["tools"]; ok && len(raw) > 2 {
		groups, totalBytes, totalTokens, markers, count := toolSegments(raw)
		result.McpSchemaBytes = totalBytes
		result.McpSchemaTokens = totalTokens
		result.CacheMarkers += markers
		result.ToolCount = count
		result.ToolGroups = groups
		for _, g := range groups {
			result.Segments = append(result.Segments, Segment{
				Name:   "tools · " + g.Group,
				Kind:   KindToolSchema,
				Group:  g.Group,
				Bytes:  g.Bytes,
				Tokens: g.Tokens,
				Items:  g.Count,
			})
		}
	}

	// --- conversation -----------------------------------------------------
	if raw, ok := top["messages"]; ok {
		segs, historyBytes, historyTokens, trBytes, trTokens, thBytes, thTokens, known := messageSegments(raw)
		result.HistoryBytes = historyBytes
		result.HistoryTokens = historyTokens
		result.ToolResultBytes = trBytes
		result.ToolResultTokens = trTokens
		result.ThinkingBytes = thBytes
		result.ThinkingTokens = thTokens
		_ = known
		result.Segments = append(result.Segments, segs...)
	} else if raw, ok := top["input"]; ok {
		segs, bytes, tokens, trBytes, trTokens, thBytes, thTokens := responsesInputSegments(raw)
		result.HistoryBytes, result.HistoryTokens = bytes, tokens
		result.ToolResultBytes, result.ToolResultTokens = trBytes, trTokens
		result.ThinkingBytes, result.ThinkingTokens = thBytes, thTokens
		result.Segments = append(result.Segments, segs...)
	}

	if raw, ok := top["messages"]; ok {
		result.MessageCount = countArray(raw)
	} else if raw, ok := top["input"]; ok {
		result.MessageCount = countArray(raw)
	}

	// Derive totals from the categories so a payload without tools/system still
	// reports a coherent number, then fall back to the raw length.
	result.TotalTokens = result.SystemTokens + result.McpSchemaTokens + result.HistoryTokens + result.ThinkingTokens
	if result.TotalTokens == 0 {
		result.TotalTokens = EstimateTokensBytes(rawJSON)
	}

	// Prefix = up to the last cache marker; without markers, whole request is one prefix.
	result.PrefixBytes = result.TotalBytes
	result.PrefixTokens = result.TotalTokens
	if result.CacheMarkers > 0 {
		var pBytes, pTokens int64
		for _, s := range result.Segments {
			if s.Kind == KindToolResult || s.Kind == KindThinking {
				break
			}
			pBytes += s.Bytes
			pTokens += s.Tokens
		}
		if pBytes > 0 {
			result.PrefixBytes, result.PrefixTokens = pBytes, pTokens
		}
	}

	fillShares(result.Segments, result.TotalTokens)
	sort.SliceStable(result.Segments, func(i, j int) bool { return result.Segments[i].Tokens > result.Segments[j].Tokens })
	return result, nil
}

func detectProtocol(top map[string]json.RawMessage) string {
	if _, ok := top["input"]; ok {
		return "openai-responses"
	}
	if _, ok := top["contents"]; ok {
		return "gemini"
	}
	if _, ok := top["system"]; ok {
		return "anthropic"
	}
	if _, ok := top["messages"]; ok {
		var msgs []map[string]json.RawMessage
		if json.Unmarshal(top["messages"], &msgs) == nil && len(msgs) > 0 {
			if _, ok := msgs[0]["role"]; ok {
				return "openai-chat"
			}
		}
		return "anthropic"
	}
	return "unknown"
}

func rawOr(top map[string]json.RawMessage, key string) []byte {
	if raw, ok := top[key]; ok && string(raw) != "null" {
		return raw
	}
	return nil
}

// systemSegment handles both `"system": "text"` and the block form
// `"system": [{"type":"text","text":"...","cache_control":{"type":"ephemeral"}}]`.
func systemSegment(raw json.RawMessage) (Segment, int) {
	seg := Segment{Name: "system prompt", Kind: KindSystem, Group: "system", Bytes: int64(len(raw))}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		seg.Tokens = EstimateTokens(asString)
		return seg, 0
	}
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err == nil {
		var text strings.Builder
		markers := 0
		for _, b := range blocks {
			var t string
			_ = json.Unmarshal(b["text"], &t)
			text.WriteString(t)
			if _, ok := b["cache_control"]; ok {
				markers++
				seg.Cached = true
			}
		}
		seg.Items = len(blocks)
		seg.Tokens = EstimateTokens(text.String())
		return seg, markers
	}
	seg.Tokens = EstimateTokensBytes(raw)
	return seg, 0
}

// toolSegments groups tool definitions by MCP server prefix (mcp__server__tool)
// and reports the single largest schema, which is usually the real token hog.
func toolSegments(raw json.RawMessage) ([]ToolGroup, int64, int64, int, int) {
	var tools []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, int64(len(raw)), EstimateTokensBytes(raw), 0, 0
	}
	byGroup := map[string]*ToolGroup{}
	markers := 0
	var totalBytes, totalTokens int64
	for _, t := range tools {
		name := jsonString(t["name"])
		if name == "" {
			if fn, ok := t["function"]; ok {
				var f map[string]json.RawMessage
				if json.Unmarshal(fn, &f) == nil {
					name = jsonString(f["name"])
				}
			}
		}
		definition, _ := json.Marshal(t)
		size := int64(len(definition))
		tokens := EstimateTokensBytes(definition)
		totalBytes += size
		totalTokens += tokens
		if _, ok := t["cache_control"]; ok {
			markers++
		}
		group := mcpGroup(name)
		g, ok := byGroup[group]
		if !ok {
			g = &ToolGroup{Group: group}
			byGroup[group] = g
		}
		g.Bytes += size
		g.Tokens += tokens
		g.Count++
		g.Tools = append(g.Tools, name)
		if size > g.LargestBytes {
			g.LargestBytes = size
			g.Largest = name
		}
	}
	groups := make([]ToolGroup, 0, len(byGroup))
	for _, g := range byGroup {
		sort.Strings(g.Tools)
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Bytes > groups[j].Bytes })
	return groups, totalBytes, totalTokens, markers, len(tools)
}

// mcpGroup extracts the server name from Claude Code's mcp__server__tool convention.
func mcpGroup(toolName string) string {
	if strings.HasPrefix(toolName, "mcp__") {
		rest := strings.TrimPrefix(toolName, "mcp__")
		if i := strings.Index(rest, "__"); i > 0 {
			return rest[:i]
		}
		return rest
	}
	return "builtin"
}

func messageSegments(raw json.RawMessage) ([]Segment, int64, int64, int64, int64, int64, int64, bool) {
	var msgs []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &msgs); err != nil {
		tok := EstimateTokensBytes(raw)
		return nil, int64(len(raw)), tok, 0, 0, 0, 0, false
	}
	var (
		histBytes, histTokens, trBytes, trTokens, thBytes, thTokens int64
		segs                                                        []Segment
	)
	for i, m := range msgs {
		content := m["content"]
		role := jsonString(m["role"])
		if len(content) == 0 || string(content) == "null" {
			continue
		}
		var asString string
		if json.Unmarshal(content, &asString) == nil {
			size := int64(len(content))
			tokens := EstimateTokens(asString)
			histBytes += size
			histTokens += tokens
			segs = append(segs, Segment{Name: labelTurn(i, role), Kind: KindHistory, Group: role, Bytes: size, Tokens: tokens})
			continue
		}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(content, &blocks) != nil {
			size := int64(len(content))
			histBytes += size
			histTokens += EstimateTokensBytes(content)
			continue
		}
		for j, b := range blocks {
			typ := jsonString(b["type"])
			encoded, _ := json.Marshal(b)
			size := int64(len(encoded))
			text := blockText(b, typ)
			tokens := EstimateTokens(text)
			switch typ {
			case "tool_result":
				trBytes += size
				trTokens += tokens
				segs = append(segs, Segment{
					Name:  labelTurn(i, role) + " tool_result",
					Kind:  KindToolResult,
					Group: toolResultSource(b),
					Bytes: size, Tokens: tokens,
				})
			case "thinking", "redacted_thinking":
				thBytes += size
				thTokens += tokens
				segs = append(segs, Segment{Name: "thinking " + itoa(j), Kind: KindThinking, Group: "thinking", Bytes: size, Tokens: tokens})
			case "image", "document":
				histBytes += size
				histTokens += tokens
				segs = append(segs, Segment{Name: labelTurn(i, role) + " " + typ, Kind: KindImage, Group: typ, Bytes: size, Tokens: tokens})
			default:
				histBytes += size
				histTokens += tokens
				segs = append(segs, Segment{Name: labelTurn(i, role), Kind: KindHistory, Group: role, Bytes: size, Tokens: tokens})
			}
		}
	}
	return segs, histBytes, histTokens, trBytes, trTokens, thBytes, thTokens, true
}

// responsesInputSegments handles the OpenAI Responses API `input` array.
func responsesInputSegments(raw json.RawMessage) ([]Segment, int64, int64, int64, int64, int64, int64) {
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		size := int64(len(raw))
		tokens := EstimateTokens(asString)
		return []Segment{{Name: "input", Kind: KindInput, Group: "user", Bytes: size, Tokens: tokens}}, size, tokens, 0, 0, 0, 0
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, int64(len(raw)), EstimateTokensBytes(raw), 0, 0, 0, 0
	}
	var histBytes, histTokens, trBytes, trTokens, thBytes, thTokens int64
	var segs []Segment
	for i, it := range items {
		typ := jsonString(it["type"])
		encoded, _ := json.Marshal(it)
		size := int64(len(encoded))
		tokens := EstimateTokensBytes(encoded)
		switch typ {
		case "function_call_output", "computer_call_output":
			trBytes += size
			trTokens += tokens
			segs = append(segs, Segment{Name: "output " + itoa(i), Kind: KindToolResult, Group: typ, Bytes: size, Tokens: tokens})
		case "reasoning":
			thBytes += size
			thTokens += tokens
			segs = append(segs, Segment{Name: "reasoning " + itoa(i), Kind: KindThinking, Group: "thinking", Bytes: size, Tokens: tokens})
		default:
			histBytes += size
			histTokens += tokens
			segs = append(segs, Segment{Name: "item " + itoa(i), Kind: KindInput, Group: jsonString(it["role"]), Bytes: size, Tokens: tokens})
		}
	}
	return segs, histBytes, histTokens, trBytes, trTokens, thBytes, thTokens
}

func blockText(b map[string]json.RawMessage, typ string) string {
	for _, key := range []string{"text", "thinking", "content", "input"} {
		if raw, ok := b[key]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil {
				return s
			}
			return string(raw)
		}
	}
	if typ == "tool_result" {
		return string(b["content"])
	}
	return ""
}

func toolResultSource(b map[string]json.RawMessage) string {
	if v := jsonString(b["tool_use_id"]); v != "" {
		return "tool_result"
	}
	return "tool_result"
}

func jsonString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func countArray(raw json.RawMessage) int {
	var arr []json.RawMessage
	if json.Unmarshal(raw, &arr) != nil {
		return 0
	}
	return len(arr)
}

func fillShares(segs []Segment, total int64) {
	if total <= 0 {
		return
	}
	for i := range segs {
		segs[i].Share = float64(segs[i].Tokens) / float64(total)
	}
}

func labelTurn(i int, role string) string {
	if role == "" {
		role = "msg"
	}
	return role + " #" + itoa(i)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [8]byte
	pos := len(buf)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}
