package seen

import (
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/testwait"
)

// fakeRecorder records the writes instead of writing a file; the clock is
// set by the test, and a scheduled write runs when the test fires it.
type fakeRecorder struct {
	*Recorder
	mu      sync.Mutex
	clock   time.Time
	writes  []File
	pending []func()
	delays  []time.Duration
}

func newFake() *fakeRecorder {
	f := &fakeRecorder{clock: time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)}
	f.Recorder = &Recorder{
		Now: func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock },
		Write: func(fl File) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.writes = append(f.writes, fl)
			return nil
		},
		After: func(d time.Duration, fn func()) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.pending, f.delays = append(f.pending, fn), append(f.delays, d)
		},
	}
	return f
}

func (f *fakeRecorder) advance(d time.Duration) { f.mu.Lock(); f.clock = f.clock.Add(d); f.mu.Unlock() }

func (f *fakeRecorder) nWrites() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.writes) }

func (f *fakeRecorder) lastDelay() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.delays) == 0 {
		return 0
	}
	return f.delays[len(f.delays)-1]
}

func (f *fakeRecorder) fire(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	p := f.pending
	f.pending = nil
	f.mu.Unlock()
	for _, fn := range p {
		fn()
	}
	f.idle(t)
}

func (f *fakeRecorder) last() File {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes[len(f.writes)-1]
}

func (f *fakeRecorder) idle(t *testing.T) {
	t.Helper()
	testwait.For(t, "writer idle", func() bool {
		f.Recorder.mu.Lock()
		defer f.Recorder.mu.Unlock()
		return !f.writing
	})
}

var (
	addrA = netip.MustParseAddr("198.51.100.7")
	addrB = netip.MustParseAddr("203.0.113.9")
)

// #52: a client is written at once when first seen or from another
// address, otherwise at most once per RefreshGap — a controller polling
// every few seconds is not a write per request.
func TestSeenBoundedWrites(t *testing.T) {
	f := newFake()
	start := f.Now()
	f.Seen("spiffe://example.com/watari", "east", addrA)
	f.idle(t)
	if n := f.nWrites(); n != 1 {
		t.Fatalf("first sighting: %d writes", n)
	}
	c, ok := f.last().Find("spiffe://example.com/watari")
	if !ok || c.Name != "east" || c.Source != addrA || !c.LastSeen.Equal(start) || !f.last().Since.Equal(start) {
		t.Fatalf("first: %+v %v", c, f.last())
	}

	// Polls every 5 s for a while: no write until RefreshGap has passed.
	for range 11 {
		f.advance(5 * time.Second)
		f.Seen("spiffe://example.com/watari", "east", addrA)
	}
	f.idle(t)
	if n := f.nWrites(); n != 1 || f.lastDelay() != RefreshGap-5*time.Second {
		t.Fatalf("polls: %d writes, scheduled after %v", n, f.lastDelay())
	}
	f.advance(5 * time.Second)
	f.fire(t)
	if n := f.nWrites(); n != 2 {
		t.Fatalf("after RefreshGap: %d writes", n)
	}
	if c, _ := f.last().Find("spiffe://example.com/watari"); !c.LastSeen.Equal(start.Add(55*time.Second)) || !c.FirstSeen.Equal(start) {
		t.Fatalf("refreshed: %+v", c)
	}

	// Another address: within minGap, not a minute.
	f.advance(10 * time.Second)
	f.Seen("spiffe://example.com/watari", "east", addrA)
	f.Seen("spiffe://example.com/watari", "east", addrB)
	f.idle(t)
	if c, _ := f.last().Find("spiffe://example.com/watari"); f.nWrites() != 3 || c.Source != addrB {
		t.Fatalf("new source not written at once: %d writes, %+v", f.nWrites(), c)
	}
}

// Restore keeps the entries and the time the list has been kept since.
func TestSeenRestore(t *testing.T) {
	f := newFake()
	since := f.Now().Add(-48 * time.Hour)
	n := f.Restore(File{Since: since, Clients: []Client{
		{Identity: "name=east", Name: "east", Source: addrA, LastSeen: f.Now().Add(-time.Hour), FirstSeen: since},
		{Identity: "name=old", Name: "old", Source: addrB, LastSeen: f.Now().Add(-Retention - time.Hour)},
	}})
	snap := f.Snapshot()
	if n != 1 || !snap.Since.Equal(since) || len(snap.Clients) != 1 || snap.Clients[0].Name != "east" {
		t.Fatalf("restored %d: %+v", n, snap)
	}
	if err := f.Sync(); err != nil || f.nWrites() != 1 {
		t.Fatalf("sync: %v, %d writes", err, f.nWrites())
	}
}
