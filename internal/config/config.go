package config

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
)

// Config holds runtime settings for the local transparent proxy and Web UI.
type Config struct {
	ProxyAddr            string
	UIAddr               string
	UpstreamAnthropicURL string
	UpstreamOpenAIURL    string
	UpstreamGeminiURL    string
	CacheTTLSeconds      int64
	RedactSecrets        bool
	// RedactHighEntropy enables the heuristic high-entropy detector on top of the
	// named credential patterns. It masks opaque blobs that are not part of the
	// fixed rule set, at the cost of occasionally masking hashes in code.
	RedactHighEntropy bool
	// RedactEmail masks e-mail addresses on the outbound path (PII).
	RedactEmail bool
	// OpenUI launches the default browser on `serve`.
	OpenUI bool
	// DemoTrace seeds the dashboard with a synthetic multi-turn conversation so the
	// UI (and README screenshots) have something to show offline.
	DemoTrace bool
	// TraceDir, when set, appends every exchange as one JSONL line.
	TraceDir string
	// MaxBodyBytes caps how much of a request/response body is retained in memory.
	MaxBodyBytes int64
	// BufferSize is the number of exchanges kept in the ring buffer.
	BufferSize int
	// PricingJSON optionally overrides the per-model price table.
	PricingJSON string
	// TerminalAlerts prints cache warnings to stderr (on by default: a warning
	// nobody sees is not a warning).
	TerminalAlerts bool
	// TTLWarnSeconds is how long before cache expiry the terminal warns.
	TTLWarnSeconds int64
}

// LoadFromEnv loads configuration from environment variables with safe loopback defaults.
func LoadFromEnv() Config {
	return Config{
		ProxyAddr:            envOrDefault("AGENTXRAY_PROXY_ADDR", "127.0.0.1:8787"),
		UIAddr:               envOrDefault("AGENTXRAY_UI_ADDR", "127.0.0.1:8788"),
		UpstreamAnthropicURL: envOrDefault("UPSTREAM_ANTHROPIC_URL", "https://api.anthropic.com"),
		UpstreamOpenAIURL:    envOrDefault("UPSTREAM_OPENAI_URL", "https://api.openai.com"),
		UpstreamGeminiURL:    envOrDefault("UPSTREAM_GEMINI_URL", "https://generativelanguage.googleapis.com"),
		CacheTTLSeconds:      envInt64OrDefault("AGENTXRAY_CACHE_TTL_SECONDS", 300),
		RedactSecrets:        envBoolOrDefault("AGENTXRAY_REDACT_SECRETS", true),
		RedactHighEntropy:    envBoolOrDefault("AGENTXRAY_REDACT_HIGH_ENTROPY", true),
		RedactEmail:          envBoolOrDefault("AGENTXRAY_REDACT_EMAIL", false),
		OpenUI:               envBoolOrDefault("AGENTXRAY_OPEN_UI", false),
		DemoTrace:            envBoolOrDefault("AGENTXRAY_DEMO_TRACE", false),
		TraceDir:             envOrDefault("AGENTXRAY_TRACE_DIR", ""),
		MaxBodyBytes:         envInt64OrDefault("AGENTXRAY_MAX_BODY_BYTES", 8<<20),
		BufferSize:           int(envInt64OrDefault("AGENTXRAY_BUFFER_SIZE", 200)),
		PricingJSON:          envOrDefault("AGENTXRAY_PRICING_JSON", ""),
		TerminalAlerts:       envBoolOrDefault("AGENTXRAY_TERMINAL_ALERTS", true),
		TTLWarnSeconds:       envInt64OrDefault("AGENTXRAY_TTL_WARN_SECONDS", 60),
	}
}

// Validate makes sure the defaults cannot silently expose the proxy to a LAN.
func (c Config) Validate() error {
	for _, addr := range []string{c.ProxyAddr, c.UIAddr} {
		host := hostOf(addr)
		if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
			return &BindError{Addr: addr}
		}
	}
	if c.CacheTTLSeconds <= 0 {
		return &TTLError{Value: c.CacheTTLSeconds}
	}
	if c.BufferSize <= 0 {
		return &BufferError{Value: c.BufferSize}
	}
	return nil
}

// BindError reports a non-loopback bind address.
type BindError struct{ Addr string }

func (e *BindError) Error() string {
	return "refusing to bind " + e.Addr + " (set AGENTXRAY_ALLOW_PUBLIC_BIND=1 to override at your own risk)"
}

// TTLError reports an invalid cache TTL.
type TTLError struct{ Value int64 }

func (e *TTLError) Error() string {
	return "invalid AGENTXRAY_CACHE_TTL_SECONDS: " + strconv.FormatInt(e.Value, 10)
}

// BufferError reports an invalid ring buffer size.
type BufferError struct{ Value int }

func (e *BufferError) Error() string {
	return "invalid AGENTXRAY_BUFFER_SIZE: " + strconv.Itoa(e.Value)
}

func hostOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return strings.Trim(addr[:i], "[]")
	}
	return addr
}

// AllowPublicBind reports whether the operator explicitly opted into a non-loopback bind.
func AllowPublicBind() bool {
	return envBoolOrDefault("AGENTXRAY_ALLOW_PUBLIC_BIND", false)
}

// ProxyURL is the ANTHROPIC_BASE_URL / OPENAI_BASE_URL value to hand to a child agent.
func (c Config) ProxyURL() string {
	if strings.HasPrefix(c.ProxyAddr, "127.0.0.1") || strings.HasPrefix(c.ProxyAddr, "localhost") {
		return "http://" + c.ProxyAddr
	}
	return "http://" + c.ProxyAddr
}

// UIURL is the DevTools address.
func (c Config) UIURL() string { return "http://" + c.UIAddr }

// PricingOverrides decodes AGENTXRAY_PRICING_JSON into a model -> price map.
func (c Config) PricingOverrides() map[string]PriceOverride {
	if strings.TrimSpace(c.PricingJSON) == "" {
		return nil
	}
	var out map[string]PriceOverride
	if err := json.Unmarshal([]byte(c.PricingJSON), &out); err != nil {
		return nil
	}
	return out
}

// PriceOverride is a partial price row; unset fields inherit the built-in table.
type PriceOverride struct {
	Input      *float64 `json:"input_usd_per_mtok"`
	Output     *float64 `json:"output_usd_per_mtok"`
	CacheRead  *float64 `json:"cache_read_usd_per_mtok"`
	CacheWrite *float64 `json:"cache_write_usd_per_mtok"`
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt64OrDefault(key string, fallback int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func envBoolOrDefault(key string, fallback bool) bool {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return parsed
}
