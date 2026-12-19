package notify

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Batch is a group of events taken for delivery. It is delivered as a whole
// by one instance, in order.
type Batch struct {
	Group   string
	Events  []Event
	Dropped int // memory: how many events were pushed out by overflow

	src   string // "memory" or "redis" (for the failover store)
	owner string // redis: who took it
	// The identities of Events, in order (#101): Ack and Nack remove the
	// delivered events themselves, not the first n of the group, which may
	// have changed during the delivery (an overflow pushed out its head).
	seqs []uint64 // memory: the store's sequence numbers
	raw  []string // redis: the list items as read
}

// Store is the notification queue store.
//
//   - Push puts an event into a group. The group becomes "ready" one merge
//     window after the first event (so that identical events from other
//     instances have time to arrive).
//   - Claim atomically takes one ready group (or nil).
//   - Ack removes the first n events of the batch (the delivered ones, by
//     identity) and releases the group.
//   - Nack removes the first n events of the batch the same way and
//     postpones the rest with a growing backoff; after MaxAttempts failures
//     in a row the rest of the batch is dropped (events pushed to the group
//     during the delivery stay).
//
// Events pushed during a delivery are never removed by its Ack or Nack.
type Store interface {
	Push(ctx context.Context, e Event) error
	Claim(ctx context.Context, now time.Time) (*Batch, error)
	Ack(ctx context.Context, b *Batch, n int, now time.Time) error
	Nack(ctx context.Context, b *Batch, n int, now time.Time, r Retry) (NackResult, error)
	Len() int
}

// Retry is the retry rule.
type Retry struct {
	Base, Cap   time.Duration
	RetryAfter  time.Duration // from the Bot API (429), if longer than the backoff
	MaxAttempts int
}

// NackResult is the outcome of a postponed delivery.
type NackResult struct {
	Attempts int
	Wait     time.Duration
	Dropped  bool // attempts exhausted, the rest dropped
}

func (r Retry) wait(attempts int) time.Duration {
	w := r.Base << min(attempts-1, 20)
	if w > r.Cap || w <= 0 {
		w = r.Cap
	}
	return max(w, r.RetryAfter)
}

// memoryStore is the queue in process memory. There is one sender, so no
// "in progress" locks are needed. A common size limit: overflow pushes out
// the oldest event that is not being delivered and increments the "skipped"
// counter. The events being delivered are neither skipped nor counted
// against the size meanwhile (they go out or stay): during a delivery the
// queue may hold the batch beyond its size, and it is trimmed when the
// delivery is settled.
type memoryStore struct {
	mu      sync.Mutex
	seq     uint64          // the last sequence number given to an event
	flight  map[uint64]bool // the events of the batch being delivered
	window  time.Duration
	size    int
	groups  map[string]*memGroup
	total   int
	dropped int
	// dropAttempts and dropDue: the retry state of a batch that is only the
	// "N skipped" note (there is no group to keep it in).
	dropAttempts int
	dropDue      time.Time
	onDrop       func()
}

type memGroup struct {
	events   []Event
	seqs     []uint64 // the events' sequence numbers
	due      time.Time
	attempts int
}

func newMemoryStore(window time.Duration, size int, onDrop func()) *memoryStore {
	return &memoryStore{window: window, size: max(size, 1), groups: map[string]*memGroup{}, onDrop: onDrop}
}

func (m *memoryStore) Push(_ context.Context, e Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g, ok := m.groups[e.Group()]
	if !ok {
		g = &memGroup{due: e.Emitted.Add(m.window)}
		m.groups[e.Group()] = g
	}
	m.seq++
	g.events, g.seqs = append(g.events, e), append(g.seqs, m.seq)
	m.total++
	m.trim()
	return nil
}

// trim pushes out the oldest events while the queue is over its size. The
// events being delivered do not count: they go out or stay, and the queue is
// trimmed again when the delivery is settled.
func (m *memoryStore) trim() {
	for m.total-len(m.flight) > m.size && m.dropOldest() {
	}
}

// dropOldest pushes out the oldest event that is not being delivered; false
// if there is none.
func (m *memoryStore) dropOldest() bool {
	var oldestKey string
	var oldestIdx int
	var oldest time.Time
	for k, g := range m.groups {
		for i := range g.events {
			if m.flight[g.seqs[i]] {
				continue
			}
			if oldestKey == "" || g.events[i].Emitted.Before(oldest) {
				oldestKey, oldestIdx, oldest = k, i, g.events[i].Emitted
			}
			break // the first one not in flight is the group's oldest
		}
	}
	if oldestKey == "" {
		return false
	}
	g := m.groups[oldestKey]
	g.events = slices.Delete(g.events, oldestIdx, oldestIdx+1)
	g.seqs = slices.Delete(g.seqs, oldestIdx, oldestIdx+1)
	if len(g.events) == 0 {
		delete(m.groups, oldestKey)
	}
	m.total--
	m.dropped++
	if m.onDrop != nil {
		m.onDrop()
	}
	return true
}

func (m *memoryStore) Claim(_ context.Context, now time.Time) (*Batch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var key string
	var best *memGroup
	for k, g := range m.groups {
		if !g.due.After(now) && (best == nil || g.due.Before(best.due)) {
			key, best = k, g
		}
	}
	if best == nil {
		if m.dropped > 0 && len(m.groups) == 0 && !now.Before(m.dropDue) {
			return &Batch{Dropped: m.dropped, src: "memory"}, nil
		}
		return nil, nil
	}
	m.flight = map[uint64]bool{}
	for _, q := range best.seqs {
		m.flight[q] = true
	}
	return &Batch{Group: key, Events: slices.Clone(best.events), seqs: slices.Clone(best.seqs), Dropped: m.dropped, src: "memory"}, nil
}

// settle removes the events of batch b given by seqs from its group (by
// identity: events pushed meanwhile stay), ends the delivery and trims the
// queue to its size. It returns the group if events remain in it.
func (m *memoryStore) settle(b *Batch, seqs []uint64) *memGroup {
	defer m.trim()
	m.flight = nil
	if b.Dropped > 0 {
		// The note went out (or was rejected for good).
		m.dropped -= min(b.Dropped, m.dropped)
		m.dropAttempts, m.dropDue = 0, time.Time{}
	}
	g, ok := m.groups[b.Group]
	if !ok {
		return nil
	}
	if len(seqs) > 0 {
		gone := map[uint64]bool{}
		for _, q := range seqs {
			gone[q] = true
		}
		k := 0
		for i, q := range g.seqs {
			if !gone[q] {
				g.events[k], g.seqs[k] = g.events[i], q
				k++
			}
		}
		m.total -= len(g.seqs) - k
		clear(g.events[k:])
		g.events, g.seqs = g.events[:k], g.seqs[:k]
	}
	if len(g.events) == 0 {
		delete(m.groups, b.Group)
		return nil
	}
	return g
}

// delivered is the identities of the first n events of batch b.
func (b *Batch) delivered(n int) []uint64 {
	return b.seqs[:min(max(n, 0), len(b.seqs))]
}

func (m *memoryStore) Ack(_ context.Context, b *Batch, n int, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.settle(b, b.delivered(n)); g != nil {
		g.due, g.attempts = now.Add(m.window), 0
	}
	return nil
}

func (m *memoryStore) Nack(_ context.Context, b *Batch, n int, now time.Time, r Retry) (NackResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b.Group == "" {
		// A batch of only the "N skipped" note: the same backoff and limit
		// of attempts as for a group, kept in the store itself.
		m.dropAttempts++
		res := NackResult{Attempts: m.dropAttempts, Wait: r.wait(m.dropAttempts)}
		if m.dropAttempts >= r.MaxAttempts {
			m.dropped, m.dropAttempts, m.dropDue = 0, 0, time.Time{}
			res.Dropped = true
			return res, nil
		}
		m.dropDue = now.Add(res.Wait)
		return res, nil
	}
	g := m.settle(b, b.delivered(n))
	if g == nil {
		return NackResult{}, nil
	}
	g.attempts++
	res := NackResult{Attempts: g.attempts, Wait: r.wait(g.attempts)}
	if g.attempts >= r.MaxAttempts {
		// The rest of the batch is dropped; events pushed during the
		// delivery stay and get their own attempts after the merge window.
		res.Dropped = true
		if g = m.settle(&Batch{Group: b.Group}, b.seqs); g != nil {
			g.due, g.attempts = now.Add(m.window), 0
		}
		return res, nil
	}
	g.due = now.Add(res.Wait)
	return res, nil
}

func (m *memoryStore) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total
}

// drain returns all events (to move them to Redis) and empties the queue.
func (m *memoryStore) drain() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Event
	for _, g := range m.groups {
		out = append(out, g.events...)
	}
	m.groups = map[string]*memGroup{}
	m.total = 0
	m.flight = nil
	return out
}

// restore puts back the events that could not be moved.
func (m *memoryStore) restore(ev []Event) {
	for _, e := range ev {
		_ = m.Push(context.Background(), e)
	}
}
