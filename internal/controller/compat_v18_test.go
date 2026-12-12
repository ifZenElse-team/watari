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
