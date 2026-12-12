package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bannin keygen -client-ca installs the CA of the controller certificates
// next to the agent pair (public, root:bannin as root on a server), says
// which config lines use it, and refuses what is not a CA certificate (#31).
func TestKeygenClientCA(t *testing.T) {
	calls := asUser(t, 0, 4243)
	dir := t.TempDir()
	ca := newTestCA(t)
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, ca.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	crt, key := filepath.Join(dir, "tls", "agent.crt"), filepath.Join(dir, "tls", "agent.key")
	if err := os.MkdirAll(filepath.Dir(crt), 0o750); err != nil {
		t.Fatal(err)
	}
	code, out, errs := bannin(t, "keygen", "-cert", crt, "-key", key, "-name", "vpn1", "-client-ca", caFile)
	installed := filepath.Join(dir, "tls", "client-ca.crt")
	if code != 0 || !strings.HasPrefix(out, "sha256:") || !strings.Contains(errs, installed) || !strings.Contains(errs, "tls.mode: ca") {
		t.Fatalf("%d %q %s", code, out, errs)
	}
	b, err := os.ReadFile(installed)
	st, _ := os.Stat(installed)
	if err != nil || string(b) != string(ca.pem) || st.Mode().Perm() != 0o644 {
		t.Fatalf("installed: %v %v", st.Mode(), err)
	}
	if !strings.Contains(strings.Join(*calls, " "), "client-ca.crt") {
		t.Fatalf("not given to root:bannin: %v", *calls)
	}
	// The file given is not needed any more: the agent reads its copy.
	if !strings.Contains(errs, caFile+" is no longer needed: the agent reads its copy "+installed) {
		t.Fatalf("no word about the original file:\n%s", errs)
	}
	// Installing the installed copy itself says nothing of the kind.
	if _, _, errs := bannin(t, "keygen", "-cert", crt, "-key", key, "-force", "-client-ca", installed); strings.Contains(errs, "no longer needed") {
		t.Fatalf("the installed copy given:\n%s", errs)
	}
	// The same CA again: fine, nothing to replace.
	if code, _, errs := bannin(t, "keygen", "-cert", crt, "-key", key, "-force", "-client-ca", caFile); code != 0 || !strings.Contains(errs, "already installed") {
		t.Fatalf("again: %d %s", code, errs)
	}
	// A different CA replaces the file only with -force.
	other := newTestCA(t)
	otherFile := filepath.Join(dir, "other.pem")
	if err := os.WriteFile(otherFile, other.pem, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := bannin(t, "keygen", "-cert", crt, "-key", key, "-force", "-client-ca", otherFile); code != 0 {
		t.Fatalf("-force: %d %s", code, errs)
	}
	if b, _ := os.ReadFile(installed); string(b) != string(other.pem) {
		t.Fatal("not replaced with -force")
	}
	if code, _, errs := bannin(t, "keygen", "-cert", crt, "-key", key, "-client-ca", caFile); code != 1 || !strings.Contains(errs, "add -force") {
		t.Fatalf("a different CA without -force: %d %s", code, errs)
	}

	// Not a CA: a private key, a leaf certificate, an empty file. Nothing
	// is written, the key pair included.
	leafCrt, leafKey := filepath.Join(dir, "leaf.crt"), filepath.Join(dir, "leaf.key")
	ca.issue(t, leafCrt, leafKey, false, "spiffe://example.com/watari/east")
	empty := filepath.Join(dir, "empty.pem")
	_ = os.WriteFile(empty, nil, 0o600)
	for f, want := range map[string]string{leafKey: "never a key", leafCrt: "is not a CA certificate", empty: "no PEM certificate"} {
		d := t.TempDir()
		code, _, errs := bannin(t, "keygen", "-cert", filepath.Join(d, "a.crt"), "-key", filepath.Join(d, "a.key"), "-client-ca", f)
		if code != 1 || !strings.Contains(errs, want) {
			t.Fatalf("%s: %d %s", filepath.Base(f), code, errs)
		}
		if files := dirFiles(t, d); len(files) != 0 {
			t.Fatalf("%s: files written: %v", filepath.Base(f), files)
		}
	}
	if code, _, _ := bannin(t, "keygen", "-client", "-cert", crt, "-key", key, "-client-ca", caFile); code != 2 {
		t.Fatalf("-client with -client-ca: %d", code)
	}
}
