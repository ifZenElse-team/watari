package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// TestAgentUnreachableSlotsExpire — round 2 of 1.9.0-rc.3: while an agent
// cannot be reached the leases of the slots there are not renewed, and when
// they run out the agent drops the slots and the tunnels die. The
// agent_unreachable issue says when that is (slots_expire_at in /status),
// a note while more than min(lease/4, 6h) is left, degraded after, and
// what happens at the expiry; nothing of it while the agent answers.
func TestAgentUnreachableSlotsExpire(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	rep := e.tc.round(t)
	ag := findUpstream(rep, "vpn-1").Agent
	if ag.SlotsExpireAt != nil || ag.LeaseExpiresAt == nil {
		t.Fatalf("reachable: slots_expire_at %v, lease_expires_at %v", ag.SlotsExpireAt, ag.LeaseExpiresAt)
	}
	exp := *ag.LeaseExpiresAt
	at := exp.UTC().Format("2006-01-02 15:04 UTC")

	e.agent.SetDown(true)
	check := func(before time.Duration, sev, text string) {
		t.Helper()
		e.tc.clk.Add(exp.Add(-before).Sub(e.tc.clk.Now()))
		rep := e.tc.round(t)
		ag := findUpstream(rep, "vpn-1").Agent
		is := hasIssue(rep, IssueAgentUnreachable)
		if ag.Reachable || ag.SlotsExpireAt == nil || !ag.SlotsExpireAt.Equal(exp) || is == nil || is.Severity != sev ||
			!strings.Contains(is.Text, text) || hasIssue(rep, IssueAccountLeaseExpiring) != nil {
			t.Fatalf("%v before the expiry: agent %+v, issues %v", before, ag, issuesView(rep))
		}
		if sev == SeverityDegraded && (rep.Verdict != VerdictDegraded || rep.Issues[0].Kind != IssueAgentUnreachable) {
			t.Fatalf("%v before the expiry: verdict %s, issues %v", before, rep.Verdict, issuesView(rep))
		}
	}
	// The time left is rounded down, never up (round 3: "1d" with 23 h 56 min left).
	check(23*time.Hour+56*time.Minute, SeverityNote,
		"The slots of this cluster there expire in 23h (at "+at+") unless the agent is reached: then the agent deletes them and the tunnels through this server stop.")
	check(6*time.Hour+time.Minute, SeverityNote, "expire in 6h (at "+at+")")
	check(6*time.Hour, SeverityDegraded, "expire in 6h (at "+at+")")
	check(30*time.Minute+50*time.Second, SeverityDegraded, "expire in 30m (at "+at+")")
	check(59*time.Second, SeverityDegraded, "expire in 59s (at "+at+")")
	check(-time.Minute, SeverityDegraded, "The slots of this cluster there expired at "+at+": the agent deletes them at its next lease check")
	ru := hasIssue(e.tc.ReportIn(i18n.RU), IssueAgentUnreachable)
	if ru == nil || !strings.Contains(ru.Text, i18n.T(i18n.RU, "accounts.issue.slots_expired", "at", at)) {
		t.Fatalf("ru: %+v", ru)
	}
}

// TestAgentRefusingSlotsExpire — round 4 of 1.9.0-rc.5: an agent that
// refuses this cluster's address for a day does not renew the slots either;
// the issue said only that the address is not admitted, never that the
// slots expire. It says so now, with slots_expire_at, as for an agent that
// cannot be reached.
func TestAgentRefusingSlotsExpire(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	rep := e.tc.round(t)
	exp := *findUpstream(rep, "vpn-1").Agent.LeaseExpiresAt
	at := exp.UTC().Format("2006-01-02 15:04 UTC")

	e.agent.RefuseSource(true)
	e.agent.DropConnections()
	e.tc.clk.Add(exp.Add(-(23*time.Hour + 30*time.Minute)).Sub(e.tc.clk.Now()))
	rep = e.tc.round(t)
	ag := findUpstream(rep, "vpn-1").Agent
	is := hasIssue(rep, IssueSourceNotAdmitted)
	if ag.Refused != refusalSource || ag.SlotsExpireAt == nil || !ag.SlotsExpireAt.Equal(exp) || is == nil ||
		is.Severity != SeverityDegraded || !strings.Contains(is.Text, "The slots of this cluster there expire in 23h (at "+at+")") {
		t.Fatalf("refused by source: agent %+v, issues %v", ag, issuesView(rep))
	}
	e.tc.clk.Add(exp.Add(time.Minute).Sub(e.tc.clk.Now()))
	rep = e.tc.round(t)
	if is := hasIssue(rep, IssueSourceNotAdmitted); is == nil || !strings.Contains(is.Text, "there expired at "+at) {
		t.Fatalf("after the expiry: %v", issuesView(rep))
	}
}

// slotExpiry: the agent's expires_at, else the last confirmation plus the
// agent's lease (or the default lease of a day); the threshold is a
// quarter of the lease when that is less than 6 h.
func TestSlotExpiryFallback(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	p := client.Peer{ConfirmedAt: t0, ExpiresAt: t0.Add(12 * time.Hour)}
	if exp, lease := slotExpiry(p, serverState{}); !exp.Equal(t0.Add(12*time.Hour)) || lease != 12*time.Hour {
		t.Fatalf("told: %v %v", exp, lease)
	}
	p.ExpiresAt = time.Time{}
	if exp, lease := slotExpiry(p, serverState{}); !exp.Equal(t0.Add(24*time.Hour)) || lease != 24*time.Hour {
		t.Fatalf("not told: %v %v", exp, lease)
	}
	st := serverState{info: &client.ServerInfo{LeaseTTLSeconds: 3600}, lastRenew: t0.Add(time.Minute)}
	if exp, _ := slotExpiry(client.Peer{}, st); !exp.Equal(t0.Add(time.Hour + time.Minute)) {
		t.Fatalf("by the last renewal: %v", exp)
	}
	if exp, _ := slotExpiry(client.Peer{}, serverState{}); !exp.IsZero() {
		t.Fatalf("nothing known: %v", exp)
	}
	if _, sev := slotsExpiryText(i18n.EN, t0.Add(time.Hour), 2*time.Hour, t0); sev != SeverityNote {
		t.Fatalf("a lease of 2h, 1h left: %s (the quarter is 30m)", sev)
	}
	if _, sev := slotsExpiryText(i18n.EN, t0.Add(29*time.Minute), 2*time.Hour, t0); sev != SeverityDegraded {
		t.Fatalf("a lease of 2h, 29m left: %s", sev)
	}
	// Rounded down, never up, in both languages and at every scale.
	for _, c := range []struct {
		left time.Duration
		en   string
	}{
		{47*time.Hour + 59*time.Minute, "expire in 1d 23h "},
		{23*time.Hour + 59*time.Minute + 59*time.Second, "expire in 23h "},
		{time.Hour + 59*time.Minute, "expire in 1h "},
		{59*time.Minute + 59*time.Second, "expire in 59m "},
		{90 * time.Second, "expire in 1m "},
		{1500 * time.Millisecond, "expire in 1s "},
	} {
		text, _ := slotsExpiryText(i18n.EN, t0.Add(c.left), 24*time.Hour, t0)
		if !strings.Contains(text, c.en) {
			t.Errorf("%v left: %q, want %q", c.left, text, c.en)
		}
		ru, _ := slotsExpiryText(i18n.RU, t0.Add(c.left), 24*time.Hour, t0)
		want := i18n.Compact(c.left.Truncate(time.Second)).Localize(i18n.RU)
		if c.left > time.Hour {
			want = i18n.Compact(c.left.Truncate(time.Hour)).Localize(i18n.RU)
		} else if c.left >= time.Minute {
			want = i18n.Compact(c.left.Truncate(time.Minute)).Localize(i18n.RU)
		}
		if !strings.Contains(ru, want) {
			t.Errorf("%v left, ru: %q, want %q", c.left, ru, want)
		}
	}
}
