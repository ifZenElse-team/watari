package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// TestAccountsDecommission — accounts.decommission: the leader releases all
// slots of its cluster (both in use and surplus), does not touch other
// clusters' slots and registers nothing any more; the result is
// accounts.decommissioned.
func TestAccountsDecommission(t *testing.T) {
	e := newEnv(t, 2)
	_, k7 := peerstest.GenKey(t)
	e.agent.AddPlace("cluster-a/egress-7", k7)
	_, kf := peerstest.GenKey(t)
	e.agent.AddPlace("other/egress-0", kf)
	e.tc.round(t)
	for _, c := range e.copies {
		e.waitActive(t, c)
	}
	if n := len(e.agent.Places()); n != 4 {
		t.Fatalf("before decommission %d slots, expected 4", n)
	}
	e.tc.tune(func(c *Config) { c.Accounts.Decommission = true })
	rep := e.tc.round(t)
	places := e.agent.Places()
	for p := range places {
		if p != "other/egress-0" {
			t.Errorf("slot %s not released", p)
		}
	}
	if _, ok := places["other/egress-0"]; !ok {
		t.Error("a slot of another cluster was released")
	}
	a := rep.Accounts
	if !a.Decommission || !a.Decommissioned || a.DecommissionRemaining != 0 ||
		a.DecommissionText != i18n.T(i18n.EN, "accounts.decommission.done", "cluster", "cluster-a", "servers", 1) {
		t.Fatalf("decommission state: %+v", a)
	}
	// The same state in Russian: the text is rendered in the report language.
	if ru := e.tc.ReportIn(i18n.RU).Accounts.DecommissionText; !hasCyrillic(ru) || !strings.Contains(ru, "cluster-a") {
		t.Fatalf("decommission_text in Russian: %q", ru)
	}
	// The instances are visible and wait for parameters — no more registration.
	rep = e.tc.round(t)
	if n := len(e.agent.Places()); n != 1 {
		t.Fatalf("slots registered again after decommission: %v", e.agent.Places())
	}
	if !rep.Accounts.Decommissioned {
		t.Fatal("decommissioned was reset")
	}
	// Switched off — registration resumes.
	e.tc.tune(func(c *Config) { c.Accounts.Decommission = false })
	e.tc.round(t)
	e.tc.round(t)
	if n := len(e.agent.Places()); n != 3 {
		t.Fatalf("after switching the mode off %d slots, expected 3: %v", n, e.agent.Places())
	}
	if e.tc.Report().Accounts.Decommission {
		t.Fatal("the mode is still on in the report")
	}
}

// TestAccountsDecommissionAgentDown — the agent is unreachable: the
// decommission is not considered complete.
func TestAccountsDecommissionAgentDown(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	e.waitActive(t, e.copies[0])
	e.agent.SetDown(true)
	e.tc.tune(func(c *Config) { c.Accounts.Decommission = true })
	rep := e.tc.round(t)
	if rep.Accounts.Decommissioned {
		t.Fatalf("the agent is unreachable, yet decommission is complete: %+v", rep.Accounts)
	}
	if !strings.Contains(rep.Accounts.DecommissionText, "server_unavailable") {
		t.Fatalf("decommission_text must name the agent error: %q", rep.Accounts.DecommissionText)
	}
	// The slots this controller holds there and the command that removes
	// them, should they be left behind.
	for _, want := range []string{"cluster-a/egress-0", "runuser -u bannin -- bannin delete -cluster cluster-a -yes"} {
		if !strings.Contains(rep.Accounts.DecommissionText, want) {
			t.Fatalf("decommission_text must name %q: %q", want, rep.Accounts.DecommissionText)
		}
	}
	e.agent.SetDown(false)
	e.tc.clk.Add(10 * time.Minute)
	rep = e.tc.round(t)
	if !rep.Accounts.Decommissioned || len(e.agent.Places()) != 0 {
		t.Fatalf("after the agent is back: %+v, slots %v", rep.Accounts, e.agent.Places())
	}
}

// decommissionNow switches decommission on and makes one round, with no time
// passing: the agents are asked at once, whatever backoff the earlier
// failures left.
func decommissionNow(t *testing.T, tc *testCtl, held bool) AccountsInfo {
	t.Helper()
	tc.tune(func(c *Config) {
		c.Accounts.Decommission = true
		c.Accounts.Servers = slices.Clone(c.Accounts.Servers)
		c.Accounts.Servers[0].Held = held
	})
	return tc.round(t).Accounts
}

// TestDecommissionNotClient — the agent does not know the controller's key
// (it was never registered there): the key owns nothing at that agent, so
// decommission is complete at once, after several refused attempts too, and
// says why.
func TestDecommissionNotClient(t *testing.T) {
	tc, agent := refusalEnv(t, nil, false)
	agent.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
	tc.round(t)
	tc.retry(t)
	if rep := tc.round(t); findUpstream(rep, "vpn-1").Agent.Refused != refusalKey {
		t.Fatalf("not refused by key: %+v", findUpstream(rep, "vpn-1").Agent)
	}
	a := decommissionNow(t, tc, false)
	want := i18n.T(i18n.EN, "accounts.decommission.not_client", "upstream", "vpn-1")
	if !a.Decommissioned || a.DecommissionRemaining != 0 || !strings.Contains(a.DecommissionText, want) {
		t.Fatalf("decommission: %+v", a)
	}
	if ru := tc.ReportIn(i18n.RU).Accounts.DecommissionText; !hasCyrillic(ru) {
		t.Fatalf("decommission_text in Russian: %q", ru)
	}
	// Even with slots remembered there (servers[].held) the key cannot
	// release them: complete, with the command for the server.
	tc2, agent2 := refusalEnv(t, nil, false)
	agent2.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
	tc2.round(t)
	a = decommissionNow(t, tc2, true)
	if !a.Decommissioned || !strings.Contains(a.DecommissionText, DeleteSlotsCommand("cluster-a")) {
		t.Fatalf("decommission with held slots: %+v", a)
	}
}

// TestDecommissionNeverHeld — an agent that refuses the controller's address
// or does not answer at all, where the cluster has never had a slot:
// nothing to release, decommission is complete at once. Where it has had
// slots (servers[].held from the operator), it is waited for and the text
// names the command that removes them.
func TestDecommissionNeverHeld(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T) *testCtl
	}{
		{"source not admitted", func(t *testing.T) *testCtl {
			tc, agent := refusalEnv(t, nil, false)
			agent.RefuseSource(true)
			return tc
		}},
		{"unreachable", func(t *testing.T) *testCtl {
			dead := "https://" + deadAddr(t)
			tc, _ := refusalEnv(t, func(*peerstest.Agent) string { return dead }, false)
			return tc
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tc := c.setup(t)
			tc.round(t)
			tc.retry(t)
			a := decommissionNow(t, tc, false)
			if !a.Decommissioned || !strings.Contains(a.DecommissionText, "never had a slot there") {
				t.Fatalf("never held: %+v", a)
			}

			tc = c.setup(t)
			tc.round(t)
			a = decommissionNow(t, tc, true)
			if a.Decommissioned || !strings.Contains(a.DecommissionText, DeleteSlotsCommand("cluster-a")) ||
				!strings.Contains(a.DecommissionText, "not listed since this controller started") {
				t.Fatalf("held: %+v", a)
			}
		})
	}
}

// TestDecommissionSkipsJoin — decommission registers nothing, a join with a
// token included: an agent that does not know the key is not asked to.
func TestDecommissionSkipsJoin(t *testing.T) {
	e, _ := joinEnv(t, goodToken)
	e.agent.RequireJoin(goodToken, client.CodeUnauthenticated)
	a := decommissionNow(t, e.tc, false)
	if !a.Decommissioned || e.agent.Calls("JOIN") != 0 || len(e.agent.Places()) != 0 {
		t.Fatalf("decommission: %+v, joins %d, slots %v", a, e.agent.Calls("JOIN"), e.agent.Places())
	}
}
