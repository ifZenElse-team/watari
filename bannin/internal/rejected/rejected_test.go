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
	f := &fakeRecorder{clock: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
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

func (f *fakeRecorder) nPending() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.pending) }

// fire runs the scheduled writes (their time has come).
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

// idle waits until the background writer has finished.
func (f *fakeRecorder) idle(t *testing.T) {
	t.Helper()
	testwait.For(t, "writer idle", func() bool {
		f.Recorder.mu.Lock()
		defer f.Recorder.mu.Unlock()
		return !f.writing
	})
}

// Round 2 of 1.9.0-rc.3: `bannin rejected` reads the file, which was
// written only for a new address and once a minute, so LAST SEEN and
// CONNECTIONS lagged up to a minute. Now every change is written within
// minGap (a second) of the last write: the first at once, a burst within a
// second as one write when the second is over, a quiet change after it at
// once again; the most recent address comes first.
func TestRecorderWrites(t *testing.T) {
	f := newFake()
	a, b := netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("203.0.113.9")
	f.Add(a, ReasonSource, "")
	f.idle(t)
	if f.nWrites() != 1 || len(f.last().Sources) != 1 || f.last().Sources[0].Address != a || f.nPending() != 0 {
		t.Fatalf("first address: %+v", f.writes)
	}
	for range 100 {
		f.Add(netip.AddrFrom16(a.As16()), ReasonSource, "") // the IPv4-mapped form is the same address
	}
	f.advance(300 * time.Millisecond)
	f.Add(b, ReasonSource, "") // new, but within minGap of the last write: held back
	f.idle(t)
	if f.nWrites() != 1 || f.nPending() != 1 || f.delays[0] != minGap {
		t.Fatalf("writes within minGap: %d, scheduled %v", f.nWrites(), f.delays)
	}
	f.advance(minGap)
	f.fire(t)
	got := f.last()
	if f.nWrites() != 2 || len(got.Sources) != 2 || got.Sources[0].Address != b || got.Sources[1].Connections != 101 {
		t.Fatalf("after minGap: %+v", got)
	}
	f.Flush() // nothing new: no write
	f.idle(t)
	if f.nWrites() != 2 || f.nPending() != 0 {
		t.Fatalf("a flush without changes wrote: %d", f.nWrites())
	}
	// A cluster that knocks every 10 s: each connection is in the file at
	// once (LAST SEEN, CONNECTIONS current).
	for i := range 3 {
		f.advance(10 * time.Second)
		f.Add(a, ReasonSource, "")
		f.idle(t)
		got := f.last()
		if f.nWrites() != 3+i || got.Sources[0].Address != a || got.Sources[0].Connections != 102+i || !got.Sources[0].LastSeen.Equal(f.Now()) {
			t.Fatalf("knock %d: %d writes, %+v", i, f.nWrites(), got.Sources[0])
		}
	}
	f.advance(minGap)
	f.Add(netip.MustParseAddr("192.0.2.1"), ReasonClientSource, "east")
	f.idle(t)
	if got := f.last(); got.Sources[0].Reason != ReasonClientSource || got.Sources[0].Client != "east" {
		t.Fatalf("a new address after minGap: %+v", got)
	}
}

// A scan of the public port (a connection every millisecond for 3 s) is a
// write per minGap, not per connection.
func TestRecorderWritesBounded(t *testing.T) {
	f := newFake()
	for i := range 3000 {
		f.advance(time.Millisecond)
		f.Add(netip.AddrFrom4([4]byte{203, 0, 113, byte(i % 200)}), ReasonSource, "")
		if f.nPending() > 0 && f.Now().Sub(f.lastWriteAt()) >= minGap {
			f.fire(t)
		}
		f.idle(t)
	}
	if n := f.nWrites(); n < 2 || n > 4 {
		t.Fatalf("%d writes for 3 s of connections", n)
	}
}

func (f *fakeRecorder) lastWriteAt() time.Time {
	f.Recorder.mu.Lock()
	defer f.Recorder.mu.Unlock()
	return f.lastWrite
}

// When the service stops, what is held back is written at once (Sync).
func TestRecorderSyncOnShutdown(t *testing.T) {
	f := newFake()
	a := netip.MustParseAddr("198.51.100.7")
	f.Add(a, ReasonSource, "")
	f.idle(t)
	f.Add(a, ReasonSource, "")
	if f.nWrites() != 1 || f.nPending() != 1 {
		t.Fatalf("held back: %d %d", f.nWrites(), f.nPending())
	}
	if err := f.Sync(); err != nil || f.nWrites() != 2 || f.last().Sources[0].Connections != 2 {
		t.Fatalf("sync: %v %d", err, f.nWrites())
	}
	f.fire(t) // the scheduled write finds nothing new
	if err := f.Sync(); err != nil || f.nWrites() != 2 {
		t.Fatalf("nothing new: %v %d", err, f.nWrites())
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

// After a restart (an update) the service takes back the entries of the
// file seen within RestoreMaxAge: a refusal from before the restart is still
// listed, with its counts, and the first write after the restart keeps it
// instead of overwriting the file with the new refusals only. Older entries
// are dropped.
func TestRestoreAfterRestart(t *testing.T) {
	dir := t.TempDir()
	before := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	cluster, old := netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("203.0.113.9")
	first := &Recorder{Now: func() time.Time { return before }, Write: func(File) error { return nil }}
	for range 3 {
		first.Add(cluster, ReasonSource, "")
	}
	first.Add(old, ReasonSource, "")
	f := first.Snapshot()
	f.Sources[1].LastSeen = before.Add(-RestoreMaxAge - time.Hour) // the scanner was seen a day and more before
	if err := NewRecorder(dir, nil).Write(f); err != nil {
		t.Fatal(err)
	}

	// The service restarts five minutes later.
	now := before.Add(5 * time.Minute)
	r := &Recorder{Now: func() time.Time { return now }, Write: NewRecorder(dir, nil).Write}
	saved, ok, err := Read(dir)
	if err != nil || !ok {
		t.Fatalf("read: %v %v", ok, err)
	}
	if n := r.Restore(saved); n != 1 {
		t.Fatalf("restored %d entries, want 1 (the one within %v)", n, RestoreMaxAge)
	}
	r.Add(netip.MustParseAddr("192.0.2.44"), ReasonSource, "")
	testwait.For(t, "file rewritten", func() bool { g, _, _ := Read(dir); return g.UpdatedAt.Equal(now) })
	g, _, _ := Read(dir)
	if len(g.Sources) != 2 || g.Sources[1].Address != cluster || g.Sources[1].Connections != 3 || !g.Sources[1].FirstSeen.Equal(before) {
		t.Fatalf("after the restart: %+v", g.Sources)
	}
	var nilRec *Recorder
	if nilRec.Restore(saved) != 0 {
		t.Fatal("a nil recorder restored entries")
	}
}

// #118: the service restored only the entries of the last RestoreMaxAge into
// memory but left the file as it was until the next refusal, so on a quiet
// server `bannin rejected` went on listing what the service had dropped
// (the log said "sources 0"). RestoreFile rewrites the file at once when it
// left anything out; when it took everything, the file is not touched.
func TestRestoreFileRewritesWhatWasDropped(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	recent, old := netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("203.0.113.9")
	f := File{Version: 1, UpdatedAt: now.Add(-6 * 24 * time.Hour), Sources: []Source{
		{Address: recent, Reason: ReasonSource, FirstSeen: now.Add(-2 * time.Hour), LastSeen: now.Add(-time.Hour), Connections: 4},
		{Address: old, Reason: ReasonSource, FirstSeen: now.Add(-6 * 24 * time.Hour), LastSeen: now.Add(-6 * 24 * time.Hour), Connections: 1},
	}, Identities: []Identity{
		{Address: recent, Reason: ReasonIdentity, Mode: "pinned", PublicKeySHA256: "sha256:old", FirstSeen: now.Add(-3 * 24 * time.Hour), LastSeen: now.Add(-3 * 24 * time.Hour), Connections: 2},
	}}
	w := NewRecorder(dir, nil)
	if err := w.Write(f); err != nil {
		t.Fatal(err)
	}
	saved, _, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRecorder(dir, nil)
	r.Now = func() time.Time { return now }
	ns, ni, err := r.RestoreFile(saved)
	if err != nil || ns != 1 || ni != 0 {
		t.Fatalf("restored %d sources, %d identities, %v; want 1, 0", ns, ni, err)
	}
	g, _, err := Read(dir)
	if err != nil || !g.UpdatedAt.Equal(now) || len(g.Sources) != 1 || g.Sources[0].Address != recent ||
		g.Sources[0].Connections != 4 || len(g.Identities) != 0 {
		t.Fatalf("the file after the restore: %+v %v", g, err)
	}

	// Everything taken: no write (the file keeps its updated_at).
	r2 := NewRecorder(dir, nil)
	r2.Now = func() time.Time { return now.Add(time.Minute) }
	if ns, ni, err := r2.RestoreFile(g); err != nil || ns != 1 || ni != 0 {
		t.Fatalf("second restore: %d %d %v", ns, ni, err)
	}
	if h, _, _ := Read(dir); !h.UpdatedAt.Equal(now) {
		t.Fatalf("rewritten although nothing was dropped: %v", h.UpdatedAt)
	}
	var nilRec *Recorder
	if ns, ni, err := nilRec.RestoreFile(g); ns != 0 || ni != 0 || err != nil {
		t.Fatal("a nil recorder restored entries")
	}
}

// #118: Current leaves out what the service drops at its next write (not
// seen for Retention) and keeps the rest, in a file of any agent: here one
// of an agent older than 1.9.0-rc.5 (no identities) and one of 1.9.x
// (identities without chain_verified).
func TestCurrentAppliesRetention(t *testing.T) {
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	for name, raw := range map[string]string{
		"before 1.9.0-rc.5": `{"version":1,"updated_at":"2026-12-12T10:00:00Z","sources":[` +
			`{"address":"198.51.100.7","reason":"source","first_seen":"2026-12-19T09:00:00Z","last_seen":"2026-12-19T10:00:00Z","connections":3},` +
			`{"address":"203.0.113.9","reason":"source","first_seen":"2026-12-12T09:00:00Z","last_seen":"2026-12-12T10:00:00Z","connections":1}]}`,
		"1.9.x": `{"version":1,"updated_at":"2026-12-12T10:00:00Z","sources":[` +
			`{"address":"198.51.100.7","reason":"source","first_seen":"2026-12-19T09:00:00Z","last_seen":"2026-12-19T10:00:00Z","connections":3},` +
			`{"address":"203.0.113.9","reason":"source","first_seen":"2026-12-12T09:00:00Z","last_seen":"2026-12-12T10:00:00Z","connections":1}],` +
			`"identities":[{"address":"198.51.100.8","reason":"identity","mode":"pinned","public_key_sha256":"sha256:a","first_seen":"2026-12-12T09:00:00Z","last_seen":"2026-12-12T10:00:00Z","connections":1},` +
			`{"address":"198.51.100.8","reason":"identity","mode":"pinned","public_key_sha256":"sha256:b","first_seen":"2026-12-18T09:00:00Z","last_seen":"2026-12-18T10:00:00Z","connections":2}]}`,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(Path(dir), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		f, ok, err := Read(dir)
		if err != nil || !ok || len(f.Sources) != 2 {
			t.Fatalf("%s: %+v %v %v", name, f, ok, err)
		}
		c := f.Current(now)
		if len(c.Sources) != 1 || c.Sources[0].Address.String() != "198.51.100.7" || c.Sources[0].Connections != 3 || !c.UpdatedAt.Equal(f.UpdatedAt) {
			t.Fatalf("%s: sources %+v", name, c.Sources)
		}
		if want := min(len(f.Identities), 1); len(c.Identities) != want || (want == 1 && c.Identities[0].PublicKeySHA256 != "sha256:b") {
			t.Fatalf("%s: identities %+v", name, c.Identities)
		}
		if len(f.Sources) != 2 {
			t.Fatalf("%s: Current changed the file it was given", name)
		}
	}
}
