package redactor

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"
)

// Rules are named credential patterns. Each one is anchored on a real prefix so
// false positives stay low even on large code-heavy prompts.
var Rules = []struct {
	Name string
	Re   *regexp.Regexp
}{
	{"anthropic", regexp.MustCompile(`sk-ant-(?:api\d{2}-)?[A-Za-z0-9_\-]{20,}`)},
	{"openai", regexp.MustCompile(`sk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_\-]{20,}`)},
	{"github", regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{16,}`)},
	{"github-fine", regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)},
	{"aws-akid", regexp.MustCompile(`(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}`)},
	{"aws-secret", regexp.MustCompile(`(?i)aws_?secret_?access_?key\s*[=:]\s*["']?([A-Za-z0-9/+=]{40})`)},
	{"slack", regexp.MustCompile(`xox[abprs]-[A-Za-z0-9\-]{10,}`)},
	{"google", regexp.MustCompile(`AIza[0-9A-Za-z_\-]{35}`)},
	{"stripe", regexp.MustCompile(`(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`)},
	{"huggingface", regexp.MustCompile(`hf_[A-Za-z0-9]{30,}`)},
	{"npm", regexp.MustCompile(`npm_[A-Za-z0-9]{30,}`)},
	{"jwt", regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{10,}\.eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}`)},
	{"private-key", regexp.MustCompile(`-----BEGIN (?:RSA |EC |OPENSSH |PGP |DSA )?PRIVATE KEY-----`)},
	{"bearer", regexp.MustCompile(`(?i)bearer\s+([A-Za-z0-9\-._~+/]{20,}=*)`)},
	{"basic-auth", regexp.MustCompile(`(?i)authorization:\s*basic\s+([A-Za-z0-9+/]{16,}={0,2})`)},
	{"db-url", regexp.MustCompile(`(?i)\b(?:postgres|postgresql|mysql|mongodb(?:\+srv)?|redis|amqp)://[^\s:@/]+:[^\s@/]+@`)},
	{"ssh-pass", regexp.MustCompile(`(?i)(?:password|passwd|pwd)\s*[=:]\s*["']([^\s"']{8,})["']`)},
}

var emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
var entropyCandidateRe = regexp.MustCompile(`[A-Za-z0-9+/_\-]{32,}`)

// Redactor masks sensitive values outbound and restores them locally on inbound
// responses, keyed by a placeholder that survives SSE chunk boundaries.
type Redactor struct {
	mu                  sync.RWMutex
	secretToPlaceholder map[string]string
	placeholderToSecret map[string]string
	counter             int
	highEntropy         bool
	withEmail           bool
	secretCount         int
	budgetBytes         int64
	saturated           bool
}

// Options configures a Redactor.
type Options struct {
	HighEntropy bool
	Email       bool
	// BudgetBytes caps the total length of secrets kept in memory; once exceeded
	// the redactor stops recording and reports a saturated vault.
	BudgetBytes int64
}

// New creates an ephemeral in-memory secret redactor with all detectors enabled.
func New() *Redactor { return NewWithOptions(Options{HighEntropy: true, BudgetBytes: 4 << 20}) }

// NewWithOptions creates a redactor with explicit detector settings.
func NewWithOptions(o Options) *Redactor {
	if o.BudgetBytes <= 0 {
		o.BudgetBytes = 4 << 20
	}
	return &Redactor{
		secretToPlaceholder: map[string]string{},
		placeholderToSecret: map[string]string{},
		highEntropy:         o.HighEntropy,
		withEmail:           o.Email,
		budgetBytes:         o.BudgetBytes,
	}
}

// Stat is the vault summary shown in the UI.
type Stat struct {
	Secrets   int   `json:"secrets"`
	Bytes     int64 `json:"bytes"`
	Saturated bool  `json:"saturated"`
}

// Stat returns the vault counters.
func (r *Redactor) Stat() Stat {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var bytes int64
	for s := range r.secretToPlaceholder {
		bytes += int64(len(s))
	}
	return Stat{Secrets: len(r.secretToPlaceholder), Bytes: bytes, Saturated: r.saturated || bytes >= r.budgetBytes}
}

// Redact replaces recognized secrets with deterministic placeholders.
func (r *Redactor) Redact(input string) (string, int) {
	if r == nil {
		return input, 0
	}
	count := 0
	out := input
	for _, rule := range Rules {
		name := rule.Name
		re := rule.Re
		out = re.ReplaceAllStringFunc(out, func(match string) string {
			// Keep the key name / header prefix, mask only the credential body.
			prefix, secret := splitCredential(name, match)
			if secret == "" {
				return match
			}
			ph, ok := r.placeholder(name, secret)
			if !ok {
				return match
			}
			count++
			return prefix + ph
		})
	}
	if r.withEmail {
		out = emailRe.ReplaceAllStringFunc(out, func(match string) string {
			ph, ok := r.placeholder("email", match)
			if !ok {
				return match
			}
			count++
			return ph
		})
	}
	if r.highEntropy {
		out = entropyCandidateRe.ReplaceAllStringFunc(out, func(match string) string {
			if !looksSecret(match) {
				return match
			}
			ph, ok := r.placeholder("entropy", match)
			if !ok {
				return match
			}
			count++
			return ph
		})
	}
	return out, count
}

// splitCredential separates a non-secret lead-in (e.g. "Authorization: Bearer ")
// from the credential itself so the redacted text still reads correctly.
func splitCredential(rule, match string) (string, string) {
	switch rule {
	case "bearer":
		if i := strings.Index(strings.ToLower(match), "bearer"); i >= 0 {
			rest := match[i+len("bearer"):]
			trimmed := strings.TrimLeft(rest, " \t")
			return match[:len(match)-len(trimmed)], trimmed
		}
	case "basic-auth":
		if i := strings.Index(strings.ToLower(match), "basic"); i >= 0 {
			rest := match[i+len("basic"):]
			trimmed := strings.TrimLeft(rest, " \t")
			return match[:len(match)-len(trimmed)], trimmed
		}
	case "aws-secret", "ssh-pass":
		if i := strings.Index(match, "="); i >= 0 {
			return match[:i+1], strings.Trim(match[i+1:], ` "'`)
		}
		if i := strings.Index(match, ":"); i >= 0 {
			return match[:i+1], strings.Trim(match[i+1:], ` "'`)
		}
	case "db-url":
		// postgres://user:password@host -> keep the scheme, user and the "@"
		if at := strings.LastIndex(match, "@"); at >= 0 {
			head := match[:at]
			if c := strings.LastIndex(head, ":"); c >= 0 {
				return match[:c+1], match[c+1 : at+1]
			}
		}
	}
	return "", match
}

// placeholder returns (and records) the placeholder for a secret value.
func (r *Redactor) placeholder(rule, secret string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ph, ok := r.secretToPlaceholder[secret]; ok {
		return ph, true
	}
	var used int64
	for s := range r.secretToPlaceholder {
		used += int64(len(s))
	}
	if used+int64(len(secret)) > r.budgetBytes {
		r.saturated = true
		return "", false
	}
	r.counter++
	ph := fmt.Sprintf("__AXR_SECRET_%d__", r.counter)
	r.secretToPlaceholder[secret] = ph
	r.placeholderToSecret[ph] = secret
	r.secretCount++
	return ph, true
}

// Rehydrate restores redacted placeholders back to original secrets locally.
func (r *Redactor) Rehydrate(input string) string {
	if r == nil || input == "" {
		return input
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.placeholderToSecret) == 0 {
		return input
	}
	out := input
	for ph, secret := range r.placeholderToSecret {
		if strings.Contains(out, ph) {
			out = strings.ReplaceAll(out, ph, secret)
		}
	}
	return out
}

// Placeholders lists the active placeholders (for the UI vault panel).
func (r *Redactor) Placeholders() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.placeholderToSecret))
	for ph := range r.placeholderToSecret {
		out = append(out, ph)
	}
	return out
}

// looksSecret is a Shannon-entropy + charset heuristic that rejects prose,
// paths, and identifiers that merely happen to be long.
func looksSecret(cand string) bool {
	var digits, upper, lower, symbols int
	for _, c := range cand {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c >= 'A' && c <= 'Z':
			upper++
		case c >= 'a' && c <= 'z':
			lower++
		default:
			symbols++
		}
	}
	if digits < 4 {
		return false
	}
	if upper == 0 || lower == 0 {
		// All-lower hex or all-upper base32 still qualifies if mixed with symbols.
		if symbols == 0 {
			return false
		}
	}
	classes := 0
	for _, n := range []int{digits, upper, lower, symbols} {
		if n > 0 {
			classes++
		}
	}
	if classes < 3 {
		return false
	}
	return entropy(cand) >= 3.6
}

func entropy(s string) float64 {
	if len(s) == 0 {
		return 0
	}
	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}
	var e float64
	total := float64(len(s))
	for _, c := range counts {
		if c == 0 {
			continue
		}
		p := float64(c) / total
		e -= p * math.Log2(p)
	}
	return e
}

// --- streaming -------------------------------------------------------------

// maxPlaceholderLen bounds the tail we must hold back to catch a placeholder
// that straddles two SSE chunks.
const maxPlaceholderLen = 32

const placeholderMarker = "__AXR_SECRET_"

var completePlaceholderRe = regexp.MustCompile(`^__AXR_SECRET_[0-9]+__$`)

// StreamRehydrator restores placeholders inside a byte stream that may split
// them across chunk boundaries. Feed every chunk, Flush at the end.
type StreamRehydrator struct {
	r       *Redactor
	pending string
}

// NewStreamRehydrator wraps a redactor for chunked (SSE) rehydration.
func NewStreamRehydrator(r *Redactor) *StreamRehydrator {
	return &StreamRehydrator{r: r}
}

// Write rehydrates as much of chunk as is safe and returns the bytes to emit now.
func (s *StreamRehydrator) Write(chunk []byte) []byte {
	if s == nil || s.r == nil {
		return chunk
	}
	buf := s.pending + string(chunk)
	s.pending = ""
	if buf == "" {
		return nil
	}
	if hold := partialPlaceholderTail(buf); hold > 0 {
		s.pending = buf[len(buf)-hold:]
		buf = buf[:len(buf)-hold]
	}
	if buf == "" {
		return nil
	}
	return []byte(s.r.Rehydrate(buf))
}

// Flush returns whatever tail was held back.
func (s *StreamRehydrator) Flush() []byte {
	if s == nil || s.pending == "" {
		return nil
	}
	out := s.r.Rehydrate(s.pending)
	s.pending = ""
	return []byte(out)
}

// partialPlaceholderTail returns the length of the longest trailing fragment
// that a later chunk could still complete into a placeholder.
func partialPlaceholderTail(s string) int {
	// A placeholder that is already complete at the tail is safe to emit now.
	if i := strings.LastIndex(s, placeholderMarker); i >= 0 && completePlaceholderRe.MatchString(s[i:]) {
		return 0
	}
	maxLen := maxPlaceholderLen
	if len(s) < maxLen {
		maxLen = len(s)
	}
	for k := maxLen; k > 0; k-- {
		if isPlaceholderPrefix(s[len(s)-k:]) {
			return k
		}
	}
	return 0
}

// isPlaceholderPrefix reports whether t could be the beginning of a placeholder:
// a prefix of the marker itself, or the marker followed by digits and at most one
// underscore of the closing "__".
func isPlaceholderPrefix(t string) bool {
	if t == "" {
		return false
	}
	if len(t) <= len(placeholderMarker) {
		return strings.HasPrefix(placeholderMarker, t)
	}
	if !strings.HasPrefix(t, placeholderMarker) {
		return false
	}
	rest := t[len(placeholderMarker):]
	digits := 0
	for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return false
	}
	tail := rest[digits:]
	return tail == "" || tail == "_"
}
