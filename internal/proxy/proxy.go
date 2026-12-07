package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"agent-xray/internal/analyzer"
	"agent-xray/internal/config"
	"agent-xray/internal/notify"
	"agent-xray/internal/redactor"
	"agent-xray/internal/store"
	"agent-xray/internal/trace"
)

// hop-by-hop headers must not be forwarded by a proxy (RFC 7230 §6.1).
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	"Content-Length",
}

// Proxy is the transparent BASE_URL front-end: it forwards to the real upstream,
// taps the request/response for analysis, redacts secrets outbound, and
// rehydrates placeholders inbound without buffering the SSE stream.
type Proxy struct {
	cfg      config.Config
	store    *store.Store
	redactor *redactor.Redactor
	tracker  *analyzer.TTLTracker
	client   *http.Client
	tracers  *trace.Writer
	notifier *notify.Notifier
}

// SetNotifier attaches a terminal warning sink. It is optional: with no notifier
// the proxy still records everything for the dashboard.
func (p *Proxy) SetNotifier(n *notify.Notifier) { p.notifier = n }

// Tracker exposes the prompt-cache TTL tracker so the dashboard can show the
// live countdown for the newest turn.
func (p *Proxy) Tracker() *analyzer.TTLTracker { return p.tracker }

// New creates the proxy handler.
func New(cfg config.Config, st *store.Store, red *redactor.Redactor, tracer *trace.Writer) (*Proxy, error) {
	if cfg.UpstreamAnthropicURL == "" || cfg.UpstreamOpenAIURL == "" {
		return nil, errors.New("upstream URLs must be configured")
	}
	p := &Proxy{
		cfg:      cfg,
		store:    st,
		redactor: red,
		tracker:  analyzer.NewTTLTracker(time.Duration(cfg.CacheTTLSeconds) * time.Second),
		tracers:  tracer,
		client: &http.Client{
			Timeout: 0, // agent streams can legitimately run for many minutes
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   15 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          64,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
				ResponseHeaderTimeout: 10 * time.Minute,
				DisableCompression:    true, // we set Accept-Encoding: identity ourselves
			},
		},
	}
	return p, nil
}

// UpstreamFor decides which provider a path belongs to. The agents all talk to
// the same local address, so the request shape is the only dispatcher.
func (p *Proxy) UpstreamFor(r *http.Request, body []byte) (string, string) {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/_anthropic/"):
		return strings.TrimPrefix(p.cfg.UpstreamAnthropicURL, "/"), strings.TrimPrefix(path, "/_anthropic")
	case strings.HasPrefix(path, "/_openai/"):
		return strings.TrimPrefix(p.cfg.UpstreamOpenAIURL, "/"), strings.TrimPrefix(path, "/_openai")
	case strings.HasPrefix(path, "/v1/messages"), path == "/v1/messages/count_tokens":
		return p.cfg.UpstreamAnthropicURL, path
	case strings.HasPrefix(path, "/v1/chat/completions"),
		strings.HasPrefix(path, "/v1/responses"),
		strings.HasPrefix(path, "/v1/completions"),
		strings.HasPrefix(path, "/v1/embeddings"),
		strings.HasPrefix(path, "/v1/models"),
		strings.HasPrefix(path, "/v1/images"):
		return p.cfg.UpstreamOpenAIURL, path
	case strings.HasPrefix(path, "/v1beta/"), strings.HasPrefix(path, "/v1/projects/"):
		if p.cfg.UpstreamGeminiURL != "" {
			return p.cfg.UpstreamGeminiURL, path
		}
		return p.cfg.UpstreamOpenAIURL, path
	}
	// Header-based fallbacks: anthropic-beta / x-api-key => Anthropic.
	if r.Header.Get("anthropic-version") != "" || r.Header.Get("anthropic-beta") != "" {
		return p.cfg.UpstreamAnthropicURL, path
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") && r.Header.Get("anthropic-version") == "" {
		if len(body) > 0 && bytes.Contains(body, []byte(`"max_tokens"`)) && !bytes.Contains(body, []byte(`"max_completion_tokens"`)) {
			return p.cfg.UpstreamAnthropicURL, path
		}
		return p.cfg.UpstreamOpenAIURL, path
	}
	return p.cfg.UpstreamAnthropicURL, path
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()

	body, readErr := readBody(r, p.cfg.MaxBodyBytes)
	if readErr != nil {
		http.Error(w, "agent-xray: request body read failed: "+readErr.Error(), http.StatusBadGateway)
		return
	}

	upstream, path := p.UpstreamFor(r, body.Appendix)
	original := body.All

	// --- outbound redaction -------------------------------------------------
	outbound := original
	redactions := 0
	if p.cfg.RedactSecrets && len(original) > 0 {
		if out, n := p.redactor.Redact(string(original)); n > 0 {
			outbound = []byte(out)
			redactions = n
		}
	}

	ex := &store.Exchange{
		ID:           fmt.Sprintf("x%d-%d", time.Now().UnixNano(), p.store.NextSeq()),
		StartedAt:    started,
		Method:       r.Method,
		Path:         path,
		Upstream:     upstream,
		RequestBytes: int64(len(original)),
		Redactions:   redactions,
		Protocol:     "unknown",
		Turn:         1,
	}

	// --- request analysis ---------------------------------------------------
	var reqForDiff []byte
	if len(outbound) > 0 && looksJSON(r.Header.Get("Content-Type"), outbound) {
		if bd, err := analyzer.AnalyzePayload(outbound); err == nil {
			ex.Breakdown = bd
			ex.Model = bd.Model
			ex.Protocol = bd.Protocol
		}
		reqForDiff = outbound
	} else if len(outbound) > 0 {
		ex.Protocol = "raw"
	}
	if ex.Model == "" {
		ex.Model = store.ParseModel(outbound)
	}
	ex.ConvID = store.ConversationID(outbound)
	if ex.ConvID == "" {
		ex.ConvID = strings.TrimPrefix(strings.Split(r.Header.Get("Authorization"), " ")[0], "") + path
	}

	// Keep the analysable snapshot on the exchange before forwarding, so a failed
	// request still carries its body and can serve as the baseline for the next
	// turn's diff.
	ex.RequestBodyHead = head(outbound, 200_000)
	ex.CacheSnapshot = reqForDiff

	// --- prompt cache diff against the previous turn ------------------------
	if len(reqForDiff) > 0 {
		// Compare against the newest turn that could actually be analysed; a
		// request that failed upstream must not reset the conversation.
		if prev := p.store.LastComparable(ex.ConvID); prev != nil {
			ex.Turn = prev.Turn + 1
			price := analyzer.DefaultPrice(ex.Model)
			remain, tracked := p.tracker.Remaining(prev.TTLKey, started)
			diff := analyzer.DiffRequests(prev.CacheSnapshot, reqForDiff,
				p.cfg.CacheTTLSeconds, price, tracked && remain <= 0)
			if tracked {
				diff.TTLRemainingSec = int64(remain.Seconds())
				diff.TTLExpired = remain <= 0
			}
			ex.Diff = diff
		}
	}

	// --- forward ------------------------------------------------------------
	outReq, err := http.NewRequestWithContext(r.Context(), r.Method, upstream+path, bytes.NewReader(outbound))
	if err != nil {
		http.Error(w, "agent-xray: build upstream request: "+err.Error(), http.StatusBadGateway)
		return
	}
	copyHeaders(outReq.Header, r.Header)
	outReq.Header.Del("Accept-Encoding")
	outReq.Header.Set("Accept-Encoding", "identity")
	outReq.Host = hostOf(upstream)
	outReq.ContentLength = int64(len(outbound))
	if r.URL.RawQuery != "" {
		outReq.URL.RawQuery = r.URL.RawQuery
	}

	resp, err := p.client.Do(outReq)
	if err != nil {
		ex.Status = http.StatusBadGateway
		ex.Error = err.Error()
		ex.DurationMS = time.Since(started).Milliseconds()
		p.finish(w, ex)
		http.Error(w, "agent-xray: upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ex.Status = resp.StatusCode
	ex.Stream = isEventStream(resp.Header.Get("Content-Type"))
	if !ex.Stream && len(outbound) > 0 && bytes.Contains(outbound, []byte(`"stream":true`)) {
		ex.Stream = true
	}

	// Publish the turn as soon as the upstream answers, so the dashboard shows it
	// while the stream is still running; finish() replaces it with final numbers.
	// The store gets a copy: this struct is still being filled in below.
	p.store.Add(store.Snapshot(ex))

	copyHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Length") // rehydration changes length
	if ex.Stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
	}

	flusher, _ := w.(http.Flusher)
	w.WriteHeader(resp.StatusCode)

	var tapped bytes.Buffer
	var firstByte time.Time
	writeChunk := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		if firstByte.IsZero() {
			firstByte = time.Now()
			ex.TTFBMS = firstByte.Sub(started).Milliseconds()
		}
		_, err := w.Write(b)
		if flusher != nil {
			flusher.Flush()
		}
		return err
	}

	if ex.Stream {
		sr := redactor.NewStreamRehydrator(p.redactor)
		buf := make([]byte, 32*1024)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				tapped.Write(chunk)
				if err := writeChunk(sr.Write(chunk)); err != nil {
					break
				}
			}
			if rerr != nil {
				if tail := sr.Flush(); len(tail) > 0 {
					_ = writeChunk(tail)
				}
				if rerr != io.EOF {
					ex.Error = rerr.Error()
				}
				break
			}
		}
	} else {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		if rerr != nil {
			ex.Error = rerr.Error()
		}
		tapped.Write(raw)
		payload := raw
		if p.cfg.RedactSecrets {
			payload = []byte(p.redactor.Rehydrate(string(raw)))
		}
		if err := writeChunk(payload); err != nil {
			ex.Error = err.Error()
		}
	}

	ex.DurationMS = time.Since(started).Milliseconds()
	ex.ResponseBytes = int64(tapped.Len())
	bodyText := tapped.String()
	if ex.Stream {
		ex.Usage = store.ParseUsageFromSSE(bodyText)
		ex.EventCount = strings.Count(bodyText, "data:")
	} else {
		ex.Usage = store.ParseUsageFromJSON(tapped.Bytes())
	}
	if !ex.Usage.Reported {
		// The provider did not tell us how it billed this turn. Rather than showing
		// a reassuring $0.0000, price the input we can actually measure (the analysed
		// request) and flag it as an estimate.
		ex.Usage = store.Usage{
			InputTokens: ex.Breakdown.TotalTokens,
			Estimated:   true,
		}
	}
	ex.Price = analyzer.DefaultPrice(ex.Model)
	ex.CostUSD = round6(ex.Price.CostOfUsage(
		ex.Usage.InputTokens, ex.Usage.OutputTokens, ex.Usage.CacheReadTokens, ex.Usage.CacheWriteTokens))
	// A non-zero cache-read count means the provider served part of the prefix from
	// cache. It says nothing about whether the rest of the prefix survived; that is
	// Diff.CacheBroken, computed independently.
	ex.CacheRead = ex.Usage.CacheReadTokens > 0
	// The request body was already stored before forwarding (a failed request must
	// keep its baseline), so only the response side is filled in here.
	ex.ResponseBodyHead = head([]byte(bodyText), 120_000)

	if p.notifier != nil && ex.ConvID != "" {
		kind := ""
		if ex.Diff.CacheBroken {
			kind = "break"
		}
		p.notifier.Observe(ex.ConvID, notify.Event{
			Kind:       kind,
			Turn:       ex.Turn,
			Model:      ex.Model,
			BreakPath:  ex.Diff.BreakPath,
			BreakByte:  ex.Diff.BreakOffset,
			DeltaUSD:   ex.Diff.EstimatedDeltaUSD,
			Multiple:   ex.Diff.CostMultiple,
			TTLSeconds: p.cfg.CacheTTLSeconds,
			Tokens:     ex.Breakdown.PrefixTokens,
		})
	}

	if len(reqForDiff) > 0 && ex.ConvID != "" {
		// The provider caches the prefix this turn wrote, so the TTL window for the
		// conversation restarts now. A cache hit means the provider just refreshed
		// that same entry, which is the same clock.
		p.tracker.Observe(ex.ConvID, time.Now())
		ex.TTLKey = ex.ConvID
	}

	p.finish(nil, ex)
}

// finish publishes the completed exchange in place of the placeholder added when
// the upstream answered, and appends the trace line when tracing is enabled.
func (p *Proxy) finish(_ http.ResponseWriter, ex *store.Exchange) {
	published := store.Snapshot(ex)
	if !p.store.Update(published) {
		p.store.Add(published)
	}
	if p.tracers != nil {
		p.tracers.Write(ex)
	}
}

func readBody(r *http.Request, max int64) (*bodyBuffer, error) {
	if r.Body == nil {
		return &bodyBuffer{}, nil
	}
	defer r.Body.Close()
	limited := io.LimitReader(r.Body, 64<<20)
	all, err := io.ReadAll(limited)
	if err != nil {
		return &bodyBuffer{All: all}, err
	}
	buf := &bodyBuffer{All: all}
	if int64(len(all)) > max {
		buf.Appendix = all[:max]
	} else {
		buf.Appendix = all
	}
	return buf, nil
}

// bodyBuffer keeps the full body (needed for redaction/replay) plus the capped
// copy used for analysis output.
type bodyBuffer struct {
	All      []byte
	Appendix []byte
}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
	for _, h := range hopHeaders {
		dst.Del(h)
	}
}

func isEventStream(ct string) bool {
	return strings.Contains(strings.ToLower(ct), "text/event-stream")
}

func looksJSON(contentType string, body []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "json") {
		return true
	}
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) > 1 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func hostOf(rawURL string) string {
	u := strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://")
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	return u
}

func head(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n])
}

func round6(f float64) float64 { return float64(int(f*1e6+0.5)) / 1e6 }
