package controller

import (
	"strings"
	"testing"
	"time"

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
	e.agent.SetDown(false)
	e.tc.clk.Add(10 * time.Minute)
	rep = e.tc.round(t)
	if !rep.Accounts.Decommissioned || len(e.agent.Places()) != 0 {
		t.Fatalf("after the agent is back: %+v, slots %v", rep.Accounts, e.agent.Places())
	}
}
