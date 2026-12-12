package rejected

import (
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/testwait"
)

// fakeRecorder records the writes instead of writing a file; the clock is
// set by the test.
type fakeRecorder struct {
	*Recorder
	mu     sync.Mutex
	clock  time.Time
	writes []File
}

func newFake() *fakeRecorder {
	f := &fakeRecorder{clock: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	f.Recorder = &Recorder{
		Now: func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.clock },
		Write: func(fl File) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.writes = append(f.writes, fl)
			return nil
		},
	}
	return f
}

func (f *fakeRecorder) advance(d time.Duration) { f.mu.Lock(); f.clock = f.clock.Add(d); f.mu.Unlock() }

func (f *fakeRecorder) nWrites() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.writes) }

func (f *fakeRecorder) last() File {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes[len(f.writes)-1]
}

// idle waits until the background writer has finished.
func (f *fakeRecorder) idle(t *testing.T) {
	t.Helper()
	testwait.For(t, "writer idle", func() bool {
		f.Recorder.mu.Lock()
		defer f.Recorder.mu.Unlock()
		return !f.writing
	})
}

// A new address is written at once (at most once per minGap); repeated
// connections are counted and written when the period of the reject log
// ends (Flush); the most recent address comes first.
func TestRecorderWrites(t *testing.T) {
	f := newFake()
	a, b := netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("203.0.113.9")
	f.Add(a, ReasonSource, "")
	f.idle(t)
	if f.nWrites() != 1 || len(f.last().Sources) != 1 || f.last().Sources[0].Address != a {
		t.Fatalf("first address: %+v", f.writes)
	}
	for range 100 {
		f.Add(netip.AddrFrom16(a.As16()), ReasonSource, "") // the IPv4-mapped form is the same address
	}
	f.advance(time.Second)
	f.Add(b, ReasonSource, "") // new, but within minGap of the last write: held back
	f.idle(t)
	if f.nWrites() != 1 {
		t.Fatalf("writes within minGap: %d", f.nWrites())
	}
	f.Flush()
	f.idle(t)
	got := f.last()
	if f.nWrites() != 2 || len(got.Sources) != 2 || got.Sources[0].Address != b || got.Sources[1].Connections != 101 {
		t.Fatalf("after the period: %+v", got)
	}
	f.Flush() // nothing new: no write
	f.idle(t)
	if f.nWrites() != 2 {
		t.Fatalf("a flush without changes wrote: %d", f.nWrites())
	}
	f.advance(minGap)
	f.Add(netip.MustParseAddr("192.0.2.1"), ReasonClientSource, "east")
	f.idle(t)
	if got := f.last(); f.nWrites() != 3 || got.Sources[0].Reason != ReasonClientSource || got.Sources[0].Client != "east" {
		t.Fatalf("a new address after minGap: %+v", got)
	}
}

// The list is bounded: the address seen longest ago goes; entries older
// than Retention are dropped.
func TestRecorderBounded(t *testing.T) {
	f := newFake()
	for i := range MaxSources + 10 {
		f.advance(time.Second)
		f.Add(netip.AddrFrom4([4]byte{203, 0, 113, byte(i)}), ReasonSource, "")
	}
	f.idle(t)
	s := f.Snapshot()
	if len(s.Sources) != MaxSources || s.Sources[0].Address != netip.AddrFrom4([4]byte{203, 0, 113, MaxSources + 9}) ||
		s.Sources[MaxSources-1].Address != netip.AddrFrom4([4]byte{203, 0, 113, 10}) {
		t.Fatalf("bounded list: %d first %v last %v", len(s.Sources), s.Sources[0].Address, s.Sources[len(s.Sources)-1].Address)
	}
	f.advance(Retention + time.Minute)
	if s := f.Snapshot(); len(s.Sources) != 0 {
		t.Fatalf("old entries kept: %d", len(s.Sources))
	}
}

// The file: written 0600 by NewRecorder, read back by Read; a missing file
// is an empty list.
func TestFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if f, ok, err := Read(dir); err != nil || ok || len(f.Sources) != 0 {
		t.Fatalf("missing file: %+v %v %v", f, ok, err)
	}
	r := NewRecorder(dir, nil)
	r.Add(netip.MustParseAddr("198.51.100.7"), ReasonSource, "")
	testwait.For(t, "file written", func() bool { _, ok, _ := Read(dir); return ok })
	f, _, err := Read(dir)
	if err != nil || len(f.Sources) != 1 || f.Sources[0].Address.String() != "198.51.100.7" || f.Sources[0].Connections != 1 {
		t.Fatalf("%+v %v", f, err)
	}
	st, err := os.Stat(Path(dir))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", st.Mode(), err)
	}
}
