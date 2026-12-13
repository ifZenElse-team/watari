package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// TestAgentRefusalKinds — the errors a client can get from an agent, sorted
// into "the address is not admitted", "the key is not registered" and
// "unreachable" (no refusal).
func TestAgentRefusalKinds(t *testing.T) {
	dial := &url.Error{Op: "Get", URL: "https://vpn-1.example.com:7443/v1/peers",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"403 unauthenticated", &client.Error{Status: 403, Code: client.CodeUnauthenticated}, refusalKey},
		{"403 forbidden_source", &client.Error{Status: 403, Code: client.CodeForbiddenSource}, refusalSource},
		{"another agent error", &client.Error{Status: 503, Code: client.CodeServerUnavailable}, ""},
		{"closed before TLS", &url.Error{Op: "Get", Err: io.EOF}, refusalSource},
		{"reset before TLS", &url.Error{Op: "Get", Err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}}, refusalSource},
		{"certificate alert", &url.Error{Op: "Get", Err: &net.OpError{Op: "remote error", Err: errors.New("tls: bad certificate")}}, refusalKey},
		{"other alert", &url.Error{Op: "Get", Err: &net.OpError{Op: "remote error", Err: errors.New("tls: protocol version not supported")}}, ""},
		{"connection refused", dial, ""},
		{"timeout", fmt.Errorf("list: %w", context.DeadlineExceeded), ""},
		{"nil", nil, ""},
	} {
		if got := agentRefusal(c.err, false); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// TestRegisterSlots — the slot limit this egress suggests: room for a
// doubling of the count and for a mode switch (count + eligible nodes),
// 2 × count while the nodes are unknown, never below 4, rounded up to a
// multiple of 4, at most what the agent accepts; the command carries it,
// and leaves it out when it is 0.
func TestRegisterSlots(t *testing.T) {
	fixed := func(n int) Config { return Config{Scaling: &Scaling{Mode: ScaleFixed, Count: n}} }
	for _, c := range []struct {
		cfg   Config
		nodes int
		known bool
		want  int
	}{
		{fixed(1), 0, false, 4},  // the live case: count 1 gave -max-slots 1
		{fixed(2), 0, false, 4},  // and count 2 gave 2
		{fixed(2), 3, true, 8},   // max(4, 2+3) = 5 → 8
		{fixed(2), 2, true, 4},   // max(4, 4)
		{fixed(3), 0, false, 8},  // 6 → 8
		{fixed(3), 4, true, 8},   // max(6, 7) → 8
		{fixed(5), 30, true, 36}, // 35 → 36
		{Config{ExpectedInstances: 2}, 5, false, 4},
		{Config{ExpectedInstances: 3, Scaling: &Scaling{Mode: ScaleDaemonSet}}, 3, true, 8}, // daemonset: n = the nodes, 2n
		{fixed(64), 400, true, 250},
		{fixed(200), 0, false, 250},
	} {
		if got := RegisterSlots(&c.cfg, c.nodes, c.known); got != c.want {
			t.Errorf("%+v %d, %d nodes (known %v): %d, want %d", c.cfg.Scaling, c.cfg.ExpectedInstances, c.nodes, c.known, got, c.want)
		}
	}
	// Held: only raised while the object lives; back only when the spec
	// shrank a lot (a quarter or less).
	for _, c := range []struct{ prev, now, want int }{
		{0, 4, 4}, {4, 8, 8}, {8, 4, 8}, {8, 8, 8}, {20, 8, 20}, {20, 4, 4}, {16, 4, 4}, {250, 4, 4}, {36, 12, 36},
	} {
		if got := StableRegisterSlots(c.prev, c.now); got != c.want {
			t.Errorf("StableRegisterSlots(%d, %d) = %d, want %d", c.prev, c.now, got, c.want)
		}
	}
	if got := RegisterCommand("sha256:x", "egress-nl-3fa9c1", 7); got != "bannin client add -name egress-nl-3fa9c1 -key sha256:x -cluster egress-nl-3fa9c1 -max-slots 7 -source <address>" {
		t.Fatalf("with a limit: %q", got)
	}
	if got := RegisterCommand("", "c", 0); got != "bannin client add -name c -key sha256:… -cluster c -source <address>" {
		t.Fatalf("without: %q", got)
	}
}

// refusalEnv — a controller with one instance whose only upstream (vpn-1,
// managed key) waits for its slot, and a fake agent; no tunnel is healthy.
// The cluster has held slots at the agent before (servers[].held: a working
// object), so a refusal is a failure; see newRefusalEnv for one that has
// not.
func refusalEnv(t *testing.T, agentURL func(*peerstest.Agent) string, healthyFile bool) (*testCtl, *peerstest.Agent) {
	t.Helper()
	return newRefusalEnv(t, agentURL, healthyFile, true)
}

// newRefusalEnv is refusalEnv; held: the cluster has held slots at the
// agent (servers[].held).
func newRefusalEnv(t *testing.T, agentURL func(*peerstest.Agent) string, healthyFile, held bool) (*testCtl, *peerstest.Agent) {
	t.Helper()
	tc, agent, _ := newRefusalEnvFake(t, agentURL, healthyFile, held)
	return tc, agent
}

// newRefusalEnvFake is newRefusalEnv that also returns the instance.
func newRefusalEnvFake(t *testing.T, agentURL func(*peerstest.Agent) string, healthyFile, held bool, opts ...Options) (*testCtl, *peerstest.Agent, *fakeInstance) {
	t.Helper()
	agent := peerstest.New(t)
	ups := map[string]bool{"vpn-1": false}
	if healthyFile {
		ups["vpn-2"] = true
	}
	f := newFake(t, "egress-0", "v1", ups)
	_, pub := peerstest.GenKey(t)
	waiting := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	f.setPatch(func(m map[string]any) {
		for _, u := range m["upstreams"].([]any) {
			if u := u.(map[string]any); u["name"] == "vpn-1" {
				u["key_source"] = "managed"
				u["managed"] = map[string]any{"public_key": pub, "state": "waiting", "waiting_since": waiting}
			}
		}
	})
	cfg := ctlConfigText(agent, 1, f.addr())
	if held {
		cfg = strings.Replace(cfg, "agent: "+strconv.Quote(agent.URL())+"}", "agent: "+strconv.Quote(agent.URL())+", held: true}", 1)
	}
	if agentURL != nil {
		cfg = strings.Replace(cfg, agent.URL(), agentURL(agent), 1)
	}
	o := Options{}
	if len(opts) > 0 {
		o = opts[0]
	}
	return newCtlOpts(t, cfg, o).realTime(), agent, f
}

// retry — the next round after the backoff of a failed attempt.
func (tc *testCtl) retry(t *testing.T) Report {
	t.Helper()
	tc.clk.Add(10 * time.Minute)
	return tc.round(t)
}

// retryConfirmed — two retries: a failure of another kind than the one
// reported changes the report on its second consecutive attempt
// (settleRefusal).
func (tc *testCtl) retryConfirmed(t *testing.T) Report {
	t.Helper()
	tc.retry(t)
	return tc.retry(t)
}

// TestAgentNotRegisteredHeadline — an agent of a working object (the
// cluster held slots there) that no longer lets the cluster in: the report
// says so first (not "no healthy tunnel"), names which of the refusals it
// is, and gives the command with the controller's identity (its
// certificate is issued by a CA and has a URI SAN: -uri) and cluster.
func TestAgentNotRegisteredHeadline(t *testing.T) {
	tc, agent := refusalEnv(t, nil, false)

	// The address is admitted, the key is not registered: the handshake is
	// rejected.
	agent.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
	rep := tc.round(t)
	cmd := "bannin client add -name cluster-a -uri " + peerstest.ClientURI + " -cluster cluster-a -max-slots 4 -source <address>"
	if rep.Accounts.ClientIdentityKind != IdentityURI || rep.Accounts.ClientIdentity != peerstest.ClientURI || rep.Accounts.RegisterCommand != cmd {
		t.Fatalf("register_command %q, want %q", rep.Accounts.RegisterCommand, cmd)
	}
	wantHead := func(rep Report, kind, refused, text string) {
		t.Helper()
		if len(rep.Issues) == 0 || rep.Issues[0].Kind != kind || rep.Issues[0].Severity != SeverityCritical {
			t.Fatalf("first issue: %+v", rep.Issues)
		}
		if rep.Verdict != VerdictCritical || rep.Reason != rep.Issues[0].Text {
			t.Fatalf("verdict %s %q", rep.Verdict, rep.Reason)
		}
		if !strings.Contains(rep.Issues[0].Text, text) || !strings.Contains(rep.Issues[0].Text, cmd) ||
			!strings.Contains(rep.Issues[0].Text, "the controller cannot know it") {
			t.Fatalf("text %q", rep.Issues[0].Text)
		}
		if hasIssue(rep, IssueNoHealthyTunnels) == nil || hasIssue(rep, IssueAgentUnreachable) != nil {
			t.Fatalf("issues: %+v", rep.Issues)
		}
		if ag := findUpstream(rep, "vpn-1").Agent; ag.Refused != refused || ag.Reachable {
			t.Fatalf("agent: refused %q reachable %v", ag.Refused, ag.Reachable)
		}
	}
	wantHead(rep, IssueNotRegisteredAtAgent, refusalKey, "vpn-1: not registered at the bannin agent "+agent.URL()+
		": it does not accept this cluster's certificate ("+peerstest.ClientURI+"). On the VPN server, as root, run: ")
	if strings.Contains(rep.Issues[0].Text, "-key") || strings.Contains(rep.Issues[0].Text, rep.Accounts.ClientKeyFingerprint) {
		t.Fatalf("the text suggests the key in CA mode: %q", rep.Issues[0].Text)
	}
	if ta := rep.Tunnels[0].Account; ta == nil || !strings.Contains(ta.StatusText, "does not accept this cluster's certificate") {
		t.Fatalf("tunnel account: %+v", rep.Tunnels)
	}

	// The address is not admitted: the connection is closed before TLS.
	agent.SetClientMode(peerstest.ModeCA)
	agent.RefuseSource(true)
	agent.DropConnections()
	rep = tc.retryConfirmed(t)
	wantHead(rep, IssueSourceNotAdmitted, refusalSource, "vpn-1: the bannin agent "+agent.URL()+" does not admit the address this cluster connects from")

	// The same in Russian.
	ru := tc.ReportIn(i18n.RU)
	if !strings.Contains(ru.Issues[0].Text, cmd) || ru.Issues[0].Kind != IssueSourceNotAdmitted {
		t.Fatalf("ru: %+v", ru.Issues[0])
	}

	// Registered: the refusal is gone.
	agent.RefuseSource(false)
	rep = tc.retry(t)
	if hasIssue(rep, IssueSourceNotAdmitted) != nil || hasIssue(rep, IssueNotRegisteredAtAgent) != nil ||
		findUpstream(rep, "vpn-1").Agent.Refused != "" || !findUpstream(rep, "vpn-1").Agent.Reachable {
		t.Fatalf("after registration: %+v", rep.Issues)
	}

	// The agent's own answers: 403 forbidden_source (a registered key from
	// an address that is not its own) and 403 unauthenticated.
	agent.RequireJoin("x", client.CodeForbiddenSource)
	agent.DropConnections()
	wantHead(tc.retry(t), IssueSourceNotAdmitted, refusalSource, "does not admit the address")
	agent.RequireJoin("x", client.CodeUnauthenticated)
	wantHead(tc.retryConfirmed(t), IssueNotRegisteredAtAgent, refusalKey, "not registered at the bannin agent")
}

// TestAgentUnreachableWhileWaiting — an agent nobody answers at, while the
// instances wait for their slots: the third cause, at the head of the report
// with what to check; no refusal.
func TestAgentUnreachableWhileWaiting(t *testing.T) {
	dead := "https://" + deadAddr(t)
	tc, _ := refusalEnv(t, func(*peerstest.Agent) string { return dead }, false)
	rep := tc.round(t)
	if len(rep.Issues) == 0 || rep.Issues[0].Kind != IssueAgentUnreachable || rep.Issues[0].Severity != SeverityCritical {
		t.Fatalf("issues: %+v", rep.Issues)
	}
	if !strings.Contains(rep.Issues[0].Text, "The instances wait for their slots on this server") ||
		strings.Contains(rep.Issues[0].Text, "tunnels keep working") || findUpstream(rep, "vpn-1").Agent.Refused != "" {
		t.Fatalf("text %q", rep.Issues[0].Text)
	}
}

// TestAgentRefusalWithHealthyTunnels — with a healthy tunnel elsewhere the
// refusal is not the cause of an outage: degraded, and an unreachable agent
// stays a note.
func TestAgentRefusalWithHealthyTunnels(t *testing.T) {
	tc, agent := refusalEnv(t, nil, true)
	agent.RefuseSource(true)
	rep := tc.round(t)
	is := hasIssue(rep, IssueSourceNotAdmitted)
	if is == nil || is.Severity != SeverityDegraded || hasIssue(rep, IssueNoHealthyTunnels) != nil {
		t.Fatalf("issues: %+v", rep.Issues)
	}

	dead := "https://" + deadAddr(t)
	tc, _ = refusalEnv(t, func(*peerstest.Agent) string { return dead }, true)
	rep = tc.round(t)
	if is := hasIssue(rep, IssueAgentUnreachable); is == nil || is.Severity != SeverityNote || !strings.Contains(is.Text, "tunnels keep working") {
		t.Fatalf("issues: %+v", rep.Issues)
	}
}
