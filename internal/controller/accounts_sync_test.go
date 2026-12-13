package controller

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
	"github.com/ifZenElse-team/watari/internal/oneline"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// countingRT counts the mutating requests (not GET/HEAD) of the controller's
// client — deliveries of parameters to the instances.
type countingRT struct {
	next    http.RoundTripper
	changes atomic.Int64
}

func (c *countingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		c.changes.Add(1)
	}
	return c.next.RoundTrip(r)
}

// agentChanges — mutating calls at the agent (PUT, DELETE, renewal).
func agentChanges(a *peerstest.Agent) int {
	return a.Calls("PUT") + a.Calls("DELETE") + a.Calls("RENEW")
}

// twoControllers — leader a (lower address) and follower b over the same
// instances and agent; bRT counts b's mutating requests to the instances.
func twoControllers(t *testing.T, agent *peerstest.Agent, addrs ...string) (a, b *testCtl, bRT *countingRT) {
	t.Helper()
	cfg := ctlConfigText(agent, len(addrs), addrs...) + "replicas: {dns: egress-controller-headless, port: 9090}\n"
	res := &fakeResolver{}
	res.set([]string{"10.0.0.1", "10.0.0.2"}, nil)
	a = newCtlOpts(t, cfg, Options{Resolver: res, SelfIPs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.1")} }}).realTime()
	aSrv := a.serve(t)
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "10.0.0.1:9090" {
			addr = aSrv.Listener.Addr().String()
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	bRT = &countingRT{next: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
	b = newCtlOpts(t, cfg, Options{Resolver: res, SelfIPs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.2")} },
		Client: &http.Client{Transport: bRT}}).realTime()
	return a, b, bRT
}

// accountView — what must be the same about a tunnel's connection at both controller replicas.
func accountView(r Report) map[string]string {
	out := map[string]string{}
	for _, tr := range r.Tunnels {
		if tr.Account == nil {
			continue
		}
		reg := "null"
		if tr.Account.Registered != nil {
			reg = fmt.Sprint(*tr.Account.Registered)
		}
		out[tr.ID] = fmt.Sprintf("%s registered=%s delivered=%v address=%s last_error=%q text=%q", tr.Account.State, reg,
			tr.Account.Delivered, tr.Account.Address, tr.Account.LastError, tr.Account.StatusText)
	}
	for _, u := range r.Upstreams {
		if u.Agent != nil {
			out["agent/"+u.Name] = fmt.Sprintf("reachable=%v slots=%d last_error=%q", u.Agent.Reachable, u.Agent.Slots, u.Agent.LastError)
		}
	}
	return out
}

func issuesView(r Report) []string {
	out := []string{}
	for _, is := range r.Issues {
		out = append(out, is.Severity+" "+is.Kind+" "+is.Text)
	}
	return out
}

// TestAccountsFollowerSeesLeaderState — the leader registers slots and
// delivers parameters, the follower shows the same connection state (active,
// registered, delivered) without making a single mutating call; in the steady
// state issues[] and the verdict are the same at both.
//
// Before the fix the follower kept pending_registration / registered: false
// until its next reconciliation (accounts.interval), and after a pod was
// recreated — until the next slot list.
func TestAccountsFollowerSeesLeaderState(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	probe := probePort(t)
	pin := agent.ServerInfo().PublicKey
	c0 := startCopy(t, "egress-0", probe, copyOpts{pin: pin})
	c1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin})
	a, b, bRT := twoControllers(t, agent, c0.admin(), c1.admin())

	followerOnly := func(what string, f func()) {
		t.Helper()
		before, deliveries := agentChanges(agent), bRT.changes.Load()
		f()
		if d := agentChanges(agent) - before; d != 0 {
			t.Fatalf("%s: the follower made %d mutating calls at the agent", what, d)
		}
		if d := bRT.changes.Load() - deliveries; d != 0 {
			t.Fatalf("%s: the follower made %d mutating requests to the instances", what, d)
		}
	}

	// The follower reconciles first: no slots — waiting for registration.
	a.cycle(t.Context())
	followerOnly("first reconciliation of the follower", func() {
		b.cycle(t.Context())
		b.acc.step(t.Context())
	})
	rb := b.Report()
	if rb.Accounts.Leader {
		t.Fatal("b must be the follower")
	}
	if tr := findTunnel(rb, "egress-0/vpn-1"); tr.Account.State != AccountPendingRegistration {
		t.Fatalf("before registration at the follower: %+v", tr.Account)
	}

	// The leader registers and delivers parameters.
	a.acc.step(t.Context())
	for _, c := range []*copyApp{c0, c1} {
		waitUntil(t, c.name+": parameters at the instance", func() bool { return c.managedStatus(t).State == managed.StateReady })
	}

	// The follower — only a poll of the instances (its own reconciliation is
	// not due yet): the instances' /status changed — the slots are re-read
	// from the agent, the state is the same as at the leader.
	followerOnly("follower polls the instances", func() {
		b.cycle(t.Context())
		b.acc.refresh(t.Context())
	})
	a.cycle(t.Context())
	ra, rb := a.Report(), b.Report()
	for _, id := range []string{"egress-0/vpn-1", "egress-1/vpn-1"} {
		ta, tb := findTunnel(ra, id).Account, findTunnel(rb, id).Account
		if ta.State != AccountActive {
			t.Fatalf("%s at the leader: %+v", id, ta)
		}
		if tb.State != AccountActive || tb.Registered == nil || !*tb.Registered || !tb.Delivered {
			t.Fatalf("%s at the follower after polling the instances: %+v (leader: %s)", id, tb, ta.State)
		}
	}

	// The egress-1 pod is recreated: a new key. The follower sees waiting, the
	// leader replaces the key — the follower converges again within a poll of
	// the instances.
	c1.stop()
	n1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin})
	for _, x := range []*testCtl{a, b} {
		writeConfig(t, x.path, ctlConfigText(agent, 2, c0.admin(), n1.admin())+"replicas: {dns: egress-controller-headless, port: 9090}\n")
		x.reloadOnce()
	}
	followerOnly("follower after the pod was recreated", func() {
		b.cycle(t.Context())
		b.acc.refresh(t.Context())
	})
	if tr := findTunnel(b.Report(), "egress-1/vpn-1"); tr.Account.State != AccountPendingRegistration {
		t.Fatalf("the new key is not registered yet, at the follower: %+v", tr.Account)
	}
	a.cycle(t.Context())
	a.acc.step(t.Context())
	waitUntil(t, "parameters at the new pod", func() bool {
		ms := n1.managedStatus(t)
		return ms.State == managed.StateReady
	})
	followerOnly("follower after the key was replaced", func() {
		b.cycle(t.Context())
		b.acc.refresh(t.Context())
	})
	if tr := findTunnel(b.Report(), "egress-1/vpn-1"); tr.Account.State != AccountActive {
		t.Fatalf("after the leader replaced the key, at the follower: %+v", tr.Account)
	}

	// Steady state: tunnels healthy, reconciliations of both give the same.
	waitUntil(t, "tunnels healthy", func() bool {
		for _, c := range []*copyApp{c0, n1} {
			if c.status(t)["upstreams"].([]any)[0].(map[string]any)["state"] != "healthy" {
				return false
			}
		}
		return true
	})
	a.round(t)
	followerOnly("follower reconciliation in the steady state", func() { b.round(t) })
	ra, rb = a.Report(), b.Report()
	if ra.Verdict != rb.Verdict || ra.Verdict != VerdictOK {
		t.Fatalf("verdict: leader %s (%s), follower %s (%s)", ra.Verdict, ra.Reason, rb.Verdict, rb.Reason)
	}
	if ia, ib := strings.Join(issuesView(ra), "\n"), strings.Join(issuesView(rb), "\n"); ia != ib {
		t.Fatalf("issues[] differ:\nleader:\n%s\nfollower:\n%s", ia, ib)
	}
	va, vb := accountView(ra), accountView(rb)
	for k, v := range va {
		if vb[k] != v {
			t.Errorf("%s: leader %s, follower %s", k, v, vb[k])
		}
	}
	if len(va) != len(vb) {
		t.Errorf("entries: leader %d, follower %d", len(va), len(vb))
	}
}

// TestAccountsFollowerClearsStaleErrors — a controller replica that was the
// leader becomes a follower: the errors of its mutating calls are no longer
// shown (the leader makes and sees them).
func TestAccountsFollowerClearsStaleErrors(t *testing.T) {
	e := newEnv(t, 1)
	e.agent.SetPutError(client.CodeSlotLimit)
	rep := e.tc.round(t)
	if tr := findTunnel(rep, "egress-0/vpn-1"); !strings.Contains(tr.Account.LastError, "slot_limit") {
		t.Fatalf("registration error at the leader: %+v", tr.Account)
	}
	e.agent.SetPutError("")
	// The leader role went to another replica (replica DNS: another replica with a lower address answers).
	other := e.tc.serve(t)
	host, port, _ := net.SplitHostPort(other.Listener.Addr().String())
	e.tc.tune(func(c *Config) { c.Replicas = Replicas{DNS: "egress-controller-headless", Port: atoiT(t, port)} })
	e.tc.opt.Resolver = &fakeResolver{ips: []string{host, "200.0.0.1"}}
	e.tc.opt.SelfIPs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("200.0.0.1")} }
	puts := e.agent.Calls("PUT")
	rep = e.tc.round(t)
	if rep.Accounts.Leader {
		t.Fatalf("the replica must become a follower: %+v", rep.Accounts)
	}
	if e.agent.Calls("PUT") != puts {
		t.Fatal("the follower made a PUT")
	}
	tr := findTunnel(rep, "egress-0/vpn-1")
	if tr.Account.LastError != "" || hasIssue(rep, IssueAccountError) != nil {
		t.Fatalf("stale error at the follower: %+v / %v", tr.Account, issuesView(rep))
	}
}

func atoiT(t *testing.T, s string) int {
	t.Helper()
	var n int
	if _, err := fmt.Sscan(s, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestAccountsAgentCertAppears — the secret with the client certificate does
// not exist yet: an agent client error, backoff. The files appeared — an
// attempt at once (the backoff belonged to another situation), the previous
// error is cleared.
func TestAccountsAgentCertAppears(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	probe := probePort(t)
	c := startCopy(t, "egress-0", probe, copyOpts{pin: agent.ServerInfo().PublicKey})
	dir := t.TempDir()
	cert, key, ca := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt")
	cfg := realTimePoll(staticConfig(1, c.admin())) + fmt.Sprintf(`accounts:
  cluster: cluster-a
  instance_prefix: egress
  tls: {cert_file: %q, key_file: %q, ca_file: %q}
  servers:
    - {upstream: vpn-1, agent: %q}
`, cert, key, ca, agent.URL())
	tc := newCtlOpts(t, cfg, Options{}).realTime()
	rep := tc.round(t)
	ag := findUpstream(rep, "vpn-1").Agent
	// The error comes from the peers client library as is; it names the CA file.
	if ag.Reachable || !strings.Contains(ag.LastError, "ca.crt") {
		t.Fatalf("without a certificate: %+v", ag)
	}
	for dst, src := range map[string]string{cert: agent.CertFile, key: agent.KeyFile, ca: agent.CAFile} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		writeConfig(t, dst, string(data))
	}
	// The clock is not moved: the backoff is still in effect, but the situation is different.
	rep = tc.round(t)
	ag = findUpstream(rep, "vpn-1").Agent
	if !ag.Reachable || ag.LastError != "" || ag.LastErrorAt != nil {
		t.Fatalf("the certificate appeared, but the agent still has an error: %+v", ag)
	}
	if agent.Calls("PUT") != 1 {
		t.Fatalf("registration right after the certificate appeared: PUT %d", agent.Calls("PUT"))
	}
}

// badObfuscation — server parameters the instance rejects with two
// validation errors at once (400 bad_request, a two-line text).
func badObfuscation(s *client.ServerInfo) {
	s.Obfuscation["Table"] = "off"
	s.Obfuscation["PostUp"] = "true"
}

func deliverErrors(tc *testCtl) float64 {
	return testutil.ToFloat64(tc.acc.m.ops.WithLabelValues("vpn-1", accOpDeliver, "error"))
}

// TestAccountsBackoffFollowsSituation — the backoff is bound to the
// situation: after a series of refusals by the instance (400) the pod is
// recreated (a new key, a new address) — the new key is registered in the
// same reconciliation, not after the accumulated backoff. After the
// connection to the agent is restored — an attempt at once too.
//
// Before the fix the registration of the new key was held by a pause from the
// previous delivery errors (~2.5 min in production instead of the
// reconciliation interval).
func TestAccountsBackoffFollowsSituation(t *testing.T) {
	e := newEnv(t, 1)
	e.agent.SetServer(badObfuscation)
	e.tc.round(t) // registration, delivery — 400
	for _, step := range []time.Duration{31 * time.Second, 61 * time.Second} {
		e.tc.clk.Add(step)
		e.tc.round(t)
	}
	if n := deliverErrors(e.tc); n != 3 {
		t.Fatalf("%v refusals by the instance, expected 3", n)
	}
	e.tc.acc.mu.Lock()
	backoff := e.tc.acc.slots["vpn-1/egress-0"].backoff
	e.tc.acc.mu.Unlock()
	if backoff != time.Minute { // 30s, 1m, then retry_max (1m)
		t.Fatalf("backoff after three refusals %s, expected 1 min", backoff)
	}
	// The same situation — wait.
	e.tc.round(t)
	if n := deliverErrors(e.tc); n != 3 {
		t.Fatal("the same delivery retried without backoff")
	}

	// The pod is recreated: a new key, a new address. The clock does not move.
	e.copies[0].stop()
	nc := startCopy(t, "egress-0", e.probe, copyOpts{pin: e.agent.ServerInfo().PublicKey, stateDir: t.TempDir()})
	writeConfig(t, e.tc.path, ctlConfigText(e.agent, 1, nc.admin()))
	e.tc.reloadOnce()
	puts := e.agent.Calls("PUT")
	e.tc.round(t)
	if e.agent.Calls("PUT") != puts+1 || e.agent.Places()["cluster-a/egress-0"].PublicKey != nc.managedStatus(t).PublicKey {
		t.Fatalf("the new key was not registered at once: PUT %d→%d", puts, e.agent.Calls("PUT"))
	}
	if n := deliverErrors(e.tc); n != 4 {
		t.Fatalf("delivery to the new pod: %v refusals, expected 4", n)
	}
	// Accumulate the backoff again (30 s → 1 min → 2 min).
	for _, step := range []time.Duration{31 * time.Second, 61 * time.Second} {
		e.tc.clk.Add(step)
		e.tc.round(t)
	}
	if n := deliverErrors(e.tc); n != 6 {
		t.Fatalf("%v refusals, expected 6", n)
	}
	// The agent disappeared and came back: we do not wait for the slot's backoff (2 min).
	e.agent.SetDown(true)
	e.tc.round(t)
	e.agent.SetDown(false)
	e.tc.clk.Add(31 * time.Second) // the agent's backoff is 30 s; the slot's backoff has not expired yet
	e.tc.round(t)
	if n := deliverErrors(e.tc); n != 7 {
		t.Fatalf("no delivery after the connection to the agent was restored: %v refusals, expected 7", n)
	}
}

// TestAccountsMultilineErrors — the instance returns all validation errors at
// once (separated by newlines): summary texts show one line (the first error
// and "… and N more"), the tunnel's last_error shows the whole text joined
// with "; ".
func TestAccountsMultilineErrors(t *testing.T) {
	e := newEnv(t, 1)
	e.agent.SetServer(badObfuscation)
	e.tc.round(t)
	rep := e.tc.round(t)
	// The validation texts are the instance's own (in its language): take
	// them from its full last_rejected_error, one error per line, ordered by
	// parameter name.
	ms := e.copies[0].managedStatus(t)
	lines := strings.Split(ms.LastRejectedError, "\n")
	if len(lines) < 2 || !strings.Contains(lines[0], `"PostUp"`) || !strings.Contains(lines[1], `"Table"`) {
		t.Fatalf("instance last_rejected_error (full text, ordered by name): %q", ms.LastRejectedError)
	}
	first, second := lines[0], lines[1]
	more := strings.TrimPrefix(oneline.SummaryIn(rep.Lang(), "a\nb"), "a") // " … and 1 more" in the summary language

	is := hasIssue(rep, IssueAccountRejected)
	if is == nil || !strings.Contains(is.Text, `"PostUp"`) || !strings.Contains(is.Text, more) || strings.Contains(is.Text, `"Table"`) {
		t.Fatalf("account_rejected: %+v", is)
	}
	ae := hasIssue(rep, IssueAccountError)
	if ae == nil || !strings.Contains(ae.Text, more+" (retrying with backoff)") {
		t.Fatalf("account_error: %+v", ae)
	}
	tr := findTunnel(rep, "egress-0/vpn-1")
	if !strings.Contains(tr.Account.LastError, `"PostUp"`) || !strings.Contains(tr.Account.LastError, "; ") ||
		!strings.Contains(tr.Account.LastError, `"Table"`) {
		t.Fatalf("tunnel last_error — the whole text joined with \"; \": %q", tr.Account.LastError)
	}
	if !strings.Contains(tr.Account.StatusText, more) {
		t.Fatalf("status_text: %q", tr.Account.StatusText)
	}
	check := func(where, s string) {
		t.Helper()
		if strings.ContainsAny(s, "\r\n") {
			t.Errorf("%s is multi-line: %q", where, s)
		}
	}
	for _, is := range rep.Issues {
		check("issues[] "+is.Kind, is.Text)
	}
	for _, p := range append(append([]string{rep.Reason}, rep.Problems...), rep.Notes...) {
		check("problems/notes/reason", p)
	}
	for _, tr := range rep.Tunnels {
		check(tr.ID+" status_text", tr.StatusText)
		check(tr.ID+" problem", tr.Problem)
		check(tr.ID+" last_error", tr.LastError)
		if tr.Account != nil {
			check(tr.ID+" account.status_text", tr.Account.StatusText)
			check(tr.ID+" account.last_error", tr.Account.LastError)
		}
	}
	for _, u := range rep.Upstreams {
		check(u.Name+" status_text", u.StatusText)
		check(u.Name+" last_error", u.LastError)
	}
	for _, in := range rep.Instances {
		check(in.Name+" status_text", in.StatusText)
	}
	for _, line := range strings.Split(RenderText(rep), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "server.obfuscation") {
			t.Errorf("text view: continuation of a multi-line text on its own line: %q", line)
		}
	}
	// At the instance: state_text and the waiting reason are one line,
	// last_rejected_error is the full text (checked above).
	check("instance state_text", ms.StateText)
	if strings.Contains(first, second) {
		t.Fatalf("lines must differ: %q", ms.LastRejectedError)
	}
	vpn1 := e.copies[0].status(t)["upstreams"].([]any)[0].(map[string]any)
	check("instance problem", vpn1["problem"].(string))

	// The refusal travels with its code: a Russian report renders the
	// instance's text in Russian.
	if ms.LastRejectedErrorCode == "" {
		t.Fatalf("last_rejected_error without a code: %+v", ms)
	}
	ruText := oneline.SummaryIn(i18n.RU, i18n.Decode(ms.LastRejectedErrorCode, ms.LastRejectedErrorParams, "").In(i18n.RU))
	ru := e.tc.ReportIn(i18n.RU)
	if is := hasIssue(ru, IssueAccountRejected); is == nil || !strings.Contains(is.Text, ruText) || ruText == oneline.SummaryIn(i18n.EN, ms.LastRejectedError) {
		t.Fatalf("account_rejected in Russian: %+v, want %q", is, ruText)
	}
}
