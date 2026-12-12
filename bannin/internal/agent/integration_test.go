package agent_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/amnezia"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

// TestIntegrationDocker runs real docker exec, awg, awg-quick and busybox in
// an amneziavpn/amneziawg-go container (scripts/it-container.sh). Enabled by
// BANNIN_IT_CONTAINER=<container name>. The contents of /opt/amnezia/awg in
// the container are overwritten — use a test container only.
func TestIntegrationDocker(t *testing.T) {
	name := os.Getenv("BANNIN_IT_CONTAINER")
	if name == "" {
		t.Skip("BANNIN_IT_CONTAINER not set — skipping the integration test with real awg")
	}
	ctx := context.Background()
	x := host.OSExecutor{}
	sh := func(stdin []byte, script string, args ...string) string {
		t.Helper()
		argv := []string{"docker", "exec"}
		if stdin != nil {
			argv = append(argv, "-i")
		}
		argv = append(argv, name, "bash", "-c", script, "bash")
		out, err := x.Run(ctx, append(argv, args...), stdin)
		if err != nil {
			t.Fatalf("%s: %v", script, err)
		}
		return string(out)
	}
	const dir = "/opt/amnezia/awg"
	// A server "as set up by the Amnezia app": two people with a shared PSK.
	priv, _ := fake.GenKey()
	_, h1 := fake.GenKey()
	_, h2 := fake.GenKey()
	commonPSK := fake.GenPSK()
	conf := fake.InterfaceSection(priv) +
		"[Peer]\nPublicKey = " + h1 + "\nPresharedKey = " + commonPSK + "\nAllowedIPs = 10.8.1.2/32\n\n" +
		"[Peer]\nPublicKey = " + h2 + "\nPresharedKey = " + commonPSK + "\nAllowedIPs = 10.8.1.3/32\n\n"
	table := `[
    {
        "clientId": "` + h1 + `",
        "userData": {
            "clientName": "Person 1",
            "creationDate": "Mon Dec 7 10:00:00 2026"
        }
    },
    {
        "clientId": "` + h2 + `",
        "userData": {
            "clientName": "Person 2",
            "creationDate": "Mon Dec 7 10:01:00 2026"
        }
    }
]
`
	sh(nil, `awg-quick down `+dir+`/awg0.conf >/dev/null 2>&1; rm -rf `+dir+`; mkdir -p `+dir)
	sh([]byte(conf), `umask 077; cat > `+dir+`/awg0.conf`)
	sh([]byte(table), `cat > `+dir+`/clientsTable; chmod 644 `+dir+`/clientsTable`)
	sh(nil, `awg-quick up `+dir+`/awg0.conf >/dev/null 2>&1`)
	t.Cleanup(func() {
		_, _ = x.Run(ctx, []string{"docker", "exec", name, "sh", "-c", "awg-quick down " + dir + "/awg0.conf >/dev/null 2>&1; rm -rf " + dir}, nil)
	})

	cfg, err := config.Parse([]byte(`
server: {name: it, endpoint: vpn.example.net}
amnezia: {docker: docker, container_pattern: "^` + regexp.QuoteMeta(name) + `$"}
tls: {mode: ca, cert_file: /x, key_file: /x, client_ca_file: /x}
clients: [{uri: "spiffe://example/demo/watari-controller", clusters: [demo]}]
allowed_sources: [127.0.0.0/8]
`))
	if err != nil {
		t.Fatal(err)
	}
	cfg.State.Dir = t.TempDir()
	store := &state.Store{Dir: cfg.State.Dir}
	_ = store.EnsureDir()
	logs := &syncBuf{}
	res := &host.DockerResolver{Exec: x, DockerCmd: "docker", Pattern: regexp.MustCompile(cfg.Amnezia.ContainerPattern),
		AWGCmd: "awg", ConfPath: cfg.Amnezia.ConfigPath, TablePath: cfg.Amnezia.TablePath()}
	ag := agent.New(agent.Options{Config: cfg, Resolver: res, Store: store, Version: "it",
		Log: slog.New(slog.NewJSONHandler(logs, nil))})

	dump := func() *amnezia.Dump {
		t.Helper()
		d, err := amnezia.ParseDump([]byte(sh(nil, "awg show awg0 dump")))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	humansIntact := func() {
		t.Helper()
		c := sh(nil, "cat "+dir+"/awg0.conf")
		for _, s := range []string{
			"[Peer]\nPublicKey = " + h1 + "\nPresharedKey = " + commonPSK + "\nAllowedIPs = 10.8.1.2/32\n",
			"[Peer]\nPublicKey = " + h2 + "\nPresharedKey = " + commonPSK + "\nAllowedIPs = 10.8.1.3/32\n",
		} {
			if !strings.Contains(c, s) {
				t.Fatalf("a person's section changed:\n%s", c)
			}
		}
		if !strings.HasPrefix(c, fake.InterfaceSection(priv)) {
			t.Fatal("[Interface] changed")
		}
		d := dump()
		if d.Peers[h1] == nil || d.Peers[h2] == nil || d.Peers[h1].PSKHash != amnezia.HashSecret(commonPSK) {
			t.Fatal("people's peers in the interface changed")
		}
		tb := sh(nil, "cat "+dir+"/clientsTable")
		if !strings.Contains(tb, "Person 1") || !strings.Contains(tb, "Person 2") {
			t.Fatal("people's table entries are gone")
		}
	}

	actor := agent.Actor{Identity: "it", Remote: "local"}
	s1 := slot("demo/egress-0")

	// Registration
	_, k1 := fake.GenKey()
	psk := fake.GenPSK()
	r, err := ag.Put(ctx, actor, s1, client.PutRequest{PublicKey: k1, PresharedKey: psk})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Applied || r.Peer.Address != "10.8.1.4/32" || r.Server.PublicKey == "" {
		t.Fatalf("%+v", r)
	}
	d := dump()
	if lp := d.Peers[k1]; lp == nil || lp.PSKHash != amnezia.HashSecret(psk) || len(lp.AllowedIPs) != 1 || lp.AllowedIPs[0].String() != "10.8.1.4/32" {
		t.Fatalf("peer in the real interface: %+v", d.Peers[k1])
	}
	if pub := strings.TrimSpace(sh(nil, "awg show awg0 public-key")); r.Server.PublicKey != pub {
		t.Fatalf("server key in the response %s, interface has %s", r.Server.PublicKey, pub)
	}
	if mode := strings.TrimSpace(sh(nil, "stat -c %a "+dir+"/awg0.conf")); mode != "600" {
		t.Fatalf("config mode changed: %s", mode)
	}
	if mode := strings.TrimSpace(sh(nil, "stat -c %a "+dir+"/clientsTable")); mode != "644" {
		t.Fatalf("table mode changed: %s", mode)
	}
	if strings.Contains(sh(nil, "ls -a "+dir), "bannin-tmp") {
		t.Fatal("a temporary file was left behind")
	}
	if !strings.Contains(sh(nil, "cat "+dir+"/clientsTable"), `"clientName": "watari · demo · egress-0"`) {
		t.Fatal("no entry in the clients table")
	}
	// awg-quick strip accepts the config (the same parsing as when the container starts)
	sh(nil, "awg-quick strip "+dir+"/awg0.conf >/dev/null")
	humansIntact()

	// Key replacement without PSK
	_, k2 := fake.GenKey()
	r, err = ag.Put(ctx, actor, s1, client.PutRequest{PublicKey: k2})
	if err != nil || r.Result != client.ResultReplaced || !r.Applied || r.Peer.Address != "10.8.1.4/32" {
		t.Fatalf("%+v %v", r, err)
	}
	d = dump()
	if d.Peers[k1] != nil || d.Peers[k2] == nil || d.Peers[k2].PSKHash != "" {
		t.Fatal("key replacement in the real interface did not work")
	}
	humansIntact()

	// A person deletes our entry "like the app": edits the file and runs syncconf.
	c := amnezia.ParseConf([]byte(sh(nil, "cat "+dir+"/awg0.conf")))
	rm := map[int]bool{}
	for _, i := range c.Peers() {
		if c.Sections[i].PublicKey() == k2 {
			rm[i] = true
		}
	}
	sh(c.Apply(amnezia.Edit{Remove: rm}).Bytes(), "cat > "+dir+"/awg0.conf && awg syncconf awg0 <(awg-quick strip "+dir+"/awg0.conf)")
	if dump().Peers[k2] != nil {
		t.Fatal("syncconf should have removed the peer")
	}
	rep, err := ag.Reconcile(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rep.Drift["demo/egress-0"], agent.DriftMissingInConfig) || !rep.Applied {
		t.Fatalf("%+v", rep)
	}
	if dump().Peers[k2] == nil || !strings.Contains(sh(nil, "cat "+dir+"/awg0.conf"), k2) {
		t.Fatal("reconcile did not restore the entry")
	}
	humansIntact()

	// The interface is down (container restart before bring-up) and brought up from the file.
	sh(nil, "awg-quick down "+dir+"/awg0.conf >/dev/null 2>&1")
	rep, err = ag.Reconcile(ctx, false)
	if err != nil || !slices.Contains(rep.Remain[""], agent.DriftInterfaceDown) {
		t.Fatalf("interface down: %+v %v", rep, err)
	}
	sh(nil, "awg-quick up "+dir+"/awg0.conf >/dev/null 2>&1")
	if rep, err := ag.Reconcile(ctx, false); err != nil || len(rep.Actions) != 0 {
		t.Fatalf("after bring-up from the file reconcile has nothing to do: %+v %v", rep, err)
	}
	humansIntact()

	// Conditional write on real busybox: a foreign edit → ErrChanged, the file is untouched.
	tg, err := res.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tg.Host.WriteFile(ctx, dir+"/awg0.conf", []byte("clobber"), strings.Repeat("0", 64)); !errors.Is(err, host.ErrChanged) {
		t.Fatalf("expected ErrChanged: %v", err)
	}
	if err := tg.Host.WriteFile(ctx, dir+"/awg0.conf", []byte("clobber"), host.AbsentSHA); !errors.Is(err, host.ErrChanged) {
		t.Fatalf("expected ErrChanged (file exists): %v", err)
	}
	if _, err := tg.Host.ReadFile(ctx, dir+"/nope"); !errors.Is(err, host.ErrNotExist) {
		t.Fatalf("expected ErrNotExist: %v", err)
	}
	if err := tg.Host.WriteFile(ctx, dir+"/new-file", []byte("x\n"), host.AbsentSHA); err != nil {
		t.Fatal(err)
	}
	if got := sh(nil, "cat "+dir+"/new-file; stat -c %a "+dir+"/new-file"); got != "x\n600\n" {
		t.Fatalf("new file: %q", got)
	}
	humansIntact()

	// Deletion
	if dr, err := ag.Delete(ctx, actor, s1); err != nil || !dr.Applied {
		t.Fatalf("%+v %v", dr, err)
	}
	if dump().Peers[k2] != nil || strings.Contains(sh(nil, "cat "+dir+"/awg0.conf "+dir+"/clientsTable"), k2) {
		t.Fatal("the entry remains")
	}
	humansIntact()
	if strings.Contains(logs.String(), psk) || strings.Contains(logs.String(), priv) {
		t.Fatal("a secret in the log")
	}
}
