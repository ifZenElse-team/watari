package controller

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// Round 3 of 1.9.0-rc.4: an ordinary first start — the object waits for its
// registration at the agent, the agent admits it, the first instance comes
// up, the second one appears (scaling up, or its pod created late) and comes
// up — is never critical, never degraded and logs no outage, while it
// completes within the start window. A start that does not complete, an
// egress that was ok once, and an egress that was up before the controller
// started are reported as before.

// managedFake is an instance whose only tunnel (vpn-1) is managed, waits for
// its parameters and has never been up.
func managedFake(t *testing.T, name string) *fakeInstance {
	t.Helper()
	f := newFake(t, name, "v1", map[string]bool{"vpn-1": false})
	f.mu.Lock()
	f.neverHealthy = true
	f.mu.Unlock()
	f.setUpstreams(map[string]bool{"vpn-1": false})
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
	return f
}

// upAt: the tunnel of f is healthy since at (the instance's own word).
func upAt(f *fakeInstance, at time.Time) {
	f.setUpstreams(map[string]bool{"vpn-1": true})
	f.set(func(r *app.StatusReport) {
		for i := range r.Upstreams {
			r.Upstreams[i].Since = at
		}
	})
}

// downNow: the tunnel of f is not healthy (and was not before).
func downNow(f *fakeInstance) { f.setUpstreams(map[string]bool{"vpn-1": false}) }

// twoStartEnv: an object of two instances whose controller key is not
// registered at the agent; only the first instance is there at first.
func twoStartEnv(t *testing.T) (tc *testCtl, agent *peerstest.Agent, f0, f1 *fakeInstance, logs *syncBuf, setInstances func(...*fakeInstance)) {
	t.Helper()
	logs = &syncBuf{}
	agent = peerstest.New(t)
	f0, f1 = managedFake(t, "egress-0"), managedFake(t, "egress-1")
	cfg := strings.Replace(ctlConfigText(agent, 2, f0.addr()), "  - {name: vpn-2}\n", "", 1)
	tc = newCtlOpts(t, cfg, Options{LogOutput: logs}).realTime()
	agent.RefuseSource(true)
	setInstances = func(fs ...*fakeInstance) {
		tc.tune(func(c *Config) {
			c.Discovery.Static = nil
			for _, f := range fs {
				c.Discovery.Static = append(c.Discovery.Static, f.addr())
			}
		})
	}
	return tc, agent, f0, f1, logs, setInstances
}

// calm: neither critical nor degraded, no alert, no outage logged.
func calm(t *testing.T, when string, rep Report, logs *syncBuf) {
	t.Helper()
	noCritical(t, when, rep, logs)
	if rep.Verdict == VerdictDegraded {
		t.Fatalf("%s: degraded: %v", when, issuesView(rep))
	}
}

// TestFirstStartTwoInstancesCalm — the whole path of round 3: wait for the
// registration, admission, the first instance up, the second instance
// appears, does not answer yet, answers not ready, comes up: ok. Every
// report on the way is unknown (awaiting the registration, then starting)
// and never critical or degraded; the instances that are not there or not
// ready yet are notes meanwhile.
func TestFirstStartTwoInstancesCalm(t *testing.T) {
	tc, agent, f0, f1, logs, setInstances := twoStartEnv(t)
	rep := tc.round(t)
	calm(t, "waiting", rep, logs)
	if hasIssue(rep, IssueAwaitingRegistration) == nil {
		t.Fatalf("waiting: %v", issuesView(rep))
	}
	for range 10 { // five minutes of waiting
		tc.clk.Add(30 * time.Second)
		calm(t, "waiting", tc.round(t), logs)
	}

	agent.RefuseSource(false)
	agent.DropConnections()
	tc.clk.Add(10 * time.Second)
	rep = tc.round(t)
	calm(t, "admitted", rep, logs)
	if is := hasIssue(rep, IssueTunnelsStarting); is == nil || rep.Verdict != VerdictUnknown {
		t.Fatalf("admitted: %s %v", rep.Verdict, issuesView(rep))
	}

	// The first instance is up; the second is not there yet.
	tc.clk.Add(5 * time.Second)
	upAt(f0, tc.clk.Now())
	rep = tc.round(t)
	calm(t, "one of two", rep, logs)
	is := hasIssue(rep, IssueTunnelsStarting)
	if is == nil || rep.Verdict != VerdictUnknown || !strings.Contains(is.Text, "1 of 2 instances are ready") || rep.Reason != is.Text {
		t.Fatalf("one of two: %s %q %v", rep.Verdict, rep.Reason, issuesView(rep))
	}
	if m := hasIssue(rep, IssueInstancesMissing); m == nil || m.Severity != SeverityNote {
		t.Fatalf("instances_missing: %v", issuesView(rep))
	}

	// The second instance appears and does not answer yet.
	f1.setFail(true)
	setInstances(f0, f1)
	tc.clk.Add(2 * time.Second)
	rep = tc.round(t)
	calm(t, "second not answering", rep, logs)
	if m := hasIssue(rep, IssueInstanceNeverAnswered); m == nil || m.Severity != SeverityNote {
		t.Fatalf("never answered: %v", issuesView(rep))
	}

	// It answers, its tunnel is not up yet.
	f1.setFail(false)
	tc.clk.Add(2 * time.Second)
	rep = tc.round(t)
	calm(t, "second not ready", rep, logs)
	if m := hasIssue(rep, IssueInstanceNotReady); m == nil || m.Severity != SeverityNote {
		t.Fatalf("not ready: %v", issuesView(rep))
	}

	tc.clk.Add(5 * time.Second)
	upAt(f1, tc.clk.Now())
	rep = tc.round(t)
	calm(t, "both up", rep, logs)
	if rep.Verdict != VerdictOK {
		t.Fatalf("both up: %s %v", rep.Verdict, issuesView(rep))
	}

	// Ok once: an instance lost afterwards is degraded at once, as before.
	tc.clk.Add(5 * time.Second)
	downNow(f1)
	rep = tc.round(t)
	if rep.Verdict != VerdictDegraded || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("lost after ok: %s %v", rep.Verdict, issuesView(rep))
	}
}

// TestFirstStartIncompleteIsDegraded — the second instance does not come up
// within the window from the admission: degraded, with its own reason.
func TestFirstStartIncompleteIsDegraded(t *testing.T) {
	tc, agent, f0, _, logs, _ := twoStartEnv(t)
	tc.round(t)
	tc.clk.Add(5 * time.Minute)
	tc.round(t)
	agent.RefuseSource(false)
	agent.DropConnections()
	tc.clk.Add(10 * time.Second)
	tc.round(t)
	upAt(f0, tc.clk.Now())
	tc.clk.Add(5 * time.Second)
	calm(t, "one of two", tc.round(t), logs)

	tc.clk.Add(tunnelsStartWindow)
	rep := tc.round(t)
	if rep.Verdict != VerdictDegraded || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("after the window: %s %v", rep.Verdict, issuesView(rep))
	}
	if m := hasIssue(rep, IssueInstancesMissing); m == nil || m.Severity != SeverityDegraded {
		t.Fatalf("instances_missing: %v", issuesView(rep))
	}
}

// TestStartPhaseNotForOtherProblems — a problem that is not one of a start
// (here: an upstream that no instance has) is degraded at once, also while
// the egress is starting.
func TestStartPhaseNotForOtherProblems(t *testing.T) {
	agent := peerstest.New(t)
	f0 := managedFake(t, "egress-0")
	tc := newCtlOpts(t, ctlConfigText(agent, 2, f0.addr()), Options{}).realTime() // vpn-2 is on no instance
	tc.round(t)
	tc.clk.Add(5 * time.Second)
	upAt(f0, tc.clk.Now())
	rep := tc.round(t)
	if rep.Verdict != VerdictDegraded || hasIssue(rep, IssueUpstreamNotConfigured) == nil || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("%s %v", rep.Verdict, issuesView(rep))
	}
}

// TestRestartedControllerNotStarting — the controller restarts in an egress
// that was up before (the instance says its tunnel has been healthy since
// before the controller started) and one instance is missing: degraded at
// once, not "starting".
func TestRestartedControllerNotStarting(t *testing.T) {
	f0 := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	tc := newCtl(t, staticConfig(2, f0.addr()), nil)
	f0.set(func(r *app.StatusReport) {
		for i := range r.Upstreams {
			r.Upstreams[i].Since = tc.clk.Now().Add(-time.Hour)
		}
	})
	rep := tc.cycleNow(t)
	if rep.Verdict != VerdictDegraded || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("%s %v", rep.Verdict, issuesView(rep))
	}
}

// TestNewInstanceGetsSlotAtOnce — round 3: the second instance got its slot
// 31 s after it appeared, at the next full reconciliation (accounts.interval,
// 30 s), because a poll cycle reconciled only on the first cycle. Now a poll
// cycle that brings an instance the last reconciliation did not see
// reconciles at once. accounts.interval is an hour here: only that can give
// the slot.
func TestNewInstanceGetsSlotAtOnce(t *testing.T) {
	testNewInstanceSlot(t, false)
}

// TestNewInstanceDuringReconciliation — #56: the poll cycle that brings the
// new instance finishes while the loop is busy with the reconciliation
// before (here: right after it, before the loop waits again — the window
// in which the loop took a fresh channel and lost the cycle). The trigger
// is not lost: the slot comes without the next full reconciliation.
func TestNewInstanceDuringReconciliation(t *testing.T) {
	testNewInstanceSlot(t, true)
}

func testNewInstanceSlot(t *testing.T, duringTick bool) {
	agent := peerstest.New(t)
	f0, f1 := managedFake(t, "egress-0"), managedFake(t, "egress-1")
	cfg := strings.Replace(ctlConfigText(agent, 2, f0.addr()), "  - {name: vpn-2}\n", "", 1)
	tc := newCtlOpts(t, cfg, Options{}).realTime()
	tc.tune(func(c *Config) { c.Accounts.Interval = Duration(time.Hour) })
	slot := func(inst string) bool {
		_, ok := agent.Places()["cluster-a/"+inst]
		return ok
	}
	ctx, cancel := context.WithCancel(t.Context())
	second := func() {
		tc.tune(func(c *Config) { c.Discovery.Static = []string{f0.addr(), f1.addr()} })
		tc.cycle(ctx)
	}
	if duringTick {
		var once sync.Once
		tc.acc.afterTick = func() {
			if slot("egress-0") {
				once.Do(second)
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tc.acc.run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	tc.cycle(t.Context())
	waitUntil(t, "the slot of egress-0", func() bool { return slot("egress-0") })
	if !duringTick {
		if tc.acc.newInstance() {
			t.Fatal("egress-0 is new after the reconciliation")
		}
		second()
	}
	waitUntil(t, "the slot of egress-1", func() bool { return slot("egress-1") })
	waitUntil(t, "nothing new after the reconciliation", func() bool { return !tc.acc.newInstance() })
}
