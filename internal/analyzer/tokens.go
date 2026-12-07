package analyzer

import "unicode/utf8"

// EstimateTokens is a dependency-free token estimator tuned for the two shapes
// that dominate agent traffic: dense English/code (≈4 bytes per token) and CJK
// text (≈1 token per character). It is intentionally cheap: the dashboard shows
// relative composition, not a billing substitute.
func EstimateTokens(s string) int64 {
	var ascii, wide, other int
	for _, r := range s {
		switch {
		case r < utf8.RuneSelf:
			ascii++
		case r >= 0x2E80: // CJK, Hangul, full-width forms, most emoji blocks
			wide++
		default:
			other++
		}
	}
	return int64((ascii+3)/4 + wide + other/2)
}

// EstimateTokensBytes is EstimateTokens over a byte slice.
func EstimateTokensBytes(b []byte) int64 { return EstimateTokens(string(b)) }
