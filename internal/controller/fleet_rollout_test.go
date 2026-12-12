package controller

import (
	"github.com/ifZenElse-team/watari/internal/app"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// A rollout run by the controller on a fake Kubernetes API.

func rolloutInvariant(t *testing.T, minHealthy int) func(r Report) {
	return func(r Report) {
		t.Helper()
		if h := healthyCopies(r); len(h) < minHealthy {
			t.Fatalf("healthy instances %d (%v) < %d; %s; rollout %s", len(h), h, minHealthy, r.Reason, r.Rollout.PhaseText)
		}
		if r.Verdict != VerdictOK && r.Rollout.Phase != RolloutStopped {
			t.Fatalf("verdict %s during the rollout: %s; issues %v; rollout %s", r.Verdict, r.Reason, issueList(r), r.Rollout.PhaseText)
		}
	}
}

func newRolloutEnv(t *testing.T, extra string) *fleetEnv {
	t.Helper()
	e := newFleetEnv(t, 3, fixed3+extra, []string{"n1", "n2", "n3"}, fleetNames)
	e.kube.readyNow = true
	e.run(10, 10*time.Second, nil, func(r Report) bool {
		return len(healthyCopies(r)) == 3 && (r.Rollout.Phase == RolloutIdle || r.Rollout.Phase == RolloutDone)
	})
	return e
}

func versionsOf(r Report) map[string]string {
	out := map[string]string{}
	for _, ir := range r.Instances {
		out[ir.Name] = ir.Version
	}
	return out
}

func TestRolloutFixedManualGate(t *testing.T) {
	e := newRolloutEnv(t, "")
	r := e.step()
	if r.Rollout.Mode != "controller" || r.Rollout.Canary != "egress-2" || !strings.Contains(r.Rollout.CanaryRule, "highest ordinal") {
		t.Fatalf("canary in advance: %+v", r.Rollout)
	}
	e.setVersion("v2", fixAntiAffinity)
	sawCanary, sawVerify := false, false
	r = e.run(40, 20*time.Second, func(r Report) {
		rolloutInvariant(t, 2)(r)
		switch r.Rollout.Phase {
		case RolloutCanary:
			sawCanary = true
		case RolloutVerify:
			sawVerify = true
			if !r.Changing || !slices.ContainsFunc(r.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindRollout }) {
				t.Fatalf("the rollout is not visible as a planned change: %+v", r.Planned.Changes)
			}
		}
	}, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	if !sawVerify || len(e.kube.evictLog()) != 1 || e.kube.evictLog()[0] != "egress-2" {
		t.Fatalf("canary: canary=%v verify=%v evicted %v", sawCanary, sawVerify, e.kube.evictLog())
	}
	if v := versionsOf(r); v["egress-2"] != "v2" || v["egress-1"] != "v1" || v["egress-0"] != "v1" {
		t.Fatalf("versions: %v", v)
	}
	if !hasKind(r, IssueRolloutWaiting) || r.Verdict != VerdictOK || r.Rollout.PromoteHint == "" || r.Rollout.WaitingSince == nil {
		t.Fatalf("awaiting promotion: %s %v %+v", r.Verdict, issueList(r), r.Rollout)
	}
	ch := slices.IndexFunc(r.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindRollout })
	if ch < 0 || r.Planned.Changes[ch].Deadline != nil || !strings.Contains(r.Planned.Changes[ch].Text, "awaiting promotion") {
		t.Fatalf("planned changes line: %+v", r.Planned.Changes)
	}
	// Waiting for a person has no deadline: an hour later still ok and nothing touched.
	e.tc.clk.Add(time.Hour)
	r = e.step()
	if r.Rollout.Phase != RolloutWaiting || r.Verdict != VerdictOK || len(e.kube.evictLog()) != 1 {
		t.Fatalf("an hour later: %s %s %v", r.Rollout.Phase, r.Verdict, e.kube.evictLog())
	}
	// Promoting another version does nothing.
	e.reload(fixed3 + "rollout: {promote: v9.9.9}\n")
	e.tc.clk.Add(time.Minute)
	if r = e.step(); r.Rollout.Phase != RolloutWaiting {
		t.Fatalf("promotion of another version: %s", r.Rollout.Phase)
	}
	// Promotion through git: the rest one at a time.
	e.reload(fixed3 + "rollout: {promote: v2}\n")
	r = e.run(60, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if got := e.kube.evictLog(); !slices.Equal(got, []string{"egress-2", "egress-1", "egress-0"}) {
		t.Fatalf("order: %v", got)
	}
	if v := versionsOf(r); v["egress-0"] != "v2" || v["egress-1"] != "v2" {
		t.Fatalf("versions: %v", v)
	}
	if len(r.Rollout.History) == 0 || r.Rollout.History[0].Result != "done" || r.Rollout.History[0].Version != "v2" ||
		!strings.Contains(r.Rollout.History[0].PromotedBy, "rollout.promote: v2") {
		t.Fatalf("history: %+v", r.Rollout.History)
	}
	// An edit of the controller configuration is not a rollout.
	e.reload(fixed3 + "rollout: {promote: manual}\n")
	e.tc.clk.Add(time.Minute)
	if r = e.step(); r.Rollout.Phase != RolloutDone || len(e.kube.evictLog()) != 3 {
		t.Fatalf("after a configuration edit: %s %v", r.Rollout.Phase, e.kube.evictLog())
	}
}

func TestRolloutAutoAndBlocksScaling(t *testing.T) {
	e := newRolloutEnv(t, "rollout: {promote: auto, soak: 1m, pause: 20s}\n")
	e.setVersion("v2", fixAntiAffinity)
	// The canary is updated: changes of the number of instances and of the mode wait for the rollout.
	e.run(20, 10*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutVerify })
	e.reload("  mode: fixed\n  count: 2\n  manage: true\nrollout: {promote: auto, soak: 1m, pause: 20s}\n")
	r := e.step()
	if r.Scaling.Plan.Action != ScaleDown || r.Scaling.Plan.BlockedBy != BlockRollout {
		t.Fatalf("scale-down during the rollout: %+v", r.Scaling.Plan)
	}
	e.reload(dsMode + "rollout: {promote: auto, soak: 1m, pause: 20s}\n")
	r = e.step()
	if d := r.Scaling.DaemonSet; d == nil || d.Plan.Action != DSCreate || d.Plan.BlockedBy != BlockRollout {
		t.Fatalf("mode switch during the rollout: %+v", d)
	}
	e.reload(fixed3 + "rollout: {promote: auto, soak: 1m, pause: 20s}\n")
	r = e.run(60, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if got := e.kube.evictLog(); !slices.Equal(got, []string{"egress-2", "egress-1", "egress-0"}) {
		t.Fatalf("order: %v", got)
	}
	if r.Rollout.History[0].PromotedBy == "" || !strings.Contains(r.Rollout.History[0].PromotedBy, "auto") {
		t.Fatalf("promoted by: %+v", r.Rollout.History[0])
	}
}

// The canary did not become healthy: the rollout stops, degraded with the
// reason, the rest untouched. A revert in git: the canary returns without
// the gate.
func TestRolloutCanaryFailsThenRevert(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.kube.podHook = func(p *kPod) {
		if p.Metadata.Labels["controller-revision-hash"] == e.kube.revs[templateHash(sampleTemplate(t, "v-bad", fixAntiAffinity))] {
			p.Status.Phase = "Pending"
			p.Status.Conditions = []kCondition{{Type: "PodScheduled", Status: "True"}, {Type: "Ready", Status: "False", Reason: "ContainersNotReady"}}
			p.Status.ContainerStatuses = []kContainerStatus{{Name: "egress", Image: "registry/egress:v-bad"}}
			p.Status.ContainerStatuses[0].State.Waiting = &struct {
				Reason  string `json:"reason,omitempty"`
				Message string `json:"message,omitempty"`
			}{Reason: "ImagePullBackOff", Message: "manifest unknown"}
		}
	}
	e.setVersion("v-bad", fixAntiAffinity)
	r := e.run(60, time.Minute, func(r Report) {
		if r.Rollout.Phase != RolloutStopped && r.Verdict != VerdictOK {
			t.Fatalf("before the verification deadline it is planned: %s %v", r.Verdict, issueList(r))
		}
		if h := healthyCopies(r); len(h) < 2 {
			t.Fatalf("healthy %v", h)
		}
	}, func(r Report) bool { return r.Rollout.Phase == RolloutStopped })
	if r.Verdict != VerdictDegraded || !hasKind(r, IssueRolloutFailed) || !strings.Contains(r.Rollout.Stopped, "ImagePullBackOff") {
		t.Fatalf("stop: %s %v; %q", r.Verdict, issueList(r), r.Rollout.Stopped)
	}
	if r.Rollout.Focus != "egress-2" || len(e.kube.evictLog()) != 1 {
		t.Fatalf("other instances touched: %v", e.kube.evictLog())
	}
	if hasKind(r, IssueNoHealthyTunnels) || len(r.Alert.LastSentKind) > 0 {
		t.Fatalf("no alert expected: %v", issueList(r))
	}
	// It stays stopped, touching nothing.
	e.tc.clk.Add(30 * time.Minute)
	if r = e.step(); r.Rollout.Phase != RolloutStopped || len(e.kube.evictLog()) != 1 {
		t.Fatalf("after the stop: %s %v", r.Rollout.Phase, e.kube.evictLog())
	}
	// A revert in git: the previous version; the canary returns without promotion.
	e.setVersion("v1", fixAntiAffinity)
	r = e.run(40, 20*time.Second, nil, func(r Report) bool {
		return r.Rollout.Phase == RolloutDone && len(healthyCopies(r)) == 3 && r.Verdict == VerdictOK
	})
	if got := e.kube.evictLog(); !slices.Equal(got, []string{"egress-2", "egress-2"}) {
		t.Fatalf("the revert touched too much: %v", got)
	}
	if v := versionsOf(r); v["egress-2"] != "v1" {
		t.Fatalf("versions after the revert: %v", v)
	}
	if !slices.ContainsFunc(r.Rollout.History, func(h RolloutEvent) bool { return h.Result == "stopped" && h.Version == "v-bad" }) {
		t.Fatalf("history: %+v", r.Rollout.History)
	}
}

// A failure on the third instance: two updated, the third did not become healthy.
func TestRolloutFailsOnThirdCopy(t *testing.T) {
	e := newRolloutEnv(t, "rollout: {promote: auto, soak: 1m, pause: 20s, verify_timeout: 5m}\n")
	// The third one (egress-0) does not bring its tunnels up after being recreated.
	e.breakNext["egress-0"] = true
	e.setVersion("v2", fixAntiAffinity)
	r := e.run(80, 30*time.Second, func(r Report) {
		if r.Rollout.Phase != RolloutStopped {
			rolloutInvariant(t, 2)(r)
		}
	}, func(r Report) bool { return r.Rollout.Phase == RolloutStopped })
	if r.Rollout.Focus != "egress-0" || !strings.Contains(r.Rollout.Stopped, "egress-0") {
		t.Fatalf("reason: %q", r.Rollout.Stopped)
	}
	if r.Verdict != VerdictDegraded || len(e.kube.evictLog()) != 3 {
		t.Fatalf("verdict: %s; evicted %v", r.Verdict, e.kube.evictLog())
	}
	if v := versionsOf(r); v["egress-1"] != "v2" || v["egress-2"] != "v2" {
		t.Fatalf("versions: %v", v)
	}
}

// A new rollout over an unfinished one and a change of leader in the middle of a rollout.
func TestRolloutSupersededAndLeaderChange(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.setVersion("v2", fixAntiAffinity)
	e.run(40, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	e.setVersion("v3", fixAntiAffinity)
	r := e.run(40, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool {
		return r.Rollout.Phase == RolloutWaiting && r.Rollout.Target.Version == "v3"
	})
	if got := e.kube.evictLog(); !slices.Equal(got, []string{"egress-2", "egress-2"}) {
		t.Fatalf("a new rollout means one canary again: %v", got)
	}
	if len(r.Rollout.History) == 0 || r.Rollout.History[0].Result != "superseded" || r.Rollout.History[0].Version != "v2" {
		t.Fatalf("history: %+v", r.Rollout.History)
	}
	// Promotion and a change of leader in the middle of promoting.
	e.reload(fixed3 + "rollout: {promote: v3}\n")
	e.run(40, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return len(e.kube.evictLog()) == 3 })
	e2 := e.cloneController()
	r = e2.run(60, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if got := e2.kube.evictLog(); !slices.Equal(got, []string{"egress-2", "egress-2", "egress-1", "egress-0"}) {
		t.Fatalf("after a change of leader: %v", got)
	}
}

// A rollout in daemonset mode: the canary is the last one by node name.
func TestRolloutDaemonSet(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"}) })
	r := e.step()
	if r.Rollout.Set != SetDaemonSet || r.Rollout.Canary != "n3" {
		t.Fatalf("canary in daemonset: %+v", r.Rollout)
	}
	e.setVersion("v2", fixAntiAffinity)
	r = e.run(80, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if got := e.kube.evictLog(); !slices.Equal(got, []string{"egress-node-n3", "egress-node-n2", "egress-node-n1"}) {
		t.Fatalf("order in daemonset: %v", got)
	}
	if v := versionsOf(r); v["n1"] != "v2" || v["n3"] != "v2" {
		t.Fatalf("versions: %v", v)
	}
	if w := e.kube.dsWriteLog(); !slices.Equal(w, []string{"create", "update"}) {
		t.Fatalf("DaemonSet: %v", w)
	}
}

// A hand-written StatefulSet with the previous scheme (RollingUpdate,
// partition): a configuration problem. The controller does not run the
// rollout, does not follow partition (no blocked_by rollout for scaling)
// and evicts nothing; the issue says how to fix the manifest, and
// scaling.actual.partition reports the value read.
func TestRolloutRefusesRollingUpdate(t *testing.T) {
	e := newRolloutEnv(t, "rollout: {promote: auto}\n")
	e.kube.updateSTS(func(s *kStatefulSet) {
		p := int32(2)
		s.Spec.UpdateStrategy.Type = "RollingUpdate"
		s.Spec.UpdateStrategy.RollingUpdate = &struct {
			Partition *int32 `json:"partition,omitempty"`
		}{Partition: &p}
	})
	e.setVersion("v2", fixAntiAffinity)
	e.tc.clk.Add(time.Minute)
	e.step()
	r := e.step()
	ro := r.Rollout
	if ro.Mode != "controller" || ro.Phase != RolloutBlocked || ro.BlockedBy != BlockUpdateStrategy ||
		!strings.Contains(ro.BlockedText, "updateStrategy RollingUpdate") || len(e.kube.evictLog()) != 0 {
		t.Fatalf("RollingUpdate: %+v %v", ro, e.kube.evictLog())
	}
	is := hasIssue(r, IssueUpdateStrategy)
	want := "StatefulSet egress: updateStrategy RollingUpdate with partition 2 is not supported: the previous rollout scheme was removed, " +
		"the controller does not follow partition and runs the rollout (canary, verification, promotion) only with OnDelete; " +
		"in the manifest set updateStrategy.type: OnDelete and remove rollingUpdate.partition"
	if is == nil || is.Severity != SeverityWarning || is.Text != want {
		t.Fatalf("issue: %+v", is)
	}
	if r.Verdict != VerdictOK || r.Scaling.Actual == nil || r.Scaling.Actual.Partition != 2 || r.Scaling.Rollout.InProgress ||
		r.Scaling.Plan.BlockedBy == BlockRollout {
		t.Fatalf("scaling: %s %+v %+v", r.Verdict, r.Scaling.Actual, r.Scaling.Plan)
	}
	if ru := e.tc.ReportIn(i18n.RU); hasIssue(ru, IssueUpdateStrategy).Text != i18n.T(i18n.RU, "rollout.issue.update_strategy_partition",
		"name", "egress", "type", "RollingUpdate", "partition", 2) {
		t.Fatalf("ru: %+v", hasIssue(ru, IssueUpdateStrategy))
	}
	// Without a partition: the shorter text.
	e.kube.updateSTS(func(s *kStatefulSet) { s.Spec.UpdateStrategy.RollingUpdate = nil })
	r = e.step()
	if is := hasIssue(r, IssueUpdateStrategy); is == nil || !strings.HasSuffix(is.Text, "set updateStrategy.type: OnDelete and remove rollingUpdate") ||
		strings.Contains(is.Text, "partition") || r.Scaling.Actual.Partition != 0 {
		t.Fatalf("issue without partition: %+v", is)
	}
	// The manifest is fixed: the controller runs the rollout.
	e.kube.updateSTS(func(s *kStatefulSet) { s.Spec.UpdateStrategy.Type = "OnDelete" })
	e.step()
	r = e.step()
	if hasIssue(r, IssueUpdateStrategy) != nil || r.Rollout.BlockedBy == BlockUpdateStrategy || len(e.kube.evictLog()) == 0 {
		t.Fatalf("after the fix: %+v %v", r.Rollout, e.kube.evictLog())
	}
}

func TestRolloutPDBRefusal(t *testing.T) {
	e := newRolloutEnv(t, "rollout: {promote: auto}\n")
	e.kube.mu.Lock()
	e.kube.evict429 = true
	e.kube.mu.Unlock()
	e.setVersion("v2", fixAntiAffinity)
	e.tc.clk.Add(time.Minute)
	e.step()
	r := e.step()
	if r.Rollout.Phase != RolloutCanary || len(e.kube.evictLog()) != 0 || r.Rollout.BlockedBy != BlockPDB ||
		!strings.Contains(r.Rollout.BlockedText, "PodDisruptionBudget") {
		t.Fatalf("PDB: %+v %v", r.Rollout, e.kube.evictLog())
	}
	// The PDB allows it again: after the backoff the rollout goes on.
	e.kube.mu.Lock()
	e.kube.evict429 = false
	e.kube.mu.Unlock()
	e.tc.clk.Add(20 * time.Second)
	e.run(10, 5*time.Second, nil, func(r Report) bool { return len(e.kube.evictLog()) == 1 })
}

// TestRolloutMemoryNoCopiesNotReleased: the controller starts while no
// instance pods are visible yet (not read): the current template is not
// remembered as "the last released version". Otherwise the very first
// rollout of this template would pass as a "revert" without the gate (found
// by the end-to-end run of the operator adopting a former installation).
func TestRolloutMemoryNoCopiesNotReleased(t *testing.T) {
	m := newRolloutMemory()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	empty := &rolloutPlan{Mode: "controller", Phase: RolloutIdle, Key: "daemonset/h2", Set: "daemonset", Hash: "h2"}
	m.update(empty, "", now)
	noPods := &rolloutPlan{Mode: "controller", Phase: RolloutIdle, Key: "daemonset/h2", Set: "daemonset", Hash: "h2",
		Copies: []rolloutCopy{{Name: "n1", OnTarget: true}, {Name: "n2", OnTarget: true}}} // pods not read yet
	m.update(noPods, "", now)
	if m.lastDone["daemonset"] != "" {
		t.Fatalf("released version remembered without visible pods: %q", m.lastDone["daemonset"])
	}
	seen := &rolloutPlan{Mode: "controller", Phase: RolloutIdle, Key: "daemonset/h1", Set: "daemonset", Hash: "h1",
		Copies: []rolloutCopy{{Name: "n1", OnTarget: true, Pod: &kPod{}}}}
	m.update(seen, "", now)
	if m.lastDone["daemonset"] != "h1" {
		t.Fatalf("instances visible and on the version: must be remembered: %q", m.lastDone["daemonset"])
	}
}

// Version labels without an image tag keep an English prefix inside the
// controller and get the word in the reader's language when rendered.
func TestVersionLabelLanguages(t *testing.T) {
	tpl := versionLabel("", "0123456789abcdef")
	if tpl != "template 01234567" {
		t.Fatalf("label: %q", tpl)
	}
	if got := versionMsg(tpl).In(i18n.RU); got != i18n.T(i18n.RU, "scaling.version.template", "hash", "01234567") || got == tpl {
		t.Errorf("ru template: %q", got)
	}
	if got := versionMsg(labelRevision + "egress-5d4f").In(i18n.EN); got != "revision egress-5d4f" {
		t.Errorf("en revision: %q", got)
	}
	if got := versionMsg("v1.2.3").In(i18n.RU); got != "v1.2.3" {
		t.Errorf("tag: %q", got)
	}
	pod := localizePod(i18n.RU, ScalingPod{Version: labelRevision + "r1"})
	if pod.Version != i18n.T(i18n.RU, "scaling.version.revision", "revision", "r1") {
		t.Errorf("pod version: %q", pod.Version)
	}
	ri := RolloutInfo{Target: RolloutVersion{Version: tpl, label: tpl}}
	if got := ri.In(i18n.RU).Target.Version; got != versionMsg(tpl).In(i18n.RU) {
		t.Errorf("rollout target: %q", got)
	}
}

// An instance pod of the released version is deleted (by hand, by a drain)
// and its set recreates it from the same template: that is a restart of an
// instance, not a rollout. The rollout stays idle/done, nothing is
// "promoted" or "verified", the history gets no entry — in both sets, and
// also for a controller that does not remember the last rollout (started
// after it).
func TestRecreatedPodOfReleasedVersionIsNotARollout(t *testing.T) {
	for _, tt := range []struct {
		name, extra, pod string
		replicas         int32
	}{
		{"daemonset", dsMode, "egress-node-n2", 0},
		{"statefulset", fixed3, "egress-1", 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newFleetEnv(t, tt.replicas, tt.extra, []string{"n1", "n2", "n3"}, fleetNames)
			e.kube.readyNow = true
			settled := func(r Report) bool {
				return len(healthyCopies(r)) == 3 && (r.Rollout.Phase == RolloutIdle || r.Rollout.Phase == RolloutDone)
			}
			r := e.run(30, 10*time.Second, nil, settled)
			history := len(r.Rollout.History)
			quiet := func(when string, r Report) {
				t.Helper()
				if r.Rollout.Phase != RolloutIdle && r.Rollout.Phase != RolloutDone {
					t.Fatalf("%s: rollout phase %s (%s)", when, r.Rollout.Phase, r.Rollout.PhaseText)
				}
				if slices.ContainsFunc(r.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindRollout }) {
					t.Fatalf("%s: a rollout among the planned changes: %+v", when, r.Planned.Changes)
				}
				if len(r.Rollout.History) != history {
					t.Fatalf("%s: rollout history grew: %+v", when, r.Rollout.History[0])
				}
			}
			// The pod is terminating (kubectl delete pod).
			at := e.tc.clk.Now()
			e.kube.updatePod(tt.pod, func(p *kPod) { p.Metadata.DeletionTimestamp = &at })
			quiet("pod terminating", e.step())
			// It is gone and recreated; the next minutes are an ordinary start.
			e.kube.finalize(tt.pod)
			for i := range 12 {
				quiet("after the pod was recreated", e.step())
				e.tc.clk.Add(20 * time.Second)
				_ = i
			}
			if r := e.step(); !settled(r) {
				t.Fatalf("not settled: %v, rollout %s", healthyCopies(r), r.Rollout.Phase)
			}
		})
	}
}

// All controller replicas restart in the middle of a rollout. The canary is
// older than verify_timeout and its tunnel came back less than the soak time
// ago. The new process does not remember that the canary had passed
// verification; it must not declare the rollout stopped at once: the canary
// is verified again from the moment this process first saw it.
func TestRolloutRestartMidRolloutDoesNotStop(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.setVersion("v2", fixAntiAffinity)
	e.run(40, 20*time.Second, rolloutInvariant(t, 2), func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	e.tc.clk.Add(time.Hour) // far beyond verify_timeout

	// The canary's tunnels have just come back (a flap within the soak time).
	flap := e.tc.clk.Now().Add(-10 * time.Second)
	e.inst["egress-2"].set(func(r *app.StatusReport) {
		for i := range r.Upstreams {
			r.Upstreams[i].Since = flap
		}
	})
	e2 := e.cloneController()
	r := e2.step()
	if r.Rollout.Phase == RolloutStopped {
		t.Fatalf("stopped right after the restart: %s", r.Rollout.PhaseText)
	}
	if n := len(e.kube.evictLog()); n != 1 {
		t.Fatalf("instances touched after the restart: %v", e.kube.evictLog())
	}
	// Once the soak time has passed again the rollout waits for promotion as before.
	r = e2.run(30, 20*time.Second, func(r Report) {
		if r.Rollout.Phase == RolloutStopped {
			t.Fatalf("stopped: %s", r.Rollout.PhaseText)
		}
	}, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	if len(e.kube.evictLog()) != 1 {
		t.Fatalf("instances touched: %v", e.kube.evictLog())
	}
	_ = r
}
