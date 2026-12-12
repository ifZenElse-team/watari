package controller

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Planned operations (docs/reference.md, "Planned operations"): scenarios
// A–F end to end — the sequence of report states on a fake Kubernetes API
// and fake egress instances (static discovery sets their visibility).
//
// Reports are in the server language (English). Where the Russian catalog
// matters, the Russian report is compared with the expected text rendered
// by i18n.T(i18n.RU, …).

type plannedEnv struct {
	t     *testing.T
	kube  *fakeKube
	inst  map[string]*fakeInstance
	tc    *testCtl
	extra string
	vis   []string
	acc   string // an accounts block appended to the configuration
}

const plannedUps = "upstreams: [{name: vpn-1}, {name: vpn-2}]\n"

func newPlannedEnv(t *testing.T, replicas int32, extra string, nodes ...string) *plannedEnv {
	t.Helper()
	e := &plannedEnv{t: t, inst: map[string]*fakeInstance{}, extra: extra}
	for i := range 5 {
		name := fmt.Sprintf("egress-%d", i)
		e.inst[name] = newFake(t, name, "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	}
	for i := range int(replicas) {
		e.vis = append(e.vis, fmt.Sprintf("egress-%d", i))
	}
	var clk func() time.Time
	e.kube = newFakeKube(t, func() time.Time { return clk() })
	e.kube.graceful = true
	e.tc = newCtlOpts(t, e.config(), Options{})
	clk = e.tc.clk.Now
	e.kube.createStatefulSet(replicas)
	e.kube.antiAffinity()
	for _, n := range nodes {
		e.kube.addNode(n, nil)
	}
	e.kube.reconcile()
	e.apply()
	return e
}

func (e *plannedEnv) config() string {
	var addrs []string
	for _, n := range e.vis {
		addrs = append(addrs, e.inst[n].addr())
	}
	return strings.Replace(scaleCtlConfig(e.kube, e.extra, addrs...), "upstreams: [{name: vpn-1}]\n", plannedUps, 1) + e.acc
}

// apply writes the configuration (visible instances and the scaling block) and reloads it.
func (e *plannedEnv) apply() {
	e.t.Helper()
	writeConfig(e.t, e.tc.path, e.config())
	e.tc.reloadOnce()
	if r := e.tc.Report(); r.Controller.ConfigError != "" {
		e.t.Fatalf("configuration: %s", r.Controller.ConfigError)
	}
}

func (e *plannedEnv) visible(names ...string) {
	e.vis = names
	e.apply()
}

func (e *plannedEnv) scaling(extra string) {
	e.extra = extra
	e.apply()
}

// step runs the scaling computation (after API changes), polls the
// instances and returns the report.
func (e *plannedEnv) step() Report {
	e.t.Helper()
	se := &scaleEnv{kube: e.kube, tc: e.tc}
	se.waitSynced(e.t)
	e.tc.cycle(e.t.Context())
	e.tc.scale.step(e.t.Context())
	e.tc.cycle(e.t.Context())
	return e.tc.Report()
}

func dump(r Report) string {
	b, _ := json.MarshalIndent(struct {
		Verdict, Reason string
		Issues          []Issue
		Planned         PlannedInfo
	}{r.Verdict, r.Reason, r.Issues, r.Planned}, "", " ")
	return string(b)
}

func instNames(r Report) []string {
	var out []string
	for _, in := range r.Instances {
		out = append(out, in.Name)
	}
	return out
}

func changeOf(r Report, kind string) *PlannedChange {
	for i := range r.Planned.Changes {
		if r.Planned.Changes[i].Kind == kind {
			return &r.Planned.Changes[i]
		}
	}
	return nil
}

func eventOf(r Report, kind, inst string) *PlannedEvent {
	for i := range r.Planned.Recent {
		if r.Planned.Recent[i].Kind == kind && r.Planned.Recent[i].Instance == inst {
			return &r.Planned.Recent[i]
		}
	}
	return nil
}

// noneOf fails if issues contain any of the codes.
func noneOf(t *testing.T, r Report, codes ...string) {
	t.Helper()
	for _, c := range codes {
		if is := hasIssue(r, c); is != nil {
			t.Fatalf("unexpected issue %s: %s\n%s", c, is.Text, dump(r))
		}
	}
}

// A. The controller decreases 3 → 2 → 1: the instance is stopping and then
// stopped normally — not "gone", no "?" in the table, no degraded.
func TestPlannedScaleDown(t *testing.T) {

	const fixed = "  mode: fixed\n  count: %d\n  manage: true\n"
	e := newPlannedEnv(t, 3, fmt.Sprintf(fixed, 3), "node-a", "node-b", "node-c")
	r := e.step()
	if r.Verdict != VerdictOK || r.Changing {
		t.Fatalf("initially: %s", dump(r))
	}
	e.scaling(fmt.Sprintf(fixed, 2))
	e.step()
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	// Pod egress-2 is terminating, the instance reports stopping.
	e.kube.reconcile()
	e.inst["egress-2"].set(func(r *app.StatusReport) { r.Stopping, r.Ready = true, false })
	r = e.step()
	if r.Verdict != VerdictOK || !r.Changing || slices.Contains(instNames(r), "egress-2") || r.Matrix["egress-2"] != nil {
		t.Fatalf("stopping: %s\ninstances %v", dump(r), instNames(r))
	}
	for _, tn := range r.Tunnels {
		if tn.Instance == "egress-2" {
			t.Fatal("a tunnel of the stopped instance is listed")
		}
	}
	noneOf(t, r, IssueInstanceStopping, IssueInstancesExtra, IssueInstanceGone, IssueInstancesMissing)
	ch := changeOf(r, PlanKindScaleDown)
	if ch == nil || !slices.Equal(ch.Instances, []string{"egress-2"}) || ch.Initiator != InitConfig || *ch.From != 3 || *ch.To != 2 ||
		!strings.Contains(ch.Text, "instance count 3 → 2 (scaling.count setting: 2") || !strings.Contains(ch.Text, "egress-2 stopping normally") {
		t.Fatalf("change: %+v", ch)
	}
	// The same change in Russian, word for word from the catalog (the cause
	// comes from the scaling action: plain text, shown as is).
	if ru := changeOf(e.tc.ReportIn(i18n.RU), PlanKindScaleDown); ru == nil || ru.Text != i18n.T(i18n.RU, "planned.change.scale_down",
		"from", 3, "to", 2, "cause", ru.Cause, "instances", "egress-2", "elapsed", ru.ElapsedText) {
		t.Fatalf("change in Russian: %+v", ru)
	}
	if r.Summary.InstancesVisible != 2 || r.Summary.InstancesExpected != 2 || r.Summary.TunnelsTotal != 4 {
		t.Fatalf("summary: %+v", r.Summary)
	}
	if is := hasIssue(r, IssuePlannedChange); is == nil || is.Severity != SeverityNote {
		t.Fatalf("planned_change: %+v", r.Issues)
	}
	// The pod is deleted, the address left discovery — in recent, not "gone".
	e.kube.finalize("egress-2")
	e.kube.reconcile()
	e.visible("egress-0", "egress-1")
	r = e.step()
	if r.Verdict != VerdictOK || r.Changing {
		t.Fatalf("stopped: %s", dump(r))
	}
	noneOf(t, r, IssueInstanceGone, IssueInstancesMissing, IssuePlannedChange)
	ev := eventOf(r, EventInstanceStopped, "egress-2")
	if ev == nil || !strings.Contains(ev.Text, "egress-2 stopped normally: instance count 3 → 2") || ev.Initiator != InitConfig ||
		ev.TextCode != "planned.event.stopped" {
		t.Fatalf("recent: %+v", r.Planned.Recent)
	}
	// 2 → 1 (after change_interval).
	e.scaling(fmt.Sprintf(fixed, 1))
	e.tc.clk.Add(2*time.Minute + time.Second)
	e.step()
	e.kube.reconcile()
	r = e.step()
	if r.Verdict != VerdictOK || slices.Contains(instNames(r), "egress-1") {
		t.Fatalf("2 → 1: %s", dump(r))
	}
	e.kube.finalize("egress-1")
	e.kube.reconcile()
	e.visible("egress-0")
	r = e.step()
	if r.Verdict != VerdictOK || eventOf(r, EventInstanceStopped, "egress-1") == nil || eventOf(r, EventInstanceStopped, "egress-2") == nil {
		t.Fatalf("after 2 → 1: %s", dump(r))
	}
	// Recent events expire by themselves after recent_keep (15 min).
	e.tc.clk.Add(16 * time.Minute)
	r = e.step()
	if len(r.Planned.Recent) != 0 {
		t.Fatalf("recent events did not expire: %+v", r.Planned.Recent)
	}
	if !strings.Contains(RenderText(r), "egress-0") {
		t.Error("text view")
	}
}

// An unexpected disappearance (the instance is in the desired set, the pod
// exists, but its address is not in discovery) is still instance_gone and
// degraded.
func TestPlannedUnexpectedGone(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", "node-a", "node-b", "node-c")
	e.step()
	e.visible("egress-0", "egress-1")
	r := e.step()
	if hasIssue(r, IssueInstanceGone) == nil || r.Verdict != VerdictDegraded || hasIssue(r, IssueInstancesMissing) == nil || r.Changing {
		t.Fatalf("unexpected disappearance: %s", dump(r))
	}
}

// C. Increase 1 → 2: while the new instance starts and registers — ok and
// "change in progress"; ready — recent; longer than start_grace — degraded.
func TestPlannedScaleUp(t *testing.T) {
	const fixed = "  mode: fixed\n  count: %d\n  manage: true\n"
	e := newPlannedEnv(t, 1, fmt.Sprintf(fixed, 1), "node-a", "node-b", "node-c")
	e.kube.slowStart = true
	e.step()
	e.scaling(fmt.Sprintf(fixed, 2))
	e.step()
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	// The pod is created, the instance is not in discovery yet.
	r := e.step()
	if r.Verdict != VerdictOK || !r.Changing {
		t.Fatalf("pod created: %s", dump(r))
	}
	noneOf(t, r, IssueInstancesMissing)
	ch := changeOf(r, PlanKindScaleUp)
	if ch == nil || !slices.Equal(ch.Instances, []string{"egress-1"}) || !slices.Contains(ch.Suppressed, IssueInstancesMissing) ||
		!strings.Contains(ch.Text, "instance count 1 → 2") || !strings.Contains(ch.Text, "egress-1 starting") || !strings.Contains(ch.Text, "of 3m") {
		t.Fatalf("change: %+v", ch)
	}
	if ru := changeOf(e.tc.ReportIn(i18n.RU), PlanKindScaleUp); ru == nil ||
		!strings.Contains(ru.Text, i18n.T(i18n.RU, "planned.elapsed_limit", "elapsed", ru.ElapsedText, "limit", i18n.Age(3*time.Minute))) ||
		!strings.Contains(ru.Text, "egress-1 "+i18n.T(i18n.RU, "planned.phase.starting")) {
		t.Fatalf("change in Russian: %+v", ru)
	}
	// The instance answered, its tunnels are not healthy yet.
	e.inst["egress-1"].setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	e.visible("egress-0", "egress-1")
	e.tc.clk.Add(30 * time.Second)
	r = e.step()
	if r.Verdict != VerdictOK || !r.Changing || r.Summary.InstancesChanging != 1 {
		t.Fatalf("registering: %s", dump(r))
	}
	noneOf(t, r, IssueInstanceNotReady, IssueUpstreamPartial, IssueInstanceNeverAnswered)
	in := findInstance(r, "egress-1")
	if in == nil || in.Planned != PlanKindScaleUp || in.PlannedText == "" || !strings.Contains(in.StatusText, in.PlannedText) ||
		!strings.Contains(in.StatusText, "planned change") {
		t.Fatalf("instance: %+v", in)
	}
	if u := findUpstream(r, "vpn-1"); u.State != UpstreamHealthy || u.TotalInstances != 1 {
		t.Fatalf("the upstream counts the starting instance: %+v", u)
	}
	// Ready — in recent, the change is over.
	e.kube.makeReady("egress-1")
	e.kube.reconcile()
	e.inst["egress-1"].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true})
	r = e.step()
	if r.Verdict != VerdictOK || eventOf(r, EventInstanceStarted, "egress-1") == nil {
		t.Fatalf("ready: %s", dump(r))
	}
	if r.Changing || changeOf(r, PlanKindScaleUp) != nil {
		t.Fatalf("ready and healthy — the change is over: %s", dump(r))
	}
	// Transition 2 → 3, the instance never came up within start_grace — a usual degraded.
	e.scaling(fmt.Sprintf(fixed, 3))
	e.tc.clk.Add(2 * time.Minute)
	e.step()
	e.kube.reconcile()
	e.inst["egress-2"].setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	e.visible("egress-0", "egress-1", "egress-2")
	r = e.step()
	if r.Verdict != VerdictOK || !r.Changing {
		t.Fatalf("2 → 3 within the limit: %s", dump(r))
	}
	e.tc.clk.Add(3*time.Minute + time.Second)
	r = e.step()
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueInstanceNotReady) == nil {
		t.Fatalf("time limit exceeded: %s", dump(r))
	}
}

// A working instance is affected during a planned change — degraded at once.
func TestPlannedOtherCopyBroken(t *testing.T) {
	const fixed = "  mode: fixed\n  count: %d\n  manage: true\n"
	e := newPlannedEnv(t, 1, fmt.Sprintf(fixed, 1), "node-a", "node-b", "node-c")
	e.kube.slowStart = true
	e.step()
	e.scaling(fmt.Sprintf(fixed, 2))
	e.step()
	e.kube.reconcile()
	e.inst["egress-0"].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	r := e.step()
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueUpstreamPartial) == nil && hasIssue(r, IssueUpstreamDown) == nil {
		t.Fatalf("working instance: %s", dump(r))
	}
}

// D. fixed, count 5 with three nodes: do not create pods that cannot be
// placed; a warning, verdict ok; a node appears — the count grows by itself.
func TestPlannedCapacity(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 5\n  manage: true\n", "node-a", "node-b", "node-c")
	r := e.step()
	if len(e.kube.scalePuts()) != 0 {
		t.Fatalf("PUT scale: %v", e.kube.scalePuts())
	}
	s := r.Scaling
	if *s.Desired != 3 || *s.Requested != 5 || *s.Capacity != 3 || !s.OnePerNode || r.Verdict != VerdictOK || r.Scaling.Plan.Action != ScaleNone {
		t.Fatalf("capacity: %+v\n%s", s, dump(r))
	}
	// desired_text is stored by the scaling plan as a plain English string.
	w := hasIssue(r, IssueScalingCapacity)
	if w == nil || w.Severity != SeverityWarning || !strings.Contains(w.Text, "requested 5, fits 3: 3 suitable nodes (node-a, node-b, node-c)") ||
		len(r.Warnings) != 1 || slices.Contains(r.Problems, w.Text) || slices.Contains(r.Notes, w.Text) {
		t.Fatalf("warning: %+v\n%v", w, r.Warnings)
	}
	if txt := RenderText(r); !strings.Contains(txt, r.Warnings[0]) || !strings.Contains(txt, "requested 5") {
		t.Errorf("text view:\n%s", txt)
	}
	// A master with the control-plane taint adds no capacity; a worker node does.
	e.kube.addNode("cp-1", func(n *kNode) {
		n.Spec.Taints = []kTaint{{Key: "node-role.kubernetes.io/control-plane", Effect: "NoSchedule"}}
	})
	e.kube.addNode("anna", nil)
	e.step()
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4}) {
		t.Fatalf("PUT scale after a new node: %v", got)
	}
	// respect_capacity: false — as before (count as is).
	e.scaling("  mode: fixed\n  count: 5\n  manage: true\n  respect_capacity: false\n")
	e.kube.reconcile()
	e.tc.clk.Add(3 * time.Minute)
	r = e.step()
	if *r.Scaling.Desired != 5 || hasIssue(r, IssueScalingCapacity) != nil {
		t.Fatalf("respect_capacity: false: %+v", r.Scaling)
	}
}

// Without a required anti-affinity in the template the limit does not apply.
func TestPlannedCapacityNoAntiAffinity(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 5\n", "node-a", "node-b", "node-c")
	e.kube.updateSTS(func(s *kStatefulSet) { s.Spec.Template.Spec.Affinity = nil })
	r := e.step()
	if *r.Scaling.Desired != 5 || r.Scaling.OnePerNode || r.Scaling.Capacity != nil ||
		!strings.Contains(r.Scaling.CapacityText, `has no "one instance per node" rule`) {
		t.Fatalf("without anti-affinity: %+v", r.Scaling)
	}
}

// F. fixed 3, a node under maintenance: cordon — the instance works, a note;
// drain — the instance waits for a node (planned, ok) until
// maintenance_grace, then degraded; the node is back — the instance works
// again. With a free node the scheduler places it by itself and the
// controller does nothing.
func TestPlannedMaintenanceFixed(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", "node-a", "node-b", "node-c")
	e.step()
	node := ""
	for _, p := range e.tc.Report().Scaling.Pods {
		if p.Name == "egress-2" {
			node = p.Node
		}
	}
	e.kube.updateNode(node, func(n *kNode) { n.Spec.Unschedulable = true })
	r := e.step()
	if r.Verdict != VerdictOK || len(e.kube.scalePuts()) != 0 {
		t.Fatalf("cordon: %s", dump(r))
	}
	nm := hasIssue(r, IssueNodeMaintenance)
	if nm == nil || !strings.Contains(nm.Text, node) || !slices.Contains(nm.Instances, "egress-2") {
		t.Fatalf("node_maintenance: %+v", nm)
	}
	var st ScalingNode
	for _, n := range r.Scaling.Nodes {
		if n.Name == node {
			st = n
		}
	}
	if st.State != NodeMaintenance || !st.Capable || !slices.Equal(r.Scaling.MaintenanceNodes, []string{node}) {
		t.Fatalf("node: %+v", st)
	}
	for _, p := range r.Scaling.Pods {
		if p.Name == "egress-2" && !strings.Contains(p.StatusText, node) {
			t.Fatalf("instance on the node: %+v", p)
		}
	}
	// drain: the instance is evicted and waits for a node.
	e.kube.evict("egress-2")
	e.kube.reconcile()
	e.visible("egress-0", "egress-1")
	r = e.step()
	if r.Verdict != VerdictOK || !r.Changing || len(e.kube.scalePuts()) != 0 {
		t.Fatalf("drain: %s", dump(r))
	}
	noneOf(t, r, IssueInstancesMissing, IssueInstanceGone)
	ch := changeOf(r, PlanKindMaintenance)
	if ch == nil || !strings.Contains(ch.Text, "egress-2 waiting for a node: "+node+" under maintenance, no free suitable nodes") || ch.Initiator != InitNode ||
		ch.Cause != "node "+node+" is under maintenance" {
		t.Fatalf("change: %+v\n%s", ch, dump(r))
	}
	if ru := changeOf(e.tc.ReportIn(i18n.RU), PlanKindMaintenance); ru == nil ||
		!strings.Contains(ru.Text, "egress-2 "+i18n.T(i18n.RU, "planned.phase.waiting_node", "nodes", node)) ||
		ru.Cause != i18n.T(i18n.RU, "planned.node.maintenance", "node", node) {
		t.Fatalf("change in Russian: %+v", ru)
	}
	for _, p := range r.Scaling.Pods {
		if p.Name == "egress-2" && (p.State != PodUnschedulable || !strings.Contains(p.SchedulerMessage, "anti-affinity") ||
			strings.Contains(p.StatusText, "anti-affinity") || p.Planned != PlanKindMaintenance) {
			t.Fatalf("waiting instance: %+v", p)
		}
	}
	// Longer than maintenance_grace (30 min) — degraded.
	e.tc.clk.Add(31 * time.Minute)
	r = e.step()
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueInstancesMissing) == nil {
		t.Fatalf("maintenance took too long: %s", dump(r))
	}
	if ch := changeOf(r, PlanKindMaintenance); ch == nil || !ch.Overdue || !strings.Contains(ch.Text, "time limit exceeded (30m)") {
		t.Fatalf("change not marked overdue: %+v", ch)
	}
	// The node is back.
	e.kube.updateNode(node, func(n *kNode) { n.Spec.Unschedulable = false })
	e.kube.reconcile()
	e.visible("egress-0", "egress-1", "egress-2")
	r = e.step()
	if r.Verdict != VerdictOK || len(e.kube.scalePuts()) != 0 || r.Changing || changeOf(r, PlanKindMaintenance) != nil ||
		eventOf(r, EventInstanceStarted, "egress-2") == nil {
		t.Fatalf("node back: %s", dump(r))
	}
	e.tc.clk.Add(4 * time.Minute)
	if r = e.step(); len(r.Planned.Changes) != 0 {
		t.Fatalf("the transition did not end: %s", dump(r))
	}
}

func TestPlannedMaintenanceFreeNode(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", "anna", "node-a", "node-b", "node-c")
	e.step()
	node := ""
	for _, p := range e.tc.Report().Scaling.Pods {
		if p.Name == "egress-2" {
			node = p.Node
		}
	}
	e.kube.updateNode(node, func(n *kNode) { n.Spec.Unschedulable = true })
	r := e.step()
	if nm := hasIssue(r, IssueNodeMaintenance); nm == nil || !strings.Contains(nm.Text, node) {
		t.Fatalf("node_maintenance: %+v", nm)
	}
	e.kube.evict("egress-2")
	e.kube.reconcile() // the scheduler places it on the free node by itself
	r = e.step()
	if len(e.kube.scalePuts()) != 0 || r.Verdict != VerdictOK {
		t.Fatalf("the controller intervened: %v\n%s", e.kube.scalePuts(), dump(r))
	}
	for _, p := range r.Scaling.Pods {
		if p.Name == "egress-2" && (p.Node == node || p.State != PodReady) {
			t.Fatalf("the instance did not move: %+v", p)
		}
	}
}

// Rollout: the StatefulSet recreates an instance — a planned change, ok.
func TestPlannedRollout(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", "node-a", "node-b", "node-c")
	e.step()
	e.kube.updateSTS(func(s *kStatefulSet) { s.Status.UpdateRevision = "egress-r2" })
	e.kube.updatePod("egress-2", func(p *kPod) { at := e.tc.clk.Now(); p.Metadata.DeletionTimestamp = &at })
	e.inst["egress-2"].set(func(r *app.StatusReport) { r.Stopping, r.Ready = true, false })
	r := e.step()
	if r.Verdict != VerdictOK || !r.Changing {
		t.Fatalf("stopping for the update: %s", dump(r))
	}
	noneOf(t, r, IssueInstanceStopping)
	ch := changeOf(r, PlanKindRollout)
	if ch == nil || ch.Initiator != InitRollout || !strings.Contains(ch.Text, "rollout: egress-2 stopping for the update") {
		t.Fatalf("change: %+v", ch)
	}
	e.kube.finalize("egress-2")
	e.kube.slowStart = true
	e.kube.reconcile()
	e.visible("egress-0", "egress-1")
	r = e.step()
	if r.Verdict != VerdictOK {
		t.Fatalf("being recreated: %s", dump(r))
	}
	e.kube.makeReady("egress-2")
	e.inst["egress-2"].set(func(r *app.StatusReport) { r.Stopping, r.Ready, r.Version = false, true, "v2" })
	e.visible("egress-0", "egress-1", "egress-2")
	r = e.step()
	if ev := eventOf(r, EventInstanceUpdated, "egress-2"); r.Verdict != VerdictOK || ev == nil || !strings.Contains(ev.Text, "egress-2 updated (rollout: ") {
		t.Fatalf("updated: %s", dump(r))
	}
	ru := eventOf(e.tc.ReportIn(i18n.RU), EventInstanceUpdated, "egress-2")
	if ru == nil || !strings.HasPrefix(ru.Text, "egress-2 "+strings.Fields(i18n.T(i18n.RU, "planned.event.updated"))[1]) ||
		!strings.Contains(ru.Text, i18n.T(i18n.RU, "planned.cause.rollout_detail", "detail", "")) {
		t.Fatalf("updated, Russian: %+v", ru)
	}
}

// settled=1 of /check waits for planned changes to end; without it — as before.
func TestCheckSettled(t *testing.T) {
	const fixed = "  mode: fixed\n  count: %d\n  manage: true\n"
	e := newPlannedEnv(t, 3, fmt.Sprintf(fixed, 3), "node-a", "node-b", "node-c")
	e.step()
	e.scaling(fmt.Sprintf(fixed, 2))
	e.step()
	e.kube.reconcile()
	e.step()
	srv := e.tc.serve(t)
	if code, body := get(t, srv.URL+"/check"); code != 200 {
		t.Fatalf("/check: %d %s", code, body)
	}
	code, body := get(t, srv.URL+"/check?settled=1")
	if code != 503 || !strings.Contains(body, "egress-2") || !strings.Contains(body, `"changing": true`) && !strings.Contains(body, `"changing":true`) {
		t.Fatalf("/check?settled=1: %d %s", code, body)
	}
	if code, _ := get(t, srv.URL+"/check?settled=x"); code != 400 {
		t.Fatalf("settled=x: %d", code)
	}
	e.kube.finalize("egress-2")
	e.kube.reconcile()
	e.visible("egress-0", "egress-1")
	e.step()
	if code, body := get(t, srv.URL+"/check?settled=1"); code != 200 {
		t.Fatalf("after: %d %s", code, body)
	}
}

// Without the scaling block — the old behaviour: the instance is gone — instance_gone.
func TestPlannedWithoutScaling(t *testing.T) {
	f0 := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	f1 := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	tc := newCtl(t, staticConfig(2, f0.addr(), f1.addr()), nil)
	tc.cycleNow(t)
	writeConfig(t, tc.path, staticConfig(2, f0.addr()))
	tc.reloadOnce()
	r := tc.cycleNow(t)
	if hasIssue(r, IssueInstanceGone) == nil || r.Verdict != VerdictDegraded || r.Planned.Enabled || r.Changing || len(r.Planned.Changes) != 0 {
		t.Fatalf("without scaling: %s", dump(r))
	}
}

// E. A new configuration reaches the controller replicas at different times:
// the leader does not change the instance count until the second replica has
// the same configuration (or config_wait runs out); both answer the desired
// count of the leader.
func TestPlannedConfigWait(t *testing.T) {
	var clk func() time.Time
	kube := newFakeKube(t, func() time.Time { return clk() })
	var addrs []string
	for i := range 3 {
		f := newFake(t, fmt.Sprintf("egress-%d", i), "v1", map[string]bool{"vpn-1": true})
		addrs = append(addrs, f.addr())
	}
	cfg := func(count int) string {
		return scaleCtlConfig(kube, fmt.Sprintf("  mode: fixed\n  count: %d\n  manage: true\n", count)+replicasYAML, addrs...)
	}
	p := newPair(t, cfg(2), cfg(2), Options{})
	clk = p.a.clk.Now
	kube.createStatefulSet(2)
	kube.antiAffinity()
	for _, n := range []string{"node-a", "node-b", "node-c"} {
		kube.addNode(n, nil)
	}
	kube.reconcile()
	stepBoth := func() (Report, Report) {
		t.Helper()
		for _, c := range []*testCtl{p.a, p.b} {
			(&scaleEnv{kube: kube, tc: c}).waitSynced(t)
			c.cycle(t.Context())
			c.replicas.sync(t.Context())
			c.scale.step(t.Context())
		}
		return p.sync(t)
	}
	advance := func(d time.Duration) {
		p.a.clk.Add(d)
		p.b.clk.Add(d)
	}
	stepBoth()
	// The leader got count 3 before the follower.
	writeConfig(t, p.a.path, cfg(3))
	p.a.reloadOnce()
	stepBoth()
	ra, rb := stepBoth()
	if len(kube.scalePuts()) != 0 {
		t.Fatalf("the leader changed the instance count without waiting for the second replica: %v", kube.scalePuts())
	}
	waiting := ra.Scaling.Plan.ConfigWait
	if ra.Scaling.Plan.BlockedBy != BlockConfigWait || !strings.Contains(waiting, "waiting for the other controller replica") {
		t.Fatalf("leader: %+v", ra.Scaling.Plan)
	}
	if *ra.Scaling.Desired != 3 || *rb.Scaling.Desired != 3 || rb.Scaling.DesiredText != ra.Scaling.DesiredText {
		t.Fatalf("desired: leader %d, follower %d", *ra.Scaling.Desired, *rb.Scaling.Desired)
	}
	for _, r := range []Report{ra, rb} {
		is := hasIssue(r, IssueControllerConfigSplit)
		if is == nil || is.Severity != SeverityNote || !strings.Contains(is.Text, "waiting for the second replica") || !r.Changing || changeOf(r, PlanKindConfig) == nil ||
			r.Verdict != VerdictOK {
			t.Fatalf("configuration note: %s", dump(r))
		}
	}
	// The second replica got the same one — the leader acts at once.
	writeConfig(t, p.b.path, cfg(3))
	p.b.reloadOnce()
	stepBoth()
	ra, _ = stepBoth()
	if got := kube.scalePuts(); !slices.Equal(got, []int{3}) {
		t.Fatalf("PUT scale after alignment: %v; %+v", got, ra.Scaling.Plan)
	}
	if ra.Changing && changeOf(ra, PlanKindConfig) != nil {
		t.Fatalf("waiting for the configuration did not end: %s", dump(ra))
	}
	kube.reconcile()
	// The follower never got the new configuration — the leader acts after config_wait.
	writeConfig(t, p.a.path, cfg(2))
	p.a.reloadOnce()
	advance(3 * time.Minute)
	stepBoth()
	stepBoth()
	if len(kube.scalePuts()) != 1 {
		t.Fatalf("action before the time limit: %v", kube.scalePuts())
	}
	advance(2*time.Minute + time.Second)
	stepBoth()
	ra, _ = stepBoth()
	if got := kube.scalePuts(); !slices.Equal(got, []int{3, 2}) {
		t.Fatalf("PUT after config_wait: %v; %+v", got, ra.Scaling.Plan)
	}
	// config_wait has run out: the plan says so (a different text than while waiting).
	if ch := changeOf(ra, PlanKindConfig); ch == nil || !ch.Overdue || !strings.Contains(ra.Scaling.Plan.ConfigWait, "did not get the new configuration") {
		t.Fatalf("after the time limit: %s\n%+v", dump(ra), ra.Scaling.Plan)
	}
}

// A (per-node). The node of the instance with the highest ordinal is taken
// out for maintenance: after the grace period the instance stops — a planned
// change initiated by the node.
func TestPlannedPerNodeCordon(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: per-node\n  manage: true\n", "node-a", "node-b", "node-c")
	e.step()
	node := ""
	for _, p := range e.tc.Report().Scaling.Pods {
		if p.Name == "egress-2" {
			node = p.Node
		}
	}
	e.kube.updateNode(node, func(n *kNode) { n.Spec.Unschedulable = true })
	r := e.step()
	if r.Verdict != VerdictOK || hasIssue(r, IssueNodeMaintenance) == nil {
		t.Fatalf("cordon: %s", dump(r))
	}
	for _, n := range r.Scaling.Nodes {
		if n.Name == node && n.State != NodeMaintenance {
			t.Fatalf("node: %+v", n)
		}
	}
	e.tc.clk.Add(2*time.Minute + time.Second)
	e.step()
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	r = e.step()
	ch := changeOf(r, PlanKindScaleDown)
	// The cause comes from the scaling action (plain text, English).
	if r.Verdict != VerdictOK || ch == nil || ch.Initiator != InitNode || !strings.Contains(ch.Cause, "node "+node+" is under maintenance") {
		t.Fatalf("stopping: %+v\n%s", ch, dump(r))
	}
	if r.Scaling.LastAction == nil || r.Scaling.LastAction.Initiator != InitNode {
		t.Fatalf("action: %+v", r.Scaling.LastAction)
	}
}

// The text of an instance in a planned transition follows the language of
// the reader.
func TestPlannedTextLanguages(t *testing.T) {
	since := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	tr := newRolloutTransit("v2", since, since.Add(4*time.Minute))
	now := since.Add(65 * time.Second)
	if got, want := plannedText(i18n.EN, tr, now), "rollout: being recreated (rollout of v2), 1m 5s of 4m"; got != want {
		t.Errorf("en: %q, want %q", got, want)
	}
	want := i18n.T(i18n.RU, "planned.instance_text", "kind", i18n.M("planned.kind.rollout"), "phase", i18n.M("planned.phase.recreating"),
		"cause", i18n.M("planned.cause.rollout_version", "version", "v2"), "elapsed", i18n.Age(65*time.Second), "limit", i18n.Age(4*time.Minute))
	if got := plannedText(i18n.RU, tr, now); got != want || got == plannedText(i18n.EN, tr, now) {
		t.Errorf("ru: %q, want %q", got, want)
	}
	// A text without a key (i18n.Plain) is shown as is in any language.
	plain := newTransit(PlanKindRollout, i18n.Plain("p"), i18n.Plain("c"), since, since.Add(time.Minute), InitRollout)
	if got := plannedText(i18n.RU, plain, now); !strings.Contains(got, ": p (c), ") {
		t.Errorf("plain: %q", got)
	}
}

// Recent planned changes and the rollout block travel from the leader to the
// follower (/v1/replica) with their codes; the follower renders them in its
// own language. Without a code (an older leader) the text stays as received.
func TestPlannedRolloutWire(t *testing.T) {
	var tk plannedTracker
	tk.addEvent(PlannedEvent{Kind: EventInstanceUpdated, Instance: "egress-1"},
		i18n.M("planned.event.updated", "instance", "egress-1", "cause", i18n.M("planned.cause.rollout_version", "version", "v2"), "took", i18n.Age(90*time.Second)))
	ri := RolloutInfo{Mode: "controller", Phase: RolloutStopped, Copies: []RolloutCopyInfo{{Name: "egress-1", text: i18n.M("rollout.copy.canary")}},
		History: []RolloutEvent{newRolloutEvent(RolloutEvent{Version: "v2", Result: "done"},
			i18n.M("rollout.history.done", "version", "v2", "updated", 3, "total", 3, "took", i18n.Age(5*time.Minute)),
			i18n.M("rollout.from_build", "build", "v1"), i18n.M("rollout.promoted_by.auto"))}}
	ri.msg = rolloutTexts{mode: i18n.M("rollout.mode.controller"), stopped: i18n.M("rollout.stopped", "instance", "egress-1", "version", "v2",
		"timeout", i18n.Age(10*time.Minute), "why", "image pull failed"), promoteHint: i18n.Plain("kubectl annotate egress x promote=v2")}
	ri.msg.phase = i18n.M("rollout.phase.stopped", "version", "v2", "reason", ri.msg.stopped)
	enRI := ri.In(i18n.EN)
	b, err := json.Marshal(ReplicaScaling{Recent: nonNilEvents(tk.events), Rollout: &enRI})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"text":"egress-1 updated (rollout of v2), in 1m 30s"`) || !strings.Contains(string(b), `"text_code":"planned.event.updated"`) ||
		!strings.Contains(string(b), `"phase_text_code":"rollout.phase.stopped"`) {
		t.Fatalf("leader JSON: %s", b)
	}
	var got ReplicaScaling
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if ev := localizeEvents(got.Recent, i18n.RU); ev[0].Text != i18n.T(i18n.RU, "planned.event.updated", "instance", "egress-1",
		"cause", i18n.M("planned.cause.rollout_version", "version", "v2"), "took", i18n.Age(90*time.Second)) {
		t.Errorf("event ru: %q", ev[0].Text)
	}
	ru := got.Rollout.In(i18n.RU)
	stopped := i18n.M("rollout.stopped", "instance", "egress-1", "version", "v2", "timeout", i18n.Age(10*time.Minute), "why", "image pull failed")
	for name, c := range map[string][2]string{
		"mode":    {ru.ModeText, i18n.T(i18n.RU, "rollout.mode.controller")},
		"phase":   {ru.PhaseText, i18n.T(i18n.RU, "rollout.phase.stopped", "version", "v2", "reason", stopped)},
		"stopped": {ru.Stopped, stopped.In(i18n.RU)},
		"hint":    {ru.PromoteHint, "kubectl annotate egress x promote=v2"},
		"copy":    {ru.Copies[0].Text, i18n.T(i18n.RU, "rollout.copy.canary")},
		"history": {ru.History[0].Text, i18n.T(i18n.RU, "rollout.history.done", "version", "v2", "updated", 3, "total", 3, "took", i18n.Age(5*time.Minute))},
		"from":    {ru.History[0].From, i18n.T(i18n.RU, "rollout.from_build", "build", "v1")},
		"by":      {ru.History[0].PromotedBy, i18n.T(i18n.RU, "rollout.promoted_by.auto")},
	} {
		if c[0] != c[1] || c[0] == "" {
			t.Errorf("%s ru: %q, want %q", name, c[0], c[1])
		}
	}
	if ru.PhaseText == got.Rollout.PhaseText {
		t.Errorf("phase not re-rendered: %q", ru.PhaseText)
	}
	if line := rolloutStatusLine(ru); !strings.HasPrefix(line, i18n.T(i18n.RU, "rollout.status.phase", "text", "v2 ")) {
		t.Errorf("status line ru: %q", line)
	}
	if line := rolloutStatusLine(got.Rollout.In(i18n.EN)); !strings.HasPrefix(line, "rollout: v2 stopped: ") {
		t.Errorf("status line en: %q", line)
	}
	// An older leader: no codes — the text as received.
	old := RolloutInfo{PhaseText: "text of an older leader", History: []RolloutEvent{{Text: "older history"}}}.In(i18n.RU)
	if old.PhaseText != "text of an older leader" || old.History[0].Text != "older history" {
		t.Errorf("without codes: %+v", old)
	}
}

// Rollout configuration errors are localizable; Error() is English.
func TestRolloutConfigErrorsLanguages(t *testing.T) {
	r := Rollout{Promote: "v1 v2", Soak: Duration(time.Second), Pause: Duration(30 * time.Second), VerifyTimeout: Duration(10 * time.Minute),
		MinAvailable: -1, Canary: "Bad Name"}
	errs := r.validate(nil)
	var en, ru []string
	for _, err := range errs {
		en, ru = append(en, err.Error()), append(ru, i18n.Text(i18n.RU, err))
	}
	wantEN := []string{
		"rollout: the scaling block is required — the rollout goes through the Kubernetes API",
		`rollout.promote: "v1 v2" — manual, auto or a version (image tag, digest)`,
		"rollout.soak: from 10s to 1d 0h",
		"rollout.min_available: 0 (all other instances) or more",
		`rollout.canary: "Bad Name" — an instance name`,
	}
	if !slices.Equal(en, wantEN) {
		t.Errorf("en:\n%s", strings.Join(en, "\n"))
	}
	if len(ru) != 5 || ru[2] != i18n.T(i18n.RU, "rollout.config.range", "name", "soak", "min", i18n.Age(10*time.Second), "max", i18n.Age(24*time.Hour)) {
		t.Errorf("ru:\n%s", strings.Join(ru, "\n"))
	}
	cfg := &Config{Scaling: &Scaling{Mode: ScalePerNode}, Rollout: &Rollout{Promote: PromoteAuto, Soak: Duration(2 * time.Minute)}}
	lines, warns := ScalingCheckLinesIn(cfg, i18n.RU)
	if len(lines) != 1 || !strings.Contains(lines[0], i18n.T(i18n.RU, "rollout.promote.auto", "soak", i18n.Age(2*time.Minute))) || len(warns) != 2 ||
		warns[0] != i18n.T(i18n.RU, "rollout.check.per_node_deprecated") {
		t.Errorf("-check ru: %v %v", lines, warns)
	}
	if lines, _ := ScalingCheckLinesIn(cfg, i18n.EN); len(lines) != 1 || !strings.Contains(lines[0], "continue automatically once it has been healthy for 2m") {
		t.Errorf("-check en: %v", lines)
	}
}
