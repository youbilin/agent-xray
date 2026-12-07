package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"agent-xray/internal/analyzer"
	"agent-xray/internal/config"
	"agent-xray/internal/demo"
	"agent-xray/internal/notify"
	"agent-xray/internal/proxy"
	"agent-xray/internal/redactor"
	"agent-xray/internal/store"
	"agent-xray/internal/trace"
	"agent-xray/internal/ui"
)

// version is overridden at build time by GoReleaser (-X main.version={{.Tag}}).
// The value here is the fallback for `go run` and `go build` from a checkout, and
// must match the version reported by the release it is closest to.
var version = "v0.2.1"

func printHelp() {
	fmt.Printf(`agentxray (%s) - Local AI Agent Traffic & Prompt Cache Inspector

Usage:
  agentxray serve                Start the proxy and the DevTools dashboard
  agentxray wrap <cmd> [args]    Run a coding agent with BASE_URL pointed at the proxy
  agentxray claude [args]        Shortcut for: wrap claude [args]
  agentxray codex [args]         Shortcut for: wrap codex [args]
  agentxray opencode [args]      Shortcut for: wrap opencode [args]
  agentxray export [--format html|jsonl|json] [-o FILE] [--addr HOST:PORT]
                                 Save the running session (default: jsonl)
  agentxray --check              Validate config, embedded UI, analyzer and redactor
  agentxray --version            Print version
  agentxray --help               Show this help

Environment:
  AGENTXRAY_PROXY_ADDR            proxy listen address   (default 127.0.0.1:8787)
  AGENTXRAY_UI_ADDR               dashboard address      (default 127.0.0.1:8788)
  UPSTREAM_ANTHROPIC_URL          Anthropic upstream     (default https://api.anthropic.com)
  UPSTREAM_OPENAI_URL             OpenAI upstream        (default https://api.openai.com)
  AGENTXRAY_CACHE_TTL_SECONDS     prompt cache window    (default 300)
  AGENTXRAY_REDACT_SECRETS        outbound secret masking (default true)
  AGENTXRAY_TRACE_DIR             append JSONL traces here
  AGENTXRAY_TERMINAL_ALERTS       cache warnings on stderr (default true)
  AGENTXRAY_TTL_WARN_SECONDS      warn this long before expiry (default 60)
  AGENTXRAY_OPEN_UI               open the dashboard on start (default false)
`, version)
}

// applyPricingOverrides merges AGENTXRAY_PRICING_JSON into the built-in table.
func applyPricingOverrides(cfg config.Config) {
	raw := cfg.PricingOverrides()
	if len(raw) == 0 {
		return
	}
	overrides := make(map[string]struct {
		Input, Output, CacheRead, CacheWrite *float64
	}, len(raw))
	for model, o := range raw {
		overrides[model] = struct {
			Input, Output, CacheRead, CacheWrite *float64
		}{Input: o.Input, Output: o.Output, CacheRead: o.CacheRead, CacheWrite: o.CacheWrite}
	}
	analyzer.ApplyOverrides(overrides)
}

// startAlertLoop ticks the notifier once a second so the 5-minute cache window
// produces a warning before it lapses, not after. It returns a stop func.
func (rt *runtime) startAlertLoop() func() {
	if rt.notifier == nil || !rt.cfg.TerminalAlerts {
		return func() {}
	}
	ttl := time.Duration(rt.cfg.CacheTTLSeconds) * time.Second
	done := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-ticker.C:
				rt.notifier.Tick(now, ttl)
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// isTerminal reports whether w is a character device, so colour escapes are only
// written to a real console and never into a log file or a pipe.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// runtime holds everything a `serve` or `wrap` invocation needs.
type runtime struct {
	cfg      config.Config
	store    *store.Store
	red      *redactor.Redactor
	tracer   *trace.Writer
	notifier *notify.Notifier
}

func boot(cfg config.Config) (*runtime, error) {
	if err := cfg.Validate(); err != nil && !config.AllowPublicBind() {
		return nil, err
	}
	applyPricingOverrides(cfg)
	tracer, err := trace.NewWriter(cfg.TraceDir)
	if err != nil {
		return nil, fmt.Errorf("trace writer: %w", err)
	}
	red := redactor.NewWithOptions(redactor.Options{
		HighEntropy: cfg.RedactHighEntropy,
		Email:       cfg.RedactEmail,
		BudgetBytes: 8 << 20,
	})
	return &runtime{
		cfg:    cfg,
		store:  store.New(cfg.BufferSize),
		red:    red,
		tracer: tracer,
		notifier: notify.New(os.Stderr, notify.Options{
			Enabled:    cfg.TerminalAlerts,
			WarnBefore: time.Duration(cfg.TTLWarnSeconds) * time.Second,
			Color:      isTerminal(os.Stderr),
		}),
	}, nil
}

// startServers binds both listeners and returns a shutdown func.
func (rt *runtime) startServers() (func(), error) {
	proxyHandler, err := proxy.New(rt.cfg, rt.store, rt.red, rt.tracer)
	if err != nil {
		return nil, err
	}
	uiHandler, err := ui.NewServer(rt.cfg, rt.store, rt.red, rt.tracer, proxyHandler.Tracker())
	if err != nil {
		return nil, err
	}
	proxyHandler.SetNotifier(rt.notifier)
	stopAlerts := rt.startAlertLoop()

	proxyLn, err := net.Listen("tcp", rt.cfg.ProxyAddr)
	if err != nil {
		return nil, fmt.Errorf("proxy listen %s: %w", rt.cfg.ProxyAddr, err)
	}
	uiLn, err := net.Listen("tcp", rt.cfg.UIAddr)
	if err != nil {
		_ = proxyLn.Close()
		return nil, fmt.Errorf("ui listen %s: %w", rt.cfg.UIAddr, err)
	}

	proxySrv := &http.Server{Handler: proxyHandler, ReadHeaderTimeout: 15 * time.Second}
	uiSrv := &http.Server{Handler: uiHandler, ReadHeaderTimeout: 15 * time.Second}

	go func() {
		if err := proxySrv.Serve(proxyLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("proxy server stopped: %v", err)
		}
	}()
	go func() {
		if err := uiSrv.Serve(uiLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("ui server stopped: %v", err)
		}
	}()

	if rt.cfg.DemoTrace {
		demo.Seed(rt.store)
	}
	log.Printf("proxy  → http://%s   (ANTHROPIC_BASE_URL / OPENAI_BASE_URL)", rt.cfg.ProxyAddr)
	log.Printf("dashboard → %s", rt.cfg.UIURL())

	return func() {
		stopAlerts()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = proxySrv.Shutdown(ctx)
		_ = uiSrv.Shutdown(ctx)
		if rt.tracer != nil {
			_ = rt.tracer.Close()
		}
	}, nil
}

func runServe(cfg config.Config) error {
	rt, err := boot(cfg)
	if err != nil {
		return err
	}
	shutdown, err := rt.startServers()
	if err != nil {
		return err
	}
	defer shutdown()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	fmt.Println("\nshutting down")
	return nil
}

// runWrap launches a child agent with the proxy injected as its BASE_URL.
func runWrap(cfg config.Config, argv []string) error {
	if len(argv) == 0 {
		return errors.New("wrap needs a command, e.g. agentxray wrap claude")
	}
	bin, err := exec.LookPath(argv[0])
	if err != nil {
		return fmt.Errorf("cannot find %q in PATH: %w", argv[0], err)
	}

	rt, err := boot(cfg)
	if err != nil {
		return err
	}
	shutdown, err := rt.startServers()
	if err != nil {
		return err
	}
	defer shutdown()

	base := rt.cfg.ProxyURL()
	cmd := exec.Command(bin, argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = withProxyEnv(os.Environ(), base)

	log.Printf("launching %s with ANTHROPIC_BASE_URL=%s", argv[0], base)
	if err := cmd.Start(); err != nil {
		return err
	}

	// Forward Ctrl-C to the child instead of dying ourselves.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	select {
	case s := <-sigCh:
		_ = cmd.Process.Signal(s)
		<-done
		return nil
	case err := <-done:
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				log.Printf("%s exited with status %d", argv[0], exitErr.ExitCode())
				return nil
			}
			return err
		}
		return nil
	}
}

// withProxyEnv returns env with both provider base URLs pointed at the proxy and
// any conflicting third-party routing preserved as a separate variable.
func withProxyEnv(env []string, base string) []string {
	out := make([]string, 0, len(env)+6)
	for _, kv := range env {
		key := kv
		if i := strings.Index(kv, "="); i >= 0 {
			key = kv[:i]
		}
		switch key {
		case "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "OPENAI_API_BASE",
			"ANTHROPIC_API_URL", "AGENTXRAY_ORIGINAL_ANTHROPIC_BASE_URL":
			continue
		case "NO_PROXY", "no_proxy":
			out = append(out, kv+",127.0.0.1,localhost")
			continue
		}
		out = append(out, kv)
	}
	out = append(out,
		"ANTHROPIC_BASE_URL="+base,
		"OPENAI_BASE_URL="+base,
		"OPENAI_API_BASE="+base,
		"AGENTXRAY_ORIGINAL_ANTHROPIC_BASE_URL="+firstNonEmpty(envValue(env, "ANTHROPIC_BASE_URL"), "https://api.anthropic.com"),
		"AGENTXRAY_PROXY="+base,
	)
	return out
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			return strings.TrimPrefix(kv, key+"=")
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func runSelfCheck(cfg config.Config) error {
	rt, err := boot(cfg)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if _, err := proxy.New(cfg, rt.store, rt.red, nil); err != nil {
		return fmt.Errorf("proxy init failed: %w", err)
	}
	if _, err := ui.NewServer(cfg, rt.store, rt.red, nil, analyzer.NewTTLTracker(time.Duration(cfg.CacheTTLSeconds)*time.Second)); err != nil {
		return fmt.Errorf("ui init failed: %w", err)
	}

	payload := []byte(`{"model":"claude-sonnet-4","system":[{"type":"text","text":"rules","cache_control":{"type":"ephemeral"}}],` +
		`"tools":[{"name":"mcp__jira__search","description":"search"},{"name":"Read","description":"read"}],` +
		`"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	breakdown, err := analyzer.AnalyzePayload(payload)
	if err != nil {
		return fmt.Errorf("analyzer check failed: %w", err)
	}
	if breakdown.TotalTokens == 0 || len(breakdown.Segments) == 0 {
		return errors.New("analyzer produced an empty breakdown")
	}
	if len(breakdown.ToolGroups) != 2 {
		return fmt.Errorf("expected 2 tool groups (mcp + builtin), got %d", len(breakdown.ToolGroups))
	}

	diff := analyzer.DiffRequests(
		[]byte(`{"system":"a","messages":[{"role":"user","content":"x"}]}`),
		[]byte(`{"system":"b","messages":[{"role":"user","content":"x"}]}`), 240, analyzer.DefaultPrice("claude-sonnet-4"), false)
	if !diff.CacheBroken || diff.BreakPath == "" {
		return fmt.Errorf("diff check failed: %+v", diff)
	}

	red := redactor.New()
	masked, count := red.Redact("token=sk-ant-api03-abcdefghijklmnopqrstuvwxyz012345 key=AKIAIOSFODNN7EXAMPLE")
	restored := red.Rehydrate(masked)
	if count < 2 || strings.Contains(masked, "AKIAIOSFODNN7EXAMPLE") {
		return fmt.Errorf("redactor failed to mask (%d matched): %s", count, masked)
	}
	if !strings.Contains(restored, "AKIAIOSFODNN7EXAMPLE") {
		return errors.New("redactor round-trip failed")
	}
	sr := redactor.NewStreamRehydrator(red)
	var streamed string
	for _, part := range []string{"__AXR_", "SECRET_1", "__ and tail"} {
		streamed += string(sr.Write([]byte(part)))
	}
	streamed += string(sr.Flush())
	if !strings.Contains(streamed, "sk-ant-") {
		return fmt.Errorf("streaming rehydration failed: %q", streamed)
	}

	fmt.Printf("agentxray %s self-check OK\n", version)
	fmt.Printf("  proxy        %s\n", cfg.ProxyAddr)
	fmt.Printf("  dashboard    %s\n", cfg.UIURL())
	fmt.Printf("  tokens       %d (system %d, tools %d, history %d)\n",
		breakdown.TotalTokens, breakdown.SystemTokens, breakdown.McpSchemaTokens, breakdown.HistoryTokens)
	fmt.Printf("  cache break  %s @%d\n", diff.BreakPath, diff.BreakOffset)
	fmt.Printf("  redactor     %d rules, %d masked, stream-safe\n", len(redactor.Rules), count)
	return nil
}

// runExport renders the live session by asking the running dashboard for it, so
// the CLI and the browser produce byte-identical, already-redacted output.
func runExport(cfg config.Config, args []string) error {
	format := "jsonl"
	out := ""
	addr := cfg.UIAddr
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--format", "-f":
			if i+1 < len(args) {
				format = args[i+1]
				i++
			}
		case "-o", "--output":
			if i+1 < len(args) {
				out = args[i+1]
				i++
			}
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		}
	}
	switch format {
	case "html", "jsonl", "json":
	default:
		return fmt.Errorf("unknown format %q (expected html, jsonl or json)", format)
	}

	url := "http://" + addr + "/api/export?format=" + format
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("no dashboard on %s (is `agentxray serve` running?): %w", addr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("export failed: %s", resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}

	if out == "" {
		switch format {
		case "html":
			out = "agent-xray-report.html"
		case "jsonl":
			out = "agent-xray-trace.jsonl"
		default:
			out = "agent-xray-session.json"
		}
	}
	if err := os.WriteFile(out, data, 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s (%d bytes, %s)\n", out, len(data), format)
	return nil
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("agentxray: ")

	if len(os.Args) < 2 {
		printHelp()
		return
	}

	cfg := config.LoadFromEnv()
	args := os.Args[1:]
	switch args[0] {
	case "--help", "-h", "help":
		printHelp()
	case "--version", "-v", "version":
		fmt.Println(version)
	case "--check", "check":
		if err := runSelfCheck(cfg); err != nil {
			log.Fatal(err)
		}
	case "serve":
		if err := runServe(cfg); err != nil {
			log.Fatal(err)
		}
	case "wrap":
		if err := runWrap(cfg, args[1:]); err != nil {
			log.Fatal(err)
		}
	case "claude", "codex", "opencode", "gemini":
		if err := runWrap(cfg, append([]string{args[0]}, args[1:]...)); err != nil {
			log.Fatal(err)
		}
	case "export":
		if err := runExport(cfg, args[1:]); err != nil {
			log.Fatal(err)
		}
	default:
		// Unknown first token that exists in PATH is treated as a wrapped command.
		if _, err := exec.LookPath(args[0]); err == nil {
			if err := runWrap(cfg, args); err != nil {
				log.Fatal(err)
			}
			return
		}
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", args[0])
		printHelp()
		os.Exit(1)
	}
}
