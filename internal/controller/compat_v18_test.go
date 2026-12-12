package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Compatibility with 1.8.0 after the removals of 1.9.0 (#28, #29): the
// /status fields of the removed things stay in the contract, and a pair of
// controller replicas of different versions keeps working while a rollout
// replaces one of them.

// statusMap is the controller's /status as a consumer decodes it.
func statusMap(t *testing.T, r Report) map[string]any {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The fields that existed only for per-node stay in scaling with their zero
// value: deprecated and clamped are "".
func TestStatusKeepsRemovedModeFields(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", []string{"node-a", "node-b", "node-c"})
	e.kube.reconcile()
	sc := statusMap(t, e.step(t))["scaling"].(map[string]any)
	for _, k := range []string{"deprecated", "clamped"} {
		if v, ok := sc[k]; !ok || v != "" {
			t.Errorf("scaling.%s: %v (present %v), want \"\"", k, v, ok)
		}
	}
	// scaling.actual.partition stays: informational, the value read (0).
	if v, ok := sc["actual"].(map[string]any)["partition"]; !ok || v != float64(0) {
		t.Errorf("scaling.actual.partition: %v (present %v)", v, ok)
	}
}

// A follower of this version next to a leader of 1.8.0 that runs a
// StatefulSet with the previous rollout scheme (RollingUpdate, partition):
// its rollout block says mode and phase "partition" and its plan waits with
// blocked_by rollout, with catalog codes this version no longer has. The
// follower decodes it and shows the leader's rollout and plan with the texts
// as received; its own view of the StatefulSet reports the configuration
// problem.
func TestFollowerOfV18LeaderPartition(t *testing.T) {
	extra := "  mode: fixed\n  count: 3\n  manage: true\n" + replicasYAML
	e := newScaleEnv(t, 3, extra, []string{"n1", "n2", "n3"})
	var addrs []string
	for _, f := range e.inst {
		addrs = append(addrs, f.addr())
	}
	cfg := scaleCtlConfig(e.kube, extra, addrs...)
	p := newPair(t, cfg, cfg, Options{})
	e.kube.updateSTS(func(s *kStatefulSet) {
		part := int32(2)
		s.Spec.UpdateStrategy.Type = "RollingUpdate"
		s.Spec.UpdateStrategy.RollingUpdate = &struct {
			Partition *int32 `json:"partition,omitempty"`
		}{Partition: &part}
	})
	e.kube.reconcile()
	const (
		modeText  = "legacy scheme: StatefulSet RollingUpdate — Kubernetes updates the instances by partition (deploy-canary / deploy-all); the controller only reports"
		phaseText = "rollout via partition: canary (partition 2), 1 of 3 updated"
		blocked   = "rolling update in progress: canary (partition 2), 1 of 3 updated"
	)
	edit := func(m map[string]any) {
		sc := m["scaling"].(map[string]any)
		sc["rollout"] = map[string]any{"enabled": false, "mode": "partition", "mode_text": modeText, "mode_text_code": "rollout.mode.partition",
			"phase": "partition", "phase_text": phaseText, "phase_text_code": "rollout.phase.partition",
			"phase_text_params": map[string]any{"detail": map[string]any{"code": "scaling.rollout.canary", "params": map[string]any{"partition": 2, "updated": 1, "total": 3}}},
			"set":               "statefulset", "target": map[string]any{"version": "v2"}, "updated": 1, "total": 3, "checks": []any{}, "copies": []any{}, "history": []any{}}
		sc["plan"] = map[string]any{"action": ScaleUp, "from": 3, "to": 4, "reason": "scale up 3 → 4", "blocked": true, "blocked_by": BlockRollout,
			"blocked_text": blocked, "blocked_text_code": "scaling.block.rollout",
			"blocked_text_params": map[string]any{"rollout": map[string]any{"code": "scaling.rollout.canary", "params": map[string]any{"partition": 2, "updated": 1, "total": 3}}}}
	}
	p.aEdit.Store(&edit)
	for _, c := range []*testCtl{p.a, p.b} {
		(&scaleEnv{kube: e.kube, inst: e.inst, tc: c}).waitSynced(t)
		waitUntil(t, "instances polled", func() bool { c.cycle(t.Context()); return c.Report().Verdict != VerdictCritical })
		c.scale.step(t.Context())
	}
	_, rb := p.sync(t)
	if rb.Controller.LeaderState.Source != SourceLeader || rb.Controller.LeaderState.Error != "" {
		t.Fatalf("the follower did not take the leader's state: %+v", rb.Controller.LeaderState)
	}
	for _, l := range i18n.Supported {
		r := p.b.ReportIn(l)
		ro := r.Rollout
		if ro.Source != SourceLeader || ro.Mode != "partition" || ro.Phase != "partition" || ro.ModeText != modeText || ro.PhaseText != phaseText {
			t.Fatalf("%s: the leader's rollout at the follower: %+v", l, ro)
		}
		if pl := r.Scaling.Plan; pl.BlockedBy != BlockRollout || pl.BlockedText != i18n.T(l, "scaling.block.rollout", "rollout", "canary (partition 2), 1 of 3 updated") &&
			pl.BlockedText != blocked {
			t.Fatalf("%s: the leader's plan at the follower: %+v", l, pl)
		}
		// The follower's own view: the configuration problem, partition read.
		if hasIssue(r, IssueUpdateStrategy) == nil || r.Scaling.Actual == nil || r.Scaling.Actual.Partition != 2 {
			t.Fatalf("%s: follower's own view: %+v %+v", l, r.Issues, r.Scaling.Actual)
		}
	}
	// /check with rollout= at the follower answers from the leader's block:
	// not the controller's scheme, so not met (and no failure).
	if unmet := (checkCond{level: VerdictDegraded, rollout: "done"}).rolloutUnmet(i18n.EN, rb.Rollout); len(unmet) != 1 {
		t.Fatalf("/check rollout=done against a 1.8.0 partition leader: %v", unmet)
	}
}

// A follower of this version next to a leader of 1.8.0 that still reports
// the removed mode per-node: the desired number from the nodes, a clamp,
// blocked_by no_gain, with catalog codes this version no longer has. The
// follower decodes the leader's /v1/replica, shows the leader's plan and
// renders the texts whose codes it does not know as received.
func TestFollowerOfV18LeaderPerNode(t *testing.T) {
	extra := "  mode: fixed\n  count: 3\n  manage: true\n" + replicasYAML
	e := newScaleEnv(t, 3, extra, []string{"n1", "n2", "n3"})
	var addrs []string
	for _, f := range e.inst {
		addrs = append(addrs, f.addr())
	}
	cfg := scaleCtlConfig(e.kube, extra, addrs...)
	p := newPair(t, cfg, cfg, Options{})
	e.kube.reconcile()
	const (
		desired = "eligible nodes 2: n1, n3"
		clamped = "eligible nodes 1 < min 2: desired 2"
		blocked = "egress-1 (node n2) still runs on an ineligible node; scaling down would remove the healthy egress-2: a replacement with no gain"
	)
	edit := func(m map[string]any) {
		sc := m["scaling"].(map[string]any)
		sc["desired"], sc["desired_source"], sc["desired_text"] = 2, "nodes", desired
		sc["desired_text_code"], sc["desired_text_params"] = "scaling.desired.nodes_list", map[string]any{"eligible": 2, "nodes": "n1, n3"}
		sc["clamped"], sc["clamped_code"], sc["clamped_params"] = clamped, "scaling.clamped.min", map[string]any{"eligible": 1, "min": 2, "desired": 2}
		sc["plan"] = map[string]any{"action": ScaleDown, "from": 3, "to": 2, "reason": "scale down 3 → 2 (desired 2: " + desired + ")",
			"blocked": true, "blocked_by": "no_gain", "blocked_text": blocked,
			"blocked_text_code": "scaling.block.no_gain", "blocked_text_params": map[string]any{"misplaced": "egress-1 (node n2)", "removed": "egress-2"}}
	}
	p.aEdit.Store(&edit)
	var rb Report
	for _, c := range []*testCtl{p.a, p.b} {
		(&scaleEnv{kube: e.kube, inst: e.inst, tc: c}).waitSynced(t)
		waitUntil(t, "instances polled", func() bool { c.cycle(t.Context()); return c.Report().Verdict != VerdictCritical })
		c.scale.step(t.Context())
	}
	_, rb = p.sync(t)
	if rb.Controller.LeaderState.Source != SourceLeader || rb.Controller.LeaderState.Error != "" {
		t.Fatalf("the follower did not take the leader's state: %+v", rb.Controller.LeaderState)
	}
	pl := rb.Scaling.Plan
	if rb.Scaling.PlanSource != SourceLeader || pl.BlockedBy != "no_gain" || pl.BlockedText != blocked || pl.BlockedTextCode != "scaling.block.no_gain" {
		t.Fatalf("the leader's plan at the follower: %+v", pl)
	}
	if rb.Scaling.DesiredSource != "nodes" || rb.Scaling.DesiredText != desired || rb.Scaling.Clamped != "" {
		t.Fatalf("the leader's desired number at the follower: %q %q clamped %q", rb.Scaling.DesiredSource, rb.Scaling.DesiredText, rb.Scaling.Clamped)
	}
	// The same in Russian: an unknown code is the text as received.
	if ru := p.b.ReportIn(i18n.RU); ru.Scaling.Plan.BlockedText != blocked || ru.Scaling.DesiredText != desired {
		t.Fatalf("ru: %q %q", ru.Scaling.Plan.BlockedText, ru.Scaling.DesiredText)
	}
	// A code this version does not know still gets a generic sentence.
	if got := waitingWhy(p.b.cfg.Load().Scaling, "no_gain").In(i18n.EN); !strings.Contains(got, "no_gain") {
		t.Errorf("an unknown blocked_by: %q", got)
	}
	// Without the edit the follower shows this version's leader again.
	p.aEdit.Store(nil)
	p.b.clk.Add(time.Second)
	if _, rb = p.sync(t); rb.Scaling.Plan.BlockedBy == "no_gain" {
		t.Fatalf("stale plan: %+v", rb.Scaling.Plan)
	}
}
