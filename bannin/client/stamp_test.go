package client

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// put writes body to path through a temporary file renamed into place
// (inPlace false) or over the file itself (inPlace true), and gives it the
// modification time the file had: the file system clock "did not move".
func put(t *testing.T, path string, body []byte, inPlace bool) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	target := path
	if !inPlace {
		target = path + ".new"
	}
	if err := os.WriteFile(target, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if !inPlace {
		if err := os.Rename(target, path); err != nil {
			t.Fatal(err)
		}
	}
}

func pinOfPair(t *testing.T, r *certReloader) Pin {
	t.Helper()
	c, err := r.get()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return PinOf(leaf)
}

// The client's own pair is re-read when it is replaced — by rename or in
// place — even with the same size and modification time; an unchanged pair
// is not loaded again.
func TestCertReloaderSameSizeSameMtime(t *testing.T) {
	dir := t.TempDir()
	cf, kf, first := clientPair(t, dir)
	var errs []error
	r := &certReloader{certFile: cf, keyFile: kf, every: time.Nanosecond, onError: func(err error) { errs = append(errs, err) }}
	if got := pinOfPair(t, r); got != first {
		t.Fatal("first pair")
	}
	for _, inPlace := range []bool{false, true} {
		c, k, pin, err := GenerateKeyPair(KeygenOptions{Name: "watari-controller"})
		if err != nil {
			t.Fatal(err)
		}
		put(t, kf, k, inPlace)
		put(t, cf, c, inPlace)
		if got := pinOfPair(t, r); got != pin {
			t.Fatalf("in place %v: the new pair is not loaded", inPlace)
		}
		loaded, _ := r.get()
		for range 3 {
			if c, _ := r.get(); c != loaded {
				t.Fatalf("in place %v: an unchanged pair was loaded again", inPlace)
			}
		}
	}
	if len(errs) != 0 {
		t.Fatalf("errors: %v", errs)
	}
}

// The pins file rewritten in place (same size, same modification time) or
// replaced by rename is re-read; an unchanged file is not.
func TestPinsFileSameSizeSameMtime(t *testing.T) {
	dir := t.TempDir()
	cf, kf, _ := clientPair(t, dir)
	_, p1 := selfSigned(t, UsageServer)
	pins := filepath.Join(dir, "agent.pins")
	if err := os.WriteFile(pins, []byte(p1.String()+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tr := &trust{opts: TLSOptions{CertFile: cf, KeyFile: kf, ServerPinsFile: pins, CheckEvery: time.Nanosecond}}
	if err := tr.reload(true); err != nil {
		t.Fatal(err)
	}
	for _, inPlace := range []bool{true, false} {
		_, p := selfSigned(t, UsageServer)
		put(t, pins, []byte(p.String()+"\n"), inPlace)
		if _, got := tr.current(); len(got) != 1 || got[0] != p {
			t.Fatalf("in place %v: pins %v, want %v", inPlace, got, p)
		}
		_, loaded := tr.current()
		for range 3 {
			if _, got := tr.current(); &got[0] != &loaded[0] {
				t.Fatalf("in place %v: an unchanged pins file was read again", inPlace)
			}
		}
	}
}
