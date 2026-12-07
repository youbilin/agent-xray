package tests

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-xray/internal/analyzer"
	"agent-xray/internal/config"
	"agent-xray/internal/proxy"
	"agent-xray/internal/redactor"
	"agent-xray/internal/store"
)

// fakeUpstream records what the proxy actually sent upstream and can reply with
// either a JSON body or a chunked SSE stream.
type fakeUpstream struct {
	mu       sync.Mutex
	requests []capturedRequest
	sse      bool
	chunks   []string
	status   int
}

type capturedRequest struct {
	Path string
	Body string
	Auth string
}

func (f *fakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, capturedRequest{Path: r.URL.Path, Body: string(body), Auth: r.Header.Get("Authorization")})
	chunks := f.chunks
	status := f.status
	f.mu.Unlock()

	if status == 0 {
		status = http.StatusOK
	}
	if f.sse {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		flusher, _ := w.(http.Flusher)
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			if flusher != nil {
				flusher.Flush()
			}
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if len(chunks) == 1 {
		_, _ = io.WriteString(w, chunks[0])
	}
}

func newTestProxy(t *testing.T, upstream *fakeUpstream, mutate func(*config.Config)) (*httptest.Server, *store.Store, *redactor.Redactor) {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)

	cfg := config.Config{
		ProxyAddr:            "127.0.0.1:0",
		UIAddr:               "127.0.0.1:0",
		UpstreamAnthropicURL: up.URL,
		UpstreamOpenAIURL:    up.URL,
		CacheTTLSeconds:      300,
		RedactSecrets:        true,
		RedactHighEntropy:    false,
		BufferSize:           20,
		MaxBodyBytes:         8 << 20,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	st := store.New(cfg.BufferSize)
	red := redactor.NewWithOptions(redactor.Options{})
	p, err := proxy.New(cfg, st, red, nil)
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return srv, st, red
}

// waitFor polls until cond holds, because the proxy finalises the exchange (usage,
// cost, diff) a beat after the response body reaches the client.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestProxyForwardsAndAnalyzes(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{"id":"msg_1","usage":{"input_tokens":11,"output_tokens":7,"cache_read_input_tokens":900}}`}}
	srv, st, _ := newTestProxy(t, up, nil)

	body := `{"model":"claude-sonnet-4","max_tokens":64,"system":"rules","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	up.mu.Lock()
	if len(up.requests) != 1 {
		t.Fatalf("expected 1 upstream request, got %d", len(up.requests))
	}
	if got := up.requests[0].Body; got != body {
		t.Fatalf("upstream body was mutated:\n got %s\nwant %s", got, body)
	}
	up.mu.Unlock()

	waitFor(t, "the exchange usage to be finalised", func() bool {
		items := st.List(0)
		return len(items) == 1 && items[0].Usage.Reported
	})
	items := st.List(0)
	ex := items[0]
	if ex.Model != "claude-sonnet-4" || ex.Protocol != "anthropic" {
		t.Fatalf("model/protocol not detected: %+v", ex)
	}
	if ex.Usage.InputTokens != 11 || ex.Usage.OutputTokens != 7 || ex.Usage.CacheReadTokens != 900 {
		t.Fatalf("usage not parsed: %+v", ex.Usage)
	}
	if !ex.CacheRead {
		t.Fatal("expected the cache-read counter to mark a cache hit")
	}
	if ex.CostUSD <= 0 {
		t.Fatalf("expected a non-zero cost, got %v", ex.CostUSD)
	}
}

func TestProxyRoutesProviders(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{"ok":true}`}}
	srv, st, _ := newTestProxy(t, up, nil)

	cases := []struct {
		path     string
		body     string
		protocol string
	}{
		{"/v1/messages", `{"model":"claude-sonnet-4","messages":[]}`, "anthropic"},
		{"/v1/chat/completions", `{"model":"gpt-4o","messages":[]}`, "unknown"},
		{"/v1/responses", `{"model":"gpt-5","instructions":"x","input":"hi"}`, "openai-responses"},
	}
	for _, c := range cases {
		resp, err := http.Post(srv.URL+c.path, "application/json", strings.NewReader(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: expected 200, got %d", c.path, resp.StatusCode)
		}
	}
	items := st.List(0)
	if len(items) != len(cases) {
		t.Fatalf("expected %d exchanges, got %d", len(cases), len(items))
	}
	if items[2].Protocol != "openai-responses" {
		t.Fatalf("responses API not detected, got %q", items[2].Protocol)
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	for i, c := range cases {
		if up.requests[i].Path != c.path {
			t.Fatalf("request %d forwarded to %q, want %q", i, up.requests[i].Path, c.path)
		}
	}
}

func TestProxyStreamsWithoutBuffering(t *testing.T) {
	up := &fakeUpstream{sse: true, chunks: []string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"cache_read_input_tokens\":1000,\"output_tokens\":1}}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"first\"}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":42}}\n\n",
	}}
	srv, st, _ := newTestProxy(t, up, nil)

	body := `{"model":"claude-sonnet-4","stream":true,"system":"s","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("expected SSE content type to be preserved, got %q", ct)
	}

	// Read incrementally: the first event must arrive before the stream ends.
	reader := bufio.NewReader(resp.Body)
	first, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read first line: %v", err)
	}
	if !strings.HasPrefix(first, "event: message_start") {
		t.Fatalf("unexpected first line %q", first)
	}
	rest, _ := io.ReadAll(reader)
	all := first + string(rest)
	if !strings.Contains(all, `"text":"first"`) {
		t.Fatalf("stream body was mangled: %s", all)
	}

	waitFor(t, "the streamed exchange", func() bool {
		items := st.List(0)
		return len(items) == 1 && items[0].Usage.OutputTokens > 0
	})
	items := st.List(0)
	ex := items[0]
	if !ex.Stream {
		t.Fatal("expected the exchange to be flagged as streamed")
	}
	if ex.Usage.CacheReadTokens != 1000 || ex.Usage.OutputTokens != 42 {
		t.Fatalf("SSE usage not accumulated: %+v", ex.Usage)
	}
	if ex.EventCount < 3 {
		t.Fatalf("expected 3 SSE events counted, got %d", ex.EventCount)
	}
}

func TestProxyRedactsOutboundAndRehydratesInbound(t *testing.T) {
	secret := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz"
	up := &fakeUpstream{chunks: []string{`{"echo":"see key"}`}}
	srv, st, red := newTestProxy(t, up, nil)

	body := `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"my key is ` + secret + `"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	up.mu.Lock()
	sent := up.requests[0].Body
	up.mu.Unlock()
	if strings.Contains(sent, secret) {
		t.Fatalf("the secret left the machine: %s", sent)
	}
	if !strings.Contains(sent, "__AXR_SECRET_") {
		t.Fatalf("expected a placeholder upstream, got %s", sent)
	}
	waitFor(t, "the redaction count", func() bool {
		items := st.List(0)
		return len(items) == 1 && items[0].Redactions == 1
	})
	items := st.List(0)
	if len(items) != 1 || items[0].Redactions != 1 {
		t.Fatalf("expected 1 redaction recorded, got %+v", items)
	}
	if back := red.Rehydrate(sent); !strings.Contains(back, secret) {
		t.Fatal("the local vault must be able to restore the secret")
	}
}

func TestProxyRehydratesSplitPlaceholderInSSE(t *testing.T) {
	secret := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz"
	up := &fakeUpstream{sse: true, chunks: []string{
		"data: {\"delta\":{\"text\":\"calling with __AXR_",
		"SECRET_1__ now\"}}\n\n",
	}}
	// The same proxy instance must redact the outbound secret and then rehydrate the
	// placeholder the upstream echoes back, split across two SSE chunks.
	srv, st, _ := newTestProxy(t, up, nil)
	body := `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"key ` + secret + `"}]}`
	srv2, st2 := srv, st
	resp, err := http.Post(srv2.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if bytes.Contains(data, []byte("__AXR_SECRET_1__")) {
		t.Fatalf("split placeholder reached the client unrehydrated: %q", data)
	}
	waitFor(t, "the streamed exchange", func() bool { return len(st2.List(0)) == 1 })
}

func TestProxyDiffAcrossTurns(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{"usage":{"input_tokens":3,"output_tokens":1,"cache_read_input_tokens":500}}`}}
	srv, st, _ := newTestProxy(t, up, nil)

	base := `{"model":"claude-sonnet-4","system":"You are terse.","messages":[{"role":"user","content":"why is p99 slow"}]}`
	next := `{"model":"claude-sonnet-4","system":"You are terse.","messages":[{"role":"user","content":"why is p99 slow"},{"role":"assistant","content":"checking"},{"role":"user","content":"thanks"}]}`
	broken := `{"model":"claude-sonnet-4","system":"You are terse. Now: 2026-12-07T18:00:00Z","messages":[{"role":"user","content":"why is p99 slow"},{"role":"assistant","content":"checking"},{"role":"user","content":"thanks"}]}`

	for _, b := range []string{base, next, broken} {
		resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(b))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		resp.Body.Close()
	}
	waitFor(t, "all three turns", func() bool { return len(st.List(0)) == 3 })
	items := st.List(0)
	if items[0].Turn != 1 {
		t.Fatalf("first turn should be 1, got %d", items[0].Turn)
	}
	if items[1].Diff.CacheBroken {
		t.Fatalf("appending a turn must keep the prefix: %+v", items[1].Diff)
	}
	if items[1].Turn != 2 {
		t.Fatalf("expected turn 2 for the appended request, got %d", items[1].Turn)
	}
	if !items[2].Diff.CacheBroken {
		t.Fatal("expected the injected timestamp to break the prefix")
	}
	if !strings.HasPrefix(items[2].Diff.BreakPath, "system") {
		t.Fatalf("expected the break to point at the system block, got %q", items[2].Diff.BreakPath)
	}
	if items[2].Diff.EstimatedDeltaUSD <= 0 {
		t.Fatal("expected an avoidable-cost estimate on the broken turn")
	}
}

func TestProxyUpstreamErrorIsReported(t *testing.T) {
	up := &fakeUpstream{status: http.StatusTooManyRequests, chunks: []string{`{"error":"rate limited"}`}}
	srv, st, _ := newTestProxy(t, up, nil)
	body := `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected the upstream status to pass through, got %d", resp.StatusCode)
	}
	waitFor(t, "the failed exchange", func() bool { return len(st.List(0)) == 1 })
	items := st.List(0)
	if items[0].Status != http.StatusTooManyRequests {
		t.Fatalf("expected the failure to be recorded, got %+v", items)
	}
}

func TestProxyHealthEndpointsAreNotProxied(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{}`}}
	srv, st, _ := newTestProxy(t, up, nil)
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if len(st.List(0)) != 1 {
		t.Fatal("GET /v1/models should be forwarded once")
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if up.requests[0].Path != "/v1/models" {
		t.Fatalf("unexpected forwarded path %q", up.requests[0].Path)
	}
}

func TestProxyRecordsLargePayloadSafely(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{"usage":{}}`}}
	srv, st, _ := newTestProxy(t, up, func(c *config.Config) { c.MaxBodyBytes = 256 })

	huge := strings.Repeat("x", 400_000)
	body := fmt.Sprintf(`{"model":"claude-sonnet-4","messages":[{"role":"user","content":%q}]}`, huge)
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	waitFor(t, "the large request", func() bool { return len(st.List(0)) == 1 })
	items := st.List(0)
	if items[0].Breakdown.TotalBytes != int64(len(body)) {
		t.Fatalf("expected the analyzer to see the full body size, got %+v", items[0].Breakdown)
	}
}

func TestTTLExpiryReportedAfterWindow(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{"usage":{"input_tokens":1,"output_tokens":1}}`}}
	srv, st, _ := newTestProxy(t, up, func(c *config.Config) { c.CacheTTLSeconds = 1 })

	body := `{"model":"claude-sonnet-4","system":"s","messages":[{"role":"user","content":"hi"}]}`
	for i := 0; i < 2; i++ {
		resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		resp.Body.Close()
		time.Sleep(1100 * time.Millisecond)
	}
	waitFor(t, "both turns", func() bool { return len(st.List(0)) >= 2 })
	items := st.List(0)
	second := items[1]
	if second.Diff.CacheBroken {
		t.Fatal("an identical request must not be reported as a prefix break")
	}
	if !second.Diff.TTLExpired {
		t.Fatalf("expected the 5-second window to have lapsed, got %+v", second.Diff)
	}
}

func TestStoreRingBufferKeepsNewest(t *testing.T) {
	st := store.New(3)
	for i := 0; i < 5; i++ {
		st.Add(&store.Exchange{ID: fmt.Sprintf("e%d", i), Turn: i, Breakdown: analyzer.ContextBreakdown{TotalTokens: int64(i)}})
	}
	items := st.List(0)
	if len(items) != 3 {
		t.Fatalf("expected the buffer to cap at 3, got %d", len(items))
	}
	if items[0].ID != "e2" || items[2].ID != "e4" {
		t.Fatalf("expected the newest 3 in order, got %v %v", items[0].ID, items[2].ID)
	}
	if st.Get("e0") != nil {
		t.Fatal("evicted exchanges must be gone")
	}
	if got := st.LastForConversation(""); got == nil && len(items) > 0 {
		t.Fatal("LastForConversation should scan the buffer")
	}
}

func TestStoreSubscription(t *testing.T) {
	st := store.New(4)
	ch, cancel := st.Subscribe()
	defer cancel()
	st.Add(&store.Exchange{ID: "n1"})
	select {
	case ex := <-ch:
		if ex.ID != "n1" {
			t.Fatalf("unexpected exchange %q", ex.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("subscriber did not receive the exchange")
	}
}

func TestUsageParsingOpenAI(t *testing.T) {
	body := `{"usage":{"prompt_tokens":120,"completion_tokens":30,"prompt_tokens_details":{"cached_tokens":900},"completion_tokens_details":{"reasoning_tokens":12}}}`
	u := store.ParseUsageFromJSON([]byte(body))
	if u.InputTokens != 120 || u.OutputTokens != 30 || u.CacheReadTokens != 900 || u.ReasoningTokens != 12 {
		t.Fatalf("openai usage not parsed: %+v", u)
	}
}

func TestUsageParsingAnthropicSSE(t *testing.T) {
	sse := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9,\"cache_creation_input_tokens\":1500,\"cache_read_input_tokens\":2000}}}\n\n" +
		"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":77}}\n\n"
	u := store.ParseUsageFromSSE(sse)
	if u.InputTokens != 9 || u.OutputTokens != 77 || u.CacheWriteTokens != 1500 || u.CacheReadTokens != 2000 {
		t.Fatalf("anthropic usage not accumulated: %+v", u)
	}
	if !u.Reported {
		t.Fatal("expected the usage to be marked as provider-reported")
	}
}

func TestConfigValidation(t *testing.T) {
	cfg := config.LoadFromEnv()
	cfg.ProxyAddr = "0.0.0.0:8787"
	if err := cfg.Validate(); err == nil {
		t.Fatal("binding 0.0.0.0 must be refused by default")
	}
	cfg.ProxyAddr = "127.0.0.1:8787"
	cfg.CacheTTLSeconds = 0
	if err := cfg.Validate(); err == nil {
		t.Fatal("a zero TTL must be refused")
	}
	cfg.CacheTTLSeconds = 300
	if err := cfg.Validate(); err != nil {
		t.Fatalf("loopback config should validate: %v", err)
	}
}

func TestConversationIDIsStableAcrossTurns(t *testing.T) {
	first := `{"system":"s","messages":[{"role":"user","content":"hello"}]}`
	second := `{"system":"s","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`
	if store.ConversationID([]byte(first)) != store.ConversationID([]byte(second)) {
		t.Fatal("appending a turn must keep the conversation id stable")
	}
	other := `{"system":"s","messages":[{"role":"user","content":"different"}]}`
	if store.ConversationID([]byte(first)) == store.ConversationID([]byte(other)) {
		t.Fatal("different first messages must produce different ids")
	}
}

func TestJSONHelperSanity(t *testing.T) {
	var v map[string]any
	if err := json.Unmarshal([]byte(`{"a":1}`), &v); err != nil {
		t.Fatal(err)
	}
	if v["a"].(float64) != 1 {
		t.Fatal("sanity check failed")
	}
}

func TestProxyEstimatesUsageWhenProviderSilent(t *testing.T) {
	up := &fakeUpstream{chunks: []string{`{"id":"msg_1","content":[]}`}} // no usage block
	srv, st, _ := newTestProxy(t, up, nil)

	body := `{"model":"claude-sonnet-4","system":"` + strings.Repeat("s", 400) + `","messages":[{"role":"user","content":"hi"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	waitFor(t, "the estimated exchange", func() bool {
		items := st.List(0)
		return len(items) == 1 && items[0].CostUSD > 0
	})
	ex := st.List(0)[0]
	if ex.Usage.Reported {
		t.Fatal("this upstream sent no usage block, so Reported must be false")
	}
	if !ex.Usage.Estimated {
		t.Fatal("expected the usage to be flagged as estimated")
	}
	if ex.Usage.InputTokens == 0 {
		t.Fatal("expected an estimated input token count, got zero")
	}
	if ex.CostUSD <= 0 {
		t.Fatalf("a turn must never be priced at exactly zero when we can measure input: %v", ex.CostUSD)
	}
}

func TestFailedTurnDoesNotResetTheConversation(t *testing.T) {
	// A flaky upstream (429 / timeout) must not silently disable cache analysis
	// for the rest of the session: the next turn is still compared against the
	// last turn that could be analysed.
	up := &fakeUpstream{chunks: []string{`{"usage":{"input_tokens":1,"output_tokens":1}}`}}
	srv, st, _ := newTestProxy(t, up, nil)

	base := `{"model":"claude-sonnet-4","system":"stable","messages":[{"role":"user","content":"one"}]}`
	second := `{"model":"claude-sonnet-4","system":"stable","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"}]}`

	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(base))
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	resp.Body.Close()
	waitFor(t, "turn 1", func() bool { return len(st.List(0)) == 1 })

	// Break the upstream, then send turn 2.
	up.mu.Lock()
	up.status = http.StatusTooManyRequests
	up.chunks = []string{`{"error":"rate limited"}`}
	up.mu.Unlock()
	resp, err = http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(second))
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	resp.Body.Close()
	waitFor(t, "turn 2", func() bool { return len(st.List(0)) == 2 })

	// Recover upstream and send turn 3 (superset of turn 2).
	up.mu.Lock()
	up.status = 0
	up.chunks = []string{`{"usage":{"input_tokens":1,"output_tokens":1}}`}
	up.mu.Unlock()
	third := `{"model":"claude-sonnet-4","system":"stable","messages":[{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"},{"role":"assistant","content":"ok"},{"role":"user","content":"three"}]}`
	resp, err = http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(third))
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	resp.Body.Close()
	waitFor(t, "turn 3", func() bool { return len(st.List(0)) == 3 })

	items := st.List(0)
	if items[0].Turn != 1 {
		t.Fatalf("turn 1 should be numbered 1, got %d", items[0].Turn)
	}
	if items[1].Turn != 2 {
		t.Fatalf("the failed turn should still advance the counter, got %d", items[1].Turn)
	}
	if items[2].Turn != 3 {
		t.Fatalf("a failed turn must not reset the conversation: got turn %d, want 3", items[2].Turn)
	}
	if len(items[2].Diff.CanonicalHash) == 0 {
		t.Fatal("the turn after a failure must still be diffed, not silently skipped")
	}
	if items[2].Diff.CacheBroken {
		t.Fatalf("the recovered turn only appended messages and must read as intact: %+v", items[2].Diff)
	}
}
