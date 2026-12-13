package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
)

func TestRunBasics(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"version"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "bannin ") {
		t.Fatalf("version: %d %q", code, out.String())
	}
	if code := run(nil, &out, &errb); code != 2 {
		t.Fatalf("no command: %d", code)
	}
	if code := run([]string{"nope"}, &out, &errb); code != 2 {
		t.Fatalf("unknown command: %d", code)
	}
	out.Reset()
	if code := run([]string{"check", "-config", "/nonexistent/peers.yaml"}, &out, &errb); code != 1 || !strings.Contains(out.String(), "FAIL") {
		t.Fatalf("check without a config: %d %q", code, out.String())
	}
	if code := run([]string{"delete", "-config", "/nonexistent/peers.yaml", "-all"}, &out, &errb); code != 1 {
		t.Fatalf("delete without a config: %d", code)
	}
}

func TestKeygenFingerprint(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	var out, errb bytes.Buffer
	if code := run([]string{"keygen", "-cert", cert, "-key", key, "-name", "vpn1", "-host", "vpn1.example.com"}, &out, &errb); code != 0 {
		t.Fatalf("keygen: %d %s", code, errb.String())
	}
	pin := strings.TrimSpace(out.String())
	if _, err := client.ParsePin(pin); err != nil || !strings.HasPrefix(pin, "sha256:") {
		t.Fatalf("keygen prints the fingerprint: %q", pin)
	}
	if st, _ := os.Stat(key); st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", st.Mode().Perm())
	}
	// stdout holds the fingerprint alone; the explanation is on stderr and
	// comes first, so in one combined stream the fingerprint is the last line.
	if !strings.Contains(errb.String(), key) || strings.Contains(errb.String(), "sha256:") {
		t.Fatalf("stderr: %q", errb.String())
	}
	var both bytes.Buffer
	key2 := filepath.Join(dir, "other.key")
	if code := run([]string{"keygen", "-cert", filepath.Join(dir, "other.crt"), "-key", key2, "-name", "vpn2"}, &both, &both); code != 0 {
		t.Fatalf("keygen: %d %s", code, both.String())
	}
	lines := strings.Split(strings.TrimSpace(both.String()), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], key2) || !strings.HasPrefix(lines[1], "sha256:") {
		t.Fatalf("combined output: %q", both.String())
	}
	c, _ := tls.LoadX509KeyPair(cert, key)
	leaf, _ := x509.ParseCertificate(c.Certificate[0])
	if leaf.Subject.CommonName != "vpn1" || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth || leaf.DNSNames[0] != "vpn1.example.com" {
		t.Fatalf("%+v", leaf)
	}
	// fingerprint: the same fingerprint from the certificate and from the key
	for _, f := range []string{cert, key} {
		out.Reset()
		if code := run([]string{"fingerprint", f}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) != pin {
			t.Fatalf("fingerprint %s: %d %q", f, code, out.String())
		}
	}
	out.Reset()
	if code := run([]string{"fingerprint", cert, key}, &out, &errb); code != 0 || strings.Count(out.String(), pin) != 2 {
		t.Fatalf("several files: %q", out.String())
	}
	// again — no overwrite; -force — a new key
	if code := run([]string{"keygen", "-cert", cert, "-key", key}, &out, &errb); code != 1 {
		t.Fatal("keygen must not overwrite files without -force")
	}
	out.Reset()
	if code := run([]string{"keygen", "-client", "-alg", "ecdsa-p256", "-force", "-cert", cert, "-key", key}, &out, &errb); code != 0 || strings.TrimSpace(out.String()) == pin {
		t.Fatalf("keygen -force: %d %q", code, out.String())
	}
	c, _ = tls.LoadX509KeyPair(cert, key)
	leaf, _ = x509.ParseCertificate(c.Certificate[0])
	if leaf.Subject.CommonName != "watari-controller" || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || leaf.PublicKeyAlgorithm != x509.ECDSA {
		t.Fatalf("client pair: %+v", leaf)
	}
	for _, bad := range [][]string{{"keygen"}, {"keygen", "-cert", cert}, {"fingerprint"}, {"keygen", "-cert", "a", "-key", "b", "-alg", "rsa"}} {
		if code := run(bad, &out, &errb); code == 0 {
			t.Errorf("%v: expected an error", bad)
		}
	}
	if code := run([]string{"fingerprint", filepath.Join(dir, "nope")}, &out, &errb); code != 1 {
		t.Fatal("fingerprint of a missing file")
	}
}

// Round 2: over ssh without a terminal, stdout and stderr are two pipes that
// sshd reads separately, so `ssh host bannin keygen … 2>&1` could show the
// fingerprint before the explanation. With stderr a pipe of its own the
// command pauses after the explanation, before the fingerprint; with one
// pipe for both (2>&1 on the server) it does not need to, and the
// fingerprint is the last line. stdout always holds the fingerprint alone.
func TestKeygenFingerprintLastOnPipes(t *testing.T) {
	saved := pause
	t.Cleanup(func() { pause = saved })
	var paused []time.Duration
	pause = func(d time.Duration) { paused = append(paused, d) }
	dir := t.TempDir()
	read := func(r *os.File) string {
		t.Helper()
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	// Two pipes.
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "a.key")
	code := run([]string{"keygen", "-lang", "en", "-cert", filepath.Join(dir, "a.crt"), "-key", key, "-name", "vpn1"}, outW, errW)
	_, _ = outW.Close(), errW.Close()
	stdout, stderr := read(outR), read(errR)
	if code != 0 || !strings.HasPrefix(stdout, "sha256:") || strings.Count(stdout, "\n") != 1 || !strings.Contains(stderr, key) {
		t.Fatalf("separate pipes: %d %q %q", code, stdout, stderr)
	}
	if len(paused) != 1 || paused[0] != stderrSettle {
		t.Fatalf("no pause between the explanation and the fingerprint: %v", paused)
	}

	// One pipe for both.
	paused = nil
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	key = filepath.Join(dir, "b.key")
	code = run([]string{"keygen", "-lang", "en", "-cert", filepath.Join(dir, "b.crt"), "-key", key, "-name", "vpn2"}, w, w)
	_ = w.Close()
	lines := strings.Split(strings.TrimSpace(read(r)), "\n")
	if code != 0 || len(lines) != 2 || !strings.Contains(lines[0], key) || !strings.HasPrefix(lines[1], "sha256:") || len(paused) != 0 {
		t.Fatalf("one pipe: %d %q paused %v", code, lines, paused)
	}
}
