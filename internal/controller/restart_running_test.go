package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// #54: after an operator update the canary of a running object took 68 s
// from created to ready (25 s before 1.9.0-rc.6). These tests measure, on
// the controller's clock, how long a controller restarted in a RUNNING
// object takes to see its instances — and a new one — while the pod lists
// come late (the API requests are held), and how long a recreated pod of
// the same name (the canary) waits for its slot.

// runningCtl: a controller just restarted in a running object uid-egress
// (its StatefulSet created a day ago, the pods egress-0 and egress-1 its
// own, up for an hour with healthy tunnels), with the API requests held
// (the lists come late) until release. created — the object's creation
// time for object_created (zero: not set, as an operator before 1.9.1
// writes it).
func runningCtl(t *testing.T, created time.Time) (*testCtl, *fakeKube, *fakeResolver, *podNet, func()) {
	t.Helper()
	tc, kube, res, pn, _ := foreignCtl(t, "uid-egress")
	if !created.IsZero() {
		cfg := *tc.cfg.Load()
		cfg.ObjectCreated = created
		tc.cfg.Store(&cfg)
	}
	yes := true
	kube.createStatefulSet(2)
	kube.updateSTS(func(s *kStatefulSet) {
		at := tc.clk.Now().Add(-24 * time.Hour)
		s.Metadata.CreationTimestamp = &at
		s.Metadata.OwnerReferences = []kOwnerRef{{UID: "uid-egress", Kind: "Egress", Name: "egress", Controller: &yes}}
	})
	for _, n := range []string{"n1", "n2", "n3"} {
		kube.addNode(n, nil)
	}
	kube.reconcile()
	for i, name := range []string{"egress-0", "egress-1"} {
		ip := []string{"10.42.0.1", "10.42.0.2"}[i]
		kube.updatePod(name, func(p *kPod) {
			p.Status.PodIP = ip
			p.Metadata.OwnerReferences[0].Controller = &yes
		})
		f := newFake(t, name, "v1", map[string]bool{"vpn-1": true})
		f.set(func(r *app.StatusReport) {
			r.StartedAt = tc.clk.Now().Add(-time.Hour)
			for i := range r.Upstreams {
				r.Upstreams[i].Since = tc.clk.Now().Add(-time.Hour)
			}
		})
		pn.set(ip+":9090", f)
	}
	res.set([]string{"10.42.0.1", "10.42.0.2"}, nil)
	release := kube.holdRequests()
	t.Cleanup(release)
	tc.foreignWait = 10 * time.Millisecond
	tc.scale.step(t.Context()) // the lists start, and wait
	return tc, kube, res, pn, release
}

// secondsUntil runs a poll cycle every second of the controller's clock
// (poll.interval of foreignCtl) from the start, calling at(second) first,
// until cond holds; it returns the seconds passed (-1: not within limit).
func secondsUntil(t *testing.T, tc *testCtl, limit int, at func(int), cond func(Report) bool) int {
	t.Helper()
	for s := 0; s <= limit; s++ {
		if at != nil {
			at(s)
		}
		if cond(tc.cycleNow(t)) {
			return s
		}
		tc.clk.Add(time.Second)
	}
	return -1
}

func reachable(n int) func(Report) bool {
	return func(r Report) bool { return r.Summary.InstancesReachable == n }
}

// TestRestartedRunningObjectSeesInstances — a controller restarted in a
// running object, whose pod lists come late, sees its instances at its
// first poll cycle when the configuration has object_created: they started
// after the object was created, so they are this object's. Without
// object_created (an operator before 1.9.1) it waits for the lists, at most
// the startup window (poll.stale_after, 15 s here), as in 1.9.0.
func TestRestartedRunningObjectSeesInstances(t *testing.T) {
	t.Run("object_created", func(t *testing.T) {
		tc, _, _, _, _ := runningCtl(t, newClock().Now().Add(-24*time.Hour))
		if s := secondsUntil(t, tc, 30, nil, reachable(2)); s != 0 {
			t.Fatalf("instances seen after %d s, want at the first cycle", s)
		}
	})
	t.Run("without", func(t *testing.T) {
		tc, _, _, _, _ := runningCtl(t, time.Time{})
		grace := int(startupGrace(tc.cfg.Load()) / time.Second)
		if s := secondsUntil(t, tc, 30, nil, reachable(2)); s != grace+1 {
			t.Fatalf("instances seen after %d s, want after the startup window (%d s)", s, grace)
		}
	})
}

// TestRestartedRunningObjectNewInstance — the canary: a pod appears 3 s
// after the controller's restart, with the lists still not taken. With
// object_created it is seen at the cycle it answers.
func TestRestartedRunningObjectNewInstance(t *testing.T) {
	for _, withCreated := range []bool{true, false} {
		name := map[bool]string{true: "object_created", false: "without"}[withCreated]
		t.Run(name, func(t *testing.T) {
			var created time.Time
			if withCreated {
				created = newClock().Now().Add(-24 * time.Hour)
			}
			tc, _, res, pn, _ := runningCtl(t, created)
			canary := newFake(t, "egress-2", "v2", map[string]bool{"vpn-1": true})
			appear := func(s int) {
				if s != 3 {
					return
				}
				canary.set(func(r *app.StatusReport) { r.StartedAt = tc.clk.Now() })
				pn.set("10.42.0.3:9090", canary)
				res.set([]string{"10.42.0.1", "10.42.0.2", "10.42.0.3"}, nil)
			}
			s := secondsUntil(t, tc, 30, appear, reachable(3))
			t.Logf("%s: the canary is seen %d s after the restart (it appeared at 3 s)", name, s)
			grace := int(startupGrace(tc.cfg.Load()) / time.Second)
			switch {
			case withCreated && s != 3:
				t.Fatalf("the canary seen after %d s, want 3 s (at once)", s)
			case !withCreated && s != grace+1:
				t.Fatalf("the canary seen after %d s, want %d s", s, grace+1)
			}
		})
	}
}

// TestRecreatedByStartTime — #54 keeps the protection of round 4: an
// object deleted and applied again at once, the pod lists held, with
// object_created. The new egress-0 (started after the object was created)
// is taken at the first cycle; the previous object's egress-1 (started
// before, terminating, its tunnel healthy) is not, and its healthy tunnel
// does not count: the object is starting, never critical or ok, through
// the startup window and after it.
func TestRecreatedByStartTime(t *testing.T) {
	tc, e, res, release := recreateCtl(t)
	cfg := *tc.cfg.Load()
	cfg.ObjectCreated = tc.clk.Now().Add(-time.Minute)
	tc.cfg.Store(&cfg)
	for s := range 20 {
		rep := tc.cycleNow(t)
		recreateNotCritical(t, "lists held", rep)
		if rep.Summary.InstancesReachable != 1 || hasIssue(rep, IssueTunnelsStarting) == nil {
			t.Fatalf("%d s: reachable %d %v", s, rep.Summary.InstancesReachable, issuesView(rep))
		}
		for _, ir := range rep.Instances {
			if ir.Name == "egress-1" {
				t.Fatalf("%d s: the previous object's pod is an instance: %+v", s, ir)
			}
		}
		tc.clk.Add(time.Second)
		if s == 10 {
			res.set([]string{"10.42.0.1"}, nil) // the previous pod is gone
		}
	}
	release()
	e.waitSynced(t)
}

// TestTwoPodsOfOneNameNotStoppingChosen — a DaemonSet pod replaced on its
// node answers under the same name as the old one, still terminating: the
// connection manager takes the one that is not stopping, whatever the order
// of answers, so the instance does not look new at every poll cycle.
func TestTwoPodsOfOneNameNotStoppingChosen(t *testing.T) {
	agent := peerstest.New(t)
	old, fresh := managedFake(t, "node-a"), managedFake(t, "node-a")
	old.set(func(r *app.StatusReport) { r.Stopping = true })
	tc := newCtlOpts(t, ctlConfigText(agent, 1, old.addr(), fresh.addr()), Options{}).realTime()
	for range 5 {
		old.set(func(r *app.StatusReport) {}) // answers again, maybe later than fresh
		tc.cycle(t.Context())
		in, ok := tc.accountsInput(tc.cfg.Load(), tc.clk.Now())
		if !ok || len(in.insts) != 1 || in.insts["node-a"].addr != fresh.addr() {
			t.Fatalf("chosen: %+v", in.insts)
		}
		tc.clk.Add(time.Second)
	}
}

// TestRecreatedPodGetsSlotAtOnce — #54: the canary is a pod recreated under
// the same name, with another address and key. The connection manager
// reconciled at once only for a NAME the last full reconciliation had not
// seen, so the canary waited for the next full reconciliation
// (accounts.interval, 30 s) for its registration and parameters. Simulated
// on the controller's clock as the loop runs (run): a poll cycle every 5 s;
// the old egress-0 goes at 5 s, the new one answers at 10 s and is
// registered in that poll cycle.
func TestRecreatedPodGetsSlotAtOnce(t *testing.T) {
	agent := peerstest.New(t)
	f0, f1 := managedFake(t, "egress-0"), managedFake(t, "egress-1")
	cfg := strings.Replace(ctlConfigText(agent, 2, f0.addr(), f1.addr()), "  - {name: vpn-2}\n", "", 1)
	tc := newCtlOpts(t, cfg, Options{}).realTime()
	tc.tune(func(c *Config) {
		c.Poll.Interval = Duration(5 * time.Second)
		c.Accounts.Interval = Duration(30 * time.Second)
	})
	key := func(inst string) string { return agent.Places()["cluster-a/"+inst].PublicKey }
	var stepped bool
	var fullAt time.Time
	second := func(s int) {
		force := false
		if s%5 == 0 {
			tc.cycle(t.Context())
			force = !stepped || tc.acc.newInstance() // run: a poll cycle
		}
		var done bool
		fullAt, _, done = tc.acc.tick(t.Context(), fullAt, force)
		stepped = stepped || done
		tc.clk.Add(time.Second)
	}
	second(0)
	old := key("egress-0")
	if old == "" || key("egress-1") == "" {
		t.Fatalf("no slots after the first reconciliation: %v", agent.Places())
	}
	canary := managedFake(t, "egress-0")
	got := -1
	for s := 1; s <= 60 && got < 0; s++ {
		switch s {
		case 5: // evicted
			tc.tune(func(c *Config) { c.Discovery.Static = []string{f1.addr()} })
		case 10: // recreated: another address and key
			tc.tune(func(c *Config) { c.Discovery.Static = []string{canary.addr(), f1.addr()} })
		}
		second(s)
		if k := key("egress-0"); k != "" && k != old {
			got = s
		}
	}
	t.Logf("the recreated egress-0 is registered at %d s (it answers from 10 s)", got)
	if got != 10 {
		t.Fatalf("registered at %d s, want 10 s (the poll cycle it answers in)", got)
	}
}
