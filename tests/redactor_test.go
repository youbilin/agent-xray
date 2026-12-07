package tests

import (
	"strings"
	"testing"

	"agent-xray/internal/redactor"
)

func TestRedactorRoundTrip(t *testing.T) {
	r := redactor.New()
	input := "Authorization: Bearer sk-liveSecretToken1234567890 and ghp_DemoToken9876543210"
	masked, count := r.Redact(input)
	if count != 2 {
		t.Fatalf("expected 2 redacted tokens, got %d (%s)", count, masked)
	}
	if masked == input {
		t.Fatalf("expected secrets to be masked")
	}
	if strings.Contains(masked, "ghp_DemoToken9876543210") || strings.Contains(masked, "sk-liveSecretToken1234567890") {
		t.Fatalf("leaked a secret: %s", masked)
	}
	restored := r.Rehydrate(masked)
	if restored != input {
		t.Fatalf("expected exact rehydration %q, got %q", input, restored)
	}
}

func TestRedactorKeepsHeaderShape(t *testing.T) {
	r := redactor.New()
	masked, _ := r.Redact("Authorization: Bearer sk-abcdefghijklmnopqrstuvwxyz012345")
	if !strings.HasPrefix(masked, "Authorization: Bearer __AXR_SECRET_") {
		t.Fatalf("expected the header prefix to survive redaction, got %q", masked)
	}
}

func TestRedactorCoversCredentialFamilies(t *testing.T) {
	cases := map[string]string{
		"anthropic": "sk-ant-api03-abcdefghijklmnopqrstuvwxyz",
		"openai":    "sk-proj-abcdefghijklmnopqrstuvwxyz012345",
		"github":    "ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"aws":       "AKIAIOSFODNN7EXAMPLE",
		"slack":     "xoxb-1234567890-abcdefghijkl",
		"google":    "AIzaSyA1234567890abcdefghijklmnopqrstuv",
		"stripe":    "sk_live_abcdefghijklmnop1234",
		"jwt":       "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"pg-url":    "postgres://app:hunter2pass@db.internal:5432/prod",
	}
	for name, secret := range cases {
		r := redactor.New()
		masked, count := r.Redact("value=" + secret + " done")
		if count == 0 {
			t.Errorf("%s: nothing was redacted (%s)", name, masked)
			continue
		}
		if strings.Contains(masked, secret) {
			t.Errorf("%s: secret survived redaction: %s", name, masked)
		}
		if back := r.Rehydrate(masked); back != "value="+secret+" done" {
			t.Errorf("%s: rehydration mismatch: %q", name, back)
		}
	}
}

func TestRedactorLeavesOrdinaryCodeAlone(t *testing.T) {
	r := redactor.New()
	code := `func handler(w http.ResponseWriter) { log.Printf("request_id=%s", id) }`
	masked, count := r.Redact(code)
	if count != 0 || masked != code {
		t.Fatalf("ordinary code must pass through untouched, got %d changes: %s", count, masked)
	}
}

func TestRedactorReusesPlaceholder(t *testing.T) {
	r := redactor.New()
	secret := "sk-abcdefghijklmnopqrstuvwxyz012345"
	first, _ := r.Redact(secret)
	second, _ := r.Redact("again " + secret)
	if !strings.Contains(second, strings.TrimSpace(first)) {
		t.Fatalf("the same secret must map to the same placeholder: %q vs %q", first, second)
	}
	if n := len(r.Placeholders()); n != 1 {
		t.Fatalf("expected exactly one placeholder in the vault, got %d", n)
	}
}

func TestStreamRehydrationAcrossChunkBoundaries(t *testing.T) {
	r := redactor.New()
	secret := "sk-abcdefghijklmnopqrstuvwxyz012345"
	masked, _ := r.Redact("key=" + secret)

	// Split the placeholder at every possible byte offset and confirm the
	// reassembled stream is byte-identical to the original.
	for split := 0; split <= len(masked); split++ {
		sr := redactor.NewStreamRehydrator(r)
		var out strings.Builder
		out.Write(sr.Write([]byte(masked[:split])))
		out.Write(sr.Write([]byte(masked[split:])))
		out.Write(sr.Flush())
		if got := out.String(); got != "key="+secret {
			t.Fatalf("split at %d produced %q, want %q", split, got, "key="+secret)
		}
	}
}

func TestStreamRehydrationByteAtATime(t *testing.T) {
	r := redactor.New()
	secret := "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	masked, _ := r.Redact(secret)
	sr := redactor.NewStreamRehydrator(r)
	var out strings.Builder
	for i := 0; i < len(masked); i++ {
		out.Write(sr.Write([]byte{masked[i]}))
	}
	out.Write(sr.Flush())
	if out.String() != secret {
		t.Fatalf("byte-at-a-time rehydration failed: %q", out.String())
	}
}

func TestStreamRehydrationPassesThroughNormalText(t *testing.T) {
	r := redactor.New()
	sr := redactor.NewStreamRehydrator(r)
	sse := "data: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hello ____ world\"}}\n\n"
	var out strings.Builder
	for i := 0; i < len(sse); i += 7 {
		end := i + 7
		if end > len(sse) {
			end = len(sse)
		}
		out.Write(sr.Write([]byte(sse[i:end])))
	}
	out.Write(sr.Flush())
	if out.String() != sse {
		t.Fatalf("plain text must stream through unchanged, got %q", out.String())
	}
}

func TestRedactorBudgetSaturation(t *testing.T) {
	r := redactor.NewWithOptions(redactor.Options{HighEntropy: false, BudgetBytes: 24})
	masked, count := r.Redact("ak=AKIAIOSFODNN7EXAMPLE second=AKIAIOSFODNN7EXAMPLF")
	if count != 1 {
		t.Fatalf("expected the vault budget to accept only one secret, masked %d", count)
	}
	if !strings.Contains(masked, "AKIAIOSFODNN7EXAMPLF") {
		t.Fatal("the value that exceeded the budget must be left intact rather than lost")
	}
	if !r.Stat().Saturated {
		t.Fatal("expected the vault to report saturation")
	}
}
