package notify

import (
	"context"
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
}

// Store is the notification queue store.
//
//   - Push puts an event into a group. The group becomes "ready" one merge
//     window after the first event (so that identical events from other
//     instances have time to arrive).
//   - Claim atomically takes one ready group (or nil).
//   - Ack removes the first n delivered events and releases the group.
//   - Nack removes the first n delivered events and postpones the rest with
//     a growing backoff; after MaxAttempts failures in a row the rest of the
//     group is dropped.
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
// the oldest event and increments the "skipped" counter.
type memoryStore struct {
	mu      sync.Mutex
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
	g.events = append(g.events, e)
	m.total++
	for m.total > m.size {
		m.dropOldest()
	}
	return nil
}

func (m *memoryStore) dropOldest() {
	var oldestKey string
	var oldest time.Time
	for k, g := range m.groups {
		if len(g.events) > 0 && (oldestKey == "" || g.events[0].Emitted.Before(oldest)) {
			oldestKey, oldest = k, g.events[0].Emitted
		}
	}
	g := m.groups[oldestKey]
	g.events = g.events[1:]
	if len(g.events) == 0 {
		delete(m.groups, oldestKey)
	}
	m.total--
	m.dropped++
	if m.onDrop != nil {
		m.onDrop()
	}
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
	return &Batch{Group: key, Events: append([]Event(nil), best.events...), Dropped: m.dropped, src: "memory"}, nil
}

func (m *memoryStore) settle(b *Batch, n int) *memGroup {
	if b.Dropped > 0 {
		// The note went out (or was rejected for good).
		m.dropped -= min(b.Dropped, m.dropped)
		m.dropAttempts, m.dropDue = 0, time.Time{}
	}
	g, ok := m.groups[b.Group]
	if !ok {
		return nil
	}
	n = min(n, len(g.events))
	g.events = g.events[n:]
	m.total -= n
	if len(g.events) == 0 {
		delete(m.groups, b.Group)
		return nil
	}
	return g
}

func (m *memoryStore) Ack(_ context.Context, b *Batch, n int, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if g := m.settle(b, n); g != nil {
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
	g := m.settle(b, n)
	if g == nil {
		return NackResult{}, nil
	}
	g.attempts++
	res := NackResult{Attempts: g.attempts, Wait: r.wait(g.attempts)}
	if g.attempts >= r.MaxAttempts {
		m.total -= len(g.events)
		delete(m.groups, b.Group)
		res.Dropped = true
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
	return out
}

// restore puts back the events that could not be moved.
func (m *memoryStore) restore(ev []Event) {
	for _, e := range ev {
		_ = m.Push(context.Background(), e)
	}
}
