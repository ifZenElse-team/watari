package controller

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// Talking to agents without a CA (peers v0.2.0): verifying the agent by the
// CA, by a pinned key or by either of the two; the fingerprint file on the
// fly; a fully autonomous setup; compatibility with agent v0.1.0; live data
// and server information.

// pinEnv — one egress instance, a fake agent and a controller with the given tls block.
type pinEnv struct {
	agent *peerstest.Agent
	c     *copyApp
	tc    *testCtl
	dir   string
}

// ctlTLSText — the controller configuration: the tls block and the server line are set by the test.
func ctlTLSText(agent *peerstest.Agent, tlsBlock, serverExtra string, addrs ...string) string {
	return realTimePoll(staticConfig(len(addrs), addrs...)) + fmt.Sprintf(`accounts:
  cluster: cluster-a
  instance_prefix: egress
  tls: %s
  servers:
    - {upstream: vpn-1, agent: %q%s}
`, tlsBlock, agent.URL(), serverExtra)
}

func newPinEnv(t *testing.T, prepare func(e *pinEnv) (tlsBlock, serverExtra string)) *pinEnv {
	t.Helper()
	e := &pinEnv{agent: peerstest.New(t), dir: t.TempDir()}
	e.agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	e.c = startCopy(t, "egress-0", probePort(t), copyOpts{pin: e.agent.ServerInfo().PublicKey, stateDir: t.TempDir()})
	tlsBlock, extra := prepare(e)
	e.tc = newCtlOpts(t, ctlTLSText(e.agent, tlsBlock, extra, e.c.admin()), Options{}).realTime()
	return e
}

func (e *pinEnv) agentReport(t *testing.T) *UpstreamAgent {
	t.Helper()
	ag := findUpstream(e.tc.round(t), "vpn-1").Agent
	if ag == nil {
		t.Fatal("upstreams[vpn-1].agent: null")
	}
	return ag
}

func (e *pinEnv) waitActive(t *testing.T) {
	t.Helper()
	waitUntil(t, "tunnel vpn-1 on the managed key", func() bool {
		k := e.c.tunnelKey()
		return k != "" && k == e.c.managed().PublicKey("vpn-1")
	})
	if st := findTunnel(e.tc.round(t), "egress-0/vpn-1").Account.State; st != AccountActive {
		t.Fatalf("connection: %s", st)
	}
}

func caBlock(a *peerstest.Agent) string {
	return fmt.Sprintf("{cert_file: %q, key_file: %q, ca_file: %q}", a.CertFile, a.KeyFile, a.CAFile)
}

func noCABlock(a *peerstest.Agent, extra string) string {
	return fmt.Sprintf("{cert_file: %q, key_file: %q%s}", a.CertFile, a.KeyFile, extra)
}

// TestPinsCAOnly — the former configuration (CA only): the agent is verified
// by the CA, its key is visible in the report.
func TestPinsCAOnly(t *testing.T) {
	e := newPinEnv(t, func(e *pinEnv) (string, string) { return caBlock(e.agent), "" })
	ag := e.agentReport(t)
	if !ag.Reachable || ag.TrustMode != TrustCA || ag.VerifiedBy != VerifiedCA || ag.KeyFingerprint != e.agent.ServerPin() ||
		len(ag.Pins) != 0 || ag.VerifiedAt == nil {
		t.Fatalf("agent: %+v", ag)
	}
	e.waitActive(t)
	rep := e.tc.Report()
	if !rep.Accounts.AgentsCA || rep.Accounts.ClientKeyFingerprint == "" || rep.Accounts.ClientCertSelfSigned ||
		rep.Accounts.ClientCertNotAfter == nil || rep.Accounts.ServerPinsFile != nil {
		t.Fatalf("accounts: %+v", rep.Accounts)
	}
	pin, err := client.FingerprintFile(e.agent.CertFile)
	if err != nil || rep.Accounts.ClientKeyFingerprint != pin.String() {
		t.Fatalf("fingerprint of the own key pair: %s / %s %v", rep.Accounts.ClientKeyFingerprint, pin, err)
	}
	if text := RenderText(e.tc.Report()); !strings.Contains(text, "✅ vpn-1: "+e.agent.URL()) || !strings.Contains(text, "verified by the CA") {
		t.Fatalf("text view:\n%s", text)
	}
}

// TestPinsRecommended — the recommended setup: the controller's client is a
// certificate from a CA, the agent has a self-signed key pinned at the
// controller; the controller does not need the agents' CA.
func TestPinsRecommended(t *testing.T) {
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		pin := e.agent.UseSelfSigned()
		return noCABlock(e.agent, ""), fmt.Sprintf(", pins: [%q]", pin)
	})
	ag := e.agentReport(t)
	if !ag.Reachable || ag.TrustMode != TrustPin || ag.VerifiedBy != VerifiedPin || ag.KeyFingerprint != e.agent.ServerPin() {
		t.Fatalf("agent: %+v", ag)
	}
	e.waitActive(t)
	if e.tc.Report().Accounts.AgentsCA {
		t.Fatal("agents_ca: there is no CA")
	}
	if text := RenderText(e.tc.Report()); !strings.Contains(text, "verified by the pinned key "+shortPin(e.agent.ServerPin())) {
		t.Fatalf("text view: the pinned key must be shown:\n%s", text)
	}
}

// TestPinsAutonomous — both sides by fingerprint: the controller's own
// self-signed key pair (keygen), the agent accepts it by fingerprint
// (pinned).
func TestPinsAutonomous(t *testing.T) {
	var ctlPin string
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		cert, key, pin := peerstest.SelfSignedClient(t, e.dir)
		ctlPin = pin
		e.agent.SetClientMode(peerstest.ModePinned, pin)
		srvPin := e.agent.UseSelfSigned()
		return fmt.Sprintf("{cert_file: %q, key_file: %q}", cert, key), fmt.Sprintf(", pins: [%q]", srvPin)
	})
	e.waitActiveAfterRound(t)
	rep := e.tc.Report()
	if !rep.Accounts.ClientCertSelfSigned || rep.Accounts.ClientKeyFingerprint != ctlPin ||
		rep.Accounts.ClientCertNotAfter == nil || rep.Accounts.ClientCertNotAfter.Year() != 9999 {
		t.Fatalf("own key pair: %+v", rep.Accounts)
	}
	if ag := findUpstream(rep, "vpn-1").Agent; ag.VerifiedBy != VerifiedPin {
		t.Fatalf("agent: %+v", ag)
	}
	// The agent stopped trusting the controller's key — the connection is lost (the refusal is visible).
	e.agent.SetClientMode(peerstest.ModePinned, e.agent.ServerPin())
	e.agent.DropConnections()
	if ag := e.agentReport(t); ag.Reachable || ag.LastError == "" {
		t.Fatalf("a client that is not pinned was accepted: %+v", ag)
	}
}

func (e *pinEnv) waitActiveAfterRound(t *testing.T) {
	t.Helper()
	e.tc.round(t)
	e.waitActive(t)
}

// TestPinsBoth — a CA and a fingerprint: either of the two is accepted; the
// agent moves from a CA certificate to a self-signed key without a single
// failure.
func TestPinsBoth(t *testing.T) {
	var caPin string
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		caPin = e.agent.ServerPin() // the key of the certificate from the CA
		return caBlock(e.agent), ""
	})
	e.waitActiveAfterRound(t)
	// The agent's future key (bannin keygen on the server): created, but the
	// agent is still on the CA certificate; the fingerprint is pinned at the
	// controller.
	newPin := e.agent.UseSelfSigned()
	setAgentKey(t, e.agent, caPin)
	pinsFile := filepath.Join(e.dir, "pins.yaml")
	writeConfig(t, pinsFile, "vpn-1: ["+newPin+"]\n")
	writeConfig(t, e.tc.path, ctlTLSText(e.agent, fmt.Sprintf("{cert_file: %q, key_file: %q, ca_file: %q, server_pins_file: %q}",
		e.agent.CertFile, e.agent.KeyFile, e.agent.CAFile, pinsFile), "", e.c.admin()))
	e.tc.reloadOnce()
	ag := e.agentReport(t)
	if !ag.Reachable || ag.TrustMode != TrustCAPin || len(ag.Pins) != 1 || ag.Pins[0] != newPin || ag.VerifiedBy != VerifiedCA {
		t.Fatalf("CA and fingerprint, agent on the CA: %+v", ag)
	}
	if text := RenderText(e.tc.Report()); !strings.Contains(text, "(key "+shortPin(caPin)+" is not pinned)") {
		t.Fatalf("text view: the agent's key that is not pinned yet must be shown:\n%s", text)
	}
	// The agent moves to the key whose fingerprint is pinned (the same key
	// keygen printed): the test sets it directly.
	setAgentKey(t, e.agent, newPin)
	e.agent.DropConnections()
	ag = e.agentReport(t)
	if !ag.Reachable || ag.VerifiedBy != VerifiedPin || ag.KeyFingerprint != newPin || ag.LastError != "" {
		t.Fatalf("after the agent moved to the pinned key: %+v", ag)
	}
	// The CA is no longer needed.
	writeConfig(t, e.tc.path, ctlTLSText(e.agent, noCABlock(e.agent, fmt.Sprintf(", server_pins_file: %q", pinsFile)), "", e.c.admin()))
	e.tc.reloadOnce()
	if r := e.tc.Report(); r.Controller.ConfigError != "" {
		t.Fatal(r.Controller.ConfigError)
	}
	ag = e.agentReport(t)
	if !ag.Reachable || ag.TrustMode != TrustPin || ag.VerifiedBy != VerifiedPin {
		t.Fatalf("without a CA: %+v", ag)
	}
	if fi := e.tc.Report().Accounts.ServerPinsFile; fi == nil || !fi.OK || len(fi.Upstreams) != 1 || fi.LoadedAt == nil {
		t.Fatalf("server_pins_file: %+v", fi)
	}
}

// setAgentKey switches the fake agent to the self-signed key pair with the
// given fingerprint: UseSelfSigned creates a new one, so the test remembers
// the pairs itself.
func setAgentKey(t *testing.T, a *peerstest.Agent, pin string) {
	t.Helper()
	if !a.UseKey(pin) {
		t.Fatalf("the agent has no key pair with fingerprint %s", pin)
	}
}

// TestPinsWrong — a wrong fingerprint: the agent is unreachable, the report
// shows which key it presented; a CA and a wrong fingerprint with a
// self-signed agent — also a refusal.
func TestPinsWrong(t *testing.T) {
	other := peerstest.RandomPin(t)
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		e.agent.UseSelfSigned()
		return noCABlock(e.agent, ""), fmt.Sprintf(", pins: [%q]", other)
	})
	ag := e.agentReport(t)
	// The verification error comes from the bannin client library as is.
	if ag.Reachable || !strings.Contains(ag.LastError, "bannin: ") || ag.RejectedKeyFingerprint != e.agent.ServerPin() ||
		ag.RejectedAt == nil || ag.VerifiedBy != "" || e.agent.Calls("GET /v1/peers") != 0 {
		t.Fatalf("wrong fingerprint: %+v", ag)
	}
	if !strings.Contains(RenderText(e.tc.Report()), e.agent.ServerPin()) {
		t.Fatalf("text view: the agent's key to compare against:\n%s", RenderText(e.tc.Report()))
	}
	// A CA and a wrong fingerprint, the agent is self-signed — also a refusal.
	writeConfig(t, e.tc.path, ctlTLSText(e.agent, caBlock(e.agent), fmt.Sprintf(", pins: [%q]", other), e.c.admin()))
	e.tc.reloadOnce()
	if ag := e.agentReport(t); ag.Reachable || ag.TrustMode != TrustCAPin || !strings.Contains(ag.LastError, "x509") {
		t.Fatalf("CA and a wrong fingerprint: %+v", ag)
	}
	// The fingerprint is right — connected at once (the situation changed — no backoff).
	writeConfig(t, e.tc.path, ctlTLSText(e.agent, caBlock(e.agent), fmt.Sprintf(", pins: [%q, %q]", other, e.agent.ServerPin()), e.c.admin()))
	e.tc.reloadOnce()
	if ag := e.agentReport(t); !ag.Reachable || ag.VerifiedBy != VerifiedPin || ag.RejectedKeyFingerprint != "" {
		t.Fatalf("after the fix: %+v", ag)
	}
}

// TestPinsRotateViaFile — rotating the agent's key through the fingerprint
// file on the fly: add the new one → the agent changes its key → remove the
// old one; not a single failed reconciliation. Then an ordering mistake (the
// agent changed its key too early) — a refusal with the key in the report,
// and recovery as soon as the fingerprint is added.
func TestPinsRotateViaFile(t *testing.T) {
	pinsFile := ""
	var oldPin string
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		oldPin = e.agent.UseSelfSigned()
		pinsFile = filepath.Join(e.dir, "pins.yaml")
		writeConfig(t, pinsFile, "# upstream: fingerprints of the agent's key\nvpn-1: "+oldPin+"\n")
		return noCABlock(e.agent, fmt.Sprintf(", server_pins_file: %q", pinsFile)), ""
	})
	e.waitActiveAfterRound(t)
	newPin := e.agent.UseSelfSigned()
	setAgentKey(t, e.agent, oldPin) // the new pair is created, the agent is still on the old one
	writeConfig(t, pinsFile, "vpn-1:\n  - "+oldPin+"\n  - "+newPin+"\n")
	if ag := e.agentReport(t); !ag.Reachable || len(ag.Pins) != 2 || ag.KeyFingerprint != oldPin {
		t.Fatalf("both fingerprints: %+v", ag)
	}
	setAgentKey(t, e.agent, newPin)
	e.agent.DropConnections()
	if ag := e.agentReport(t); !ag.Reachable || ag.KeyFingerprint != newPin || ag.VerifiedBy != VerifiedPin {
		t.Fatalf("agent on the new key: %+v", ag)
	}
	writeConfig(t, pinsFile, "vpn-1: ["+newPin+"]\n")
	if ag := e.agentReport(t); !ag.Reachable || len(ag.Pins) != 1 || ag.Pins[0] != newPin {
		t.Fatalf("old fingerprint removed: %+v", ag)
	}
	// The agent changed its key without waiting for it to be pinned.
	third := e.agent.UseSelfSigned()
	e.agent.DropConnections()
	ag := e.agentReport(t)
	if ag.Reachable || ag.RejectedKeyFingerprint != third {
		t.Fatalf("new key not pinned: %+v", ag)
	}
	// An invalid file is not applied — the previous fingerprints stay in effect.
	writeConfig(t, pinsFile, "vpn-1: [not-a-fingerprint]\n")
	e.tc.round(t)
	fi := e.tc.Report().Accounts.ServerPinsFile
	if fi == nil || fi.OK || fi.Error == "" || !fi.Loaded {
		t.Fatalf("invalid file: %+v", fi)
	}
	if ag := findUpstream(e.tc.Report(), "vpn-1").Agent; len(ag.Pins) != 1 || ag.Pins[0] != newPin {
		t.Fatalf("with an invalid file the previous fingerprints stay in effect: %+v", ag.Pins)
	}
	// The fingerprint is added — connected in the same reconciliation, without backoff.
	writeConfig(t, pinsFile, "vpn-1: ["+newPin+", "+third+"]\n")
	if ag := e.agentReport(t); !ag.Reachable || ag.KeyFingerprint != third || ag.RejectedKeyFingerprint != "" {
		t.Fatalf("after pinning: %+v", ag)
	}
}

// TestPinsLegacyAgent — agent v0.1.0: no lease_ttl_seconds, does not
// understand ?live=0. Works as before: renewal every renew_interval.
func TestPinsLegacyAgent(t *testing.T) {
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		e.agent.SetLegacy(true)
		e.agent.SetVersion("0.1.0")
		return caBlock(e.agent), ""
	})
	e.waitActiveAfterRound(t)
	ag := e.agentReport(t)
	if ag.LeaseTTLSeconds != nil || ag.RenewIntervalSeconds == nil || *ag.RenewIntervalSeconds != 3600 || ag.Version != "0.1.0" {
		t.Fatalf("agent v0.1.0: %+v", ag)
	}
	r1 := e.agent.Calls("RENEW")
	e.tc.clk.Add(31 * time.Minute)
	e.tc.round(t)
	if e.agent.Calls("RENEW") != r1 {
		t.Fatal("agent v0.1.0: renewal more often than renew_interval")
	}
	e.tc.clk.Add(30 * time.Minute)
	e.tc.round(t)
	if e.agent.Calls("RENEW") != r1+1 {
		t.Fatal("agent v0.1.0: no renewal after renew_interval")
	}
}

// TestPinsLeaseTTL — the renewal interval from the agent's lease term: a
// quarter of lease_ttl if it is less than renew_interval.
func TestPinsLeaseTTL(t *testing.T) {
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		e.agent.SetLease(2 * time.Hour)
		return caBlock(e.agent), ""
	})
	e.waitActiveAfterRound(t)
	ag := e.agentReport(t)
	if ag.LeaseTTLSeconds == nil || *ag.LeaseTTLSeconds != 7200 || *ag.RenewIntervalSeconds != 1800 {
		t.Fatalf("2h lease: %+v", ag)
	}
	r1 := e.agent.Calls("RENEW")
	e.tc.clk.Add(31 * time.Minute)
	e.tc.round(t)
	if e.agent.Calls("RENEW") != r1+1 {
		t.Fatalf("renewal after a quarter of the lease term: %d → %d", r1, e.agent.Calls("RENEW"))
	}
	if renewEvery(&Accounts{RenewInterval: Duration(time.Hour), Interval: Duration(30 * time.Second)},
		&client.ServerInfo{LeaseTTLSeconds: 60}) != 30*time.Second {
		t.Fatal("no more often than reconciliation")
	}
}

// TestPinsAgentVersionRefresh — the agent version is refreshed after the
// agent is updated (a new connection) and no later than infoRefresh, not only
// when the fingerprint of the server parameters changes.
func TestPinsAgentVersionRefresh(t *testing.T) {
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		e.agent.SetVersion("0.1.0")
		return caBlock(e.agent), ""
	})
	if ag := e.agentReport(t); ag.Version != "0.1.0" || ag.ServerInfoAt == nil {
		t.Fatalf("version: %+v", ag)
	}
	fp := e.agent.ServerInfo().Fingerprint
	// Update: the agent restarted with a new version, the server parameters are the same.
	e.agent.SetVersion("0.2.0")
	e.agent.DropConnections()
	if ag := e.agentReport(t); ag.Version != "0.2.0" {
		t.Fatalf("after the agent restart the version is %q", ag.Version)
	}
	if e.agent.ServerInfo().Fingerprint != fp {
		t.Fatal("the fingerprint must not have changed")
	}
	// Without a new connection — after infoRefresh.
	e.agent.SetVersion("0.2.1")
	srv := e.agent.Calls("GET /v1/server")
	e.tc.round(t)
	if e.agent.Calls("GET /v1/server") != srv {
		t.Fatal("server information read more often than infoRefresh")
	}
	e.tc.clk.Add(infoRefresh + time.Second)
	if ag := e.agentReport(t); ag.Version != "0.2.1" {
		t.Fatalf("after infoRefresh the version is %q", ag.Version)
	}
}

// TestPinsLiveOnlyWhenNeeded — frequent reconciliation without live data
// (awg show at the agent); with it — once per liveRefresh and when deciding
// to delete a slot.
func TestPinsLiveOnlyWhenNeeded(t *testing.T) {
	e := newPinEnv(t, func(e *pinEnv) (string, string) { return caBlock(e.agent), "" })
	e.waitActiveAfterRound(t)
	l1 := e.agent.Calls("LIVE")
	if l1 == 0 {
		t.Fatal("the first reconciliation is with live data (for display)")
	}
	for range 3 {
		e.tc.round(t)
	}
	if e.agent.Calls("LIVE") != l1 {
		t.Fatalf("frequent reconciliations with live data: %d → %d", l1, e.agent.Calls("LIVE"))
	}
	e.tc.clk.Add(liveRefresh + time.Second)
	ag := e.agentReport(t)
	if e.agent.Calls("LIVE") != l1+1 || ag.LiveAt == nil {
		t.Fatalf("once per liveRefresh: %d → %d", l1, e.agent.Calls("LIVE"))
	}
	// A surplus slot: when deciding to delete it, the handshake is read at that moment.
	e.tc.tune(func(c *Config) { c.Accounts.OrphanAfter = Duration(time.Minute) })
	_, k := peerstest.GenKey(t)
	e.agent.AddPlace("cluster-a/egress-9", k)
	e.tc.round(t)
	l2 := e.agent.Calls("LIVE")
	e.tc.clk.Add(2 * time.Minute)
	hs := e.tc.clk.Now().Add(-10 * time.Second)
	e.agent.SetHandshake("cluster-a/egress-9", &hs)
	rep := e.tc.round(t)
	if e.agent.Calls("LIVE") != l2+1 {
		t.Fatalf("one read of live data when deciding to delete: %d → %d", l2, e.agent.Calls("LIVE"))
	}
	if _, ok := e.agent.Places()["cluster-a/egress-9"]; !ok {
		t.Fatal("slot with a recent handshake deleted")
	}
	o := findUpstream(rep, "vpn-1").Agent.OrphanSlots
	if len(o) != 1 || !strings.Contains(o[0].Blocked, "recent handshake") || o[0].LastHandshakeAt == nil {
		t.Fatalf("orphan_slots: %+v", o)
	}
	e.agent.SetHandshake("cluster-a/egress-9", nil)
	e.tc.clk.Add(time.Second)
	e.tc.round(t)
	if _, ok := e.agent.Places()["cluster-a/egress-9"]; ok {
		t.Fatal("surplus slot without a handshake not deleted")
	}
}

func TestPinsConfig(t *testing.T) {
	base := "expected_instances: 1\ndiscovery: {static: [\"127.0.0.1:9090\"]}\naccounts:\n  cluster: cluster-a\n"
	pin := "sha256:" + strings.Repeat("A", 43) + "="
	pin2 := "sha256:" + strings.Repeat("B", 42) + "A="
	srv := func(extra string) string {
		return "  servers:\n    - {upstream: vpn-1, agent: \"https://a.example:7443\"" + extra + "}\n    - {upstream: vpn-2, agent: \"https://b.example:7443\"}\n"
	}
	good := map[string]string{
		"former (CA)":            base + "  tls: {cert_file: /c, key_file: /k, ca_file: /ca}\n" + srv(""),
		"CA and fingerprints":    base + "  tls: {cert_file: /c, key_file: /k, ca_file: /ca}\n" + srv(", pins: ["+pin+"]"),
		"no CA, file":            base + "  tls: {cert_file: /c, key_file: /k, server_pins_file: /p.yaml}\n" + srv(""),
		"no CA, pins everywhere": base + "  tls: {cert_file: /c, key_file: /k}\n  servers:\n    - {upstream: vpn-1, agent: \"https://a.example:7443\", pins: [" + pin + ", " + pin2 + "]}\n",
		"sha256// notation":      base + "  tls: {cert_file: /c, key_file: /k, ca_file: /ca}\n" + srv(", pins: [\"sha256//"+strings.TrimPrefix(pin, "sha256:")+"\"]"),
	}
	for name, text := range good {
		if _, err := ParseConfig([]byte(text)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]string{
		"no CA, nothing for vpn-2": base + "  tls: {cert_file: /c, key_file: /k}\n" + srv(", pins: ["+pin+"]"),
		"invalid fingerprint":      base + "  tls: {cert_file: /c, key_file: /k, ca_file: /ca}\n" + srv(", pins: [sha256:abc]"),
		"repeated fingerprint":     base + "  tls: {cert_file: /c, key_file: /k, ca_file: /ca}\n" + srv(", pins: ["+pin+", "+pin+"]"),
		"relative file":            base + "  tls: {cert_file: /c, key_file: /k, server_pins_file: p.yaml}\n" + srv(""),
		"no own key pair":          base + "  tls: {ca_file: /ca}\n" + srv(""),
	}
	for name, text := range bad {
		_, err := ParseConfig([]byte(text))
		if err == nil {
			t.Errorf("%s: no error found", name)
			continue
		}
		if name == "no CA, nothing for vpn-2" && !strings.Contains(err.Error(), "vpn-2") {
			t.Errorf("%s: the error does not name the server: %v", name, err)
		}
	}
}

func TestPinsFileFormat(t *testing.T) {
	pin := "sha256:" + strings.Repeat("A", 43) + "="
	pin2 := "sha256:" + strings.Repeat("B", 42) + "A="
	m, err := parsePinsFile([]byte("# comment\nvpn-1: " + pin + "\nvpn-2:\n  - " + pin + "   # previous\n  - " + pin2 + "\nvpn-3:\n"))
	if err != nil || len(m["vpn-1"]) != 1 || len(m["vpn-2"]) != 2 || len(m["vpn-3"]) != 0 {
		t.Fatalf("%v %v", m, err)
	}
	if m, err := parsePinsFile(nil); err != nil || len(m) != 0 {
		t.Fatalf("empty file: %v %v", m, err)
	}
	for name, text := range map[string]string{
		"list without names":  "- " + pin + "\n",
		"invalid name":        "VPN_1: [" + pin + "]\n",
		"invalid fingerprint": "vpn-1: [sha256:xyz]\n",
		"repeat":              "vpn-1: [" + pin + ", " + pin + "]\n",
		"map as a value":      "vpn-1: {a: b}\n",
		"two documents":       "vpn-1: [" + pin + "]\n---\nvpn-2: []\n",
	} {
		if _, err := parsePinsFile([]byte(text)); err == nil {
			t.Errorf("%s: no error found", name)
		}
	}
	// The file is re-read when it changes; an invalid one is not applied.
	dir := t.TempDir()
	p := filepath.Join(dir, "pins.yaml")
	var st pinsFileState
	if _, err := st.reload(p, time.Now()); err == nil || st.loaded {
		t.Fatal("no file — an error and no content")
	}
	if err := os.WriteFile(p, []byte("vpn-1: ["+pin+"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ch, err := st.reload(p, time.Now()); err != nil || !ch || len(st.byUp["vpn-1"]) != 1 {
		t.Fatalf("%v %v %+v", ch, err, st)
	}
	if ch, _ := st.reload(p, time.Now()); ch {
		t.Fatal("no change of the file — no change")
	}
	time.Sleep(10 * time.Millisecond)
	if err := os.WriteFile(p, []byte("vpn-1: [oops]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.reload(p, time.Now()); err == nil || st.err == nil || len(st.byUp["vpn-1"]) != 1 {
		t.Fatalf("invalid file: %+v", st)
	}
}

// TestPinsCheckLines — `watari controller -check`: the mode for every server,
// the fingerprint of the own key pair, warnings about servers without a
// fingerprint and without a CA. English by default; the Russian catalog is
// checked at the end.
func TestPinsCheckLines(t *testing.T) {
	dir := t.TempDir()
	cert, key, ctlPin := peerstest.SelfSignedClient(t, dir)
	pin := peerstest.RandomPin(t)
	pinsFile := filepath.Join(dir, "pins.yaml")
	text := fmt.Sprintf(`expected_instances: 1
discovery: {static: ["127.0.0.1:9090"]}
accounts:
  cluster: cluster-a
  instance_prefix: egress
  tls: {cert_file: %q, key_file: %q, server_pins_file: %q}
  servers:
    - {upstream: vpn-1, agent: "https://a.example:7443"}
    - {upstream: vpn-2, agent: "https://b.example:7443", pins: [%q]}
`, cert, key, pinsFile, pin)
	cfg, err := ParseConfig([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	lines, warns := AccountsCheckLinesIn(cfg, i18n.EN)
	all := strings.Join(lines, "\n")
	if !strings.Contains(all, ctlPin) || !strings.Contains(all, "self-signed") || !strings.Contains(all, "not here") ||
		!strings.Contains(all, "vpn-2: https://b.example:7443, agent verified by fingerprint") {
		t.Fatalf("lines:\n%s", all)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "vpn-1") {
		t.Fatalf("warnings: %q", warns)
	}
	writeConfig(t, pinsFile, "vpn-1: ["+pin+"]\nvpn-9: ["+pin+"]\n")
	lines, warns = AccountsCheckLinesIn(cfg, i18n.EN)
	if len(warns) != 1 || !strings.Contains(warns[0], "vpn-9") || !strings.Contains(strings.Join(lines, "\n"), "vpn-1: https://a.example:7443, agent verified by fingerprint") {
		t.Fatalf("with the file: %q\n%s", warns, strings.Join(lines, "\n"))
	}
	cfg.Accounts.TLS.CAFile = "/ca.crt"
	cfg.Accounts.TLS.ServerPinsFile = ""
	lines, warns = AccountsCheckLinesIn(cfg, i18n.EN)
	if len(warns) != 0 || !strings.Contains(strings.Join(lines, "\n"), "vpn-2: https://b.example:7443, agent verified by the CA or by fingerprint") {
		t.Fatalf("CA and fingerprint: %q\n%s", warns, strings.Join(lines, "\n"))
	}
	// Russian: the same lines from the Russian catalog.
	ruLines, _ := AccountsCheckLinesIn(cfg, i18n.RU)
	want := i18n.T(i18n.RU, "accounts.check.server", "upstream", "vpn-2", "agent", "https://b.example:7443",
		"how", i18n.M("accounts.check.how_ca_pin", "pins", 1))
	if !slices.Contains(ruLines, want) || !hasCyrillic(strings.Join(ruLines, "\n")) {
		t.Fatalf("Russian lines: %q, want %q", ruLines, want)
	}
}

// TestPinsReconnect — the agent changed its key without dropping connections
// (reload without a restart): the controller sees the new key no later than
// reconnectEvery.
func TestPinsReconnect(t *testing.T) {
	var newPin string
	e := newPinEnv(t, func(e *pinEnv) (string, string) {
		caPin := e.agent.ServerPin()
		newPin = e.agent.UseSelfSigned()
		setAgentKey(t, e.agent, caPin)
		return caBlock(e.agent), fmt.Sprintf(", pins: [%q]", newPin)
	})
	if ag := e.agentReport(t); ag.VerifiedBy != VerifiedCA {
		t.Fatalf("agent on the CA certificate: %+v", ag)
	}
	setAgentKey(t, e.agent, newPin)
	if ag := e.agentReport(t); ag.VerifiedBy != VerifiedCA {
		t.Fatalf("same connection — same verification: %+v", ag)
	}
	e.tc.clk.Add(reconnectEvery + time.Second)
	if ag := e.agentReport(t); !ag.Reachable || ag.VerifiedBy != VerifiedPin || ag.KeyFingerprint != newPin {
		t.Fatalf("after reconnecting: %+v", ag)
	}
}
