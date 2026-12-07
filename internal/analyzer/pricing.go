package analyzer

// PrefixKind selects which price column to use.
type PrefixKind int

const (
	// PrefixInput is a plain, uncached input token.
	PrefixInput PrefixKind = iota
	// PrefixCacheWrite is a token written into the cache (Anthropic 1.25x input,
	// OpenAI 1x input).
	PrefixCacheWrite
	// PrefixCacheRead is a cache hit (Anthropic 0.1x input, OpenAI 0.25-0.5x).
	PrefixCacheRead
)

// Price is a per-million-token price row in USD.
type Price struct {
	Model      string  `json:"model"`
	Input      float64 `json:"input_usd_per_mtok"`
	Output     float64 `json:"output_usd_per_mtok"`
	CacheRead  float64 `json:"cache_read_usd_per_mtok"`
	CacheWrite float64 `json:"cache_write_usd_per_mtok"`
	Matched    string  `json:"matched"`
}

// Cost converts a token count into USD for the requested class.
func (p Price) Cost(tokens int64, kind PrefixKind) float64 {
	perMtok := p.Input
	switch kind {
	case PrefixCacheRead:
		perMtok = p.CacheRead
	case PrefixCacheWrite:
		perMtok = p.CacheWrite
	}
	return float64(tokens) / 1_000_000 * perMtok
}

// CostOfUsage prices a full usage record (input, output, cache read/write).
func (p Price) CostOfUsage(in, out, cacheRead, cacheWrite int64) float64 {
	return float64(in)/1e6*p.Input +
		float64(out)/1e6*p.Output +
		float64(cacheRead)/1e6*p.CacheRead +
		float64(cacheWrite)/1e6*p.CacheWrite
}

// priceTable holds built-in list prices. They are editable at runtime through
// AGENTXRAY_PRICING_JSON; the table is a convenience, never a billing authority.
var priceTable = []Price{
	{Model: "claude-opus-4", Input: 15, Output: 75, CacheRead: 1.5, CacheWrite: 18.75},
	{Model: "claude-sonnet-4", Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
	{Model: "claude-haiku-4", Input: 1, Output: 5, CacheRead: 0.1, CacheWrite: 1.25},
	{Model: "claude-3-7-sonnet", Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
	{Model: "claude-3-5-sonnet", Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75},
	{Model: "gpt-5", Input: 1.25, Output: 10, CacheRead: 0.125, CacheWrite: 1.25},
	{Model: "gpt-4.1", Input: 2, Output: 8, CacheRead: 0.5, CacheWrite: 2},
	{Model: "gpt-4o", Input: 2.5, Output: 10, CacheRead: 1.25, CacheWrite: 2.5},
	{Model: "o3", Input: 2, Output: 8, CacheRead: 0.5, CacheWrite: 2},
	{Model: "gemini-2.5-pro", Input: 1.25, Output: 10, CacheRead: 0.31, CacheWrite: 1.25},
	{Model: "gemini-2.5-flash", Input: 0.3, Output: 2.5, CacheRead: 0.075, CacheWrite: 0.3},
}

// DefaultPrice resolves a model id to its price row with longest-prefix matching.
func DefaultPrice(model string) Price {
	if model == "" {
		model = "claude-sonnet-4"
	}
	best := Price{}
	bestLen := 0
	for _, row := range priceTable {
		if len(row.Model) > bestLen && hasPrefixFold(model, row.Model) {
			best, bestLen = row, len(row.Model)
		}
	}
	if bestLen == 0 {
		// Unknown model: assume a mid-tier Anthropic row so the dashboard is still
		// directionally right rather than showing zero.
		best = Price{Model: "claude-sonnet-4", Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75, Matched: "fallback"}
		return best
	}
	best.Matched = best.Model
	return best
}

// ApplyOverrides merges AGENTXRAY_PRICING_JSON rows on top of the built-in table.
func ApplyOverrides(overrides map[string]struct {
	Input, Output, CacheRead, CacheWrite *float64
}) {
	for model, o := range overrides {
		for i := range priceTable {
			if priceTable[i].Model != model {
				continue
			}
			if o.Input != nil {
				priceTable[i].Input = *o.Input
			}
			if o.Output != nil {
				priceTable[i].Output = *o.Output
			}
			if o.CacheRead != nil {
				priceTable[i].CacheRead = *o.CacheRead
			}
			if o.CacheWrite != nil {
				priceTable[i].CacheWrite = *o.CacheWrite
			}
		}
	}
}

// PriceTable exposes a copy of the current table for the settings panel.
func PriceTable() []Price {
	out := make([]Price, len(priceTable))
	copy(out, priceTable)
	return out
}

func hasPrefixFold(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	return equalFold(s[:len(prefix)], prefix)
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
