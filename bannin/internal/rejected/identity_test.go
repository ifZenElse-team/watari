package rejected

import (
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

// Round 3 of 1.9.0-rc.4: identities refused from admitted addresses are
// kept like the sources — per address and key, written within minGap,
// bounded (the one seen longest ago goes), dropped after Retention, taken
// back after a restart within RestoreMaxAge — next to the sources, which
// they do not change.
func TestRecorderIdentities(t *testing.T) {
	f := newFake()
	a := netip.MustParseAddr("198.51.100.7")
	f.AddIdentity(a, "pinned", "sha256:old", "watari-controller", nil)
	f.idle(t)
	if got := f.last(); f.nWrites() != 1 || len(got.Identities) != 1 || len(got.Sources) != 0 ||
		got.Identities[0].Reason != ReasonIdentity || got.Identities[0].Connections != 1 {
		t.Fatalf("first refusal: %+v", got)
	}
	f.advance(minGap)
	f.AddIdentity(netip.AddrFrom16(a.As16()), "pinned", "sha256:old", "watari-controller", nil)
	f.idle(t)
	f.advance(minGap)
	f.AddIdentity(a, "ca", "sha256:new", "", []string{"spiffe://example.com/watari"})
	f.idle(t)
	got := f.last()
	if len(got.Identities) != 2 || got.Identities[0].PublicKeySHA256 != "sha256:new" || got.Identities[0].URIs[0] != "spiffe://example.com/watari" ||
		got.Identities[0].Mode != "ca" || got.Identities[1].Connections != 2 || !got.Identities[1].FirstSeen.Before(got.Identities[1].LastSeen) {
		t.Fatalf("two keys from one address: %+v", got.Identities)
	}
	f.AddIdentity(netip.Addr{}, "pinned", "sha256:x", "", nil)
	f.AddIdentity(a, "pinned", "", "", nil)
	if n := len(f.Snapshot().Identities); n != 2 {
		t.Fatalf("an entry without an address or a key was kept: %d", n)
	}

	for i := range MaxIdentities + 5 {
		f.advance(time.Second)
		f.AddIdentity(netip.AddrFrom4([4]byte{203, 0, 113, byte(i)}), "pinned", "sha256:k", "", nil)
	}
	f.idle(t)
	s := f.Snapshot()
	if len(s.Identities) != MaxIdentities || s.Identities[0].Address != netip.AddrFrom4([4]byte{203, 0, 113, MaxIdentities + 4}) {
		t.Fatalf("bounded: %d, first %v", len(s.Identities), s.Identities[0].Address)
	}

	// A restart: the entries within RestoreMaxAge come back.
	f.advance(time.Hour)
	saved := f.Snapshot()
	saved.Identities[len(saved.Identities)-1].LastSeen = f.Now().Add(-RestoreMaxAge - time.Hour)
	r := &Recorder{Now: f.Now, Write: func(File) error { return nil }}
	if n := r.RestoreIdentities(saved); n != MaxIdentities-1 {
		t.Fatalf("restored %d identities, want %d", n, MaxIdentities-1)
	}
	if r.Restore(saved) != 0 || len(r.Snapshot().Identities) != MaxIdentities-1 {
		t.Fatal("restoring the sources changed the identities")
	}
	var nilRec *Recorder
	nilRec.AddIdentity(a, "pinned", "sha256:x", "", nil)
	if nilRec.RestoreIdentities(saved) != 0 {
		t.Fatal("a nil recorder restored identities")
	}
	f.advance(Retention + time.Minute)
	if s := f.Snapshot(); len(s.Identities) != 0 {
		t.Fatalf("old identities kept: %d", len(s.Identities))
	}
}

// The file of an agent older than 1.9.0-rc.5 has no identities: it reads
// as an empty list of them; a file without identities does not write the
// field (an older `bannin rejected` reads the new file as before).
func TestFileWithoutIdentities(t *testing.T) {
	dir := t.TempDir()
	old := `{"version":1,"updated_at":"2026-12-13T10:00:00Z","sources":[{"address":"198.51.100.7","reason":"source","first_seen":"2026-12-13T09:00:00Z","last_seen":"2026-12-13T10:00:00Z","connections":3}]}`
	if err := os.WriteFile(Path(dir), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	f, ok, err := Read(dir)
	if err != nil || !ok || len(f.Sources) != 1 || len(f.Identities) != 0 {
		t.Fatalf("%+v %v %v", f, ok, err)
	}
	r := NewRecorder(dir, nil)
	r.Add(netip.MustParseAddr("198.51.100.8"), ReasonSource, "")
	if err := r.Sync(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(Path(dir)) // #nosec G304 -- a file of the test
	if strings.Contains(string(b), "identities") {
		t.Fatalf("an empty list of identities is written: %s", b)
	}
}
