package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
)

// keygen: the pair is written (the key 0600), only the fingerprint is printed;
// without -force existing files are not overwritten; fingerprint of the
// certificate and of the private key gives the same value, and the private
// key is never printed.
func TestKeygenFingerprint(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	var out, errOut bytes.Buffer
	if code := runKeygen([]string{"-cert", cert, "-key", key, "-name", "cluster-a-controller"}, "", &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	pin := strings.TrimSpace(out.String())
	if _, err := client.ParsePin(pin); err != nil {
		t.Fatalf("the output is not a fingerprint: %q", pin)
	}
	st, err := os.Stat(key)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode: %v %v", st.Mode(), err)
	}
	keyPEM, _ := os.ReadFile(key)
	if strings.Contains(out.String()+errOut.String(), strings.TrimSpace(string(keyPEM))) || strings.Contains(out.String(), "PRIVATE") {
		t.Fatal("private key in the output")
	}
	out.Reset()
	if code := runKeygen([]string{"-cert", cert, "-key", key}, "", &out, &errOut); code != 1 {
		t.Fatal("existing files overwritten without -force")
	}
	for _, f := range []string{cert, key} {
		out.Reset()
		if code := runFingerprint([]string{f}, "", &out, &errOut); code != 0 || strings.TrimSpace(out.String()) != pin {
			t.Fatalf("fingerprint %s: %d %q", f, code, out.String())
		}
		if strings.Contains(out.String(), "PRIVATE") {
			t.Fatal("private key in the fingerprint output")
		}
	}
	out.Reset()
	if code := runKeygen([]string{"-cert", cert, "-key", key, "-force", "-alg", "ecdsa-p256"}, "", &out, &errOut); code != 0 ||
		strings.TrimSpace(out.String()) == pin {
		t.Fatalf("-force: %d %q", code, out.String())
	}
	if code := runFingerprint([]string{filepath.Join(dir, "missing")}, "", &out, &errOut); code != 1 {
		t.Fatal("a missing file must give code 1")
	}
	if code := runKeygen([]string{"-cert", cert}, "", &out, &errOut); code != 2 {
		t.Fatal("without -key: code 2 expected")
	}
}
