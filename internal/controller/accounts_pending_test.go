package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
)

// TestAccountPendingCountsFromAcceptance — the time a person had not yet
// registered the cluster is not account_pending (#35): while the agent
// refuses the cluster the wait is that refusal's; the round in which the
// agent begins to let the controller in (and the slot is registered) has
// no warning, though the instance has been waiting for a long time; the
// pending_grace counts from that moment, and the text gives that age.
func TestAccountPendingCountsFromAcceptance(t *testing.T) {
	tc, agent := newRefusalEnv(t, nil, false, false)
	agent.RefuseSource(true)
	rep := tc.round(t)
	for range 3 { // half an hour of waiting for a person
		if hasIssue(rep, IssueAccountPending) != nil || hasIssue(rep, IssueAwaitingRegistration) == nil {
			t.Fatalf("while refused: %v", issuesView(rep))
		}
		rep = tc.retry(t)
	}
	agent.RefuseSource(false)
	agent.DropConnections()
	rep = tc.retry(t)
	if !findUpstream(rep, "vpn-1").Agent.Reachable || len(agent.Places()) == 0 {
		t.Fatalf("not registered: %v", issuesView(rep))
	}
	if is := hasIssue(rep, IssueAccountPending); is != nil {
		t.Fatalf("a warning in the round of the registration: %+v", is)
	}
	// The instance still has no parameters (the fake keeps waiting): after
	// pending_grace from the acceptance it is a warning, with that age.
	tc.clk.Add(time.Minute)
	if rep = tc.round(t); hasIssue(rep, IssueAccountPending) != nil {
		t.Fatalf("within pending_grace of the acceptance: %v", issuesView(rep))
	}
	tc.clk.Add(2 * time.Minute)
	rep = tc.round(t)
	is := hasIssue(rep, IssueAccountPending)
	if is == nil {
		t.Fatalf("no account_pending after pending_grace: %v", issuesView(rep))
	}
	if !strings.Contains(is.Text, "egress-0 (3m") {
		t.Fatalf("the age counts from the acceptance: %q", is.Text)
	}
}

// TestAccountPendingAfterSlotRefusal — a slot the agent refused for a cause
// of its own (here: the slot limit) is that refusal's while it lasts; once
// the agent stops refusing, pending_grace counts from the last refusal.
func TestAccountPendingAfterSlotRefusal(t *testing.T) {
	tc, agent := newRefusalEnv(t, nil, false, false)
	agent.SetPutError(client.CodeSlotLimit)
	rep := tc.round(t)
	for range 2 {
		if hasIssue(rep, IssueAccountPending) != nil || hasIssue(rep, IssueAgentSlotLimit) == nil {
			t.Fatalf("while the slot is refused: %v", issuesView(rep))
		}
		rep = tc.retry(t)
	}
	agent.SetPutError("")
	rep = tc.retry(t)
	if hasIssue(rep, IssueAccountPending) != nil || hasIssue(rep, IssueAgentSlotLimit) != nil {
		t.Fatalf("the round the refusal ended: %v", issuesView(rep))
	}
}
