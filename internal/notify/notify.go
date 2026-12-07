package notify

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

// Event is what the notifier reacts to.
type Event struct {
	Kind       string // "break", "expiry-soon", "expired"
	Turn       int
	Model      string
	BreakPath  string
	BreakByte  int64
	DeltaUSD   float64
	Multiple   float64
	TTLSeconds int64
	Tokens     int64
}

// Notifier writes cache warnings to a terminal stream. It is deliberately dumb:
// no desktop notification daemons, no platform APIs, just stderr lines that a
// wrapped CLI cannot swallow and that survive a `tee`.
type Notifier struct {
	mu       sync.Mutex
	out      io.Writer
	warnAt   time.Duration
	lastFire map[string]time.Time
	convs    map[string]watch
	enabled  bool
	color    bool
}

type watch struct {
	lastSeen   time.Time
	lastWarned time.Time
	turn       int
	model      string
	tokens     int64
	price      float64
	multiple   float64
}

// Options configures a Notifier.
type Options struct {
	WarnBefore time.Duration // how long before expiry to warn (default 60s)
	Color      bool
	Enabled    bool
}

// New builds a notifier writing to out.
func New(out io.Writer, o Options) *Notifier {
	if out == nil {
		out = os.Stderr
	}
	if o.WarnBefore <= 0 {
		o.WarnBefore = 60 * time.Second
	}
	return &Notifier{
		out:      out,
		warnAt:   o.WarnBefore,
		lastFire: map[string]time.Time{},
		convs:    map[string]watch{},
		enabled:  o.Enabled,
		color:    o.Color,
	}
}

// Observe records a turn and emits a warning immediately if it broke the prefix.
func (n *Notifier) Observe(convID string, ev Event) {
	if n == nil || !n.enabled || convID == "" {
		return
	}
	n.mu.Lock()
	w := n.convs[convID]
	w.lastSeen = time.Now()
	w.turn = ev.Turn
	w.model = ev.Model
	w.tokens = ev.Tokens
	w.price = ev.DeltaUSD
	w.multiple = ev.Multiple
	n.convs[convID] = w
	n.mu.Unlock()

	if ev.Kind == "break" {
		n.emit(fmt.Sprintf("%s turn %d broke the prompt cache at %s (byte %d) — rebuilding this prefix costs %s, %.1f× a cache read",
			n.paint(cYellow, "cache"), ev.Turn, orUnknown(ev.BreakPath), ev.BreakByte,
			n.money(ev.DeltaUSD), ev.Multiple))
	}
}

// Tick scans tracked conversations and warns as each cache window runs out.
// Call it from a goroutine; it is cheap and safe to call every second.
func (n *Notifier) Tick(now time.Time, ttl time.Duration) {
	if n == nil || !n.enabled {
		return
	}
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	n.mu.Lock()
	type pending struct {
		conv  string
		w     watch
		state string
	}
	var fire []pending
	for conv, w := range n.convs {
		if w.lastSeen.IsZero() {
			continue
		}
		remaining := ttl - now.Sub(w.lastSeen)
		switch {
		case remaining <= 0 && w.lastWarned.Before(w.lastSeen.Add(ttl)):
			w.lastWarned = now
			n.convs[conv] = w
			fire = append(fire, pending{conv, w, "expired"})
		case remaining <= n.warnAt && remaining > 0 && w.lastWarned.Before(w.lastSeen.Add(ttl-n.warnAt)):
			w.lastWarned = now
			n.convs[conv] = w
			fire = append(fire, pending{conv, w, "expiry-soon"})
		}
	}
	n.mu.Unlock()

	for _, f := range fire {
		switch f.state {
		case "expiry-soon":
			if f.w.multiple > 0 {
				n.emit(fmt.Sprintf("%s cache window on turn %d expires in %ds — %s to keep it warm, or the next turn pays %s (%.1f×)",
					n.paint(cAmber, "expiring"), f.w.turn,
					int((ttl - now.Sub(f.w.lastSeen)).Seconds()),
					n.paint(cDim, "say something"), n.money(f.w.price), f.w.multiple))
			} else {
				n.emit(fmt.Sprintf("%s cache window on turn %d expires in %ds — %s to keep it warm",
					n.paint(cAmber, "expiring"), f.w.turn,
					int((ttl - now.Sub(f.w.lastSeen)).Seconds()),
					n.paint(cDim, "say something")))
			}
		case "expired":
			if f.w.tokens > 0 {
				n.emit(fmt.Sprintf("%s cache window on turn %d lapsed (%s idle) — the next request rebuilds %d tokens at %s",
					n.paint(cRed, "expired"), f.w.turn, now.Sub(f.w.lastSeen).Round(time.Second),
					f.w.tokens, n.money(f.w.price)))
			} else {
				n.emit(fmt.Sprintf("%s cache window on turn %d lapsed (%s idle) — the next request rebuilds the whole prefix",
					n.paint(cRed, "expired"), f.w.turn, now.Sub(f.w.lastSeen).Round(time.Second)))
			}
		}
	}
}

// Forget drops a conversation (used by tests and by /api/clear).
func (n *Notifier) Forget(convID string) {
	if n == nil {
		return
	}
	n.mu.Lock()
	delete(n.convs, convID)
	n.mu.Unlock()
}

func (n *Notifier) emit(line string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	fmt.Fprintln(n.out, line)
}

func orUnknown(s string) string {
	if s == "" {
		return "an unknown field"
	}
	return s
}

// money keeps four decimals below a dollar: these are sub-cent amounts and
// rounding $0.0143 to "$0.01" hides the whole point of the warning.
func (n *Notifier) money(v float64) string {
	if v < 1 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}

const (
	cReset  = "\033[0m"
	cDim    = "\033[2m"
	cRed    = "\033[31m"
	cAmber  = "\033[33m"
	cYellow = "\033[33m"
)

func (n *Notifier) paint(color, s string) string {
	if !n.color {
		return s
	}
	return color + s + cReset
}
