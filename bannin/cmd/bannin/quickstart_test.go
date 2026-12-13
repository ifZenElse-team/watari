package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// asUser makes the commands believe they run with this effective uid and,
// when gid >= 0, that the service account bannin exists with uid 4242 and
// this gid; chown calls are recorded instead of made.
func asUser(t *testing.T, euid, gid int) *[]string {
	t.Helper()
	prevE, prevL, prevC := geteuid, lookupService, chown
	t.Cleanup(func() { geteuid, lookupService, chown = prevE, prevL, prevC })
	geteuid = func() int { return euid }
	lookupService = func() (int, int, bool) { return 4242, gid, gid >= 0 }
	var calls []string
	chown = func(name string, uid, g int) error {
		calls = append(calls, filepath.Base(name))
		return nil
	}
	return &calls
}

// quickstartConfig is the config of the quick start before any cluster is
// registered: a real agent pair, no clients, no allowed_sources, read-only,
// a fake Amnezia server.
func quickstartConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	fk := fake.New("alice")
	prev := newExecutor
	newExecutor = func(*config.Config) host.Executor { return fk }
	t.Cleanup(func() { newExecutor = prev })
	if _, err := client.WriteKeyPair(filepath.Join(dir, "agent.crt"), filepath.Join(dir, "agent.key"),
		client.KeygenOptions{Name: "vpn1", Usage: client.UsageServer}, false); err != nil {
		t.Fatal(err)
	}
	body := `
server: {name: vpn1}
amnezia: {docker: docker, container: ` + fake.Name + `, interface: ` + fake.Iface + `}
state: {dir: ` + filepath.Join(dir, "state") + `}
tls: {mode: pinned, cert_file: ` + filepath.Join(dir, "agent.crt") + `, key_file: ` + filepath.Join(dir, "agent.key") + `}
clients: []
include: [clients.d/*.yaml]
read_only: true
`
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// An agent without clients passes `bannin check` with a warning that says
// what to do, and `bannin reconcile -dry-run` works; `bannin client add`
// then turns the warning off.
func TestCheckWithoutClients(t *testing.T) {
	asUser(t, 4242, -1)
	cfg := quickstartConfig(t)
	code, out, errs := bannin(t, "check", "-config", cfg)
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("check without clients: %d\n%s%s", code, out, errs)
	}
	if !strings.Contains(out, "WARN  no clients yet: register a cluster with `bannin client add` or a join token") {
		t.Fatalf("no warning about the missing clients:\n%s", out)
	}
	if code, out, errs := bannin(t, "reconcile", "-config", cfg, "-dry-run"); code != 0 || !strings.Contains(out, "No drift") {
		t.Fatalf("reconcile -dry-run without clients: %d\n%s%s", code, out, errs)
	}
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "demo", "-key", testPin("B"), "-cluster", "demo",
		"-source", "198.51.100.7/32"); code != 0 {
		t.Fatalf("client add with -source and no common allowed_sources: %d %s", code, errs)
	}
	if code, out, _ := bannin(t, "check", "-config", cfg); code != 0 || strings.Contains(out, "no clients yet") {
		t.Fatalf("check with a client: %d\n%s", code, out)
	}
	// The last client can go again: the agent is back to "no clients".
	if code, _, errs := bannin(t, "client", "remove", "-config", cfg, "demo"); code != 0 {
		t.Fatalf("remove the last client: %d %s", code, errs)
	}
}

// The CA quick start with its config step missed: `bannin keygen
// -client-ca` installed client-ca.crt next to the agent pair, tls.mode is
// still pinned. `bannin check` says the CA is not used (a WARN, the agent
// works with pinned keys), also for the file the commented client_ca_file
// line names; nothing when no CA is installed or the mode uses it.
func TestCheckWarnsAboutAnUnusedClientCA(t *testing.T) {
	asUser(t, 4242, -1)
	cfg := quickstartConfig(t)
	const unused = "but tls.mode is pinned: the CA is not used"
	if _, out, _ := bannin(t, "check", "-config", cfg); strings.Contains(out, unused) {
		t.Fatalf("a warning without a client CA:\n%s", out)
	}
	ca := filepath.Join(filepath.Dir(cfg), clientCAName)
	if err := os.WriteFile(ca, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := bannin(t, "check", "-config", cfg)
	if code != 0 || !strings.Contains(out, "WARN  a client CA is installed ("+ca+") "+unused) || !strings.Contains(out, "set tls.mode: ca and client_ca_file: "+ca) {
		t.Fatalf("pinned with client-ca.crt installed: %d\n%s%s", code, out, errs)
	}
	if err := os.Remove(ca); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(t.TempDir(), "corp-ca.pem")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(cfg) // #nosec G304 -- the test's config
	if err := os.WriteFile(cfg, append(b, []byte("# tls:\n#   client_ca_file: "+other+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, out, _ := bannin(t, "check", "-config", cfg); !strings.Contains(out, "a client CA is installed ("+other+")") {
		t.Fatalf("pinned with the commented client_ca_file naming an existing file:\n%s", out)
	}
	if _, out, _ := bannin(t, "-lang", "ru", "check", "-config", cfg); !strings.Contains(out, i18n.T(i18n.RU, "check.client_ca_unused", "path", other)) {
		t.Fatalf("ru:\n%s", out)
	}
}

// A config the calling user cannot read: the failure says how to make it
// readable for the service.
func TestCheckUnreadableConfig(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	asUser(t, 4242, -1)
	cfg := quickstartConfig(t)
	if err := os.Chmod(cfg, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o600) }) // #nosec G302 -- a test file, so that it can be removed
	code, out, _ := bannin(t, "check", "-config", cfg)
	if code != 1 || !strings.Contains(out, "permission denied") ||
		!strings.Contains(out, "must be readable by the service user bannin: chown root:bannin "+cfg+" && chmod 0640 "+cfg) {
		t.Fatalf("%d\n%s", code, out)
	}
}

// Run as root, `bannin check` reads files the service cannot (cp as root
// leaves root:root 0640): it fails and says what to run.
func TestCheckAsRootServiceCannotRead(t *testing.T) {
	cfg := quickstartConfig(t)
	key := filepath.Join(filepath.Dir(cfg), "agent.key")
	// The files belong to the test user and its group; the service account
	// is another user in another group: 0600 and 0640 are unreadable for it.
	asUser(t, 0, os.Getgid()+1)
	if err := os.Chmod(cfg, 0o640); err != nil {
		t.Fatal(err)
	}
	code, out, _ := bannin(t, "check", "-config", cfg)
	for _, p := range []string{cfg, key} {
		if !strings.Contains(out, "FAIL  the service user bannin cannot read "+p) || !strings.Contains(out, "chown root:bannin "+p+" && chmod 0640 "+p) {
			t.Fatalf("no failure for %s: %d\n%s", p, code, out)
		}
	}
	if code != 1 {
		t.Fatalf("exit code %d", code)
	}
	// In the group of the service with 0640: fine.
	asUser(t, 0, os.Getgid())
	if err := os.Chmod(key, 0o640); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := bannin(t, "check", "-config", cfg); code != 0 || strings.Contains(out, "cannot read") {
		t.Fatalf("readable by the group: %d\n%s", code, out)
	}
}

// keygen of the agent pair, run as root on a server with the service
// account: root:bannin, key 0640, and it says so. A client pair, or no
// root, or no account: the key stays 0600.
func TestKeygenAgentKeyForService(t *testing.T) {
	dir := t.TempDir()
	mode := func(f string) os.FileMode {
		st, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode().Perm()
	}
	calls := asUser(t, 0, 4243)
	code, _, errs := bannin(t, "keygen", "-cert", filepath.Join(dir, "agent.crt"), "-key", filepath.Join(dir, "agent.key"), "-name", "vpn1")
	if code != 0 || mode("agent.key") != 0o640 || strings.Join(*calls, ",") != "agent.key,agent.crt" ||
		!strings.Contains(errs, "(secret, root:bannin 0640: readable by the service)") {
		t.Fatalf("agent pair as root: %d %v %v %s", code, mode("agent.key"), *calls, errs)
	}
	*calls = nil
	if code, _, errs := bannin(t, "keygen", "-client", "-cert", filepath.Join(dir, "ctl.crt"), "-key", filepath.Join(dir, "ctl.key")); code != 0 ||
		mode("ctl.key") != 0o600 || len(*calls) != 0 || !strings.Contains(errs, "(secret, 0600)") {
		t.Fatalf("client pair: %d %v %s", code, mode("ctl.key"), errs)
	}
	asUser(t, 0, -1)
	if code, _, errs := bannin(t, "keygen", "-cert", filepath.Join(dir, "a2.crt"), "-key", filepath.Join(dir, "a2.key")); code != 0 ||
		mode("a2.key") != 0o600 || !strings.Contains(errs, "(secret, 0600)") {
		t.Fatalf("no service account: %d %v %s", code, mode("a2.key"), errs)
	}
	asUser(t, 1000, 4243)
	if code, _, _ := bannin(t, "keygen", "-cert", filepath.Join(dir, "a3.crt"), "-key", filepath.Join(dir, "a3.key")); code != 0 || mode("a3.key") != 0o600 {
		t.Fatalf("not root: %d %v", code, mode("a3.key"))
	}
}
