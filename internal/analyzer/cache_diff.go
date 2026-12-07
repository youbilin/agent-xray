package analyzer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// CacheDiffResult reports whether an outgoing request preserves the previous prompt cache prefix.
type CacheDiffResult struct {
	PrefixMatchBytes  int64 `json:"prefix_match_bytes"`
	PrefixMatchTokens int64 `json:"prefix_match_tokens"`
	BreakOffset       int64 `json:"break_offset"`
	CacheBroken       bool  `json:"cache_broken"`
	// PreviousPrefixBytes is the cacheable size of the previous turn, i.e. what we
	// would have to pay to rebuild.
	PreviousPrefixBytes int64 `json:"previous_prefix_bytes"`
	// BreakPath is the JSON path of the field that first diverged, e.g. messages[7].content[0].text.
	BreakPath string `json:"break_path"`
	BreakKind string `json:"break_kind"`
	// Before / After are short windows around the divergence for the diff view.
	Before string `json:"before"`
	After  string `json:"after"`

	EstimatedRebuildCostUSD float64 `json:"estimated_rebuild_cost_usd"`
	EstimatedCachedCostUSD  float64 `json:"estimated_cached_cost_usd"`
	EstimatedDeltaUSD       float64 `json:"estimated_delta_usd"`
	CostMultiple            float64 `json:"cost_multiple"`

	TTLRemainingSec int64 `json:"ttl_remaining_sec"`
	TTLExpired      bool  `json:"ttl_expired"`

	// Suspects lists cache-killer patterns found inside the preserved prefix.
	Suspects []Suspect `json:"suspects,omitempty"`
	// CanonicalHash identifies the request shape so consecutive turns can be paired.
	CanonicalHash string `json:"canonical_hash"`
	// CurrentHash is the canonical hash of the request being diffed; it becomes the
	// conversation key that the TTL tracker watches.
	CurrentHash string `json:"current_hash"`
}

// Suspect is a dynamic fragment inside the cacheable prefix: timestamps, UUIDs,
// random ids, absolute paths with dates, and similar values that silently
// invalidate an otherwise stable prefix between turns.
type Suspect struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Sample string `json:"sample"`
	Offset int64  `json:"offset"`
}

// segmentRef maps a byte range of the canonical stream back to its JSON path.
type segmentRef struct {
	Start int
	End   int
	Path  string
	Kind  string
}

// canonicalStream serialises the cache-relevant part of a request deterministically
// (fixed top-level order, sorted object keys) and records a path index so a byte
// offset can be translated into "messages[7].content[0].text".
func canonicalStream(raw []byte) (string, []segmentRef) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return string(raw), nil
	}

	// Order matters more than alphabetical neatness here: the conversation must be
	// serialised last, because agents grow it every turn by appending. Everything
	// before it is the stable prefix, and unknown top-level keys are folded in
	// with the stable part so a plugin injecting a trace id still gets caught.
	order := stableFirst(top)

	var b strings.Builder
	var refs []segmentRef
	add := func(path, kind string, payload any) {
		data, err := json.Marshal(payload)
		if err != nil {
			return
		}
		start := b.Len()
		b.Write(data)
		refs = append(refs, segmentRef{Start: start, End: b.Len(), Path: path, Kind: kind})
		b.WriteByte('\n')
	}

	for _, key := range order {
		value := top[key]
		switch key {
		case "system", "instructions":
			appendBlocks(&b, &refs, value, key, KindSystem, add)
		case "messages":
			appendBlocks(&b, &refs, value, key, KindHistory, add)
		case "input":
			appendBlocks(&b, &refs, value, key, KindInput, add)
		case "tools":
			var tools []json.RawMessage
			if json.Unmarshal(value, &tools) != nil {
				add(key, KindToolSchema, canonicalMap(value))
				continue
			}
			for i, t := range tools {
				var obj map[string]json.RawMessage
				_ = json.Unmarshal(t, &obj)
				add(key+"["+itoa(i)+"]", KindToolSchema,
					map[string]any{"name": jsonString(obj["name"]), "def": canonical(obj)})
			}
		case "model":
			var s string
			_ = json.Unmarshal(value, &s)
			add(key, "model", s)
		case "max_tokens", "temperature", "top_p", "top_k", "stop", "stream", "tool_choice":
			add(key, "param", canonicalMap(value))
		default:
			add(key, "extra", canonicalMap(value))
		}
	}
	return b.String(), refs
}

// stableFirst returns the top-level keys in cache-friendly order: model, system,
// tool schemas, sampling parameters and any unknown extras first, conversation
// last. Keys inside a group are alphabetical so map iteration never leaks in.
func stableFirst(top map[string]json.RawMessage) []string {
	rank := func(k string) int {
		switch k {
		case "model":
			return 0
		case "system", "instructions":
			return 1
		case "tools":
			return 2
		case "messages", "input", "contents":
			return 9
		default:
			return 5
		}
	}
	order := make([]string, 0, len(top))
	for k := range top {
		order = append(order, k)
	}
	sort.Slice(order, func(i, j int) bool {
		ri, rj := rank(order[i]), rank(order[j])
		if ri != rj {
			return ri < rj
		}
		return order[i] < order[j]
	})
	return order
}

// appendBlocks walks a message/system array and emits one segment per block so the
// diff can point at a single text block rather than a whole turn.
func appendBlocks(b *strings.Builder, refs *[]segmentRef, raw json.RawMessage, prefix, kind string, add func(string, string, any)) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			add(prefix, kind, s)
		} else {
			add(prefix, kind, canonicalMap(raw))
		}
		return
	}
	for i, item := range items {
		var obj map[string]json.RawMessage
		if json.Unmarshal(item, &obj) != nil {
			add(prefix+"["+itoa(i)+"]", kind, string(item))
			continue
		}
		if raw, ok := obj["content"]; ok && len(raw) > 0 && raw[0] == '[' {
			var blocks []json.RawMessage
			if json.Unmarshal(raw, &blocks) == nil {
				for j, blk := range blocks {
					add(prefix+"["+itoa(i)+"].content["+itoa(j)+"]", kind, canonicalMap(blk))
				}
				continue
			}
		}
		add(prefix+"["+itoa(i)+"]", kind, canonical(obj))
	}
}

func canonicalMap(raw json.RawMessage) any {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return string(raw)
	}
	return canonicalValue(v)
}

func canonical(obj map[string]json.RawMessage) any {
	v := map[string]any{}
	for k, raw := range obj {
		var parsed any
		if json.Unmarshal(raw, &parsed) == nil {
			v[k] = canonicalValue(parsed)
		} else {
			v[k] = string(raw)
		}
	}
	return canonicalValue(v)
}

// canonical sorts map keys recursively so key ordering never looks like a cache break.
func canonicalValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		for _, k := range keys {
			out[k] = canonicalValue(t[k])
		}
		return out
	case []any:
		for i := range t {
			t[i] = canonicalValue(t[i])
		}
		return t
	default:
		return v
	}
}

func pathAt(refs []segmentRef, offset int64) (string, string) {
	for _, r := range refs {
		if int64(r.Start) <= offset && offset < int64(r.End) {
			return r.Path, r.Kind
		}
	}
	if len(refs) > 0 {
		last := refs[len(refs)-1]
		return last.Path, last.Kind
	}
	return "", ""
}

// DiffPrefix compares two serialized prompt prefixes byte-by-byte and identifies the first mismatch offset.
func DiffPrefix(prev, curr []byte, ttlRemainingSec int64) CacheDiffResult {
	return DiffRequests(prev, curr, ttlRemainingSec, DefaultPrice(""), true)
}

// DiffRequests is the full diagnostic: canonical prefix diff, breaking field,
// context window, dynamic-fragment suspects, and a rebuild cost estimate.
func DiffRequests(prev, curr []byte, ttlRemainingSec int64, price Price, ttlExpired bool) CacheDiffResult {
	prevStream, prevRefs := canonicalStream(prev)
	currStream, currRefs := canonicalStream(curr)

	limit := len(prevStream)
	if len(currStream) < limit {
		limit = len(currStream)
	}
	match := 0
	for match < limit && prevStream[match] == currStream[match] {
		match++
	}

	res := CacheDiffResult{
		PrefixMatchBytes:    int64(match),
		PrefixMatchTokens:   EstimateTokens(prevStream[:match]),
		PreviousPrefixBytes: int64(len(prevStream)),
		BreakOffset:         -1,
		TTLRemainingSec:     ttlRemainingSec,
		TTLExpired:          ttlExpired,
		CacheBroken:         len(prevStream) > 0 && match < len(prevStream),
	}
	res.CanonicalHash = hashString(prevStream)
	res.CurrentHash = hashString(currStream)
	if res.CacheBroken {
		res.BreakOffset = int64(match)
		res.BreakPath, res.BreakKind = pathAt(prevRefs, int64(match))
		res.Before, res.After = window(prevStream, match), window(currStream, match)
		// The values that broke the prefix live in the new request, so scan that.
		res.Suspects = findSuspects(currStream, currRefs)
	}

	prefixTokens := EstimateTokens(prevStream)
	cached := price.Cost(prefixTokens, PrefixCacheRead)
	rebuild := price.Cost(prefixTokens, PrefixCacheWrite)
	res.EstimatedCachedCostUSD = round6(cached)
	res.EstimatedRebuildCostUSD = round6(rebuild)
	res.EstimatedDeltaUSD = round6(rebuild - cached)
	if cached > 0 {
		res.CostMultiple = float64(int(rebuild/cached*10+0.5)) / 10
	}
	if !res.CacheBroken && ttlExpired {
		// Prefix is intact but the 5-minute window lapsed: same cost, avoidable.
		res.EstimatedDeltaUSD = res.EstimatedRebuildCostUSD - res.EstimatedCachedCostUSD
	}
	return res
}

func window(s string, at int) string {
	const pad = 60
	start := at - pad
	if start < 0 {
		start = 0
	}
	end := at + pad
	if end > len(s) {
		end = len(s)
	}
	out := s[start:end]
	out = strings.ReplaceAll(out, "\n", "⏎")
	if len(out) > 180 {
		out = out[:180] + "…"
	}
	return out
}

var (
	// Suspect patterns: values that change between turns almost every time and
	// therefore silently invalidate an otherwise stable prefix.
	rfc3339Re    = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	dateOnlyRe   = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
	uuidRe       = regexp.MustCompile(`\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\b`)
	longHexRe    = regexp.MustCompile(`\b[0-9a-f]{16,}\b`)
	epochRe      = regexp.MustCompile(`\b1[6-9]\d{8}(?:\d{3})?\b`)
	dynamicKeyRe = regexp.MustCompile(`(?i)(?:current_?date|current_?time|request_?id|session_?id|trace_?id|nonce|expires_?at|timestamp)["']?\s*[:=]\s*"?[^"',}\s]{4,}`)
)

var suspectPatterns = []struct {
	Name string
	Re   *regexp.Regexp
}{
	{"dynamic key", dynamicKeyRe},
	{"RFC3339 timestamp", rfc3339Re},
	{"UUID", uuidRe},
	{"date", dateOnlyRe},
	{"long hex id", longHexRe},
	{"unix timestamp", epochRe},
}

// findSuspects lists dynamic values inside what should have been a stable prefix.
func findSuspects(stream string, refs []segmentRef) []Suspect {
	seen := map[string]bool{}
	var out []Suspect
	for _, p := range suspectPatterns {
		for _, loc := range p.Re.FindAllStringIndex(stream, 64) {
			sample := stream[loc[0]:loc[1]]
			if len(sample) > 90 {
				sample = sample[:90] + "…"
			}
			path, _ := pathAt(refs, int64(loc[0]))
			key := p.Name + "|" + path
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Suspect{Path: path, Reason: p.Name, Sample: sample, Offset: int64(loc[0])})
			if len(out) >= 8 {
				return out
			}
		}
	}
	return out
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func round6(f float64) float64 {
	return float64(int(f*1e6+0.5)) / 1e6
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// TTLTracker remembers when a conversation last wrote its prefix into the
// provider cache, so the dashboard can warn before the 5-minute window lapses.
type TTLTracker struct {
	mu   sync.RWMutex
	last map[string]time.Time
	ttl  time.Duration
}

// NewTTLTracker creates a tracker with the provider's cache window (5m for both
// Anthropic ephemeral cache and OpenAI prompt caching).
func NewTTLTracker(ttl time.Duration) *TTLTracker {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &TTLTracker{last: map[string]time.Time{}, ttl: ttl}
}

// Observe records a cache write for key at time now.
func (t *TTLTracker) Observe(key string, now time.Time) {
	if key == "" {
		return
	}
	t.mu.Lock()
	t.last[key] = now
	t.mu.Unlock()
}

// Touch refreshes a key that just read from cache.
func (t *TTLTracker) Touch(key string, now time.Time) { t.Observe(key, now) }

// Remaining reports seconds left before the prefix expires for key.
func (t *TTLTracker) Remaining(key string, now time.Time) (time.Duration, bool) {
	t.mu.RLock()
	at, ok := t.last[key]
	t.mu.RUnlock()
	if !ok {
		return 0, false
	}
	rem := t.ttl - now.Sub(at)
	if rem < 0 {
		rem = 0
	}
	return rem, true
}

// Keys returns the tracked conversation keys.
func (t *TTLTracker) Keys() []string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]string, 0, len(t.last))
	for k := range t.last {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
