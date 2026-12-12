package controller

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
)

// gapCheck fails on InstancesMissing or a verdict other than ok.
func gapCheck(t *testing.T, r Report, what string) {
	t.Helper()
	if hasKind(r, IssueInstancesMissing) || r.Verdict != VerdictOK {
		t.Fatalf("%s: verdict %s (%s); issues %v; planned %+v", what, r.Verdict, r.Reason, issueList(r), r.Planned.Changes)
	}
}

// poll is a poll cycle without an evaluation of the scaler (the report
// between two of its steps).
func (e *fleetEnv) poll(d time.Duration) Report {
	e.t.Helper()
	e.tc.clk.Add(d)
	e.syncInstances()
	e.waitAll()
	e.tc.cycle(e.t.Context())
	return e.tc.Report()
}

// The leader of a DaemonSet rollout: an evicted pod terminates, is gone and
// its successor is held for a few polls between two evaluations; the
// instance is never counted as missing.
func TestRolloutGapLeader(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3", "n4"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3", "n4"}) })
	e.kube.mu.Lock()
	e.kube.graceful = true
	e.kube.mu.Unlock()
	e.setVersion("v2", fixAntiAffinity)
	for range 200 {
		before := len(e.kube.evictLog())
		r := e.step()
		gapCheck(t, r, "step")
		if r.Rollout.Phase == RolloutDone {
			t.Logf("done; evictions %v", e.kube.evictLog())
			return
		}
		if ev := e.kube.evictLog(); len(ev) > before {
			pod := ev[len(ev)-1]
			for range 3 {
				gapCheck(t, e.poll(time.Second), pod+" terminating")
			}
			e.kube.finalize(pod)
			for range 4 {
				gapCheck(t, e.poll(time.Second), pod+" gone, successor held")
			}
		}
		e.tc.clk.Add(10 * time.Second)
	}
	t.Fatal("rollout not done")
}

// follower: a second controller replica on the same API that never acts
// (manage: false); its own clock follows the leader's.
func (e *fleetEnv) follower() *fleetEnv {
	e.t.Helper()
	f := &fleetEnv{t: e.t, kube: e.kube, inst: e.inst, verOf: e.verOf, broken: e.broken, podUID: e.podUID, down: e.down,
		extra: strings.Replace(e.extra, "manage: true", "manage: false", 1), live: e.live}
	var addrs []string
	for _, name := range strings.Split(e.live, ",") {
		addrs = append(addrs, e.inst[name].addr())
	}
	f.tc = newCtlOpts(e.t, fleetCtlConfig(e.kube, f.extra, addrs), Options{Hostname: "egress-controller-1"})
	f.tc.clk.Add(e.tc.clk.Now().Sub(f.tc.clk.Now()))
	return f
}

// fpoll: the follower polls (its discovery as the leader's), stepping its
// scaler only when step is true.
func (f *fleetEnv) fpoll(e *fleetEnv, step bool) Report {
	f.t.Helper()
	f.tc.clk.Add(e.tc.clk.Now().Sub(f.tc.clk.Now()))
	if f.live != e.live {
		f.live = e.live
		f.writeConfig()
	}
	f.waitAll()
	f.tc.cycle(f.t.Context())
	if step {
		f.tc.scale.step(f.t.Context())
		f.tc.cycle(f.t.Context())
	}
	return f.tc.Report()
}

// A follower replica between two of its evaluations: the leader evicts a
// pod, the pod terminates and is gone before the follower evaluates again
// (it never saw it terminating), the successor is not created yet. Its
// reports must not count the instance as missing (the e2e upgrade step: an
// InstancesMissing Warning during the promotion of a DaemonSet).
func TestRolloutGapFollower(t *testing.T) {
	t.Run("daemonset", func(t *testing.T) {
		e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3", "n4"}, fleetNames)
		rolloutGapFollower(t, e, []string{"n1", "n2", "n3", "n4"})
	})
	t.Run("statefulset", func(t *testing.T) {
		e := newFleetEnv(t, 3, fixed3+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3"}, fleetNames)
		rolloutGapFollower(t, e, []string{"egress-0", "egress-1", "egress-2"})
	})
}

func rolloutGapFollower(t *testing.T, e *fleetEnv, all []string) {
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), all) })
	f := e.follower()
	for range 5 {
		gapCheck(t, f.fpoll(e, true), "follower start")
		e.tc.clk.Add(time.Second)
	}
	e.kube.mu.Lock()
	e.kube.graceful = true
	e.kube.mu.Unlock()
	e.setVersion("v2", fixAntiAffinity)
	for range 200 {
		before := len(e.kube.evictLog())
		gapCheck(t, f.fpoll(e, true), "follower before the leader's step")
		r := e.step()
		gapCheck(t, r, "step")
		if r.Rollout.Phase == RolloutDone {
			t.Logf("done; evictions %v", e.kube.evictLog())
			return
		}
		if ev := e.kube.evictLog(); len(ev) > before {
			pod := ev[len(ev)-1]
			for range 3 {
				gapCheck(t, e.poll(time.Second), pod+" terminating")
				gapCheck(t, f.fpoll(e, false), pod+" terminating (follower)")
			}
			e.kube.finalize(pod)
			for i := range 4 {
				gapCheck(t, e.poll(time.Second), pod+" gone, successor held")
				gapCheck(t, f.fpoll(e, i == 3), pod+" gone, successor held (follower)")
			}
		}
		e.tc.clk.Add(10 * time.Second)
	}
	t.Fatal("rollout not done")
}

// The leader restarts while the pod of an instance being recreated is gone
// and its successor is not there yet: the new controller's reports, before
// and after its first evaluation, do not count it as missing.
func TestRolloutGapRestart(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3", "n4"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3", "n4"}) })
	e.kube.mu.Lock()
	e.kube.graceful = true
	e.kube.mu.Unlock()
	e.setVersion("v2", fixAntiAffinity)
	for i := 0; len(e.kube.evictLog()) < 2; i++ {
		if i == 100 {
			t.Fatal("no second eviction")
		}
		before := len(e.kube.evictLog())
		gapCheck(t, e.step(), "step")
		if ev := e.kube.evictLog(); len(ev) > before && len(ev) < 2 {
			e.kube.finalize(ev[len(ev)-1])
		}
		e.tc.clk.Add(10 * time.Second)
	}
	ev := e.kube.evictLog()
	pod := ev[len(ev)-1]
	e.kube.finalize(pod)
	n := e.cloneController()
	n.syncInstances()
	n.waitAll()
	for i := range 4 {
		n.tc.clk.Add(time.Second)
		n.tc.cycle(t.Context())
		if i > 0 {
			gapCheck(t, n.tc.Report(), pod+" gone across a restart, before the first evaluation")
		}
	}
	for range 3 {
		n.tc.scale.step(t.Context())
		n.tc.clk.Add(time.Second)
		n.tc.cycle(t.Context())
		gapCheck(t, n.tc.Report(), pod+" gone across a restart")
	}
	n.kube.mu.Lock()
	n.kube.graceful = false
	n.kube.mu.Unlock()
	n.run(100, 10*time.Second, rolloutInvariant(t, 3), func(r Report) bool { return r.Rollout.Phase == RolloutDone })
}

// A pod recreated outside any planned change (deleted by hand, all pods on
// one version, no rollout in progress) whose instance does not come up is
// still a problem at once, on every replica: the starting rule needs a
// rollout seen in the last evaluation or in the lists.
func TestUnplannedSuccessorNotCovered(t *testing.T) {
	e := newFleetEnv(t, 2, "  mode: fixed\n  count: 2\n  manage: true\nrollout: {promote: auto, soak: 1m, pause: 20s}\n",
		[]string{"n1", "n2", "n3"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"egress-0", "egress-1"}) })
	f := e.follower()
	f.fpoll(e, true)
	e.breakNext["egress-1"] = true
	e.kube.finalize("egress-1")
	e.kube.reconcile()
	for _, r := range []Report{e.poll(time.Second), f.fpoll(e, false), e.step(), f.fpoll(e, true)} {
		if !hasKind(r, IssueInstanceNotReady) {
			t.Fatalf("an unplanned restart that does not come up is not reported: verdict %s; issues %v; planned %+v", r.Verdict, issueList(r), r.Planned.Changes)
		}
	}
}

// startCheck fails on a not-ready instance raised as a problem, or on a
// verdict other than ok.
func startCheck(t *testing.T, r Report, what string) {
	t.Helper()
	if hasKind(r, IssueInstanceNotReady) || hasKind(r, IssueInstancesMissing) || r.Verdict != VerdictOK {
		t.Fatalf("%s: verdict %s (%s); issues %v; planned %+v", what, r.Verdict, r.Reason, issueList(r), r.Planned.Changes)
	}
}

// A rollout recreates an instance and its successor pod exists and runs,
// but its tunnel needs a few polls to come up (a real VPN server): the
// instance answers "not ready: no healthy tunnels" meanwhile. Every report
// counts it as starting, not as a problem: the leader's, a follower's
// between two of its evaluations, and that of a controller that has just
// started and not evaluated yet (an upgrade replaces the controller pods
// seconds before the canary is evicted).
func TestRolloutStartingSuccessor(t *testing.T) {
	t.Run("statefulset", func(t *testing.T) {
		e := newFleetEnv(t, 2, "  mode: fixed\n  count: 2\n  manage: true\nrollout: {promote: auto, soak: 1m, pause: 20s}\n",
			[]string{"n1", "n2", "n3"}, fleetNames)
		rolloutStartingSuccessor(t, e, []string{"egress-0", "egress-1"})
	})
	t.Run("daemonset", func(t *testing.T) {
		e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2"}, fleetNames)
		rolloutStartingSuccessor(t, e, []string{"n1", "n2"})
	})
}

func rolloutStartingSuccessor(t *testing.T, e *fleetEnv, all []string) {
	const tunnelPolls = 6 // the successor's tunnel is healthy only after this many polls
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), all) })
	f := e.follower()
	for range 3 {
		startCheck(t, f.fpoll(e, true), "follower start")
		e.tc.clk.Add(time.Second)
	}
	for _, n := range all {
		e.breakNext[n] = true
	}
	e.setVersion("v2", fixAntiAffinity)
	recreated := 0
	for range 200 {
		before := maps.Clone(e.podUID)
		startCheck(t, f.fpoll(e, true), "follower before the leader's step")
		r := e.step()
		startCheck(t, r, "step")
		if r.Rollout.Phase == RolloutDone {
			if recreated != len(all) {
				t.Fatalf("rollout done after %d recreations, want %d", recreated, len(all))
			}
			return
		}
		var name string
		for _, n := range all {
			if before[n] != "" && e.podUID[n] != before[n] {
				name = n
			}
		}
		if name == "" {
			e.tc.clk.Add(10 * time.Second)
			continue
		}
		recreated++
		if slices.Contains(healthyCopies(r), name) {
			t.Fatalf("%s is healthy at once: the test does not exercise a starting successor", name)
		}
		// A controller started just now (the upgrade replaced it): it has
		// not evaluated yet.
		var fresh *fleetEnv
		if recreated == 1 {
			fresh = e.follower()
		}
		for range tunnelPolls {
			startCheck(t, e.poll(time.Second), name+" starting (leader)")
			startCheck(t, f.fpoll(e, false), name+" starting (follower, before its evaluation)")
			if fresh != nil {
				startCheck(t, fresh.fpoll(e, false), name+" starting (controller just started)")
			}
		}
		e.breakNext[name] = false
		up := e.tc.clk.Now()
		e.inst[name].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true})
		e.inst[name].set(func(r *app.StatusReport) {
			for i := range r.Upstreams {
				r.Upstreams[i].Since = up
			}
		})
		e.tc.clk.Add(10 * time.Second)
	}
	t.Fatal("rollout not done")
}
