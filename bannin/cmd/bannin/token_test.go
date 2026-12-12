package main

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/tokens"
)

// tokenConfig is pinnedConfig with the state directory in place.
func tokenConfig(t *testing.T, include bool) (cfg, stateDir string) {
	t.Helper()
	cfg = pinnedConfig(t, include)
	stateDir = filepath.Join(filepath.Dir(cfg), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return cfg, stateDir
}

func TestTokenCreateListRevoke(t *testing.T) {
	cfg, stateDir := tokenConfig(t, true)
	code, out, errs := bannin(t, "token", "create", "-config", cfg, "-cluster", "east-egress-egress", "-cluster", "east-2",
		"-source", "198.51.100.7", "-source", "203.0.113.0/24", "-max-slots", "12", "-ttl", "30m")
	if code != 0 {
		t.Fatalf("create: %d %s", code, errs)
	}
	text := strings.TrimSpace(out)
	id := tokens.IDOf(text)
	if id == "" || strings.Count(out, "\n") != 1 {
		t.Fatalf("stdout must be the token alone: %q", out)
	}
	// The name defaults to the first cluster; a bare address becomes /32.
	for _, want := range []string{id, "client east-egress-egress", "east-egress-egress, east-2", "198.51.100.7/32, 203.0.113.0/24", "max slots 12", "30m0s", "shown once"} {
		if !strings.Contains(errs, want) {
			t.Fatalf("no %q in:\n%s", want, errs)
		}
	}
	if strings.Contains(errs, text) {
		t.Fatal("the token is repeated on stderr")
	}
	st, err := os.Stat(filepath.Join(stateDir, tokens.FileName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("tokens file: %v %v", st, err)
	}
	raw, _ := os.ReadFile(filepath.Join(stateDir, tokens.FileName))
	if strings.Contains(string(raw), strings.SplitN(text, ".", 2)[1]) {
		t.Fatal("the secret is stored")
	}
	// nothing is registered yet
	if got := dirFiles(t, filepath.Join(filepath.Dir(cfg), "clients.d")); len(got) != 0 {
		t.Fatalf("clients.d: %v", got)
	}

	code, out, _ = bannin(t, "token", "list", "-config", cfg)
	if code != 0 || !strings.Contains(out, "STATE") || !strings.Contains(out, id) || !strings.Contains(out, "active") ||
		strings.Contains(out, strings.SplitN(text, ".", 2)[1]) {
		t.Fatalf("list:\n%s", out)
	}
	code, out, _ = bannin(t, "token", "list", "-config", cfg, "-json")
	var listed struct {
		Tokens []map[string]any `json:"tokens"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &listed) != nil || len(listed.Tokens) != 1 {
		t.Fatalf("list -json: %d\n%s", code, out)
	}
	tv := listed.Tokens[0]
	if tv["id"] != id || tv["state"] != "active" || tv["name"] != "east-egress-egress" || tv["max_slots"] != float64(12) {
		t.Fatalf("%v", tv)
	}
	for k := range tv {
		if strings.Contains(k, "secret") || strings.Contains(k, "hash") {
			t.Fatalf("list -json exposes %s", k)
		}
	}

	// used: the state and who used it
	store := &tokens.Store{Dir: stateDir}
	if _, err := store.Redeem(context.Background(), text, netip.MustParseAddr("198.51.100.7"), func(tokens.Token) (string, func(), error) {
		return testPin("B"), nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, out, _ = bannin(t, "token", "list", "-config", cfg); !strings.Contains(out, "used") || !strings.Contains(out, testPin("B")+" 198.51.100.7") {
		t.Fatalf("list after use:\n%s", out)
	}

	// revoke: by id, or by the whole token pasted
	_, out2, _ := bannin(t, "token", "create", "-config", cfg, "-cluster", "west", "-source", "198.51.100.8/32")
	if code, out, errs = bannin(t, "token", "revoke", "-config", cfg, strings.TrimSpace(out2)); code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke by token: %d %s %s", code, out, errs)
	}
	if strings.Contains(out+errs, strings.SplitN(strings.TrimSpace(out2), ".", 2)[1]) {
		t.Fatal("revoke echoed the secret")
	}
	if code, out, errs = bannin(t, "token", "revoke", id, "-config", cfg); code != 0 {
		t.Fatalf("revoke by id: %d %s %s", code, out, errs)
	}
	if code, _, errs = bannin(t, "token", "revoke", "-config", cfg, id); code != 1 || !strings.Contains(errs, "no join token") {
		t.Fatalf("revoke twice: %d %s", code, errs)
	}
	if l, _ := store.List(); len(l) != 0 {
		t.Fatalf("%+v", l)
	}
}

func TestTokenCreateRefusals(t *testing.T) {
	cfg, stateDir := tokenConfig(t, true)
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east"); code != 0 {
		t.Fatal(errs)
	}
	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"no source":         {[]string{"-cluster", "west"}, 2, "-source is required"},
		"no cluster":        {[]string{"-source", "198.51.100.7/32"}, 2, "-cluster and -source are required"},
		"bad source":        {[]string{"-cluster", "west", "-source", "nope"}, 2, `source "nope"`},
		"bad cluster":       {[]string{"-cluster", "West_1", "-source", "198.51.100.7/32"}, 2, "cluster"},
		"name from cluster": {[]string{"-cluster", "-west", "-source", "198.51.100.7/32"}, 2, "client name"},
		"bad name":          {[]string{"-cluster", "west", "-name", "We st", "-source", "198.51.100.7/32"}, 2, "client name"},
		"ttl too long":      {[]string{"-cluster", "west", "-source", "198.51.100.7/32", "-ttl", "200h"}, 2, "ttl"},
		"ttl zero":          {[]string{"-cluster", "west", "-source", "198.51.100.7/32", "-ttl", "0"}, 2, "ttl"},
		"max slots":         {[]string{"-cluster", "west", "-source", "198.51.100.7/32", "-max-slots", "999"}, 2, "max-slots"},
		"taken cluster":     {[]string{"-cluster", "demo", "-source", "198.51.100.7/32"}, 1, "demo is already in clients[0] of config.yaml"},
		"taken name":        {[]string{"-cluster", "west", "-name", "east", "-source", "198.51.100.7/32"}, 1, "already exists"},
		"name in the main":  {[]string{"-cluster", "west", "-name", "demo-controller", "-source", "198.51.100.7/32"}, 1, "duplicate name"},
	} {
		code, out, errs := bannin(t, append([]string{"token", "create", "-config", cfg}, tc.args...)...)
		if code != tc.code || !strings.Contains(errs, tc.want) || out != "" {
			t.Errorf("%s: code %d\nstdout %q\nstderr %q", name, code, out, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, tokens.FileName)); err == nil {
		t.Fatal("a refused command wrote the tokens file")
	}

	// A config that does not read clients.d: the same hint as `client add`.
	cfg2, _ := tokenConfig(t, false)
	code, out, errs := bannin(t, "token", "create", "-config", cfg2, "-cluster", "west", "-source", "198.51.100.7/32")
	if code != 1 || out != "" || !strings.Contains(errs, includeLine) {
		t.Fatalf("without include: %d %q %q", code, out, errs)
	}

	// ca mode has no clients by key.
	body, _ := os.ReadFile(cfg)
	caBody := strings.Replace(string(body), "tls: {mode: pinned, cert_file: /x, key_file: /x}", "tls: {mode: ca, cert_file: /x, key_file: /x, client_ca_file: /x}", 1)
	caBody = strings.Replace(caBody, `{name: demo-controller, public_key_sha256: ["`+testPin("A")+`"], clusters: [demo]}`, `{uri: "spiffe://example/demo", clusters: [demo]}`, 1)
	if err := os.Remove(filepath.Join(filepath.Dir(cfg), "clients.d", "east.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte(caBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfg); err != nil {
		t.Fatal(err)
	}
	code, out, errs = bannin(t, "token", "create", "-config", cfg, "-cluster", "west", "-source", "198.51.100.7/32")
	if code != 1 || out != "" || !strings.Contains(errs, "pinned or mixed") {
		t.Fatalf("ca mode: %d %q %q", code, out, errs)
	}
}

func TestTokenUsageAndLanguage(t *testing.T) {
	cfg, _ := tokenConfig(t, true)
	if code, _, errs := bannin(t, "token"); code != 2 || !strings.Contains(errs, "bannin token create") {
		t.Fatalf("%d %s", code, errs)
	}
	if code, _, errs := bannin(t, "token", "nope"); code != 2 || !strings.Contains(errs, "unknown command") {
		t.Fatalf("%d %s", code, errs)
	}
	if code, _, errs := bannin(t, "token", "revoke", "-config", cfg); code != 2 || !strings.Contains(errs, "bannin token revoke") {
		t.Fatalf("%d %s", code, errs)
	}
	var out, errb strings.Builder
	if code := run([]string{"token", "create", "-lang", "ru", "-config", cfg, "-cluster", "west"}, &out, &errb); code != 2 || !hasCyrillic(errb.String()) {
		t.Fatalf("%d %s", code, errb.String())
	}
}

func hasCyrillic(s string) bool {
	for _, r := range s {
		if r >= 0x400 && r <= 0x4ff {
			return true
		}
	}
	return false
}
