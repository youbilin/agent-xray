package tests

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"agent-xray/internal/notify"
)

func TestNotifierWarnsImmediatelyOnBreak(t *testing.T) {
	var buf bytes.Buffer
	n := notify.New(&buf, notify.Options{Enabled: true})
	n.Observe("conv", notify.Event{
		Kind: "break", Turn: 5, Model: "claude-sonnet-4",
		BreakPath: "system[0]", BreakByte: 468, DeltaUSD: 0.0143, Multiple: 12.5,
	})
	out := buf.String()
	if !strings.Contains(out, "broke the prompt cache") {
		t.Fatalf("expected a break warning, got %q", out)
	}
	if !strings.Contains(out, "system[0]") || !strings.Contains(out, "byte 468") {
		t.Fatalf("warning must name the breaking field and offset, got %q", out)
	}
	if !strings.Contains(out, "$0.0143") || !strings.Contains(out, "12.5×") {
		t.Fatalf("warning must price the rebuild, got %q", out)
	}
}

func TestNotifierStaysSilentOnIntactTurn(t *testing.T) {
	var buf bytes.Buffer
	n := notify.New(&buf, notify.Options{Enabled: true})
	n.Observe("conv", notify.Event{Kind: "", Turn: 2})
	if buf.Len() != 0 {
		t.Fatalf("an intact turn must not print anything, got %q", buf.String())
	}
}

func TestNotifierExpiryCountdown(t *testing.T) {
	var buf bytes.Buffer
	n := notify.New(&buf, notify.Options{Enabled: true, WarnBefore: 60 * time.Second})
	start := time.Now()
	n.Observe("conv", notify.Event{Turn: 3, DeltaUSD: 0.02, Multiple: 12.5, Tokens: 210_000})

	// Well inside the window: silent.
	n.Tick(start.Add(60*time.Second), 5*time.Minute)
	if buf.Len() != 0 {
		t.Fatalf("should stay quiet mid-window, got %q", buf.String())
	}

	// Inside the warning margin: warn once.
	n.Tick(start.Add(4*time.Minute+30*time.Second), 5*time.Minute)
	if !strings.Contains(buf.String(), "expires in") {
		t.Fatalf("expected an imminent-expiry warning, got %q", buf.String())
	}
	firstLen := buf.Len()
	n.Tick(start.Add(4*time.Minute+45*time.Second), 5*time.Minute)
	if buf.Len() != firstLen {
		t.Fatalf("the imminent warning must fire once, got %q", buf.String())
	}

	// Past expiry: one final warning.
	n.Tick(start.Add(6*time.Minute), 5*time.Minute)
	if !strings.Contains(buf.String(), "lapsed") {
		t.Fatalf("expected a lapsed warning, got %q", buf.String())
	}
	afterExpiry := buf.Len()
	n.Tick(start.Add(7*time.Minute), 5*time.Minute)
	if buf.Len() != afterExpiry {
		t.Fatalf("the lapsed warning must not repeat every tick, got %q", buf.String())
	}
}

func TestNotifierDisabledWritesNothing(t *testing.T) {
	var buf bytes.Buffer
	n := notify.New(&buf, notify.Options{Enabled: false})
	n.Observe("conv", notify.Event{Kind: "break", Turn: 1})
	n.Tick(time.Now().Add(time.Hour), 5*time.Minute)
	if buf.Len() != 0 {
		t.Fatalf("disabled notifier wrote %q", buf.String())
	}
}

func TestNotifierForgetStopsTracking(t *testing.T) {
	var buf bytes.Buffer
	n := notify.New(&buf, notify.Options{Enabled: true, WarnBefore: 60 * time.Second})
	start := time.Now()
	n.Observe("conv", notify.Event{Turn: 1})
	n.Forget("conv")
	n.Tick(start.Add(time.Hour), 5*time.Minute)
	if buf.Len() != 0 {
		t.Fatalf("a forgotten conversation must not warn, got %q", buf.String())
	}
}

func TestNotifierOmitsMeaninglessZeroPrice(t *testing.T) {
	var buf bytes.Buffer
	n := notify.New(&buf, notify.Options{Enabled: true, WarnBefore: 60 * time.Second})
	start := time.Now()
	n.Observe("conv", notify.Event{Turn: 1}) // no price computed yet
	n.Tick(start.Add(4*time.Minute+30*time.Second), 5*time.Minute)
	if strings.Contains(buf.String(), "0.0×") || strings.Contains(buf.String(), "$0.0000") {
		t.Fatalf("a warning must not print a meaningless zero price: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "expires in") {
		t.Fatalf("the warning itself must still fire: %q", buf.String())
	}
}
