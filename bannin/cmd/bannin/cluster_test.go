package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

// cliEnv is a config file, a state directory and a fake server behind the
// commands; slots are created through the same setup the commands use.
func cliEnv(t *testing.T, slots ...string) (cfgPath string, fk *fake.Container) {
	t.Helper()
	dir := t.TempDir()
	fk = fake.New("alice")
	prev := newExecutor
	newExecutor = func(*config.Config) host.Executor { return fk }
	t.Cleanup(func() { newExecutor = prev })
	cfgPath = filepath.Join(dir, "config.yaml")
	body := `
server: {name: vpn-test}
amnezia: {docker: docker, container: ` + fake.Name + `, interface: ` + fake.Iface + `}
state: {dir: ` + filepath.Join(dir, "state") + `}
tls: {mode: ca, cert_file: /x, key_file: /x, client_ca_file: /x}
clients:
  - {uri: "spiffe://example/one", clusters: [one]}
  - {uri: "spiffe://example/two", clusters: [two]}
allowed_sources: [127.0.0.0/8]
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	e, err := setup(cfgPath, false, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.EnsureDir(); err != nil {
		t.Fatal(err)
	}
	for _, s := range slots {
		sl, _ := client.ParseSlot(s)
		_, pub := fake.GenKey()
		if _, err := e.ag.Put(context.Background(), agent.Actor{Identity: "test"}, sl, client.PutRequest{PublicKey: pub}); err != nil {
			t.Fatalf("put %s: %v", s, err)
		}
	}
	return cfgPath, fk
}

func TestListCluster(t *testing.T) {
	cfg, _ := cliEnv(t, "one/egress-0", "two/egress-0", "one/egress-1")
	for _, extra := range [][]string{nil, {"-no-live"}} {
		var out, errb bytes.Buffer
		args := append([]string{"list", "-config", cfg, "-cluster", "one"}, extra...)
		if code := run(args, &out, &errb); code != 0 {
			t.Fatalf("%v: %d %s", args, code, errb.String())
		}
		if s := out.String(); !strings.Contains(s, "one/egress-0") || !strings.Contains(s, "one/egress-1") || strings.Contains(s, "two/") {
			t.Fatalf("%v:\n%s", args, s)
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"list", "-config", cfg, "-no-live"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "two/egress-0") {
		t.Fatalf("without -cluster every slot is listed: %d\n%s", code, out.String())
	}
	if code := run([]string{"list", "-config", cfg, "-cluster", "Bad_Name"}, &out, &errb); code != 2 {
		t.Fatalf("invalid cluster: %d", code)
	}
}

func TestDeleteCluster(t *testing.T) {
	cfg, fk := cliEnv(t, "one/egress-0", "two/egress-0", "one/egress-1")
	list := func() string {
		var out, errb bytes.Buffer
		if code := run([]string{"list", "-config", cfg, "-no-live"}, &out, &errb); code != 0 {
			t.Fatalf("list: %d %s", code, errb.String())
		}
		return out.String()
	}
	before := list()
	// refusals change nothing
	for name, args := range map[string][]string{
		"no -yes":           {"-cluster", "one"},
		"with -all":         {"-cluster", "one", "-all", "-yes"},
		"with a slot":       {"-cluster", "one", "-yes", "two/egress-0"},
		"-all with a slot":  {"-all", "-yes", "two/egress-0"},
		"invalid name":      {"-cluster", "One", "-yes"},
		"slot as a cluster": {"-cluster", "one/egress-0", "-yes"},
	} {
		var out, errb bytes.Buffer
		if code := run(append([]string{"delete", "-config", cfg}, args...), &out, &errb); code != 2 || errb.Len() == 0 {
			t.Errorf("%s: code %d, stderr %q", name, code, errb.String())
		}
		if got := list(); got != before {
			t.Fatalf("%s changed the slots:\n%s", name, got)
		}
	}
	var out, errb bytes.Buffer
	if code := run([]string{"delete", "-config", cfg, "-cluster", "one"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "-yes") || !strings.Contains(errb.String(), "2") {
		t.Fatalf("the refusal names -yes and the number of slots: %d %q", code, errb.String())
	}
	// a cluster without slots: nothing to do, no confirmation needed
	out.Reset()
	if code := run([]string{"delete", "-config", cfg, "-cluster", "gone"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "gone") {
		t.Fatalf("empty cluster: %d %q", code, out.String())
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"delete", "-config", cfg, "-cluster", "one", "-yes"}, &out, &errb); code != 0 {
		t.Fatalf("delete: %d %s %s", code, out.String(), errb.String())
	}
	if s := out.String(); !strings.Contains(s, "one/egress-0: deleted") || !strings.Contains(s, "one/egress-1: deleted") || strings.Contains(s, "two/") {
		t.Fatalf("output:\n%s", s)
	}
	if got := list(); strings.Contains(got, "one/") || !strings.Contains(got, "two/egress-0") {
		t.Fatalf("after the deletion:\n%s", got)
	}
	// the server: the human client and the slot of the other cluster remain
	if n := strings.Count(fk.File(fake.ConfPath), "[Peer]"); n != 2 {
		t.Fatalf("[Peer] sections on the server: %d\n%s", n, fk.File(fake.ConfPath))
	}
	if u := fk.UnknownCalls(); len(u) > 0 {
		t.Fatalf("commands outside the container interface: %q", u)
	}
}

// Several clients without max_slots: `bannin check` says that one of them
// can take every slot.
func TestCheckWarnsAboutUnlimitedClients(t *testing.T) {
	cfg, _ := cliEnv(t)
	_, out, _ := bannin(t, "check", "-config", cfg)
	if !strings.Contains(out, "WARN  2 clients share this server and some have no max_slots (spiffe://example/one, spiffe://example/two)") ||
		!strings.Contains(out, "all 32 slots") {
		t.Fatalf("no warning:\n%s", out)
	}
	body, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	limited := strings.ReplaceAll(string(body), "clusters: [", "max_slots: 5, clusters: [")
	if err := os.WriteFile(cfg, []byte(limited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, out, _ := bannin(t, "check", "-config", cfg); strings.Contains(out, "share this server") {
		t.Fatalf("a warning with every client limited:\n%s", out)
	}
}
