package tests

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"agent-xray/internal/analyzer"
	"agent-xray/internal/demo"
)

func TestAnalyzePayload(t *testing.T) {
	raw := []byte(`{"system":"sys","tools":[{"name":"read_file"}],"messages":[{"role":"user","content":"hello"}]}`)
	res, err := analyzer.AnalyzePayload(raw)
	if err != nil {
		t.Fatalf("AnalyzePayload returned unexpected error: %v", err)
	}
	if res.SystemBytes == 0 || res.McpSchemaBytes == 0 || res.HistoryBytes == 0 {
		t.Fatalf("expected non-zero category bytes, got %+v", res)
	}
	if res.TotalBytes != int64(len(raw)) {
		t.Fatalf("expected TotalBytes=%d, got %d", len(raw), res.TotalBytes)
	}
}

func TestAnalyzeGroupsMCPServers(t *testing.T) {
	raw := []byte(`{"model":"claude-sonnet-4",
		"tools":[
			{"name":"mcp__jira__search","description":"` + strings.Repeat("j", 400) + `"},
			{"name":"mcp__jira__create","description":"tiny"},
			{"name":"mcp__github__pr","description":"middle"},
			{"name":"Read","description":"builtin"}
		],
		"messages":[{"role":"user","content":"hi"}]}`)
	res, err := analyzer.AnalyzePayload(raw)
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if res.ToolCount != 4 {
		t.Fatalf("expected 4 tools, got %d", res.ToolCount)
	}
	if len(res.ToolGroups) != 3 {
		t.Fatalf("expected 3 groups (jira, github, builtin), got %d: %+v", len(res.ToolGroups), res.ToolGroups)
	}
	first := res.ToolGroups[0]
	if first.Group != "jira" || first.Count != 2 {
		t.Fatalf("expected jira to dominate with 2 tools, got %+v", first)
	}
	if first.Largest != "mcp__jira__search" {
		t.Fatalf("expected largest schema to be the long one, got %q", first.Largest)
	}
}

func TestAnalyzeSeparatesToolResultsAndThinking(t *testing.T) {
	raw := []byte(`{"model":"claude-sonnet-4",
		"system":[{"type":"text","text":"rules","cache_control":{"type":"ephemeral"}}],
		"messages":[
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"` + strings.Repeat("t", 300) + `"},
				{"type":"text","text":"short"}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"t1","content":"` + strings.Repeat("r", 900) + `"}
			]}
		]}`)
	res, err := analyzer.AnalyzePayload(raw)
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if res.ThinkingBytes == 0 || res.ToolResultBytes == 0 {
		t.Fatalf("expected thinking and tool_result bytes, got %+v", res)
	}
	if res.CacheMarkers != 1 {
		t.Fatalf("expected 1 cache marker, got %d", res.CacheMarkers)
	}
	if res.ToolResultBytes <= res.ThinkingBytes {
		t.Fatalf("expected the 900-byte tool_result to outweigh the 300-byte thinking block")
	}
}

func TestAnalyzeOpenAIResponses(t *testing.T) {
	raw := []byte(`{"model":"gpt-5","instructions":"be terse",
		"input":[{"type":"message","role":"user","content":"hi"},
		         {"type":"function_call_output","call_id":"c1","output":"done"},
		         {"type":"reasoning","summary":"thinking..."}]}`)
	res, err := analyzer.AnalyzePayload(raw)
	if err != nil {
		t.Fatalf("analyze: %v", err)
	}
	if res.Protocol != "openai-responses" {
		t.Fatalf("expected openai-responses protocol, got %q", res.Protocol)
	}
	if !res.SystemPresent || res.ToolResultBytes == 0 || res.ThinkingBytes == 0 {
		t.Fatalf("expected instructions, tool output and reasoning to be classified: %+v", res)
	}
}

func TestAnalyzeRejectsInvalidJSON(t *testing.T) {
	if _, err := analyzer.AnalyzePayload([]byte(`{"system":`)); err == nil {
		t.Fatal("expected an error for truncated JSON")
	}
}

func TestDiffPrefix(t *testing.T) {
	prev := []byte(`{"system":"stable-prefix","ts":100}`)
	same := []byte(`{"system":"stable-prefix","ts":100}`)
	changed := []byte(`{"system":"stable-prefix","ts":200}`)

	okRes := analyzer.DiffRequests(prev, same, 240, analyzer.DefaultPrice(""), false)
	if okRes.CacheBroken {
		t.Fatalf("expected CacheBroken=false for identical payload, got %+v", okRes)
	}

	brokenRes := analyzer.DiffPrefix(prev, changed, 240)
	if !brokenRes.CacheBroken {
		t.Fatalf("expected CacheBroken=true when prefix diverges")
	}
	if brokenRes.BreakOffset <= 0 {
		t.Fatalf("expected positive BreakOffset, got %d", brokenRes.BreakOffset)
	}
}

func TestDiffIgnoresKeyOrderAndAppends(t *testing.T) {
	// Key order shuffled, plus a new message appended: this is the normal,
	// cache-friendly agent pattern and must not be reported as a break.
	t1 := []byte(`{"model":"m","system":"s","messages":[{"role":"user","content":"a"}]}`)
	t2 := []byte(`{"system":"s","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}],"model":"m"}`)
	res := analyzer.DiffRequests(t1, t2, 240, analyzer.DefaultPrice("m"), false)
	if res.CacheBroken {
		t.Fatalf("appending a turn must keep the prefix intact, got break at %s @%d", res.BreakPath, res.BreakOffset)
	}
}

func TestDiffFindsBreakingField(t *testing.T) {
	base := []byte(`{"model":"m","system":"You are helpful.","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`)
	broken := []byte(`{"model":"m","system":"You are helpful. Current date: 2025-04-11T09:35:12Z","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}]}`)
	res := analyzer.DiffRequests(base, broken, 240, analyzer.DefaultPrice("m"), false)
	if !res.CacheBroken {
		t.Fatal("expected the injected timestamp to break the prefix")
	}
	if res.BreakPath != "system" {
		t.Fatalf("expected the break to be attributed to system, got %q", res.BreakPath)
	}
	if len(res.Suspects) == 0 {
		t.Fatal("expected the timestamp to be listed as a suspect")
	}
	if res.EstimatedRebuildCostUSD <= 0 || res.CostMultiple <= 1 {
		t.Fatalf("expected a rebuild cost above the cache-read cost, got %+v", res)
	}
}

func TestDiffTTLExpiry(t *testing.T) {
	body := []byte(`{"model":"m","system":"s","messages":[{"role":"user","content":"a"}]}`)
	res := analyzer.DiffRequests(body, body, 0, analyzer.DefaultPrice("m"), true)
	if res.CacheBroken {
		t.Fatal("identical request must not be reported as broken")
	}
	if !res.TTLExpired {
		t.Fatal("expected TTLExpired to be carried through")
	}
	if res.EstimatedDeltaUSD <= 0 {
		t.Fatalf("an expired window still costs a rebuild, got %+v", res)
	}
}

func TestTTLTracker(t *testing.T) {
	tr := analyzer.NewTTLTracker(0)
	now := time.Now()
	tr.Observe("conv", now)
	if rem, ok := tr.Remaining("conv", now.Add(60*time.Second)); !ok || rem <= 0 {
		t.Fatalf("expected a positive remaining window, got %v %v", rem, ok)
	}
	if rem, _ := tr.Remaining("conv", now.Add(600*time.Second)); rem != 0 {
		t.Fatalf("expected an expired window to report 0, got %v", rem)
	}
	if _, ok := tr.Remaining("missing", now); ok {
		t.Fatal("unknown keys must not report a window")
	}
}

func TestPricing(t *testing.T) {
	p := analyzer.DefaultPrice("claude-sonnet-4-20250514")
	if p.Input != 3 {
		t.Fatalf("expected longest-prefix match on claude-sonnet-4, got %+v", p)
	}
	if analyzer.DefaultPrice("totally-unknown-model").Input <= 0 {
		t.Fatal("unknown models must still get a non-zero fallback price")
	}
	if got := p.Cost(1_000_000, analyzer.PrefixCacheRead); got != 0.3 {
		t.Fatalf("expected a 1M-token cache read to cost 0.3, got %v", got)
	}
	if p.CostOfUsage(1_000_000, 0, 0, 0) != 3 {
		t.Fatal("expected a 1M-token input to cost 3")
	}
}

func TestDemoTurnsAreValidAndBreakExactlyOnce(t *testing.T) {
	turns := demo.Turns()
	if len(turns) != 5 {
		t.Fatalf("expected 5 demo turns, got %d", len(turns))
	}
	breaks := 0
	var prev []byte
	price := analyzer.DefaultPrice("claude-sonnet-4")
	for i, raw := range turns {
		var probe any
		if err := json.Unmarshal(raw, &probe); err != nil {
			t.Fatalf("turn %d is not valid JSON: %v", i+1, err)
		}
		if prev != nil {
			res := analyzer.DiffRequests(prev, raw, 300, price, false)
			if res.CacheBroken {
				breaks++
				if !strings.HasPrefix(res.BreakPath, "system") {
					t.Fatalf("turn %d broke at %q, expected the system block", i+1, res.BreakPath)
				}
			}
		}
		prev = raw
	}
	if breaks != 1 {
		t.Fatalf("expected exactly one cache break in the demo session, got %d", breaks)
	}
}
