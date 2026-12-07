package store

import (
	"sync"
	"sync/atomic"
	"time"

	"agent-xray/internal/analyzer"
)

// Usage is the provider-reported token accounting for one response.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	// Reported is true when the provider sent a usage block.
	Reported bool `json:"reported"`
	// Estimated is true when Reported is false and the numbers were derived from
	// the request we analysed. The UI labels the difference; the two are never
	// mixed silently.
	Estimated bool `json:"estimated"`
}

// Exchange is one request/response pair as the dashboard sees it.
type Exchange struct {
	ID     string `json:"id"`
	Seq    int64  `json:"seq"`
	Turn   int    `json:"turn"`
	ConvID string `json:"conv_id"`

	StartedAt  time.Time `json:"started_at"`
	DurationMS int64     `json:"duration_ms"`
	TTFBMS     int64     `json:"ttfb_ms"`

	Method   string `json:"method"`
	Path     string `json:"path"`
	Upstream string `json:"upstream"`
	Protocol string `json:"protocol"`
	Model    string `json:"model"`
	Status   int    `json:"status"`
	Stream   bool   `json:"stream"`

	RequestBytes  int64 `json:"request_bytes"`
	ResponseBytes int64 `json:"response_bytes"`
	EventCount    int   `json:"event_count"`
	Redactions    int   `json:"redactions"`

	Breakdown analyzer.ContextBreakdown `json:"breakdown"`
	Diff      analyzer.CacheDiffResult  `json:"diff"`
	Usage     Usage                     `json:"usage"`
	Price     analyzer.Price            `json:"price"`
	CostUSD   float64                   `json:"cost_usd"`

	// CacheRead is true when the provider reported a non-zero cache-read count.
	// It is NOT "this turn reused the cache": a turn can read a partial prefix and
	// still have fractured it further on. Use Diff.CacheBroken for that question.
	CacheRead bool   `json:"cache_read"`
	Error     string `json:"error,omitempty"`

	RequestBodyHead  string `json:"request_head"`
	ResponseBodyHead string `json:"response_head"`

	// CacheSnapshot is the redacted request body kept for the next-turn diff.
	// It never leaves the process.
	CacheSnapshot []byte `json:"-"`
	// TTLKey is the conversation key its prompt cache window is tracked under.
	TTLKey string `json:"ttl_key,omitempty"`
}

// Store is a bounded in-memory ring buffer of exchanges plus a fan-out channel
// for the Web UI. Nothing is written to disk unless the operator sets a trace dir.
type Store struct {
	mu        sync.RWMutex
	items     []*Exchange
	cap       int
	head      int
	size      int
	seq       int64
	subs      map[int]chan *Exchange
	nextSubID int
	startedAt time.Time

	// Aggregate counters for the header strip.
	totalRequests atomic.Int64
	totalBytes    atomic.Int64
	totalRedacted atomic.Int64
}

// New creates a ring buffer holding capacity exchanges.
func New(capacity int) *Store {
	if capacity <= 0 {
		capacity = 200
	}
	return &Store{
		items:     make([]*Exchange, capacity),
		cap:       capacity,
		subs:      map[int]chan *Exchange{},
		startedAt: time.Now(),
	}
}

// NextSeq reserves a monotonic sequence number.
func (s *Store) NextSeq() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.seq + 1
}

// Snapshot returns a copy of ex that is safe to publish. The proxy keeps mutating
// its own exchange while a response streams; the dashboard must never read the
// same struct, so every publish goes through a copy.
func Snapshot(ex *Exchange) *Exchange {
	cp := *ex
	return &cp
}

// Add appends an exchange, assigns its sequence number, and notifies subscribers.
func (s *Store) Add(ex *Exchange) {
	s.mu.Lock()
	s.seq++
	ex.Seq = s.seq
	s.items[s.head] = ex
	s.head = (s.head + 1) % s.cap
	if s.size < s.cap {
		s.size++
	}
	subs := make([]chan *Exchange, 0, len(s.subs))
	for _, ch := range s.subs {
		subs = append(subs, ch)
	}
	s.mu.Unlock()

	s.totalRequests.Add(1)
	s.totalBytes.Add(ex.RequestBytes + ex.ResponseBytes)
	s.totalRedacted.Add(int64(ex.Redactions))

	for _, ch := range subs {
		select {
		case ch <- ex:
		default: // slow consumer: drop rather than block the proxy path
		}
	}
}

// Update replaces an exchange in place, used when a streamed response finishes
// and the usage totals arrive late. It reports whether the exchange was already
// being tracked.
func (s *Store) Update(ex *Exchange) bool {
	s.mu.Lock()
	found := false
	for i := 0; i < s.cap; i++ {
		if s.items[i] != nil && s.items[i].ID == ex.ID {
			s.items[i] = ex
			found = true
			break
		}
	}
	subs := make([]chan *Exchange, 0, len(s.subs))
	for _, ch := range s.subs {
		subs = append(subs, ch)
	}
	s.mu.Unlock()
	if !found {
		return false
	}
	for _, ch := range subs {
		select {
		case ch <- ex:
		default:
		}
	}
	return true
}

// List returns exchanges oldest-first, capped at limit (0 = all).
func (s *Store) List(limit int) []*Exchange {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Exchange, 0, s.size)
	start := (s.head - s.size + s.cap) % s.cap
	for i := 0; i < s.size; i++ {
		if ex := s.items[(start+i)%s.cap]; ex != nil {
			out = append(out, ex)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// Get finds an exchange by id.
func (s *Store) Get(id string) *Exchange {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := 0; i < s.cap; i++ {
		if s.items[i] != nil && s.items[i].ID == id {
			return s.items[i]
		}
	}
	return nil
}

// LastComparable returns the newest exchange of a conversation that actually
// carries a request snapshot. A failed request (upstream 502, timeout, 429) must
// not break the diff chain for the rest of the session: the next turn should
// still be compared against the last turn we could analyse.
func (s *Store) LastComparable(convID string) *Exchange {
	s.mu.RLock()
	defer s.mu.RUnlock()
	start := (s.head - s.size + s.cap) % s.cap
	for i := s.size - 1; i >= 0; i-- {
		ex := s.items[(start+i)%s.cap]
		if ex != nil && ex.ConvID == convID && len(ex.CacheSnapshot) > 0 {
			return ex
		}
	}
	return nil
}

// LastForConversation returns the newest exchange of a conversation, used to
// diff the current request against the previous turn.
func (s *Store) LastForConversation(convID string) *Exchange {
	s.mu.RLock()
	defer s.mu.RUnlock()
	start := (s.head - s.size + s.cap) % s.cap
	for i := s.size - 1; i >= 0; i-- {
		ex := s.items[(start+i)%s.cap]
		if ex != nil && ex.ConvID == convID {
			return ex
		}
	}
	return nil
}

// Subscribe returns a channel of new exchanges and a cancel func.
func (s *Store) Subscribe() (<-chan *Exchange, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSubID++
	id := s.nextSubID
	ch := make(chan *Exchange, 32)
	s.subs[id] = ch
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if c, ok := s.subs[id]; ok {
			delete(s.subs, id)
			close(c)
		}
	}
}

// Clear empties the buffer without touching counters.
func (s *Store) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.items {
		s.items[i] = nil
	}
	s.head, s.size = 0, 0
}

// Stats is the header summary payload.
type Stats struct {
	Requests    int64     `json:"requests"`
	Bytes       int64     `json:"bytes"`
	Redacted    int64     `json:"redacted"`
	Buffered    int       `json:"buffered"`
	Capacity    int       `json:"capacity"`
	StartedAt   time.Time `json:"started_at"`
	UptimeSec   int64     `json:"uptime_sec"`
	CacheReads  int       `json:"cache_reads"`
	CacheBreaks int       `json:"cache_breaks"`
	WastedUSD   float64   `json:"wasted_usd"`
}

// Stats computes the dashboard header numbers over the retained window.
func (s *Store) Stats() Stats {
	items := s.List(0)
	st := Stats{
		Requests:  s.totalRequests.Load(),
		Bytes:     s.totalBytes.Load(),
		Redacted:  s.totalRedacted.Load(),
		Buffered:  len(items),
		Capacity:  s.cap,
		StartedAt: s.startedAt,
		UptimeSec: int64(time.Since(s.startedAt).Seconds()),
	}
	for _, ex := range items {
		if ex.Usage.CacheReadTokens > 0 {
			st.CacheReads++
		}
		if ex.Diff.CacheBroken {
			st.CacheBreaks++
			st.WastedUSD += ex.Diff.EstimatedRebuildCostUSD - ex.Diff.EstimatedCachedCostUSD
		}
	}
	st.WastedUSD = float64(int(st.WastedUSD*10000+0.5)) / 10000
	return st
}
