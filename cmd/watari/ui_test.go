package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

func stdinWith(t *testing.T, text string) *os.File {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p) //nolint:gosec // a temporary test file
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// ui-password: the password from standard input (not a terminal: one
// line), the output is only the bcrypt hash, the password is never printed.
func TestUIPassword(t *testing.T) {
	const pw = "long-web-ui-password-\u043f\u0430\u0440\u043e\u043b\u044c"
	var out, errOut bytes.Buffer
	if code := runUIPassword([]string{"-cost", "10"}, "", stdinWith(t, pw+"\n"), &out, &errOut); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	h := strings.TrimSpace(out.String())
	if bcrypt.CompareHashAndPassword([]byte(h), []byte(pw)) != nil {
		t.Fatalf("the hash does not match: %q", h)
	}
	if cost, _ := bcrypt.Cost([]byte(h)); cost != 10 {
		t.Errorf("cost %d", cost)
	}
	if strings.Contains(out.String()+errOut.String(), pw) {
		t.Fatal("the password was printed")
	}
	for name, in := range map[string]string{"empty": "\n", "short": "short\n", "long": strings.Repeat("x", 80) + "\n"} {
		out.Reset()
		if code := runUIPassword(nil, "", stdinWith(t, in), &out, &errOut); code == 0 || out.Len() != 0 {
			t.Errorf("%s: code %d, output %q", name, code, out.String())
		}
	}
	if code := runUIPassword([]string{"-cost", "4"}, "", stdinWith(t, pw), &out, &errOut); code != 2 {
		t.Errorf("cost 4: code %d", code)
	}
}

func TestUICheckLines(t *testing.T) {
	dir := t.TempDir()
	pf := filepath.Join(dir, "password")
	if err := os.WriteFile(pf, []byte("$2a$12$abcdefghijklmnopqrstuuVvXZ0123456789abcdefghijklmnopq\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := controller.ParseConfig([]byte("discovery: {static: [\"127.0.0.1:1\"]}\nui:\n  enabled: true\n  password: \"plain password\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	c := &cli{lang: i18n.EN}
	l := strings.Join(c.uiCheckLines(cfg.UI), "\n")
	if !strings.Contains(l, "web UI is on: address :8080, password from password") || !strings.Contains(l, "warning: ui.password") {
		t.Errorf("output:\n%s", l)
	}
	if strings.Contains(l, "plain password\"") {
		t.Error("password in the output")
	}
	cfg.UI.Password, cfg.UI.PasswordFile = "", filepath.Join(dir, "no-such-file")
	if l := strings.Join(c.uiCheckLines(cfg.UI), "\n"); !strings.Contains(l, "is not here") {
		t.Errorf("missing file:\n%s", l)
	}
	if l := strings.Join(c.uiCheckLines(nil), "\n"); l != "web UI is off" {
		t.Errorf("no block: %s", l)
	}
	ru := &cli{lang: i18n.RU}
	if l := strings.Join(ru.uiCheckLines(nil), "\n"); l != i18n.T(i18n.RU, "cli.ui.off") || l == "web UI is off" {
		t.Errorf("no block in Russian: %s", l)
	}
}
