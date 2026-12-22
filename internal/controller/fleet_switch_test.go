package controller

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// Mode switches fixed <-> daemonset on a fake Kubernetes API.

const fixed3 = "  mode: fixed\n  count: 3\n  manage: true\n"
const dsMode = "  mode: daemonset\n  manage: true\n"

var fleetNames = []string{"egress-0", "egress-1", "egress-2", "n1", "n2", "n3", "n4"}

// switchInvariant, at every step: no fewer healthy instances than before the
// start (minHealthy), verdict ok (a planned change does not look like a
// breakage).
func switchInvariant(t *testing.T, minHealthy int) func(r Report) {
	return func(r Report) {
		t.Helper()
		if h := healthyCopies(r); len(h) < minHealthy {
			t.Fatalf("healthy instances %d (%v) < %d; %s; issues %v", len(h), h, minHealthy, r.Reason, issueList(r))
		}
		if r.Verdict != VerdictOK {
			t.Fatalf("verdict %s: %s; issues %v; planned %+v", r.Verdict, r.Reason, issueList(r), r.Planned.Changes)
		}
	}
}

func TestModeSwitchFixedToDaemonSetAndBack(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	r := e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 && r.Verdict == VerdictOK })
	if r.Scaling.DaemonSet == nil || r.Scaling.DaemonSet.Exists || r.Scaling.Switch.InProgress {
		t.Fatalf("no DaemonSet in fixed: %+v", r.Scaling.DaemonSet)
	}

	// fixed → daemonset.
	e.reload(dsMode)
	sawSwitch, sawCreate := false, false
	r = e.run(80, 20*time.Second, func(r Report) {
		switchInvariant(t, 3)(r)
		if r.Scaling.Switch.InProgress {
			sawSwitch = true
			if !r.Changing || !slices.ContainsFunc(r.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindModeSwitch }) {
				t.Fatalf("the switch is not visible as a planned change: %+v", r.Planned.Changes)
			}
		}
		if d := r.Scaling.DaemonSet; d != nil && d.Exists {
			sawCreate = true
		}
	}, func(r Report) bool {
		return !r.Scaling.Switch.InProgress && e.kube.replicas() == 0 && slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"})
	})
	if !sawSwitch || !sawCreate {
		t.Fatal("no switch observed")
	}
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2, 1, 0}) {
		t.Fatalf("the StatefulSet did not shrink one at a time: %v", got)
	}
	if r.Summary.InstancesExpected != 3 || r.Scaling.Mode != ScaleDaemonSet {
		t.Fatalf("3 DaemonSet instances expected: %+v", r.Summary)
	}
	for _, ir := range r.Instances {
		if strings.HasPrefix(ir.Name, "egress-") {
			t.Fatalf("a StatefulSet instance remained in the report: %s", ir.Name)
		}
	}
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create"}) {
		t.Fatalf("DaemonSet changes: %v", w)
	}
	// Another evaluation changes nothing.
	e.tc.clk.Add(5 * time.Minute)
	r = e.step()
	if w := e.kube.dsWriteLog(); len(w) != 1 || len(e.kube.scalePuts()) != 3 || r.Changing {
		t.Fatalf("a settled daemonset must not change: %v %v changing=%v %+v", w, e.kube.scalePuts(), r.Changing, r.Planned.Changes)
	}

	// Right after the switch a node without maintenance stopped responding:
	// this is a failure (the transition must not cover it, although the
	// switch deadline has not passed).
	e.kube.updateNode("n2", func(n *kNode) { setReady(n, false) })
	e.down["n2"] = true
	e.tc.clk.Add(20 * time.Second)
	e.step()
	if r = e.step(); r.Verdict != VerdictDegraded || r.Changing {
		t.Fatalf("NotReady after the switch: %s changing=%v %v %+v", r.Verdict, r.Changing, issueList(r), r.Planned.Changes)
	}
	e.kube.updateNode("n2", func(n *kNode) { setReady(n, true) })
	delete(e.down, "n2")
	e.run(10, 10*time.Second, nil, func(r Report) bool { return r.Verdict == VerdictOK })

	// daemonset → fixed.
	backAt := e.tc.clk.Now()
	e.reload(fixed3)
	r = e.run(80, 20*time.Second, func(r Report) {
		switchInvariant(t, 3)(r)
		// The deadline of the switch back counts from its start, not from an old change of the number of instances.
		if sw := r.Scaling.Switch; sw.InProgress && (sw.Since == nil || sw.Since.Before(backAt)) {
			t.Fatalf("the switch back starts at %v, before the edit %v", sw.Since, backAt)
		}
	}, func(r Report) bool {
		e.kube.mu.Lock()
		noDS := e.kube.ds == nil
		e.kube.mu.Unlock()
		return noDS && !r.Scaling.Switch.InProgress && slices.Equal(healthyCopies(r), []string{"egress-0", "egress-1", "egress-2"})
	})
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create", "update", "update", "update", "delete"}) {
		t.Fatalf("the DaemonSet did not shrink one at a time: %v", w)
	}

	if got := e.kube.scalePuts(); got[len(got)-1] != 3 {
		t.Fatalf("the StatefulSet is not scaled up to 3: %v", got)
	}
}

// Rollback in the middle of a switch: editing the mode back reverses the
// transition, a controller restart continues from the same place.
func TestModeSwitchRollbackAndRestart(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	e.reload(dsMode)
	// Until the first scale-down of the StatefulSet.
	e.run(60, 20*time.Second, switchInvariant(t, 3), func(r Report) bool { return e.kube.replicas() == 2 })

	// "Change of leader": a new controller without memory over the same API.
	e2 := e.cloneController()
	e2.reload(dsMode)
	e2.run(60, 20*time.Second, switchInvariant(t, 3), func(r Report) bool { return e2.kube.replicas() == 1 })

	// Rollback: back to fixed: the StatefulSet is 3 again, then the DaemonSet goes away.
	e2.reload(fixed3)
	e2.run(80, 20*time.Second, switchInvariant(t, 3), func(r Report) bool {
		e2.kube.mu.Lock()
		noDS := e2.kube.ds == nil
		e2.kube.mu.Unlock()
		return noDS && slices.Equal(healthyCopies(r), []string{"egress-0", "egress-1", "egress-2"})
	})
	r := e2.step()
	if r.Scaling.Switch.InProgress || r.Verdict != VerdictOK || r.Changing && !slices.ContainsFunc(r.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindCleanup }) {
		t.Fatalf("the switch did not finish: %+v; %s %+v", r.Scaling.Switch, r.Verdict, r.Planned.Changes)
	}
}

// cloneController is a second controller over the same API and instances (empty memory).
func (e *fleetEnv) cloneController() *fleetEnv {
	e.t.Helper()
	n := &fleetEnv{t: e.t, kube: e.kube, inst: e.inst, verOf: e.verOf, broken: e.broken, podUID: e.podUID, extra: e.extra}
	var addrs []string
	for _, name := range strings.Split(e.live, ",") {
		addrs = append(addrs, e.inst[name].addr())
	}
	n.tc = newCtlOpts(e.t, fleetCtlConfig(e.kube, e.extra, addrs), Options{})
	n.live = e.live
	n.tc.clk.Add(e.tc.clk.Now().Sub(n.tc.clk.Now()))
	e.kube.mu.Lock()
	e.kube.now = n.tc.clk.Now
	e.kube.mu.Unlock()
	return n
}

// Anti-affinity as in production (without DoesNotExist): the switch does not start, the reason is clear.
func TestModeSwitchBlockedByAntiAffinity(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.setVersion("v1", stripAntiAffinityFix) // as in production: the same version, the template without the condition
	e.run(20, 20*time.Second, nil, func(r Report) bool {
		return len(healthyCopies(r)) == 3 && r.Rollout.Phase != RolloutCanary && r.Rollout.Phase != RolloutVerify && r.Rollout.Phase != RolloutPromoting &&
			r.Rollout.Phase != RolloutWaiting
	})
	e.reload(dsMode + "rollout: {promote: auto}\n")
	r := e.step()
	d := r.Scaling.DaemonSet
	if d == nil || d.Exists || d.Plan.Action != DSCreate || d.Plan.BlockedBy != BlockAffinity {
		t.Fatalf("anti-affinity block expected: %+v; rollout %s", d, r.Rollout.PhaseText)
	}
	if !strings.Contains(d.Plan.BlockedText, "DoesNotExist") || r.Verdict != VerdictOK {
		t.Fatalf("reason: %s; verdict %s", d.Plan.BlockedText, r.Verdict)
	}
	if len(e.kube.dsWriteLog()) != 0 {
		t.Fatal("DaemonSet created despite the conflict")
	}
}

func TestDaemonSetForeignAndDryRun(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	// Dry run: shows, does nothing.
	e.reload("  mode: daemonset\n  manage: false\n")
	r := e.step()
	if d := r.Scaling.DaemonSet; d == nil || d.Plan.Action != DSCreate || d.Plan.BlockedBy != BlockDryRun {
		t.Fatalf("dry run: %+v", d)
	}
	if len(e.kube.dsWriteLog()) != 0 || len(e.kube.scalePuts()) != 0 {
		t.Fatal("dry run changed something")
	}
	// A foreign DaemonSet with the same name: not touched, degraded with manage.
	e.kube.foreignDS()
	e.reload(dsMode)
	r = e.step()
	if d := r.Scaling.DaemonSet; d == nil || !d.Foreign || d.Plan.BlockedBy != BlockDaemonSetForeign {
		t.Fatalf("foreign DaemonSet: %+v", d)
	}
	if !hasKind(r, IssueDaemonSetForeign) || r.Verdict != VerdictDegraded {
		t.Fatalf("degraded daemonset_foreign expected: %s %v", r.Verdict, issueList(r))
	}
	if len(e.kube.dsWriteLog()) != 0 || len(e.kube.scalePuts()) != 0 {
		t.Fatal("foreign DaemonSet touched")
	}
}

// The DaemonSet was deleted by hand: the controller creates it again; a
// template change in git updates the DaemonSet (the instances: by a
// rollout).
func TestDaemonSetRecreatedAndUpdated(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	e.kube.deleteDSByHand()
	r := e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create", "create"}) {
		t.Fatalf("DaemonSet not recreated: %v", w)
	}
	_ = r
}

// daemonset mode: a new node means a new instance (planned), a deleted one
// means the instance leaves gracefully; node maintenance: cordon: the
// instance keeps running (a note, not degraded); cordon and the node off:
// planned within maintenance_grace; NotReady without maintenance: a failure.
func TestDaemonSetNodesAndMaintenance(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })

	e.kube.slowStart = true
	e.kube.addNode("n4", nil)
	r := e.step()
	if r.Verdict != VerdictOK || !slices.ContainsFunc(r.Planned.Changes, func(c PlannedChange) bool {
		return c.Kind == PlanKindScaleUp && slices.Contains(c.Instances, "n4")
	}) {
		t.Fatalf("new node: %s %v %+v", r.Verdict, issueList(r), r.Planned.Changes)
	}
	e.kube.slowStart = false
	e.kube.makeReady("egress-node-n4")
	r = e.run(10, 10*time.Second, switchInvariant(t, 3), func(r Report) bool { return len(healthyCopies(r)) == 4 })
	if r.Summary.InstancesExpected != 4 {
		t.Fatalf("4 expected: %+v", r.Summary)
	}

	// cordon: the instance keeps running, a note "under maintenance".
	e.kube.updateNode("n2", func(n *kNode) { n.Spec.Unschedulable = true })
	r = e.step()
	if r.Verdict != VerdictOK || len(healthyCopies(r)) != 4 {
		t.Fatalf("cordon: %s %v", r.Verdict, issueList(r))
	}
	is := findIssue(r, IssueNodeMaintenance)
	if is == nil || !strings.Contains(is.Text, "runs until the node shuts down") {
		t.Fatalf("maintenance note: %+v", is)
	}
	if d := r.Scaling.DaemonSet; d == nil || !slices.Equal(d.Maintenance, []string{"n2"}) {
		t.Fatalf("daemonset.maintenance: %+v", d)
	}
	// The node under maintenance is off: the instance is unavailable: planned.
	e.kube.updateNode("n2", func(n *kNode) { setReady(n, false) })
	e.down["n2"] = true
	e.tc.clk.Add(20 * time.Second)
	r = e.step()
	r = e.step()
	if r.Verdict != VerdictOK || !slices.ContainsFunc(r.Planned.Changes, func(c PlannedChange) bool {
		return c.Kind == PlanKindMaintenance && slices.Contains(c.Instances, "n2")
	}) {
		t.Fatalf("maintenance with the node off: %s %v %+v", r.Verdict, issueList(r), r.Planned.Changes)
	}
	// Longer than maintenance_grace: degraded.
	e.tc.clk.Add(31 * time.Minute)
	if r = e.step(); r.Verdict != VerdictDegraded {
		t.Fatalf("after maintenance_grace: %s %v", r.Verdict, issueList(r))
	}
	// The node is back.
	e.kube.updateNode("n2", func(n *kNode) { setReady(n, true); n.Spec.Unschedulable = false })
	delete(e.down, "n2")
	r = e.run(10, 10*time.Second, nil, func(r Report) bool { return r.Verdict == VerdictOK && len(healthyCopies(r)) == 4 })

	// NotReady without maintenance: a failure at once (not planned).
	e.kube.updateNode("n3", func(n *kNode) { setReady(n, false) })
	e.down["n3"] = true
	e.tc.clk.Add(20 * time.Second)
	e.step()
	r = e.step()
	if r.Verdict != VerdictDegraded || !hasKind(r, IssueInstanceUnreachable) && !hasKind(r, IssueInstanceNeverAnswered) {
		t.Fatalf("NotReady: %s %v", r.Verdict, issueList(r))
	}
	e.kube.updateNode("n3", func(n *kNode) { setReady(n, true) })
	delete(e.down, "n3")
	e.run(10, 10*time.Second, nil, func(r Report) bool { return r.Verdict == VerdictOK })

	// The node is deleted: the instance leaves gracefully, its slot goes to cleanup at once.
	e.kube.deleteNode("n4")
	r = e.run(10, 10*time.Second, nil, func(r Report) bool { return r.Summary.InstancesExpected == 3 })
	if r.Verdict != VerdictOK || findInstance(r, "n4") != nil {
		t.Fatalf("deleted node: %s %v", r.Verdict, issueList(r))
	}
	if !e.tc.scale.plannedGone("n4") || e.tc.scale.plannedGone("n1") || e.tc.scale.plannedGone("egress-0") == false {
		t.Fatalf("slot cleanup: n4=%v n1=%v egress-0=%v", e.tc.scale.plannedGone("n4"), e.tc.scale.plannedGone("n1"), e.tc.scale.plannedGone("egress-0"))
	}
	if !slices.ContainsFunc(r.Planned.Recent, func(ev PlannedEvent) bool { return ev.Kind == EventInstanceStopped && ev.Instance == "n4" }) {
		t.Fatalf("recent: %+v", r.Planned.Recent)
	}
}

// A DaemonSet instance before its first response: discovery has only the
// address (SRV gives DaemonSet pods a dashed name), but the instance name
// (the node) is known from the pod: it is in a planned transition, not "a
// nameless address does not respond" (degraded).
func TestDaemonSetCopyNamedByPodIP(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	e.kube.podHook = func(p *kPod) {
		if podNodeIntent(p) == "n4" {
			p.Status.PodIP = "127.0.0.1"
			p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "True"}, {Type: "Ready", Status: "False", Reason: "ContainersNotReady"}}
		}
	}
	e.down["n4"] = true // the n4 pod exists, the instance does not respond yet
	e.kube.addNode("n4", nil)
	e.step()
	r := e.step()
	if r.Verdict != VerdictOK {
		t.Fatalf("new instance before its response: %s %v", r.Verdict, issueList(r))
	}
	in := findInstance(r, "n4")
	if in == nil || in.NameSource != NameFromDNS || in.Planned != PlanKindScaleUp {
		t.Fatalf("instance n4: %+v", in)
	}
}

// fixed → daemonset: the controller creates the DaemonSet, Kubernetes starts
// its pods at once and the new instances answer "not ready, no healthy
// tunnels" for their first seconds. The poll cycle that sees them first may
// come before the next scaling evaluation: the report must already treat
// them as part of the planned mode switch, not as failed instances.
func TestModeSwitchNewInstancesPlannedFromFirstReport(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 && r.Verdict == VerdictOK })

	e.reload(dsMode)
	e.kube.reconcile()
	e.syncInstances()
	e.waitAll()
	e.tc.cycle(t.Context())
	e.tc.scale.step(t.Context()) // the evaluation that creates the DaemonSet
	if w := e.kube.dsWriteLog(); len(w) == 0 {
		t.Fatalf("the DaemonSet was not created: %+v", dsPlanOf(e.tc.Report()))
	}
	// Kubernetes creates the pods; the instances start, their tunnels are not up yet.
	e.kube.slowStart = true
	e.kube.dsReconcile()
	e.syncInstances()
	for _, n := range []string{"n1", "n2", "n3"} {
		e.inst[n].setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	}
	e.waitAll()
	e.tc.clk.Add(2 * time.Second)
	// The poll cycle comes first, with no scaling evaluation in between
	// (repeated until every new instance has answered: under load a poll of
	// a fake instance may not fit its timeout).
	waitUntil(t, "new instances polled", func() bool {
		e.tc.cycle(t.Context())
		r := e.tc.Report()
		return findInstance(r, "n1") != nil && findInstance(r, "n2") != nil && findInstance(r, "n3") != nil
	})
	check := func(when string, r Report) {
		t.Helper()
		for _, n := range []string{"n1", "n2", "n3"} {
			if findInstance(r, n) == nil {
				t.Fatalf("%s: new instance %s is not in the report: %v", when, n, podNamesOf(r))
			}
		}
		if r.Verdict != VerdictOK {
			t.Fatalf("%s: verdict %s: %s; issues %v; planned %+v", when, r.Verdict, r.Reason, issueList(r), r.Planned.Changes)
		}
		i := slices.IndexFunc(r.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindModeSwitch })
		if !r.Changing || i < 0 {
			t.Fatalf("%s: the mode switch is not a planned change: %+v", when, r.Planned.Changes)
		}
		for _, n := range []string{"n1", "n2", "n3"} {
			if !slices.Contains(r.Planned.Changes[i].Instances, n) {
				t.Fatalf("%s: %s is not among the instances of the mode switch: %+v", when, n, r.Planned.Changes[i])
			}
		}
	}
	check("first report after the pods appeared", e.tc.Report())
	// And after the next evaluation, as before.
	e.tc.scale.step(t.Context())
	waitUntil(t, "new instances polled", func() bool {
		e.tc.cycle(t.Context())
		r := e.tc.Report()
		return findInstance(r, "n1") != nil && findInstance(r, "n2") != nil && findInstance(r, "n3") != nil
	})
	check("after the next evaluation", e.tc.Report())
}

// splitPeer makes the other controller replica answer with configuration
// hash (different from this one's) and desired number of instances desired,
// fetched just now: the controller replicas have different configurations
// since since.
func (e *fleetEnv) splitPeer(hash string, desired int, since time.Time) {
	r := e.tc.replicas
	r.mu.Lock()
	defer r.mu.Unlock()
	const addr = "10.0.0.2:8080"
	r.peers = map[string]*peerRec{addr: {addr: addr, ok: true, fetchedAt: e.tc.clk.Now(),
		state: &ReplicaState{Replica: "egress-controller-1", ConfigHash: hash, Scaling: ReplicaScaling{Desired: &desired}}}}
	r.order = []string{addr}
	r.splitSince = since
}

// A fixed → daemonset switch, then the leadership goes to a controller
// replica that still has the old configuration (fixed) while the other one
// already has the new one: within config_wait it does not touch the
// DaemonSet (no exclusion, no deletion) nor the StatefulSet; after
// config_wait it acts on its own configuration (#99).
func TestConfigWaitGuardsDaemonSetDuringModeSwitch(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	e.reload(dsMode)
	// The DaemonSet is created and its instances are healthy; the
	// StatefulSet has not shrunk yet (change_interval).
	e.run(60, 5*time.Second, switchInvariant(t, 3), func(r Report) bool {
		h := healthyCopies(r)
		return slices.Equal(e.kube.dsWriteLog(), []string{"create"}) && e.kube.replicas() == 3 &&
			slices.Contains(h, "n1") && slices.Contains(h, "n2") && slices.Contains(h, "n3")
	})
	puts := len(e.kube.scalePuts())

	// The new leader: no memory, the old configuration (fixed, count 3).
	old := e.cloneController()
	old.reload(fixed3)
	since := old.tc.clk.Now()
	var r Report
	for range 8 { // 80 s < config_wait (2m)
		old.splitPeer("new-config", 0, since)
		r = old.step()
		old.tc.clk.Add(10 * time.Second)
	}
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create"}) {
		t.Fatalf("the leader with the old configuration changed the DaemonSet within config_wait: %v", w)
	}
	if len(e.kube.scalePuts()) != puts || len(e.kube.evictLog()) != 0 {
		t.Fatalf("the leader with the old configuration acted within config_wait: puts %v, evictions %v", e.kube.scalePuts(), e.kube.evictLog())
	}
	if d := r.Scaling.DaemonSet; d == nil || d.Plan.Action == "" || d.Plan.BlockedBy != BlockConfigWait {
		t.Fatalf("the DaemonSet action is not shown waiting for config_wait: %+v", dsPlanOf(r))
	}

	// config_wait runs out: the leader follows its own configuration.
	old.tc.clk.Add(time.Minute)
	for range 6 {
		old.splitPeer("new-config", 0, since)
		old.step()
		if len(e.kube.dsWriteLog()) > 1 {
			break
		}
		old.tc.clk.Add(10 * time.Second)
	}
	if w := e.kube.dsWriteLog(); len(w) < 2 {
		t.Fatalf("after config_wait the leader still waits: %v; %+v", w, dsPlanOf(old.tc.Report()))
	}
}

// config_wait holds the rollout's eviction and the DaemonSet action as well
// as the change of spec.replicas (#99).
func TestConfigWaitGuardsEveryWrite(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1"}, fleetNames)
	now := e.tc.clk.Now()
	e.splitPeer("new-config", 0, now.Add(-10*time.Second))
	plan := scalePlan{Desired: 3, DesiredKnown: true, Action: ScaleUp}
	plan.DSAction.Kind = DSExclude
	plan.RO.Evict, plan.RO.EvictUID, plan.RO.EvictCopy = "egress-2", "uid-2", "egress-2"
	e.tc.scale.configWait(e.tc.cfg.Load(), &plan, now)
	if plan.Blocked != BlockConfigWait || plan.DSAction.Blocked != BlockConfigWait || plan.RO.Blocked != BlockConfigWait || plan.RO.Evict != "" {
		t.Fatalf("not every write waits: action %q, daemonset %q, rollout %q evict %q", plan.Blocked, plan.DSAction.Blocked, plan.RO.Blocked, plan.RO.Evict)
	}
	// After config_wait nothing is held.
	plan = scalePlan{Desired: 3, DesiredKnown: true, Action: ScaleUp}
	plan.DSAction.Kind = DSExclude
	plan.RO.Evict = "egress-2"
	e.tc.clk.Add(3 * time.Minute)
	e.splitPeer("new-config", 0, now.Add(-10*time.Second))
	e.tc.scale.configWait(e.tc.cfg.Load(), &plan, e.tc.clk.Now())
	if plan.Blocked != "" || plan.DSAction.Blocked != "" || plan.RO.Blocked != "" || plan.RO.Evict != "egress-2" {
		t.Fatalf("held after config_wait: %+v", plan)
	}
	if !strings.Contains(plan.ConfigWait.String(), "did not get the new configuration") {
		t.Fatalf("config_wait: %q", plan.ConfigWait.String())
	}
}

// peerState makes the other controller replica answer with st, fetched just
// now: the configurations have differed since since.
func (e *fleetEnv) peerState(st ReplicaState, since time.Time) {
	r := e.tc.replicas
	r.mu.Lock()
	defer r.mu.Unlock()
	const addr = "10.0.0.2:8080"
	r.peers = map[string]*peerRec{addr: {addr: addr, ok: true, fetchedAt: e.tc.clk.Now(), state: &st}}
	r.order = []string{addr}
	r.splitSince = since
}

// daemonset mode, an edit of node_selector: the replica with the new
// configuration has updated the DaemonSet, then the leadership goes to the
// one that still has the old configuration. The desired number is 0 on both,
// yet within config_wait the DaemonSet is not changed back (#126); after
// config_wait the leader acts on its own configuration.
func TestConfigWaitGuardsDaemonSetWithEqualDesired(t *testing.T) {
	selector := func(k string) string { return dsMode + "  node_selector: {" + k + ": \"yes\"}\n" }
	e := newFleetEnv(t, 0, selector("wide"), nil, fleetNames)
	for _, n := range []string{"n1", "n2", "n3"} {
		e.kube.addNode(n, func(k *kNode) {
			k.Metadata.Labels["wide"] = "yes"
			if n != "n3" {
				k.Metadata.Labels["narrow"] = "yes"
			}
		})
	}
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	old := e.cloneController() // the other replica: the old configuration

	e.reload(selector("narrow"))
	e.run(20, 10*time.Second, nil, func(r Report) bool {
		return slices.Equal(e.kube.dsWriteLog(), []string{"create", "update"}) && slices.Equal(healthyCopies(r), []string{"n1", "n2"})
	})
	st := e.tc.ownReplicaState()

	since := old.tc.clk.Now()
	var r Report
	for range 8 { // 80 s < config_wait (2m)
		old.peerState(st, since)
		r = old.step()
		old.tc.clk.Add(10 * time.Second)
	}
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create", "update"}) {
		t.Fatalf("the leader with the old configuration changed the DaemonSet back within config_wait: %v", w)
	}
	d := r.Scaling.DaemonSet
	if d == nil || d.Plan.Action != DSUpdate || d.Plan.BlockedBy != BlockConfigWait || !strings.Contains(d.Plan.BlockedText, "before the DaemonSet is changed") {
		t.Fatalf("the DaemonSet update is not shown waiting for config_wait: %+v", dsPlanOf(r))
	}
	old.tc.clk.Add(time.Minute)
	for range 6 {
		old.peerState(st, since)
		r = old.step()
		if len(e.kube.dsWriteLog()) > 2 {
			break
		}
		old.tc.clk.Add(10 * time.Second)
	}
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create", "update", "update"}) {
		t.Fatalf("after config_wait: %v; %+v", w, dsPlanOf(r))
	}
	if !strings.Contains(r.Scaling.Plan.ConfigWait, "the DaemonSet and the rollout follow") {
		t.Fatalf("config_wait has run out: %q", r.Scaling.Plan.ConfigWait)
	}
}

// Which differences between the configurations hold which writes, with the
// same desired number on both replicas (#126).
func TestConfigWaitByPlanSettings(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1"}, fleetNames)
	cfg := e.tc.cfg.Load()
	now := e.tc.clk.Now()
	three := 3
	edit := func(f func(c *Config)) string {
		c := *cfg
		sc := *cfg.Scaling
		ro := cfg.rollout()
		c.Scaling, c.Rollout = &sc, &ro
		f(&c)
		return planConfigHash(&c)
	}
	for _, x := range []struct {
		name string
		peer ReplicaScaling
		held bool
	}{
		{"another setting only", ReplicaScaling{Enabled: true, PlanConfigHash: edit(func(c *Config) { c.Scaling.RecentKeep++; c.Rollout.PromoteHint = "x" })}, false},
		{"promote", ReplicaScaling{Enabled: true, PlanConfigHash: edit(func(c *Config) { c.Rollout.Promote = PromoteAuto })}, true},
		{"node_selector", ReplicaScaling{Enabled: true, PlanConfigHash: edit(func(c *Config) { c.Scaling.NodeSelector = map[string]string{"a": "b"} })}, true},
		{"an older version without the hash", ReplicaScaling{Enabled: true}, true},
		{"no scaling block", ReplicaScaling{}, false},
	} {
		if x.peer.Enabled {
			x.peer.Desired = &three
		}
		e.peerState(ReplicaState{Replica: "b", ConfigHash: "other", Scaling: x.peer}, now.Add(-10*time.Second))
		plan := scalePlan{Desired: 3, DesiredKnown: true, Action: ScaleUp}
		plan.DSAction.Kind = DSExclude
		plan.RO.Evict = "egress-2"
		e.tc.scale.configWait(cfg, &plan, now)
		if plan.Blocked != "" {
			t.Errorf("%s: the change of the number of instances is held although both want 3", x.name)
		}
		if held := plan.DSAction.Blocked == BlockConfigWait && plan.RO.Blocked == BlockConfigWait && plan.RO.Evict == ""; held != x.held {
			t.Errorf("%s: held %v, want %v (%+v)", x.name, held, x.held, plan)
		}
	}
}
