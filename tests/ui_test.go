package tests

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agent-xray/internal/analyzer"
	"agent-xray/internal/config"
	"agent-xray/internal/redactor"
	"agent-xray/internal/store"
	"agent-xray/internal/trace"
	"agent-xray/internal/ui"
)

func newDashboard(t *testing.T, tracer *trace.Writer) (*httptest.Server, *store.Store) {
	t.Helper()
	cfg := config.Config{
		ProxyAddr: "127.0.0.1:8787", UIAddr: "127.0.0.1:8788",
		CacheTTLSeconds: 300, RedactSecrets: true, BufferSize: 50,
	}
	st := store.New(cfg.BufferSize)
	red := redactor.New()
	tracker := analyzer.NewTTLTracker(300 * time.Second)
	srv, err := ui.NewServer(cfg, st, red, tracer, tracker)
	if err != nil {
		t.Fatalf("ui.NewServer: %v", err)
	}
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return hs, st
}

func TestUIRendersEmbeddedDashboard(t *testing.T) {
	hs, _ := newDashboard(t, nil)
	resp, err := http.Get(hs.URL + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	for _, marker := range []string{"agent", "context composition", "prompt cache", "EventSource"} {
		if !strings.Contains(string(body), marker) {
			t.Errorf("dashboard HTML is missing %q", marker)
		}
	}
}

func TestUIEndpoints(t *testing.T) {
	hs, st := newDashboard(t, nil)
	st.Add(&store.Exchange{
		ID: "u1", Turn: 1, Model: "claude-sonnet-4", Status: 200,
		Breakdown: analyzer.ContextBreakdown{TotalTokens: 100, Segments: []analyzer.Segment{
			{Name: "system prompt", Kind: analyzer.KindSystem, Tokens: 100, Share: 1},
		}},
		Diff:    analyzer.CacheDiffResult{CacheBroken: true, BreakPath: "system"},
		CostUSD: 0.01,
		Usage:   store.Usage{CacheReadTokens: 10, Reported: true},
	})

	for _, path := range []string{"/api/health", "/api/stats", "/api/exchanges", "/api/vault", "/api/pricing"} {
		resp, err := http.Get(hs.URL + path)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Errorf("%s returned %d", path, resp.StatusCode)
		}
	}

	resp, err := http.Get(hs.URL + "/api/exchange?id=u1")
	if err != nil {
		t.Fatalf("detail: %v", err)
	}
	var detail struct {
		Exchange store.Exchange `json:"exchange"`
		TTL      map[string]any `json:"ttl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	resp.Body.Close()
	if detail.Exchange.ID != "u1" {
		t.Fatalf("wrong exchange returned: %+v", detail.Exchange)
	}
	if _, ok := detail.TTL["rebuild_usd"]; !ok {
		t.Fatalf("expected a cost estimate in the ttl payload, got %+v", detail.TTL)
	}

	resp, _ = http.Get(hs.URL + "/api/exchange?id=nope")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("unknown id must 404, got %d", resp.StatusCode)
	}
}

func TestUIExportFormats(t *testing.T) {
	hs, st := newDashboard(t, nil)
	for i := 0; i < 3; i++ {
		st.Add(&store.Exchange{
			ID: "e" + string(rune('a'+i)), Turn: i + 1, Model: "claude-sonnet-4", Status: 200,
			Breakdown:       analyzer.ContextBreakdown{TotalTokens: int64(100 * (i + 1))},
			CostUSD:         0.001 * float64(i+1),
			RequestBodyHead: `{"messages":[]}`,
		})
	}

	for _, format := range []string{"html", "jsonl", "json"} {
		resp, err := http.Get(hs.URL + "/api/export?format=" + format)
		if err != nil {
			t.Fatalf("export %s: %v", format, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || len(body) == 0 {
			t.Fatalf("export %s returned %d with %d bytes", format, resp.StatusCode, len(body))
		}
		if format == "html" && !strings.Contains(string(body), "<!DOCTYPE html>") {
			t.Errorf("html export is not a document")
		}
		if format == "jsonl" && strings.Count(string(body), "\n") < 3 {
			t.Errorf("jsonl export should have one line per exchange")
		}
	}

	resp, _ := http.Get(hs.URL + "/api/export?format=exe")
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("unknown format must 400, got %d", resp.StatusCode)
	}
}

func TestUIClearRequiresPost(t *testing.T) {
	hs, st := newDashboard(t, nil)
	st.Add(&store.Exchange{ID: "x"})

	resp, _ := http.Get(hs.URL + "/api/clear")
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/clear must be rejected, got %d", resp.StatusCode)
	}
	if len(st.List(0)) != 1 {
		t.Error("a rejected clear must not empty the buffer")
	}

	resp, _ = http.Post(hs.URL+"/api/clear", "application/json", nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("POST /api/clear failed: %d", resp.StatusCode)
	}
	if len(st.List(0)) != 0 {
		t.Error("POST /api/clear should empty the buffer")
	}
}

func TestTraceWriterProducesRedactedJSONLAndHTML(t *testing.T) {
	dir := t.TempDir()
	w, err := trace.NewWriter(dir)
	if err != nil {
		t.Fatalf("trace.NewWriter: %v", err)
	}
	ex := &store.Exchange{
		ID: "t1", Seq: 1, Turn: 1, Model: "claude-sonnet-4", Status: 200,
		StartedAt:       time.Now(),
		Breakdown:       analyzer.ContextBreakdown{TotalTokens: 10},
		Usage:           store.Usage{InputTokens: 1, OutputTokens: 2},
		CostUSD:         0.002,
		RequestBodyHead: `{"k":"__AXR_SECRET_1__"}`,
	}
	w.Write(ex)
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	files, _ := filepath.Glob(filepath.Join(dir, "trace-*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("expected one trace file, got %v", files)
	}
	data, _ := os.ReadFile(files[0])
	if !strings.Contains(string(data), `"seq":1`) {
		t.Errorf("trace line missing seq: %s", data)
	}

	report, err := w.WriteHTMLReport([]*store.Exchange{ex})
	if err != nil {
		t.Fatalf("WriteHTMLReport: %v", err)
	}
	html, _ := os.ReadFile(report)
	for _, marker := range []string{"<!DOCTYPE html>", "Turns", "Context composition"} {
		if !strings.Contains(string(html), marker) {
			t.Errorf("report is missing %q", marker)
		}
	}
	if strings.Contains(string(html), "<script") {
		t.Error("exported report must not contain scripts")
	}
}

func TestNilTraceWriterIsSafe(t *testing.T) {
	var w *trace.Writer
	w.Write(&store.Exchange{ID: "x"}) // must not panic
	if err := w.Close(); err != nil {
		t.Fatalf("nil Close should be a no-op, got %v", err)
	}
}

func TestProxyStoresRedactedRequestBody(t *testing.T) {
	secret := "sk-ant-api03-abcdefghijklmnopqrstuvwxyz"
	up := &fakeUpstream{chunks: []string{`{"usage":{}}`}}
	srv, st, _ := newTestProxy(t, up, nil)

	body := `{"model":"claude-sonnet-4","messages":[{"role":"user","content":"my key is ` + secret + `"}]}`
	resp, err := http.Post(srv.URL+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	waitFor(t, "the exchange", func() bool { return len(st.List(0)) == 1 })
	stored := st.List(0)[0].RequestBodyHead
	if strings.Contains(stored, secret) {
		t.Fatalf("the retained request body leaks the secret: %s", stored)
	}
	if !strings.Contains(stored, "__AXR_SECRET_") {
		t.Fatalf("expected the retained body to carry the placeholder, got %s", stored)
	}
}
