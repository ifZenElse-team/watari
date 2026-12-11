package state

import (
	"encoding/base64"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// key returns a valid WireGuard-style key (32 bytes, base64) that differs by n.
func key(n byte) string {
	b := make([]byte, 32)
	b[0], b[31] = n, 1
	return base64.StdEncoding.EncodeToString(b)
}

func sample() *State {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s := New()
	s.Slots["demo/egress-0"] = &Slot{PublicKey: key(1), PresharedKey: key(2), Address: netip.MustParseAddr("10.8.1.5"),
		Label: "east", CreatedAt: at, ConfirmedAt: at.Add(time.Hour), UpdatedAt: at, CreatedBy: "ctl", UpdatedBy: "cli",
		TableDate: "Tue Dec 1 10:00:00 2026"}
	s.Slots["demo/egress-1"] = &Slot{PublicKey: key(3), Address: netip.MustParseAddr("10.8.1.6"), CreatedAt: at, ConfirmedAt: at, UpdatedAt: at}
	s.Retire(Retired{PublicKey: key(4), Address: netip.MustParseAddr("10.8.1.7"), Slot: "demo/egress-1", Since: at, Reason: "replaced"})
	return s
}

func TestRoundTrip(t *testing.T) {
	st := &Store{Dir: t.TempDir()}
	// No file yet: an empty state, not an error.
	empty, err := st.Load()
	if err != nil || len(empty.Slots) != 0 || empty.Version != FormatVersion {
		t.Fatalf("no file: %+v %v", empty, err)
	}
	want := sample()
	if err := st.Save(want); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip:\n%+v\nwant\n%+v", got, want)
	}
	// The file holds PSKs: only the owner reads it.
	if info, err := os.Stat(st.Path()); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", info, err)
	}
	// A state without slots written as null is still usable.
	if err := os.WriteFile(st.Path(), []byte(`{"version":1,"slots":null,"retired":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Load(); err != nil || got.Slots == nil {
		t.Fatalf("null slots: %+v %v", got, err)
	}
}

func TestOwnership(t *testing.T) {
	s := sample()
	for k, want := range map[string]bool{key(1): true, key(3): true, key(4): true, key(9): false, "": false} {
		if s.Owns(k) != want {
			t.Errorf("Owns(%q) = %v", k, !want)
		}
	}
	if s.SlotByKey(key(3)) != "demo/egress-1" || s.SlotByKey(key(4)) != "" {
		t.Fatal("SlotByKey")
	}
	if got := strings.Join(s.SortedSlots(), ","); got != "demo/egress-0,demo/egress-1" {
		t.Fatalf("SortedSlots: %s", got)
	}
	s.Retire(Retired{PublicKey: key(4), Slot: "other"}) // no duplicates
	if len(s.Retired) != 1 || s.Retired[0].Slot != "demo/egress-1" {
		t.Fatalf("Retire twice: %+v", s.Retired)
	}
	s.Unretire(key(4))
	if len(s.Retired) != 0 || s.Owns(key(4)) {
		t.Fatalf("Unretire: %+v", s.Retired)
	}
	// A clone shares nothing with the original.
	c := sample()
	d := c.Clone()
	d.Slots["demo/egress-0"].Label = "changed"
	delete(d.Slots, "demo/egress-1")
	d.Retired[0].Reason = "changed"
	if !reflect.DeepEqual(c, sample()) {
		t.Fatal("a change of the clone reached the original")
	}
}

// A corrupted or inconsistent state file is an error — never "an empty
// state", which would turn every own entry into a foreign one.
func TestCorruptedFile(t *testing.T) {
	st := &Store{Dir: t.TempDir()}
	good := sample()
	if err := st.Save(good); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(st.Path())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"empty file":        "",
		"cut in the middle": string(raw[:len(raw)/2]),
		"not JSON":          "slots: {}\n",
		"another version":   strings.Replace(string(raw), `"version": 1`, `"version": 2`, 1),
		"bad slot name":     strings.Replace(string(raw), `"demo/egress-0"`, `"Demo/egress 0"`, 1),
		"bad public key":    strings.Replace(string(raw), key(1), "AAAA", 1),
		"bad preshared key": strings.Replace(string(raw), key(2), "not-a-key", 1),
		"bad address":       strings.Replace(string(raw), `"10.8.1.5"`, `"::1"`, 1),
		"shared key":        strings.Replace(string(raw), key(3), key(1), 1),
		"shared address":    strings.Replace(string(raw), `"10.8.1.6"`, `"10.8.1.5"`, 1),
		"bad retired key":   strings.Replace(string(raw), key(4), "x", 1),
	} {
		if body == string(raw) {
			t.Fatalf("%s: the corruption did not change the file", name)
		}
		if err := os.WriteFile(st.Path(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := st.Load(); err == nil {
			t.Errorf("%s: loaded as %+v", name, got)
		}
	}
	// An unreadable file is an error too, not "no file".
	if err := os.Remove(st.Path()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(st.Path(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(); err == nil {
		t.Error("a directory in place of the file: loaded")
	}
}

func TestSaveIsAtomic(t *testing.T) {
	dir := t.TempDir()
	st := &Store{Dir: dir}
	first := sample()
	if err := st.Save(first); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(st.Path())
	// An invalid state is refused and the file on disk is untouched.
	bad := sample()
	bad.Slots["demo/egress-1"].PublicKey = key(1) // the key of another slot
	if err := st.Save(bad); err == nil {
		t.Fatal("an invalid state was saved")
	}
	if after, _ := os.ReadFile(st.Path()); string(after) != string(before) {
		t.Fatal("a refused save changed the file")
	}
	// A replace leaves exactly one file: no temporary files behind.
	next := sample()
	delete(next.Slots, "demo/egress-0")
	if err := st.Save(next); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Load(); err != nil || len(got.Slots) != 1 {
		t.Fatalf("after the replace: %+v %v", got, err)
	}
	names := func() []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			out = append(out, e.Name())
		}
		return out
	}
	if got := names(); len(got) != 1 || got[0] != "state.json" {
		t.Fatalf("files in the state directory: %v", got)
	}
	// A write that cannot complete (the target is a directory) reports the
	// error, removes its temporary file and leaves what was there.
	target := filepath.Join(dir, "taken")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte("new"), 0o600); err == nil {
		t.Fatal("a write over a directory succeeded")
	}
	if got := names(); len(got) != 2 {
		t.Fatalf("a failed write left files behind: %v", got)
	}
	if _, err := os.Stat(filepath.Join(target, "keep")); err != nil {
		t.Fatal("a failed write damaged the target")
	}
	// The mode asked for is the mode of the file, whatever the old one had.
	f := filepath.Join(dir, "file")
	if err := os.WriteFile(f, []byte("old"), 0o644); err != nil { // #nosec G306 -- the wider mode is what the test replaces
		t.Fatal(err)
	}
	if err := WriteFileAtomic(f, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(f); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode after a replace: %v", info.Mode())
	}
	if b, _ := os.ReadFile(f); string(b) != "new" { // #nosec G304 -- a file of the test
		t.Fatalf("content: %q", b)
	}
	// No directory: an error, not a panic.
	if err := WriteFileAtomic(filepath.Join(dir, "missing", "file"), []byte("x"), 0o600); err == nil {
		t.Fatal("a write into a missing directory succeeded")
	}
}

func TestEnsureDir(t *testing.T) {
	st := &Store{Dir: filepath.Join(t.TempDir(), "var", "lib", "bannin")}
	if err := st.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{st.Dir, filepath.Join(st.Dir, "backups")} {
		if info, err := os.Stat(d); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", d, info, err)
		}
	}
	if err := st.EnsureDir(); err != nil {
		t.Fatalf("a second call: %v", err)
	}
}
