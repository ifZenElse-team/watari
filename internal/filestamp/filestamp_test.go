package filestamp

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// write writes body to p and sets its modification time to at: the tests
// make the clock "not move" between two versions of a file.
func write(t *testing.T, p, body string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestUnchangedFileSameStamp(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	write(t, p, "one", time.Unix(1_700_000_000, 0))
	if a, b := Of(p), Of(p); a != b || a == Missing {
		t.Fatalf("stamps of an unchanged file differ: %q %q", a, b)
	}
}

// A file replaced by rename with the same size and modification time.
func TestReplacedByRename(t *testing.T) {
	dir := t.TempDir()
	p, n := filepath.Join(dir, "f"), filepath.Join(dir, "f.new")
	at := time.Unix(1_700_000_000, 0)
	write(t, p, "one", at)
	before := Of(p)
	write(t, n, "two", at)
	if err := os.Rename(n, p); err != nil {
		t.Fatal(err)
	}
	if Of(p) == before {
		t.Fatal("a file replaced by rename (same size, same mtime) is not noticed")
	}
}

// The same content renamed into place still changes the stamp (the inode):
// a reload then finds nothing new, which is harmless.
func TestSameContentByRename(t *testing.T) {
	dir := t.TempDir()
	p, n := filepath.Join(dir, "f"), filepath.Join(dir, "f.new")
	at := time.Unix(1_700_000_000, 0)
	write(t, p, "one", at)
	before := Of(p)
	write(t, n, "one", at)
	if err := os.Rename(n, p); err != nil {
		t.Fatal(err)
	}
	if identity(mustStat(t, p)) != "" && Of(p) == before {
		t.Fatal("a new inode is not part of the stamp")
	}
}

// A file rewritten in place with the same size and modification time.
func TestRewrittenInPlace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	at := time.Unix(1_700_000_000, 0)
	write(t, p, "one", at)
	before := Of(p)
	write(t, p, "two", at)
	if Of(p) == before {
		t.Fatal("a file rewritten in place (same size, same mtime) is not noticed")
	}
}

func TestMissingAndBack(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	if Of(p) != Missing {
		t.Fatal("a missing file")
	}
	write(t, p, "one", time.Unix(1_700_000_000, 0))
	if Of(p) == Missing {
		t.Fatal("a file that appeared")
	}
}

// A large file is not read: identity, size and time only.
func TestLargeFileNotHashed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "f")
	at := time.Unix(1_700_000_000, 0)
	big := make([]byte, MaxHashed+1)
	write(t, p, string(big), at)
	before := Of(p)
	big[0] = 1
	write(t, p, string(big), at)
	if Of(p) != before {
		t.Fatal("a large file was hashed")
	}
}

func mustStat(t *testing.T, p string) os.FileInfo {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st
}
