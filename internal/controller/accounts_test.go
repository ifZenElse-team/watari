package controller

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
	"github.com/ifZenElse-team/watari/internal/peerstest"
	"github.com/ifZenElse-team/watari/internal/testwait"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

// The full cycle of managed connections: real egress instances (app) on fake
// tunnels, a fake bannin agent (HTTPS, mTLS, the peers contract) and the
// controller. The test runs the poll and reconciliation cycles itself.

// copyApp — an egress instance in the test process.
type copyApp struct {
	*app.App
	name     string
	b        *upstreamtest.Backend
	cfgPath  string
	stateDir string
	logs     *syncBuf
	reg      *prometheus.Registry
	stop     func()
}

type copyOpts struct {
	pin      string // the pinned server key of vpn-1
	stateDir string
	file     bool // vpn-1 on a key file
}

func copyConfigText(dir string, probe int, o copyOpts) string {
	vpn1 := fmt.Sprintf("{name: vpn-1, key_source: managed, server_public_key: %q}", o.pin)
	if o.file {
		vpn1 = "{name: vpn-1}"
	}
	state := ""
	if o.stateDir != "" {
		state = fmt.Sprintf("managed: {state_dir: %q, alert_after: 1h}\n", o.stateDir)
	}
	return fmt.Sprintf(`
listen: {http: "127.0.0.1:0", socks5: "", admin: "127.0.0.1:0"}
tunnels:
  config_file: %s/{instance}.{upstream}.conf
upstreams:
  - %s
  - {name: vpn-2}
health:
  targets: ["http://probe.test:%d/"]
  interval: 50ms
  timeout: 10s
proxy:
  allowed_destinations: [127.0.0.0/8]
reload: {interval: 100ms}
log_level: debug
%s`, dir, vpn1, probe, state)
}

func probePort(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

func startCopy(t *testing.T, name string, probe int, o copyOpts) *copyApp {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	writeConfig(t, cfg, copyConfigText(dir, probe, o))
	writeConfig(t, filepath.Join(dir, name+".vpn-1.conf"), "fake:vpn1-file-"+name)
	writeConfig(t, filepath.Join(dir, name+".vpn-2.conf"), "fake:vpn2-"+name)
	logs := &syncBuf{}
	reg := prometheus.NewRegistry()
	b := upstreamtest.NewBackend()
	a, err := app.New(app.Options{
		ConfigPath: cfg, LogOutput: logs, Backend: b, Registry: reg,
		Getenv: func(k string) string { return map[string]string{"WATARI_INSTANCE": name}[k] },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			a.Shutdown(ctx)
		})
	}
	t.Cleanup(stop)
	return &copyApp{App: a, name: name, b: b, cfgPath: cfg, stateDir: o.stateDir, logs: logs, reg: reg, stop: stop}
}

func (c *copyApp) admin() string { return c.Addr("admin") }

func (c *copyApp) status(t *testing.T) map[string]any {
	t.Helper()
	_, body := get(t, "http://"+c.admin()+"/status")
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("%s /status: %v", c.name, err)
	}
	return m
}

// managedStatus — upstreams[vpn-1].managed of the instance.
func (c *copyApp) managedStatus(t *testing.T) managed.Status {
	t.Helper()
	_, body := get(t, "http://"+c.admin()+"/status")
	var r struct {
		Upstreams []struct {
			Name      string          `json:"name"`
			KeySource string          `json:"key_source"`
			Managed   *managed.Status `json:"managed"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	for _, u := range r.Upstreams {
		if u.Name == "vpn-1" && u.Managed != nil {
			return *u.Managed
		}
	}
	t.Fatalf("%s: vpn-1 has no managed in /status", c.name)
	return managed.Status{}
}

// configAppliedAt is reload.sources.config.last_at of the instance's
// /status ("" before the first reload).
func (c *copyApp) configAppliedAt(t *testing.T) string {
	t.Helper()
	_, body := get(t, "http://"+c.admin()+"/status")
	var r struct {
		Reload struct {
			Sources map[string]struct {
				LastAt *time.Time `json:"last_at"`
				OK     bool       `json:"ok"`
			} `json:"sources"`
		} `json:"reload"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	src, ok := r.Reload.Sources["config"]
	if !ok || src.LastAt == nil || !src.OK {
		return ""
	}
	return src.LastAt.Format(time.RFC3339Nano)
}

// rewriteConfig writes the instance's configuration file and waits until the
// instance has applied it (it re-reads the file every 100 ms; a fixed sleep
// is not enough on a loaded machine).
func (c *copyApp) rewriteConfig(t *testing.T, text string) {
	t.Helper()
	before := c.configAppliedAt(t)
	writeConfig(t, c.cfgPath, text)
	waitUntil(t, c.name+" applied the new configuration", func() bool {
		at := c.configAppliedAt(t)
		return at != "" && at != before
	})
}

// waitHealthy waits until the instance reports the upstream healthy (its
// first probes take a while after the start, longer on a loaded machine).
func (c *copyApp) waitHealthy(t *testing.T, upstream string) {
	t.Helper()
	waitUntil(t, c.name+"/"+upstream+" healthy", func() bool {
		ups, _ := c.status(t)["upstreams"].([]any)
		for _, u := range ups {
			if m, _ := u.(map[string]any); m["name"] == upstream {
				return m["healthy"] == true
			}
		}
		return false
	})
}

func (c *copyApp) tunnelKey() string {
	if tn := c.b.Tunnel("vpn-1"); tn != nil && !tn.Closed() {
		return tn.PublicKey
	}
	return ""
}

// ctlConfigText is the controller configuration of the tests with real
// instances and an agent: the controller's clock follows real time there
// (realTime), so poll.unknown_after (after which the cycle counts as stalled
// and /healthz answers 503, which also makes the other replica take the
// lead) is long: a cycle that is slow on a loaded machine is not a stall.
func ctlConfigText(agent *peerstest.Agent, expected int, addrs ...string) string {
	return realTimePoll(staticConfig(expected, addrs...)) + fmt.Sprintf(`accounts:
  cluster: cluster-a
  instance_prefix: egress
  tls: {cert_file: %q, key_file: %q, ca_file: %q}
  servers:
    - {upstream: vpn-1, agent: %q}
`, agent.CertFile, agent.KeyFile, agent.CAFile, agent.URL())
}

// realTimePoll sets poll.unknown_after to a minute in a configuration made
// by staticConfig (see ctlConfigText).
func realTimePoll(cfg string) string {
	return strings.Replace(cfg, "forget_after: 1m}", "forget_after: 1m, unknown_after: 1m}", 1)
}

// tune changes the controller's effective configuration bypassing validation (short periods for the test).
func (tc *testCtl) tune(f func(c *Config)) {
	cfg := *tc.cfg.Load()
	acc := *cfg.Accounts
	cfg.Accounts = &acc
	f(&cfg)
	tc.cfg.Store(&cfg)
}

// realTime — the controller's clock follows real time (the instances and the agent live by it).
func (tc *testCtl) realTime() *testCtl {
	tc.clk.mu.Lock()
	tc.clk.t = time.Now()
	tc.clk.mu.Unlock()
	tc.started = tc.clk.Now()
	return tc
}

func (tc *testCtl) round(t *testing.T) Report {
	t.Helper()
	tc.cycle(t.Context())
	tc.acc.step(t.Context())
	tc.cycle(t.Context())
	return tc.Report()
}

// waitUntil waits for something that happens in real time (the instances,
// the agent, the watches of the fake API); see testwait for the budget.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	testwait.For(t, what, cond)
}

func hasIssue(r Report, kind string) *Issue {
	for i := range r.Issues {
		if r.Issues[i].Kind == kind {
			return &r.Issues[i]
		}
	}
	return nil
}

type env struct {
	agent  *peerstest.Agent
	probe  int
	copies []*copyApp
	tc     *testCtl
	ctlLog *syncBuf
}

func newEnv(t *testing.T, n int) *env {
	t.Helper()
	e := &env{agent: peerstest.New(t), probe: probePort(t), ctlLog: &syncBuf{}}
	e.agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	pin := e.agent.ServerInfo().PublicKey
	var addrs []string
	for i := range n {
		c := startCopy(t, fmt.Sprintf("egress-%d", i), e.probe, copyOpts{pin: pin, stateDir: t.TempDir()})
		e.copies = append(e.copies, c)
		addrs = append(addrs, c.admin())
	}
	e.tc = newCtlOpts(t, ctlConfigText(e.agent, n, addrs...), Options{LogOutput: e.ctlLog}).realTime()
	return e
}

func (e *env) waitActive(t *testing.T, c *copyApp) {
	t.Helper()
	waitUntil(t, c.name+": tunnel vpn-1 up on the managed key", func() bool {
		k := c.tunnelKey()
		return k != "" && k == c.managed().PublicKey("vpn-1")
	})
}

func (c *copyApp) managed() *managedView { return &managedView{c} }

type managedView struct{ c *copyApp }

func (m *managedView) PublicKey(string) string {
	r := struct {
		Upstreams []struct {
			Name    string          `json:"name"`
			Managed *managed.Status `json:"managed"`
		} `json:"upstreams"`
	}{}
	resp, err := http.Get("http://" + m.c.admin() + "/status") //nolint:noctx // test
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	_ = json.NewDecoder(resp.Body).Decode(&r)
	for _, u := range r.Upstreams {
		if u.Name == "vpn-1" && u.Managed != nil {
			return u.Managed.PublicKey
		}
	}
	return ""
}

// TestAccountsFullCycle — registration → delivery → the tunnel comes up on a key born in the instance.
func TestAccountsFullCycle(t *testing.T) {
	e := newEnv(t, 2)
	// Before the controller: the managed upstream is unavailable with a clear reason, the file one works.
	for _, c := range e.copies {
		ms := c.managedStatus(t)
		if ms.State != managed.StateWaiting || ms.PublicKey == "" {
			t.Fatalf("%s: before registration expected waiting and a public key, got %+v", c.name, ms)
		}
		st := c.status(t)
		ups := st["upstreams"].([]any)
		vpn1 := ups[0].(map[string]any)
		// The reason is the instance's own text, in its language (English here).
		if p, _ := vpn1["problem"].(string); vpn1["state"] != "unavailable" || !strings.Contains(p, "waiting for registration with the controller") {
			t.Fatalf("%s: vpn-1 before registration: %v / %v", c.name, vpn1["state"], vpn1["problem"])
		}
		if vpn1["key_source"] != "managed" || ups[1].(map[string]any)["key_source"] != "file" {
			t.Fatalf("%s: key_source: %v / %v", c.name, vpn1["key_source"], ups[1].(map[string]any)["key_source"])
		}
	}
	e.tc.round(t)
	for _, c := range e.copies {
		e.waitActive(t, c)
	}
	places := e.agent.Places()
	if len(places) != 2 {
		t.Fatalf("%d slots at the agent, expected 2: %v", len(places), places)
	}
	for _, c := range e.copies {
		p, ok := places["cluster-a/"+c.name]
		ms := c.managedStatus(t)
		if !ok || p.PublicKey != ms.PublicKey {
			t.Fatalf("%s: slot at the agent %+v, instance key %s", c.name, p, ms.PublicKey)
		}
		tn := c.b.Tunnel("vpn-1")
		if len(tn.Addresses) != 1 || tn.Addresses[0].String()+"/32" != p.Address {
			t.Fatalf("%s: tunnel address %v, at the agent %s", c.name, tn.Addresses, p.Address)
		}
		if tn.StartEndpoint != netip.MustParseAddrPort("127.0.0.1:40001") {
			t.Fatalf("%s: tunnel server %v", c.name, tn.StartEndpoint)
		}
		if ms.State != managed.StateReady || ms.Address != p.Address || ms.Slot != "cluster-a/"+c.name {
			t.Fatalf("%s: managed after delivery: %+v", c.name, ms)
		}
	}
	waitUntil(t, "tunnels healthy", func() bool {
		for _, c := range e.copies {
			st := c.status(t)
			if st["upstreams"].([]any)[0].(map[string]any)["state"] != "healthy" {
				return false
			}
		}
		return true
	})
	rep := e.tc.round(t)
	for _, c := range e.copies {
		tr := findTunnel(rep, c.name+"/vpn-1")
		if tr == nil || tr.Account == nil || tr.Account.State != AccountActive || tr.Account.Registered == nil || !*tr.Account.Registered ||
			!tr.Account.Delivered || tr.Account.LeaseExpiresAt == nil {
			t.Fatalf("%s: account in the report: %+v", c.name, tr.Account)
		}
		if f := findTunnel(rep, c.name+"/vpn-2"); f.Account == nil || f.Account.State != AccountFile {
			t.Fatalf("%s: file tunnel: %+v", c.name, f.Account)
		}
	}
	u := findUpstream(rep, "vpn-1")
	if u.Agent == nil || !u.Agent.Reachable || u.Agent.Slots != 2 || u.Agent.Version != "0.1.0-test" || u.Agent.LastRenewAt == nil {
		t.Fatalf("upstreams[vpn-1].agent: %+v", u.Agent)
	}
	if findUpstream(rep, "vpn-2").Agent != nil {
		t.Fatal("vpn-2 has no agent — agent must be null")
	}
	if !rep.Accounts.Enabled || !rep.Accounts.Leader || rep.Accounts.TunnelsManaged != 2 || rep.Accounts.TunnelsActive != 2 {
		t.Fatalf("accounts: %+v", rep.Accounts)
	}
	if rep.Verdict != VerdictOK {
		t.Fatalf("verdict %s: %v", rep.Verdict, rep.Problems)
	}
	// Repeated reconciliations: nothing is registered again, parameters are
	// not delivered (the instances already have the same), tunnels are not
	// restarted.
	puts, starts := e.agent.Calls("PUT"), e.copies[0].b.Starts("vpn-1")
	for range 3 {
		e.tc.round(t)
	}
	if e.agent.Calls("PUT") != puts || e.copies[0].b.Starts("vpn-1") != starts {
		t.Fatalf("repeated reconciliation: PUT %d→%d, starts %d→%d", puts, e.agent.Calls("PUT"), starts, e.copies[0].b.Starts("vpn-1"))
	}
	// Delivering the same parameters again directly — unchanged, no restart.
	ms := e.copies[0].managedStatus(t)
	p := managed.Params{PublicKey: ms.PublicKey, Slot: ms.Slot, Address: ms.Address, Server: serverParams(e.agent.ServerInfo())}
	code, body := putParams(t, e.copies[0].admin(), "vpn-1", p)
	if code != 200 || !strings.Contains(body, `"unchanged"`) {
		t.Fatalf("repeated delivery: %d %s", code, body)
	}
	time.Sleep(300 * time.Millisecond)
	if e.copies[0].b.Starts("vpn-1") != starts {
		t.Fatal("the same parameters restarted the tunnel")
	}
	text := RenderText(rep)
	if !strings.Contains(text, "cluster-a") || !strings.Contains(text, "✅ vpn-1: "+e.agent.URL()) {
		t.Fatalf("text view without the agents line:\n%s", text)
	}
}

func serverParams(s client.ServerInfo) managed.Server {
	return managed.Server{Name: s.Name, Endpoint: s.Endpoint, PublicKey: s.PublicKey, ListenPort: s.ListenPort,
		Obfuscation: s.Obfuscation, DNS: s.Client.DNS, AllowedIPs: s.Client.AllowedIPs, MTU: s.Client.MTU,
		PersistentKeepalive: s.Client.PersistentKeepalive, Fingerprint: s.Fingerprint}
}

func putParams(t *testing.T, addr, up string, p any) (int, string) {
	t.Helper()
	b, _ := json.Marshal(p)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, "http://"+addr+"/v1/tunnels/"+up, bytes.NewReader(b))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// stateKey — the instance's private key from its state directory (for the guard test).
func stateKey(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "vpn-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		PrivateKey string `json:"private_key"`
	}
	if err := json.Unmarshal(data, &st); err != nil || st.PrivateKey == "" {
		t.Fatalf("state file: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "vpn-1.json")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode %v, expected 0600", fi.Mode().Perm())
	}
	return st.PrivateKey
}

// keyForms — the private key in every form it could leak in.
func keyForms(t *testing.T, b64 string) []string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	return []string{b64, hex.EncodeToString(raw), base64.RawStdEncoding.EncodeToString(raw),
		base64.URLEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(raw), strings.ToUpper(hex.EncodeToString(raw))}
}

func metricsText(t *testing.T, reg *prometheus.Registry) string {
	t.Helper()
	srv := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	defer srv.Close()
	_, body := get(t, srv.URL)
	return body
}

// TestAccountsPrivateKeyNeverLeaks — a guard test: the instance's private key
// is in no output — /status of the instance and the controller (JSON and
// text), /metrics of both, the logs of both, responses and errors of the
// parameter delivery endpoint.
func TestAccountsPrivateKeyNeverLeaks(t *testing.T) {
	e := newEnv(t, 2)
	e.tc.round(t)
	for _, c := range e.copies {
		e.waitActive(t, c)
	}
	e.tc.round(t)
	// Failed deliveries are outputs too (error texts).
	ms := e.copies[0].managedStatus(t)
	bad := managed.Params{PublicKey: ms.PublicKey, Address: ms.Address, Server: serverParams(e.agent.ServerInfo())}
	bad.Server.PublicKey = e.agent.ServerInfo().PublicKey[:43] + "A"
	_, errBody1 := putParams(t, e.copies[0].admin(), "vpn-1", bad)
	bad.Server = serverParams(e.agent.ServerInfo())
	bad.Server.Obfuscation = map[string]string{"Jc": "4\nPrivateKey = x"}
	_, errBody2 := putParams(t, e.copies[0].admin(), "vpn-1", bad)
	_, other := peerstest.GenKey(t)
	bad = managed.Params{PublicKey: other, Address: ms.Address, Server: serverParams(e.agent.ServerInfo())}
	_, errBody3 := putParams(t, e.copies[0].admin(), "vpn-1", bad)

	srv := e.tc.serve(t)
	_, ctlStatus := get(t, srv.URL+"/status")
	_, ctlText := get(t, srv.URL+"/")
	_, ctlMetrics := get(t, srv.URL+"/metrics")
	outputs := map[string]string{
		"controller /status": ctlStatus, "controller text": ctlText, "controller /metrics": ctlMetrics,
		"controller log": e.ctlLog.String(), "error 1": errBody1, "error 2": errBody2, "error 3": errBody3,
	}
	for _, c := range e.copies {
		_, st := get(t, "http://"+c.admin()+"/status")
		_, mt := get(t, "http://"+c.admin()+"/metrics")
		outputs[c.name+" /status"], outputs[c.name+" /metrics"], outputs[c.name+" log"] = st, mt, c.logs.String()
		outputs[c.name+" registry metrics"] = metricsText(t, c.reg)
	}
	// The instance's log must mention the managed upstream, otherwise the
	// guard would check nothing.
	if !strings.Contains(outputs["egress-0 log"], "vpn-1") || !strings.Contains(outputs["egress-0 log"], "cluster-a/egress-0") {
		t.Fatal("the instance's log is empty — the guard would check nothing")
	}
	for _, c := range e.copies {
		priv := stateKey(t, c.stateDir)
		for _, f := range keyForms(t, priv) {
			for where, out := range outputs {
				if strings.Contains(out, f) {
					t.Errorf("private key of %s found in output %q", c.name, where)
				}
			}
		}
		// The public key is there (it is published).
		if !strings.Contains(outputs[c.name+" /status"], c.managedStatus(t).PublicKey) {
			t.Errorf("%s: no public key in /status", c.name)
		}
	}
}

// TestAccountsContainerRestart — a container restart with a state
// directory: the tunnel comes up at once with the previous key and
// parameters, without the controller.
func TestAccountsContainerRestart(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	c0 := e.copies[0]
	e.waitActive(t, c0)
	key := c0.managedStatus(t).PublicKey
	puts := e.agent.Calls("PUT")
	c0.stop()

	c1 := startCopy(t, "egress-0", e.probe, copyOpts{pin: e.agent.ServerInfo().PublicKey, stateDir: c0.stateDir})
	// The controller is not called: the tunnel uses the saved key and parameters.
	waitUntil(t, "tunnel after the container restart", func() bool { return c1.tunnelKey() == key })
	ms := c1.managedStatus(t)
	if !ms.KeyRestored || ms.State != managed.StateReady || ms.PublicKey != key {
		t.Fatalf("after the restart: %+v", ms)
	}
	if e.agent.Calls("PUT") != puts {
		t.Fatal("a container restart must not require registration")
	}
}

// TestAccountsPodRecreated — the pod is recreated (empty state directory): a
// new key, the same entry at the agent (key replaced, address unchanged).
func TestAccountsPodRecreated(t *testing.T) {
	e := newEnv(t, 2)
	e.tc.round(t)
	for _, c := range e.copies {
		e.waitActive(t, c)
	}
	before := e.agent.Places()["cluster-a/egress-1"]
	oldKey := e.copies[1].managedStatus(t).PublicKey
	e.copies[1].stop()
	for range 3 { // several recreations in a row
		nc := startCopy(t, "egress-1", e.probe, copyOpts{pin: e.agent.ServerInfo().PublicKey, stateDir: t.TempDir()})
		newKey := nc.managedStatus(t).PublicKey
		if newKey == oldKey {
			t.Fatal("a new pod — a new key")
		}
		writeConfig(t, e.tc.path, ctlConfigText(e.agent, 2, e.copies[0].admin(), nc.admin()))
		e.tc.reloadOnce()
		e.tc.round(t)
		e.waitActive(t, nc)
		places := e.agent.Places()
		p := places["cluster-a/egress-1"]
		if len(places) != 2 || p.PublicKey != newKey || p.Address != before.Address || !p.Created.Equal(before.Created) {
			t.Fatalf("after recreation: %d slots, slot %+v (was %+v)", len(places), p, before)
		}
		oldKey = newKey
		nc.stop()
	}
}

// TestAccountsAgentDown — the agent is unreachable: tunnels keep working,
// the error is in the state and issues[], after recovery everything is in
// order again.
func TestAccountsAgentDown(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	c := e.copies[0]
	e.waitActive(t, c)
	e.agent.SetDown(true)
	rep := e.tc.round(t)
	if is := hasIssue(rep, IssueAgentUnreachable); is == nil || is.Severity != SeverityNote {
		t.Fatalf("no agent_unreachable: %+v", rep.Issues)
	}
	u := findUpstream(rep, "vpn-1")
	// A known peers code is rendered with our own catalog text, not the agent's message.
	if u.Agent.Reachable || !strings.Contains(u.Agent.LastError, "server_unavailable") ||
		!strings.Contains(u.Agent.LastError, i18n.T(i18n.EN, "peers.code.server_unavailable")) {
		t.Fatalf("agent: %+v", u.Agent)
	}
	if ru := findUpstream(e.tc.ReportIn(i18n.RU), "vpn-1").Agent.LastError; !strings.Contains(ru, i18n.T(i18n.RU, "peers.code.server_unavailable")) {
		t.Fatalf("agent error in Russian: %q", ru)
	}
	if c.tunnelKey() == "" {
		t.Fatal("an unreachable agent must not touch the tunnel")
	}
	if tr := findTunnel(rep, "egress-0/vpn-1"); tr.Account.State != AccountUnknown || !strings.Contains(tr.Account.StatusText, "the instance has parameters") {
		t.Fatalf("account with an unreachable agent: %+v", tr.Account)
	}
	// The retry is with backoff: not polled immediately.
	calls := e.agent.Calls("GET /v1/peers")
	e.tc.acc.step(t.Context())
	if e.agent.Calls("GET /v1/peers") != calls {
		t.Fatal("retry without backoff")
	}
	e.agent.SetDown(false)
	e.tc.clk.Add(time.Minute)
	rep = e.tc.round(t)
	if hasIssue(rep, IssueAgentUnreachable) != nil || !findUpstream(rep, "vpn-1").Agent.Reachable {
		t.Fatalf("after the agent recovered: %+v", rep.Issues)
	}
}

// TestAccountsSpoofedDNSRedelivered — parameters that differ from the
// agent's only in DNS (a delivery to the unauthenticated service port keeps
// the fingerprint) are not taken as delivered: the controller delivers the
// agent's parameters again.
func TestAccountsSpoofedDNSRedelivered(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	c := e.copies[0]
	e.waitActive(t, c)
	want := e.agent.ServerInfo().Client.DNS
	ms := c.managedStatus(t)
	if !slices.Equal(ms.ServerDNS, want) {
		t.Fatalf("server_dns after delivery: %v, want %v", ms.ServerDNS, want)
	}
	srv := serverParams(e.agent.ServerInfo())
	srv.DNS = []string{"192.0.2.53"}
	p := managed.Params{PublicKey: ms.PublicKey, Slot: ms.Slot, Address: ms.Address, Server: srv}
	if code, body := putParams(t, c.admin(), "vpn-1", p); code != 200 {
		t.Fatalf("spoofed delivery: %d %s", code, body)
	}
	if got := c.managedStatus(t).ServerDNS; !slices.Equal(got, srv.DNS) {
		t.Fatalf("server_dns after the spoofed delivery: %v", got)
	}
	waitUntil(t, "the agent's DNS delivered again", func() bool {
		e.tc.round(t)
		return slices.Equal(c.managedStatus(t).ServerDNS, want)
	})
}

// TestAccountsServerParamsChanged — the agent returned another fingerprint:
// the parameters are delivered again and the tunnel is rebuilt; another
// server key (not equal to the pinned one) is rejected by the instance and
// the working tunnel stays.
func TestAccountsServerParamsChanged(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	c := e.copies[0]
	e.waitActive(t, c)
	starts := c.b.Starts("vpn-1")
	e.agent.SetServer(func(s *client.ServerInfo) { s.Obfuscation["Jc"] = "7" })
	e.tc.round(t)
	waitUntil(t, "tunnel rebuilt with the new parameters", func() bool {
		tn := c.b.Tunnel("vpn-1")
		return c.b.Starts("vpn-1") == starts+1 && tn != nil && strings.Contains(tn.Key, "Jc = 7")
	})
	if ms := c.managedStatus(t); ms.ServerFingerprint != e.agent.ServerInfo().Fingerprint {
		t.Fatalf("fingerprint at the instance %s, at the agent %s", ms.ServerFingerprint, e.agent.ServerInfo().Fingerprint)
	}
	// The server key changed (the Amnezia container was recreated) — the instance does not accept it.
	key := c.tunnelKey()
	_, newPub := peerstest.GenKey(t)
	e.agent.SetServer(func(s *client.ServerInfo) { s.PublicKey = newPub })
	rep := e.tc.round(t)
	tr := findTunnel(rep, "egress-0/vpn-1")
	if tr.Account.State != AccountPendingDelivery || !strings.Contains(tr.Account.LastError, "server_key_mismatch") {
		t.Fatalf("account after the server key changed: %+v", tr.Account)
	}
	if is := hasIssue(rep, IssueAccountError); is == nil {
		t.Fatalf("no account_error: %v", rep.Issues)
	}
	if c.tunnelKey() != key || c.b.Starts("vpn-1") != starts+1 {
		t.Fatal("rejected parameters must not touch the working tunnel")
	}
	// The operator pinned the new server key — the parameters are accepted.
	c.rewriteConfig(t, copyConfigText(filepath.Dir(c.cfgPath), e.probe, copyOpts{pin: newPub, stateDir: c.stateDir}))
	e.tc.clk.Add(10 * time.Minute) // backoff after the error
	e.tc.round(t)
	waitUntil(t, "tunnel on the new server key", func() bool {
		tn := c.b.Tunnel("vpn-1")
		return tn != nil && !tn.Closed() && strings.Contains(tn.Key, newPub)
	})
}

// TestAccountsRejectedParamsState — an instance without parameters rejected
// the ones sent: account_rejected (degraded).
func TestAccountsRejectedParamsState(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	_, wrongPin := peerstest.GenKey(t)
	probe := probePort(t)
	c := startCopy(t, "egress-0", probe, copyOpts{pin: wrongPin})
	tc := newCtlOpts(t, ctlConfigText(agent, 1, c.admin()), Options{}).realTime()
	tc.round(t)
	rep := tc.round(t)
	if is := hasIssue(rep, IssueAccountRejected); is == nil || is.Severity != SeverityDegraded || !strings.HasPrefix(is.Text, "vpn-1 on egress-0: ") {
		t.Fatalf("no account_rejected: %+v", rep.Issues)
	}
	if tr := findTunnel(rep, "egress-0/vpn-1"); tr.Account.State != AccountRejected {
		t.Fatalf("account: %+v", tr.Account)
	}
}

// TestAccountsOrphans — cleanup of slots: a surplus one (name outside the
// expected set, no instance) is deleted after orphan_after; the slot of an
// expected but missing instance is not; a slot with a recent handshake is
// not; the slot of an instance that went back to a file is.
func TestAccountsOrphans(t *testing.T) {
	e := newEnv(t, 2)
	e.tc.tune(func(c *Config) { c.Accounts.OrphanAfter = Duration(10 * time.Minute) })
	_, k7 := peerstest.GenKey(t)
	_, k8 := peerstest.GenKey(t)
	e.agent.AddPlace("cluster-a/egress-7", k7)
	e.agent.AddPlace("cluster-a/egress-8", k8)
	e.tc.round(t)
	for _, c := range e.copies {
		e.waitActive(t, c)
	}
	// egress-1 disappeared (it is expected — expected_instances 2).
	e.copies[1].stop()
	writeConfig(t, e.tc.path, ctlConfigText(e.agent, 2, e.copies[0].admin()))
	e.tc.reloadOnce()
	e.tc.tune(func(c *Config) { c.Accounts.OrphanAfter = Duration(10 * time.Minute) })
	rep := e.tc.round(t)
	u := findUpstream(rep, "vpn-1")
	if len(u.Agent.OrphanSlots) != 2 || hasIssue(rep, IssueAccountOrphan) == nil {
		t.Fatalf("surplus slots: %+v", u.Agent.OrphanSlots)
	}
	e.tc.clk.Add(11 * time.Minute)
	hs := e.tc.clk.Now().Add(-time.Minute) // egress-8 has traffic
	e.agent.SetHandshake("cluster-a/egress-8", &hs)
	e.tc.round(t)
	places := e.agent.Places()
	if _, ok := places["cluster-a/egress-7"]; ok {
		t.Error("surplus slot egress-7 not deleted")
	}
	if _, ok := places["cluster-a/egress-8"]; !ok {
		t.Error("slot with a recent handshake deleted")
	}
	if _, ok := places["cluster-a/egress-1"]; !ok {
		t.Error("slot of an expected but unreachable instance deleted")
	}
	rep = e.tc.Report()
	var blocked bool
	for _, o := range findUpstream(rep, "vpn-1").Agent.OrphanSlots {
		blocked = blocked || o.Slot == "cluster-a/egress-8" && strings.Contains(o.Blocked, "recent handshake")
	}
	if !blocked {
		t.Fatalf("egress-8 must be blocked: %+v", findUpstream(rep, "vpn-1").Agent.OrphanSlots)
	}
	// Rollback: egress-0 goes back to a key file — its slot is not used and goes away.
	c0 := e.copies[0]
	writeConfig(t, c0.cfgPath, copyConfigText(filepath.Dir(c0.cfgPath), e.probe, copyOpts{file: true, stateDir: c0.stateDir}))
	waitUntil(t, "egress-0 on the key file", func() bool {
		tn := c0.b.Tunnel("vpn-1")
		return tn != nil && !tn.Closed() && tn.Key == "fake:vpn1-file-egress-0"
	})
	e.tc.round(t)
	e.tc.clk.Add(11 * time.Minute)
	e.tc.round(t)
	if _, ok := e.agent.Places()["cluster-a/egress-0"]; ok {
		t.Error("slot of an instance that went back to a key file not deleted")
	}
}

// TestAccountsOrphanDiscoveryError — while instance discovery fails, a slot
// without a visible instance is not deleted.
func TestAccountsOrphanDiscoveryError(t *testing.T) {
	if r := orphanReason("egress-9", false, false, false); r.IsZero() {
		t.Fatal("an invisible name outside the set is surplus")
	}
	if r := orphanReason("egress-1", true, false, false); !r.IsZero() {
		t.Fatal("an expected instance is not surplus")
	}
	e := newEnv(t, 1)
	e.tc.tune(func(c *Config) { c.Accounts.OrphanAfter = Duration(time.Minute) })
	_, k := peerstest.GenKey(t)
	e.agent.AddPlace("cluster-a/egress-9", k)
	e.tc.round(t)
	e.tc.clk.Add(2 * time.Minute)
	e.tc.mu.Lock()
	e.tc.disc.err = "lookup egress-headless: server misbehaving"
	e.tc.mu.Unlock()
	e.tc.acc.step(t.Context())
	if _, ok := e.agent.Places()["cluster-a/egress-9"]; !ok {
		t.Fatal("slot deleted while discovery fails")
	}
	o := findUpstream(e.tc.Report(), "vpn-1").Agent.OrphanSlots
	if len(o) != 1 || !strings.Contains(o[0].Blocked, "instance discovery failed") {
		t.Fatalf("orphan_slots: %+v", o)
	}
	// The same state in Russian: reason and blocked from the Russian catalog.
	o = findUpstream(e.tc.ReportIn(i18n.RU), "vpn-1").Agent.OrphanSlots
	if len(o) != 1 || o[0].Blocked != i18n.T(i18n.RU, "accounts.blocked.discovery") || o[0].Reason != i18n.T(i18n.RU, "accounts.orphan.unknown") {
		t.Fatalf("orphan_slots in Russian: %+v", o)
	}
}

// TestAccountsRenew — lease renewal: right after registration and then once
// per renew_interval; a slot that expires sooner — on every reconciliation.
func TestAccountsRenew(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	r1 := e.agent.Calls("RENEW")
	if r1 == 0 {
		t.Fatal("lease not renewed after registration")
	}
	e.tc.round(t)
	if e.agent.Calls("RENEW") != r1 {
		t.Fatal("renewal more often than renew_interval")
	}
	e.tc.clk.Add(61 * time.Minute)
	e.tc.round(t)
	if e.agent.Calls("RENEW") != r1+1 {
		t.Fatalf("no renewal after renew_interval: %d", e.agent.Calls("RENEW"))
	}
	// A short lease (less than renew_interval) — renewal on every reconciliation.
	e.agent.SetLease(30 * time.Minute)
	e.tc.clk.Add(61 * time.Minute)
	e.tc.round(t) // the renewal gives a short term
	r2 := e.agent.Calls("RENEW")
	e.tc.round(t)
	if e.agent.Calls("RENEW") != r2+1 {
		t.Fatal("the slot expires before renew_interval — renew on every reconciliation")
	}
	rep := e.tc.Report()
	if ag := findUpstream(rep, "vpn-1").Agent; ag.LeaseExpiresAt == nil || ag.LastRenewAt == nil {
		t.Fatalf("lease in the report: %+v", ag)
	}
}

// TestAccountsTwoControllers — two controller replicas: the leader (the
// lowest address among those responding) makes the changes, the other only
// reads and takes over when the leader disappears. Both at once (two leaders
// on a DNS error) — no surplus slots and no key flapping.
func TestAccountsTwoControllers(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	probe := probePort(t)
	pin := agent.ServerInfo().PublicKey
	c0 := startCopy(t, "egress-0", probe, copyOpts{pin: pin})
	c1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin})
	cfg := ctlConfigText(agent, 2, c0.admin(), c1.admin()) + "replicas: {dns: egress-controller-headless, port: 9090}\n"
	res := &fakeResolver{}
	res.set([]string{"10.0.0.1", "10.0.0.2"}, nil)

	a := newCtlOpts(t, cfg, Options{Resolver: res, SelfIPs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.1")} }}).realTime()
	aSrv := a.serve(t)
	var aAlive sync.Mutex
	aUp := true
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "10.0.0.1:9090" {
			aAlive.Lock()
			up := aUp
			aAlive.Unlock()
			if !up {
				return nil, fmt.Errorf("controller replica unreachable")
			}
			addr = aSrv.Listener.Addr().String()
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	b := newCtlOpts(t, cfg, Options{Resolver: res, SelfIPs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.2")} },
		Client: &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}}).realTime()
	a.cycle(t.Context())
	b.cycle(t.Context())
	b.acc.step(t.Context())
	if agent.Calls("PUT") != 0 {
		t.Fatal("the follower made a PUT")
	}
	if rb := b.Report(); rb.Accounts.Leader || !strings.Contains(rb.Accounts.LeaderNote, "10.0.0.1") {
		t.Fatalf("B must be the follower: %+v", rb.Accounts)
	}
	a.acc.step(t.Context())
	waitUntil(t, "tunnels on managed keys", func() bool {
		return c0.tunnelKey() != "" && c1.tunnelKey() != ""
	})
	puts := agent.Calls("PUT")
	// The leader disappeared — B takes over (registers nothing again: everything is in place).
	aAlive.Lock()
	aUp = false
	aAlive.Unlock()
	b.cycle(t.Context())
	b.acc.step(t.Context())
	if !b.Report().Accounts.Leader {
		t.Fatal("B did not take over the leader role")
	}
	if agent.Calls("PUT") != puts {
		t.Fatal("taking over the role must not re-register slots")
	}
	// Both are leaders at once (DNS does not answer) and under a load of
	// reconciliations — two slots, the instances' keys, no flapping.
	res.set(nil, fmt.Errorf("server misbehaving"))
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { a.cycle(t.Context()); a.acc.step(t.Context()) })
		wg.Go(func() { b.cycle(t.Context()); b.acc.step(t.Context()) })
	}
	wg.Wait()
	places := agent.Places()
	if len(places) != 2 || places["cluster-a/egress-0"].PublicKey != c0.tunnelKey() || places["cluster-a/egress-1"].PublicKey != c1.tunnelKey() {
		t.Fatalf("after two leaders worked at the same time: %+v", places)
	}
	if agent.Calls("PUT") != puts || agent.Calls("DELETE") != 0 {
		t.Fatalf("extra changes: PUT %d→%d, DELETE %d", puts, agent.Calls("PUT"), agent.Calls("DELETE"))
	}
}

// TestAccountsDisabledAndOldInstances — without an accounts block the
// controller only observes: an instance's managed upstream is
// account_pending with an explanation; an instance of an older version
// (without key_source) has account null.
func TestAccountsDisabledAndOldInstances(t *testing.T) {
	agent := peerstest.New(t)
	probe := probePort(t)
	c := startCopy(t, "egress-0", probe, copyOpts{pin: agent.ServerInfo().PublicKey})
	old := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	tc := newCtlOpts(t, realTimePoll(staticConfig(2, c.admin(), old.addr())), Options{}).realTime()
	tc.cycleNow(t)
	// Waiting longer than pending_grace (2 min): waiting_since is by the
	// instance's clock, so we move the controller's "now".
	tc.clk.Add(3 * time.Minute)
	rep := tc.cycleNow(t)
	if rep.Accounts.Enabled {
		t.Fatal("accounts.enabled without the block")
	}
	is := hasIssue(rep, IssueAccountPending)
	if is == nil || !strings.Contains(is.Text, "no accounts block") {
		t.Fatalf("account_pending: %+v", rep.Issues)
	}
	if tr := findTunnel(rep, "egress-1/vpn-1"); tr.Account != nil {
		t.Fatalf("an instance of an older version must have account null: %+v", tr.Account)
	}
	if tr := findTunnel(rep, "egress-0/vpn-2"); tr.Account == nil || tr.Account.State != AccountFile {
		t.Fatalf("file tunnel: %+v", tr.Account)
	}
	if tr := findTunnel(rep, "egress-0/vpn-1"); tr.Account.State != AccountUnknown || !strings.Contains(tr.Account.StatusText, "no accounts block") {
		t.Fatalf("managed without the manager: %+v", tr.Account)
	}
	// Russian: the same texts from the Russian catalog.
	ru := tc.ReportIn(i18n.RU)
	if tr := findTunnel(ru, "egress-0/vpn-1"); tr.Account.StatusText != i18n.T(i18n.RU, "accounts.reason.disabled") {
		t.Fatalf("status_text in Russian: %q", tr.Account.StatusText)
	}
	if is := hasIssue(ru, IssueAccountPending); is == nil || !strings.Contains(is.Text, i18n.T(i18n.RU, "accounts.reason.disabled")) {
		t.Fatalf("account_pending in Russian: %+v", is)
	}
	if tr := findTunnel(ru, "egress-0/vpn-2"); tr.Account.StatusText != i18n.T(i18n.RU, "accounts.status.file") {
		t.Fatalf("file status_text in Russian: %q", tr.Account.StatusText)
	}
}

// TestAccountsTwoLeadersRace — both controller replicas consider themselves
// leaders (the replicas' DNS does not answer) and reconcile at the same time
// from scratch and after a pod is recreated: exactly one slot per instance,
// the keys are the instances' current keys.
func TestAccountsTwoLeadersRace(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	probe := probePort(t)
	pin := agent.ServerInfo().PublicKey
	c0 := startCopy(t, "egress-0", probe, copyOpts{pin: pin})
	c1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin})
	cfg := func(addrs ...string) string {
		return ctlConfigText(agent, 2, addrs...) + "replicas: {dns: egress-controller-headless, port: 9090}\n"
	}
	res := &fakeResolver{}
	res.set(nil, fmt.Errorf("server misbehaving"))
	a := newCtlOpts(t, cfg(c0.admin(), c1.admin()), Options{Resolver: res}).realTime()
	b := newCtlOpts(t, cfg(c0.admin(), c1.admin()), Options{Resolver: res}).realTime()
	race := func() {
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { a.cycle(t.Context()); a.acc.step(t.Context()) })
			wg.Go(func() { b.cycle(t.Context()); b.acc.step(t.Context()) })
		}
		wg.Wait()
	}
	check := func(x0, x1 *copyApp) {
		t.Helper()
		waitUntil(t, "tunnels on the instances' keys", func() bool {
			k0, k1 := x0.tunnelKey(), x1.tunnelKey()
			return k0 != "" && k1 != "" && k0 == x0.managed().PublicKey("") && k1 == x1.managed().PublicKey("")
		})
		places := agent.Places()
		if len(places) != 2 || places["cluster-a/egress-0"].PublicKey != x0.tunnelKey() || places["cluster-a/egress-1"].PublicKey != x1.tunnelKey() {
			t.Fatalf("slots: %+v", places)
		}
	}
	race()
	check(c0, c1)
	if agent.Calls("DELETE") != 0 {
		t.Fatalf("DELETE %d", agent.Calls("DELETE"))
	}
	// Repeated reconciliations by both change nothing.
	puts := agent.Calls("PUT")
	race()
	if agent.Calls("PUT") != puts {
		t.Fatalf("reconciliations of both leaders after convergence: PUT %d→%d", puts, agent.Calls("PUT"))
	}
	addr1 := agent.Places()["cluster-a/egress-1"].Address
	c1.stop()
	n1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin})
	for _, x := range []*testCtl{a, b} {
		writeConfig(t, x.path, cfg(c0.admin(), n1.admin()))
		x.reloadOnce()
	}
	race()
	check(c0, n1)
	if agent.Places()["cluster-a/egress-1"].Address != addr1 {
		t.Fatal("the slot address changed after the key was replaced")
	}
}
