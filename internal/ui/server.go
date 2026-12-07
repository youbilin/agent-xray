package ui

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agent-xray/internal/analyzer"
	"agent-xray/internal/config"
	"agent-xray/internal/redactor"
	"agent-xray/internal/store"
	"agent-xray/internal/trace"
)

//go:embed assets/index.html
var embeddedAssets embed.FS

// Server serves the embedded DevTools dashboard and its JSON/SSE endpoints.
type Server struct {
	cfg      config.Config
	store    *store.Store
	redactor *redactor.Redactor
	tracer   *trace.Writer
	tracker  *analyzer.TTLTracker
	started  time.Time
	mux      *http.ServeMux
}

// NewServer builds the dashboard handler.
func NewServer(cfg config.Config, st *store.Store, red *redactor.Redactor, tracer *trace.Writer, tracker *analyzer.TTLTracker) (*Server, error) {
	s := &Server{
		cfg: cfg, store: st, redactor: red, tracer: tracer, tracker: tracker,
		started: time.Now(), mux: http.NewServeMux(),
	}
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		return nil, err
	}

	s.mux.Handle("/", http.FileServer(http.FS(sub)))
	s.mux.HandleFunc("/api/health", s.handleHealth)
	s.mux.HandleFunc("/api/stats", s.handleStats)
	s.mux.HandleFunc("/api/exchanges", s.handleExchanges)
	s.mux.HandleFunc("/api/exchange", s.handleExchange)
	s.mux.HandleFunc("/api/stream", s.handleStream)
	s.mux.HandleFunc("/api/clear", s.handleClear)
	s.mux.HandleFunc("/api/vault", s.handleVault)
	s.mux.HandleFunc("/api/pricing", s.handlePricing)
	s.mux.HandleFunc("/api/export", s.handleExport)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"proxy":   s.cfg.ProxyAddr,
		"ui":      s.cfg.UIAddr,
		"uptime":  int64(time.Since(s.started).Seconds()),
		"tracing": s.tracer != nil,
	})
}

func (s *Server) handleStats(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.store.Stats())
}

func (s *Server) handleExchanges(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	items := s.store.List(limit)
	// The list endpoint omits the big body strings; the detail endpoint carries them.
	out := make([]map[string]any, 0, len(items))
	for _, ex := range items {
		out = append(out, map[string]any{
			"id": ex.ID, "seq": ex.Seq, "turn": ex.Turn, "conv_id": ex.ConvID,
			"started_at": ex.StartedAt, "model": ex.Model, "path": ex.Path,
			"status": ex.Status, "stream": ex.Stream, "protocol": ex.Protocol,
			"request_bytes": ex.RequestBytes, "response_bytes": ex.ResponseBytes,
			"tokens": ex.Breakdown.TotalTokens, "cost_usd": ex.CostUSD,
			"cache_read": ex.CacheRead, "broken": ex.Diff.CacheBroken,
			"break_path": ex.Diff.BreakPath, "duration_ms": ex.DurationMS,
			"ttfb_ms": ex.TTFBMS, "redactions": ex.Redactions,
			"composition": kindTotals(ex.Breakdown),
			"error":       ex.Error,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"exchanges": out, "stats": s.store.Stats()})
}

func (s *Server) handleExchange(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	ex := s.store.Get(id)
	if ex == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown exchange"})
		return
	}
	// Rehydrate bodies for local display only: nothing leaves the machine.
	resp := ex.ResponseBodyHead
	reqBody := ex.RequestBodyHead
	if s.cfg.RedactSecrets {
		resp = s.redactor.Rehydrate(resp)
		reqBody = s.redactor.Rehydrate(reqBody)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exchange":      ex,
		"request_body":  reqBody,
		"response_body": resp,
		"ttl":           s.ttlFor(ex),
	})
}

func (s *Server) ttlFor(ex *store.Exchange) map[string]any {
	price := analyzer.DefaultPrice(ex.Model)
	prefixTokens := ex.Breakdown.PrefixTokens
	if prefixTokens == 0 {
		prefixTokens = ex.Breakdown.TotalTokens
	}
	cached := price.Cost(prefixTokens, analyzer.PrefixCacheRead)
	rebuild := price.Cost(prefixTokens, analyzer.PrefixCacheWrite)

	// Prefer the live tracker; fall back to the value captured with the exchange
	// (demo data and replayed traces have no live timer).
	remaining := int64(-1)
	expired := false
	if ex.TTLKey != "" {
		if rem, ok := s.tracker.Remaining(ex.TTLKey, time.Now()); ok {
			remaining, expired = int64(rem.Seconds()), rem <= 0
		}
	}
	if remaining < 0 && ex.Diff.TTLRemainingSec > 0 {
		remaining, expired = ex.Diff.TTLRemainingSec, ex.Diff.TTLExpired
	}
	return map[string]any{
		"tracked":       remaining >= 0,
		"ttl_seconds":   s.cfg.CacheTTLSeconds,
		"cached_usd":    round6(cached),
		"rebuild_usd":   round6(rebuild),
		"delta_usd":     round6(rebuild - cached),
		"multiple":      multiple(cached, rebuild),
		"remaining_sec": remaining,
		"expired":       expired,
	}
}

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, cancel := s.store.Subscribe()
	defer cancel()

	if _, err := w.Write([]byte("event: ready\ndata: {}\n\n")); err != nil {
		return
	}
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case ex, open := <-ch:
			if !open {
				return
			}
			payload, err := json.Marshal(map[string]any{
				"id": ex.ID, "seq": ex.Seq, "turn": ex.Turn, "model": ex.Model,
				"tokens": ex.Breakdown.TotalTokens, "cost_usd": ex.CostUSD,
				"cache_read": ex.CacheRead, "broken": ex.Diff.CacheBroken,
				"stats": s.store.Stats(),
			})
			if err != nil {
				continue
			}
			if _, err := w.Write([]byte("event: exchange\ndata: " + string(payload) + "\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	s.store.Clear()
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (s *Server) handleVault(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"stat":         s.redactor.Stat(),
		"placeholders": s.redactor.Placeholders(),
	})
}

func (s *Server) handlePricing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"table": analyzer.PriceTable()})
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	format := r.URL.Query().Get("format")
	items := s.store.List(0)
	switch format {
	case "html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="agent-xray-report.html"`)
		_, _ = w.Write([]byte(trace.RenderHTML("agent-xray session report", items)))
	case "jsonl":
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Disposition", `attachment; filename="agent-xray-trace.jsonl"`)
		enc := json.NewEncoder(w)
		for _, ex := range items {
			_ = enc.Encode(ex)
		}
	case "json":
		writeJSON(w, http.StatusOK, items)
	default:
		http.Error(w, "format must be html, jsonl or json", http.StatusBadRequest)
	}
}

func round6(f float64) float64 { return float64(int(f*1e6+0.5)) / 1e6 }

// kindTotals collapses the segments into per-kind sums for the rail's strip chart.
func kindTotals(bd analyzer.ContextBreakdown) []map[string]any {
	order := []string{analyzer.KindSystem, analyzer.KindToolSchema, analyzer.KindHistory, analyzer.KindToolResult, analyzer.KindThinking, analyzer.KindImage, analyzer.KindInput}
	sums := map[string]int64{}
	for _, s := range bd.Segments {
		sums[s.Kind] += s.Tokens
	}
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		if v := sums[k]; v > 0 {
			out = append(out, map[string]any{"kind": k, "tokens": v})
		}
	}
	return out
}

func multiple(cached, rebuild float64) float64 {
	if cached <= 0 {
		return 0
	}
	return float64(int(rebuild/cached*10+0.5)) / 10
}

var _ = strings.TrimSpace
