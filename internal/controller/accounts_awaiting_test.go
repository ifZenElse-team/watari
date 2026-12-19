package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// TestAwaitingRegistration — an agent at which the cluster has never held
// a slot (a new object, a server just added) refuses it: that is the
// registration not made yet, not a failure (#32). While no tunnel is
// healthy it heads the report as unknown (not critical: no alert), with a
// text that says what is awaited, the command and where the address is
// found; with a healthy tunnel elsewhere it is a note. Once the cluster has
// held a slot there, a refusal is a failure again (critical, as before).
func TestAwaitingRegistration(t *testing.T) {
	tc, agent := newRefusalEnv(t, nil, false, false)
	agent.RefuseSource(true)
	rep := tc.round(t)
	if len(rep.Issues) == 0 || rep.Issues[0].Kind != IssueAwaitingRegistration || rep.Issues[0].Severity != SeverityUnknown ||
		rep.Verdict != VerdictUnknown || rep.Reason != rep.Issues[0].Text {
		t.Fatalf("verdict %s, issues %v", rep.Verdict, issuesView(rep))
	}
	text := rep.Issues[0].Text
	for _, want := range []string{"vpn-1: waiting for this cluster to be registered at the bannin agent " + agent.URL(),
		"does not admit the address this cluster connects from yet", "never held a slot there",
		"bannin client add -name cluster-a -uri " + peerstest.ClientURI, "bannin rejected", "rejected: source address not allowed"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q: %q", want, text)
		}
	}
	if hasIssue(rep, IssueSourceNotAdmitted) != nil || hasIssue(rep, IssueNotRegisteredAtAgent) != nil ||
		findUpstream(rep, "vpn-1").Agent.Refused != refusalSource {
		t.Fatalf("issues %v", issuesView(rep))
	}
	ru := tc.ReportIn(i18n.RU)
	if ru.Issues[0].Kind != IssueAwaitingRegistration || !strings.Contains(ru.Issues[0].Text, "bannin rejected") {
		t.Fatalf("ru: %+v", ru.Issues[0])
	}

	// The key (here: the certificate) is not accepted: the same state.
	agent.RefuseSource(false)
	agent.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
	agent.DropConnections()
	rep = tc.retryConfirmed(t)
	if rep.Issues[0].Kind != IssueAwaitingRegistration || rep.Verdict != VerdictUnknown ||
		!strings.Contains(rep.Issues[0].Text, "does not accept this cluster's certificate "+peerstest.ClientURI+" yet") {
		t.Fatalf("key: %v", issuesView(rep))
	}

	// Registered: a slot is taken; a refusal from now on is a failure.
	agent.SetClientMode(peerstest.ModeCA)
	agent.DropConnections()
	tc.retry(t)
	if len(agent.Places()) == 0 {
		t.Fatal("no slot after the registration")
	}
	agent.RefuseSource(true)
	agent.DropConnections()
	rep = tc.retry(t)
	if is := hasIssue(rep, IssueSourceNotAdmitted); is == nil || hasIssue(rep, IssueAwaitingRegistration) != nil {
		t.Fatalf("after a slot was held: %v", issuesView(rep))
	}
}

// TestAwaitingRegistrationWithHealthyTunnels — a server added to a working
// object (another tunnel is healthy) whose agent does not know the cluster
// yet: a note, the verdict is not touched by it.
func TestAwaitingRegistrationWithHealthyTunnels(t *testing.T) {
	tc, agent := newRefusalEnv(t, nil, true, false)
	agent.RefuseSource(true)
	rep := tc.round(t)
	is := hasIssue(rep, IssueAwaitingRegistration)
	if is == nil || is.Severity != SeverityNote || hasIssue(rep, IssueSourceNotAdmitted) != nil {
		t.Fatalf("issues: %v", issuesView(rep))
	}
	// The server is being introduced (#34): its being down is not a
	// problem while the registration is awaited, and no planned change runs
	// against a deadline for it.
	if rep.Verdict != VerdictOK || hasIssue(rep, IssueUpstreamDown) != nil || !findUpstream(rep, "vpn-1").Introducing ||
		hasIssue(rep, IssuePlannedChange) != nil {
		t.Fatalf("verdict %s, issues: %v", rep.Verdict, issuesView(rep))
	}
	tc.clk.Add(time.Hour)
	if rep = tc.round(t); rep.Verdict != VerdictOK || hasIssue(rep, IssueUpstreamDown) != nil {
		t.Fatalf("an hour later: %s %v", rep.Verdict, issuesView(rep))
	}
}

// TestAwaitingRegistrationOutageAfterHealthy — a working egress (vpn-2
// healthy) with a server being added whose agent awaits the registration
// (vpn-1): when vpn-2 goes down, that is an outage — critical
// no_healthy_tunnels, the alert's verdict — not "awaiting registration"
// (unknown), which is only a first start's state (#101). A controller that
// restarts during that outage says the same (the instance says vpn-2 has
// worked).
func TestAwaitingRegistrationOutageAfterHealthy(t *testing.T) {
	tc, agent, f := newRefusalEnvFake(t, nil, true, false)
	agent.RefuseSource(true)
	if rep := tc.round(t); rep.Verdict != VerdictOK {
		t.Fatalf("verdict %s, issues: %v", rep.Verdict, issuesView(rep))
	}
	f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	check := func(rep Report) {
		t.Helper()
		if rep.Verdict != VerdictCritical || len(rep.Issues) == 0 || rep.Issues[0].Kind != IssueNoHealthyTunnels {
			t.Fatalf("verdict %s %q, issues: %v", rep.Verdict, rep.Reason, issuesView(rep))
		}
		if is := hasIssue(rep, IssueAwaitingRegistration); is == nil || is.Severity != SeverityNote {
			t.Fatalf("awaiting_registration: %v", issuesView(rep))
		}
	}
	check(tc.round(t))
	tc.clk.Add(time.Hour)
	check(tc.round(t))

	// A controller started during the outage: healthySeen is false, the
	// instance's last successful probe of vpn-2 says the egress has worked.
	tc.mu.Lock()
	tc.healthySeen, tc.okSeen = false, false
	tc.mu.Unlock()
	check(tc.round(t))
}
