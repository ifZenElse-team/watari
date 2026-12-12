package controller

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// A server taken out of the egress (#43): accounts.leaving.

// leavingEnv is a controller with one instance whose vpn-1 is on a managed
// key and whose slot is registered at the agent.
func leavingEnv(t *testing.T) (*testCtl, *peerstest.Agent, *fakeInstance) {
	t.Helper()
	tc, agent, f := newRefusalEnvFake(t, nil, true, false)
	tc.round(t)
	if _, ok := agent.Places()["cluster-a/egress-0"]; !ok {
		t.Fatalf("no slot registered: %v", agent.Places())
	}
	return tc, agent, f
}

// takeOut moves vpn-1 from accounts.servers to accounts.leaving (and out of
// the upstreams), as the operator renders a server removed from the object.
func takeOut(tc *testCtl, since time.Time) {
	tc.tune(func(c *Config) {
		srv := c.Accounts.Servers[0]
		c.Accounts.Servers = nil
		c.Accounts.Leaving = []LeavingServer{{AgentServer: srv, Since: since.UTC().Format(time.RFC3339)}}
		c.Upstreams = slices.DeleteFunc(slices.Clone(c.Upstreams), func(u UpstreamRef) bool { return u.Name == "vpn-1" })
	})
}

// stopUsing: the instance no longer reports vpn-1 (its file was refreshed).
func stopUsing(f *fakeInstance) {
	f.setPatch(func(m map[string]any) {
		m["upstreams"] = slices.DeleteFunc(m["upstreams"].([]any), func(u any) bool { return u.(map[string]any)["name"] == "vpn-1" })
	})
}

func leavingOf(t *testing.T, r Report) LeavingInfo {
	t.Helper()
	if len(r.Accounts.Leaving) != 1 {
		t.Fatalf("accounts.leaving: %+v", r.Accounts.Leaving)
	}
	return r.Accounts.Leaving[0]
}

func plannedRemoval(r Report) *PlannedChange {
	for i := range r.Planned.Changes {
		if r.Planned.Changes[i].Kind == PlanKindServerRemoved {
			return &r.Planned.Changes[i]
		}
	}
	return nil
}

// The release waits for the instances to stop reporting the upstream, then
// releases the slot; the entry is a planned change meanwhile and the
// verdict does not change. Dropped from the configuration, the server is
// forgotten.
func TestLeavingReleasesAfterInstancesStop(t *testing.T) {
	tc, agent, f := leavingEnv(t)
	takeOut(tc, tc.clk.Now())
	r := tc.round(t)
	li := leavingOf(t, r)
	if li.Released || li.Slots != 1 || !slices.Equal(li.Instances, []string{"egress-0"}) || !strings.Contains(li.Text, "egress-0") {
		t.Fatalf("while the instance still reports vpn-1: %+v", li)
	}
	if _, ok := agent.Places()["cluster-a/egress-0"]; !ok || agent.Calls("DELETE") != 0 {
		t.Fatal("the slot was released while the instance still reports the upstream")
	}
	ch := plannedRemoval(r)
	if ch == nil || !r.Changing || !slices.Equal(ch.Upstreams, []string{"vpn-1"}) || ch.Initiator != InitConfig {
		t.Fatalf("planned change: %+v (changing %v)", ch, r.Changing)
	}
	if r.Verdict != VerdictOK {
		t.Fatalf("verdict %s: %s", r.Verdict, r.Reason)
	}
	if ru := leavingOf(t, tc.ReportIn(i18n.RU)).Text; !hasCyrillic(ru) {
		t.Fatalf("text in Russian: %q", ru)
	}

	stopUsing(f)
	r = tc.round(t)
	li = leavingOf(t, r)
	if !li.Released || li.Outcome != LeaveReleased || li.Slots != 0 || len(agent.Places()) != 0 {
		t.Fatalf("after the instance stopped using vpn-1: %+v, slots %v", li, agent.Places())
	}
	if plannedRemoval(r) != nil || r.Verdict != VerdictOK {
		t.Fatalf("released: planned %+v, verdict %s", r.Planned.Changes, r.Verdict)
	}
	// Nothing is registered again while it stays in leaving.
	tc.round(t)
	if len(agent.Places()) != 0 || agent.Calls("PUT") != 1 {
		t.Fatalf("registered again: %v, PUT %d", agent.Places(), agent.Calls("PUT"))
	}

	tc.tune(func(c *Config) { c.Accounts.Leaving = nil })
	r = tc.round(t)
	if len(r.Accounts.Leaving) != 0 {
		t.Fatalf("leaving after the entry was dropped: %+v", r.Accounts.Leaving)
	}
	if _, ok := tc.acc.view().servers["vpn-1"]; ok {
		t.Fatal("the server is not forgotten")
	}
}

// An instance whose configuration was not refreshed (an instance of an
// earlier configuration generation) does not hold the release for ever.
func TestLeavingWaitIsBounded(t *testing.T) {
	tc, agent, _ := leavingEnv(t)
	takeOut(tc, tc.clk.Now())
	tc.round(t)
	tc.clk.Add(leaveUseWait + time.Second)
	li := leavingOf(t, tc.round(t))
	if !li.Released || len(agent.Places()) != 0 {
		t.Fatalf("after the wait: %+v, slots %v", li, agent.Places())
	}
}

// A controller restarted in the middle of a release (or a follower that
// becomes the leader) counts the wait from the operator's since: a server
// taken out long ago is released at once.
func TestLeavingAfterControllerRestart(t *testing.T) {
	_, agent, f := leavingEnv(t)
	dead := "https://" + deadAddr(t)
	leavingCfg := func(since time.Time) string {
		cfg := strings.Replace(ctlConfigText(agent, 1, f.addr()), "  servers:\n", "  servers:\n    - {upstream: vpn-2, agent: "+strconv.Quote(dead)+"}\n  leaving:\n", 1)
		cfg = strings.Replace(cfg, "agent: "+strconv.Quote(agent.URL())+"}", "agent: "+strconv.Quote(agent.URL())+", held: true, since: "+
			strconv.Quote(since.UTC().Format(time.RFC3339))+"}", 1)
		return strings.Replace(cfg, "  - {name: vpn-1}\n", "", 1)
	}
	// Taken out a moment ago: the restarted controller waits for the instance.
	tc := newCtlOpts(t, leavingCfg(time.Now()), Options{}).realTime()
	if li := leavingOf(t, tc.round(t)); li.Released || len(agent.Places()) != 1 {
		t.Fatalf("after a restart within the wait: %+v, slots %v", li, agent.Places())
	}
	// Taken out long ago: released at once.
	tc = newCtlOpts(t, leavingCfg(time.Now().Add(-10*time.Minute)), Options{}).realTime()
	if li := leavingOf(t, tc.round(t)); !li.Released || len(agent.Places()) != 0 {
		t.Fatalf("after a restart past the wait: %+v, slots %v", li, agent.Places())
	}
}

// An agent that does not answer: the release waits, and the text names the
// slots and the command; where the cluster has never had a slot, there is
// nothing to release. An agent that does not know the key: nothing this
// controller can release.
func TestLeavingAgentDownAndRefusing(t *testing.T) {
	tc, agent, _ := leavingEnv(t)
	agent.SetDown(true)
	takeOut(tc, tc.clk.Now().Add(-time.Hour))
	li := leavingOf(t, tc.round(t))
	if li.Released || li.Reachable || !strings.Contains(li.Text, DeleteSlotsCommand("cluster-a")) || !strings.Contains(li.Text, "cluster-a/egress-0") {
		t.Fatalf("agent down: %+v", li)
	}
	agent.SetDown(false)
	tc.clk.Add(10 * time.Minute)
	if li := leavingOf(t, tc.round(t)); !li.Released || len(agent.Places()) != 0 {
		t.Fatalf("agent back: %+v, slots %v", li, agent.Places())
	}

	// Never held there: the controller of a new replica has not seen a slot,
	// and the operator does not remember one (held false).
	tc2, agent2 := newRefusalEnv(t, nil, false, false)
	agent2.SetDown(true)
	takeOut(tc2, tc2.clk.Now())
	if li := leavingOf(t, tc2.round(t)); !li.Released || li.Outcome != LeaveNeverHeld {
		t.Fatalf("never held: %+v", li)
	}

	tc3, agent3 := refusalEnv(t, nil, false)
	agent3.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
	takeOut(tc3, tc3.clk.Now())
	if li := leavingOf(t, tc3.round(t)); !li.Released || li.Outcome != LeaveNotClient {
		t.Fatalf("not a client: %+v", li)
	}
}

// Added back before the release: the slot is kept, nothing is deleted or
// registered anew.
func TestLeavingAddedBack(t *testing.T) {
	tc, agent, _ := leavingEnv(t)
	before := agent.Places()["cluster-a/egress-0"]
	takeOut(tc, tc.clk.Now())
	tc.round(t)
	tc.tune(func(c *Config) {
		c.Accounts.Servers = []AgentServer{c.Accounts.Leaving[0].AgentServer}
		c.Upstreams = append(slices.Clone(c.Upstreams), UpstreamRef{Name: "vpn-1"})
	})
	tc.round(t)
	tc.clk.Add(leaveUseWait + time.Second)
	r := tc.round(t)
	if len(r.Accounts.Leaving) != 0 || plannedRemoval(r) != nil {
		t.Fatalf("still leaving: %+v", r.Accounts.Leaving)
	}
	after, ok := agent.Places()["cluster-a/egress-0"]
	if !ok || agent.Calls("DELETE") != 0 || after.PublicKey != before.PublicKey || agent.Calls("PUT") != 1 {
		t.Fatalf("the slot was touched: %v, DELETE %d, PUT %d", agent.Places(), agent.Calls("DELETE"), agent.Calls("PUT"))
	}
	if st := tc.acc.view().servers["vpn-1"]; st.leaving {
		t.Fatal("the server is still leaving")
	}
}

// Renamed: the leaving entry has the agent of a server, so its slots are
// that server's; nothing is released.
func TestLeavingRenamed(t *testing.T) {
	tc, agent, _ := leavingEnv(t)
	tc.tune(func(c *Config) {
		srv := c.Accounts.Servers[0]
		renamed := srv
		renamed.Upstream = "vpn-9"
		c.Accounts.Servers = []AgentServer{renamed}
		c.Accounts.Leaving = []LeavingServer{{AgentServer: srv}}
	})
	tc.clk.Add(leaveUseWait + time.Second)
	li := leavingOf(t, tc.round(t))
	if !li.Released || li.Outcome != LeaveShared || !strings.Contains(li.Text, "vpn-9") {
		t.Fatalf("renamed: %+v", li)
	}
	if agent.Calls("DELETE") != 0 || len(agent.Places()) != 1 {
		t.Fatalf("slots touched: DELETE %d, %v", agent.Calls("DELETE"), agent.Places())
	}
}

// The deletion of the whole object releases the slots of a server that is
// still leaving too.
func TestLeavingDecommission(t *testing.T) {
	tc, agent, _ := leavingEnv(t)
	takeOut(tc, tc.clk.Now())
	tc.round(t)
	tc.tune(func(c *Config) {
		c.Accounts.Decommission = true
		c.Accounts.Servers = []AgentServer{{Upstream: "vpn-2", Agent: "https://" + deadAddr(t)}}
	})
	tc.round(t)
	r := tc.round(t)
	if len(agent.Places()) != 0 {
		t.Fatalf("slots left at the leaving server: %v", agent.Places())
	}
	if !strings.Contains(r.Accounts.DecommissionText, "vpn-1") && !r.Accounts.Decommissioned {
		t.Fatalf("decommission: %+v", r.Accounts)
	}
}

// The configuration: accounts.leaving is checked like servers[].
func TestLeavingConfig(t *testing.T) {
	agent := peerstest.New(t)
	base := ctlConfigText(agent, 1, "127.0.0.1:1")
	ok := base + "  leaving:\n    - {upstream: vpn-3, agent: \"https://192.0.2.3:7443\", held: true, since: \"2026-12-10T12:00:00Z\"}\n"
	cfg, err := ParseConfig([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Accounts.Leaving
	if len(l) != 1 || l[0].Upstream != "vpn-3" || !l[0].Held || l[0].since().IsZero() {
		t.Fatalf("leaving: %+v", l)
	}
	// The last server taken out: no servers, only leaving (an accounts block
	// with neither is refused).
	only := strings.Replace(base, "  servers:\n    - {upstream: vpn-1, agent: "+strconv.Quote(agent.URL())+"}\n",
		"  servers: []\n  leaving:\n    - {upstream: vpn-1, agent: "+strconv.Quote(agent.URL())+"}\n", 1)
	if cfg, err := ParseConfig([]byte(only)); err != nil || len(cfg.Accounts.Servers) != 0 || len(cfg.Accounts.Leaving) != 1 {
		t.Fatalf("only leaving: %v", err)
	}
	if _, err := ParseConfig([]byte(strings.Replace(only, "  leaving:\n    - {upstream: vpn-1, agent: "+strconv.Quote(agent.URL())+"}\n", "", 1))); err == nil {
		t.Error("an accounts block without servers and leaving: accepted")
	}
	for name, bad := range map[string]string{
		"agent": "  leaving:\n    - {upstream: vpn-3, agent: \"http://192.0.2.3\"}\n",
		"since": "  leaving:\n    - {upstream: vpn-3, agent: \"https://192.0.2.3\", since: yesterday}\n",
		"name":  "  leaving:\n    - {upstream: VPN, agent: \"https://192.0.2.3\"}\n",
	} {
		if _, err := ParseConfig([]byte(base + bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
