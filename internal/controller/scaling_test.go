package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// scaleEnv is a controller with a scaling block over a fake Kubernetes API
// and fake egress instances (for the verdict).
type scaleEnv struct {
	kube *fakeKube
	inst []*fakeInstance
	tc   *testCtl
}

func scaleCtlConfig(k *fakeKube, extra string, addrs ...string) string {
	return `listen: "127.0.0.1:0"
upstreams: [{name: vpn-1}]
discovery:
  static: [` + strings.Join(quote(addrs), ", ") + `]
poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}
check: {max_wait: 5s}
reload: {interval: 1h}
` + k.scalingYAML(extra)
}

// newScaleEnv: a StatefulSet of replicas instances and worker nodes (Ready, no taints).
func newScaleEnv(t *testing.T, replicas int32, extra string, nodes []string, opts ...func(*Options)) *scaleEnv {
	t.Helper()
	e := &scaleEnv{}
	var addrs []string
	for i := range 3 {
		f := newFake(t, fmt.Sprintf("egress-%d", i), "v1", map[string]bool{"vpn-1": true})
		e.inst = append(e.inst, f)
		addrs = append(addrs, f.addr())
	}
	var clk func() time.Time
	o := Options{}
	for _, f := range opts {
		f(&o)
	}
	e.kube = newFakeKube(t, func() time.Time { return clk() })
	e.tc = newCtlOpts(t, scaleCtlConfig(e.kube, extra, addrs...), o)
	clk = e.tc.clk.Now
	e.kube.createStatefulSet(replicas)
	for _, n := range nodes {
		e.kube.addNode(n, nil)
	}
	return e
}

// waitSynced: the controller's lists have caught up with the fake API.
func (e *scaleEnv) waitSynced(t *testing.T) {
	t.Helper()
	waitUntil(t, "API lists synced", func() bool {
		e.kube.mu.Lock()
		wantSTS := e.kube.sts.Metadata.ResourceVersion
		wantPods := map[string]string{}
		for n, p := range e.kube.pods {
			wantPods[n] = p.Metadata.ResourceVersion
		}
		wantNodes := map[string]string{}
		for n, p := range e.kube.nodes {
			wantNodes[n] = p.Metadata.ResourceVersion
		}
		e.kube.mu.Unlock()
		s := e.tc.scale
		s.mu.Lock()
		defer s.mu.Unlock()
		if sc := e.tc.cfg.Load().Scaling; sc != nil {
			s.enabled = true
			s.ensure(sc) // the pod list starts after the StatefulSet list (as on a kick in run)
		}
		if s.sts == nil || s.pods == nil {
			return false
		}
		sts, _ := s.sts.snapshot()
		if len(sts) != 1 || sts[0].Metadata.ResourceVersion != wantSTS {
			return false
		}
		pods, _ := s.pods.snapshot()
		if len(pods) != len(wantPods) {
			return false
		}
		for _, p := range pods {
			if wantPods[p.Metadata.Name] != p.Metadata.ResourceVersion {
				return false
			}
		}
		if s.nodes != nil {
			nodes, _ := s.nodes.snapshot()
			if len(nodes) != len(wantNodes) {
				return false
			}
			for _, n := range nodes {
				if wantNodes[n.Metadata.Name] != n.Metadata.ResourceVersion {
					return false
				}
			}
		}
		confirmLists(s)
		return true
	})
}

// confirmLists marks the open watches of the scaler as confirmed now (under
// s.mu). A healthy watch confirms itself in real time (events, bookmarks,
// its regular reopening); a test moves the controller clock by minutes
// between two steps, so the helper that has just compared the lists with
// the fake API confirms them as a bookmark would. A watch that is broken or
// in error is left as it is.
func confirmLists(s *scaler) {
	touch := func(mu *sync.Mutex, st *refState, now func() time.Time) {
		mu.Lock()
		defer mu.Unlock()
		if st.synced && st.connected && st.err == nil {
			st.lastGood = now()
		}
	}
	if r := s.sts; r != nil {
		touch(&r.mu, &r.st, r.now)
	}
	if r := s.pods; r != nil {
		touch(&r.mu, &r.st, r.now)
	}
	if r := s.nodes; r != nil {
		touch(&r.mu, &r.st, r.now)
	}
	if r := s.ds; r != nil {
		touch(&r.mu, &r.st, r.now)
	}
}

// step: poll the instances (verdict), catch up with the API, one scaling evaluation.
func (e *scaleEnv) step(t *testing.T) Report {
	t.Helper()
	e.waitSynced(t)
	e.tc.cycle(t.Context())
	e.tc.scale.step(t.Context())
	return e.tc.Report()
}

func (e *scaleEnv) reload(t *testing.T, extra string) {
	t.Helper()
	var addrs []string
	for _, f := range e.inst {
		addrs = append(addrs, f.addr())
	}
	writeConfig(t, e.tc.path, scaleCtlConfig(e.kube, extra, addrs...))
	e.tc.reloadOnce()
	if r := e.tc.Report(); r.Controller.ConfigError != "" {
		t.Fatalf("configuration: %s", r.Controller.ConfigError)
	}
}

func wantPlan(t *testing.T, r Report, action string, to int, blockedBy string) {
	t.Helper()
	p := r.Scaling.Plan
	if p.Action != action || (action != ScaleNone && (p.To == nil || *p.To != to)) || p.BlockedBy != blockedBy {
		got, _ := json.MarshalIndent(p, "", " ")
		t.Fatalf("plan: want %s →%d blocked_by=%q, got %s", action, to, blockedBy, got)
	}
}

// Dry run: computes and shows, changes nothing; the expected number is spec.replicas.
func TestScalingFixedDryRun(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 2\n", []string{"n1", "n2", "n3", "n4", "n5"})
	e.kube.reconcile()
	r := e.step(t)
	wantPlan(t, r, ScaleDown, 2, BlockDryRun)
	if len(e.kube.scalePuts()) != 0 || e.kube.count("scale:put") != 0 {
		t.Fatal("dry run changed the number of instances")
	}
	s := r.Scaling
	if !s.Enabled || s.Manage || *s.Desired != 2 || s.DesiredSource != "count" || s.Actual.Spec != 3 || len(s.Pods) != 3 {
		t.Fatalf("scaling: %+v", s)
	}
	if r.Summary.InstancesExpected != 3 || s.ExpectedSource != "statefulset" {
		t.Errorf("expected in dry run must be spec.replicas: %d (%s)", r.Summary.InstancesExpected, s.ExpectedSource)
	}
	is := hasIssue(r, IssueScalingPending)
	if is == nil || is.Severity != SeverityNote || !strings.Contains(is.Text, "dry run") {
		t.Fatalf("scaling_pending: %+v", is)
	}
	if r.Verdict != VerdictOK {
		t.Errorf("dry run must not spoil the verdict: %s %s", r.Verdict, r.Reason)
	}
	txt := RenderText(r)
	if !strings.Contains(txt, "instances (fixed, dry run") || !strings.Contains(txt, "would do: scale down 3 → 2") {
		t.Errorf("text:\n%s", txt)
	}
	var ru strings.Builder
	writeScalingIn(&ru, r, i18n.RU)
	if want := i18n.T(i18n.RU, "scaling.text.mode_dry", "mode", "fixed"); !strings.Contains(ru.String(), want) {
		t.Errorf("Russian text view without %q:\n%s", want, ru.String())
	}
	// The lists are read by selectors with minimal permissions: the
	// StatefulSet by name (resourceNames), the pods by the StatefulSet's
	// selector; in fixed the nodes are read for capacity and maintenance
	// (without the permission, see TestScalingFixedNoNodesRight).
	if e.kube.count("nodes:get") == 0 {
		t.Error("fixed does not read the nodes")
	}
	if sel := e.kube.podsSel; len(sel) == 0 || sel[0] != "app.kubernetes.io/name=watari" {
		t.Errorf("pod selector: %v", sel)
	}
}

// fixed: scaling up at once; scaling down one at a time, with change_interval
// (also after a controller restart: the time comes from managedFields).
func TestScalingFixedUpDown(t *testing.T) {
	e := newScaleEnv(t, 2, "  mode: fixed\n  count: 2\n  manage: true\n", []string{"n1", "n2", "n3", "n4", "n5"})
	e.kube.reconcile()
	wantPlan(t, e.step(t), ScaleNone, 0, "")
	e.reload(t, "  mode: fixed\n  count: 4\n  manage: true\n")
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4}) || e.kube.managers[0] != fieldManager {
		t.Fatalf("PUT scale: %v %v", got, e.kube.managers)
	}
	e.kube.reconcile()
	r := e.step(t)
	wantPlan(t, r, ScaleNone, 0, "")
	if r.Scaling.LastAction == nil || r.Scaling.LastAction.Action != ScaleUp || r.Scaling.LastAction.From != 2 || r.Scaling.LastAction.To != 4 {
		t.Fatalf("last action: %+v", r.Scaling.LastAction)
	}
	if r.Summary.InstancesExpected != 4 {
		t.Errorf("expected: %d", r.Summary.InstancesExpected)
	}
	// Scaling down to 1: one instance at a time, at most once per change_interval.
	e.reload(t, "  mode: fixed\n  count: 1\n  manage: true\n")
	wantPlan(t, e.step(t), ScaleDown, 3, BlockInterval)
	e.tc.clk.Add(2 * time.Minute)
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4, 3}) {
		t.Fatalf("PUT scale: %v", got)
	}
	// Until the StatefulSet controller deletes the extra instance, it has not converged.
	e.tc.clk.Add(3 * time.Minute)
	e.kube.updateSTS(func(s *kStatefulSet) { s.Status.ObservedGeneration = s.Metadata.Generation })
	wantPlan(t, e.step(t), ScaleDown, 2, BlockConverging)
	e.kube.reconcile()
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4, 3, 2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	// Controller restart: the interval is taken from the StatefulSet's managedFields.
	e2 := &scaleEnv{kube: e.kube, inst: e.inst}
	var addrs []string
	for _, f := range e.inst {
		addrs = append(addrs, f.addr())
	}
	e2.tc = newCtlOpts(t, scaleCtlConfig(e.kube, "  mode: fixed\n  count: 1\n  manage: true\n", addrs...), Options{})
	e2.tc.clk.Add(5*time.Minute + 30*time.Second) // the same clock as the first one: 30s since the change
	wantPlan(t, e2.step(t), ScaleDown, 1, BlockInterval)
	e2.tc.clk.Add(2 * time.Minute)
	r = e2.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4, 3, 2, 1}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	r = e2.step(t)
	wantPlan(t, r, ScaleNone, 0, "")
	if e.kube.replicas() != 1 {
		t.Fatalf("replicas %d", e.kube.replicas())
	}
	m := metricsText(t, e2.tc.metrics.reg)
	for _, want := range []string{"watari_controller_scaling_desired 1", `watari_controller_scaling_replicas{kind="spec"} 1`,
		"watari_controller_scaling_manage 1", "watari_controller_scaling_api_up 1", `watari_controller_scaling_actions_total{action="scale_down",result="ok"} 1`} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics: no %q", want)
		}
	}
}

// A rolling update (including a canary between the steps) and a change that
// has not converged block any change; scaling down is also blocked by
// remaining instances that are not ready and by a critical verdict.
func TestScalingSafetyBlocks(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 2\n  manage: true\n", []string{"n1", "n2", "n3", "n4", "n5"})
	e.kube.reconcile()
	e.kube.updateSTS(func(s *kStatefulSet) {
		p := int32(2)
		s.Spec.UpdateStrategy.RollingUpdate = &struct {
			Partition *int32 `json:"partition,omitempty"`
		}{Partition: &p}
		s.Status.UpdateRevision, s.Status.UpdatedReplicas = "egress-r2", 1
	})
	r := e.step(t)
	wantPlan(t, r, ScaleDown, 2, BlockRollout)
	if !r.Scaling.Rollout.InProgress || !strings.Contains(r.Scaling.Rollout.Text, "partition 2") {
		t.Fatalf("rolling update: %+v", r.Scaling.Rollout)
	}
	e.reload(t, "  mode: fixed\n  count: 4\n  manage: true\n")
	wantPlan(t, e.step(t), ScaleUp, 4, BlockRollout)
	// The rolling update is over (deploy-all, all on the new revision).
	e.kube.updateSTS(func(s *kStatefulSet) {
		p := int32(0)
		s.Spec.UpdateStrategy.RollingUpdate.Partition = &p
		s.Status.CurrentRevision, s.Status.UpdatedReplicas = "egress-r2", 3
	})
	e.reload(t, "  mode: fixed\n  count: 2\n  manage: true\n")
	// egress-0 is not ready: no scaling down.
	e.kube.updatePod("egress-0", func(p *kPod) {
		p.Status.Conditions = []kCondition{{Type: "Ready", Status: "False", Reason: "ContainersNotReady"}}
	})
	r = e.step(t)
	wantPlan(t, r, ScaleDown, 2, BlockNotReady)
	if !strings.Contains(r.Scaling.Plan.BlockedText, "egress-0") {
		t.Errorf("why: %s", r.Scaling.Plan.BlockedText)
	}
	// Ready, but for less than minReadySeconds: no scaling down either.
	just := e.tc.clk.Now().Add(-10 * time.Second)
	e.kube.updatePod("egress-0", func(p *kPod) {
		p.Status.Conditions = []kCondition{{Type: "Ready", Status: "True", LastTransitionTime: &just}}
	})
	wantPlan(t, e.step(t), ScaleDown, 2, BlockNotReady)
	e.tc.clk.Add(time.Minute)
	// Verdict critical (no healthy tunnel): no scaling down.
	for _, f := range e.inst {
		f.setUpstreams(map[string]bool{"vpn-1": false})
	}
	r = e.step(t)
	if r.Verdict != VerdictCritical {
		t.Fatalf("verdict %s", r.Verdict)
	}
	wantPlan(t, r, ScaleDown, 2, BlockVerdict)
	for _, f := range e.inst {
		f.setUpstreams(map[string]bool{"vpn-1": true})
	}
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
}

// per-node: nodes appear, leave, get cordoned, tainted, NotReady, with a
// grace period; a node with an instance in the middle leaving means a
// reshuffle with the fewest restarts.
func TestScalingPerNode(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: per-node\n  manage: true\n", []string{"node-a", "node-b", "node-c"})
	e.kube.addNode("cp-1", func(n *kNode) {
		n.Spec.Taints = []kTaint{{Key: "node-role.kubernetes.io/control-plane", Effect: "NoSchedule"}}
	})
	e.kube.reconcile()
	r := e.step(t)
	wantPlan(t, r, ScaleNone, 0, "")
	if *r.Scaling.Desired != 3 || !slices.Equal(r.Scaling.EligibleNodes, []string{"node-a", "node-b", "node-c"}) {
		t.Fatalf("desired: %v %v", *r.Scaling.Desired, r.Scaling.EligibleNodes)
	}
	var master *ScalingNode
	for i := range r.Scaling.Nodes {
		if r.Scaling.Nodes[i].Name == "cp-1" {
			master = &r.Scaling.Nodes[i]
		}
		if r.Scaling.Nodes[i].Eligible && len(r.Scaling.Nodes[i].Instances) != 1 {
			t.Errorf("eligible node %s has instances %v", r.Scaling.Nodes[i].Name, r.Scaling.Nodes[i].Instances)
		}
	}
	if master == nil || master.Eligible || len(master.Reasons) != 1 || !strings.Contains(master.Reasons[0], "control-plane:NoSchedule") {
		t.Fatalf("master: %+v", master)
	}

	// A short NotReady causes no changes.
	e.kube.updateNode("node-b", func(n *kNode) { setReady(n, false) })
	e.tc.clk.Add(time.Minute)
	r = e.step(t)
	wantPlan(t, r, ScaleNone, 0, "")
	e.kube.updateNode("node-b", func(n *kNode) { setReady(n, true) })
	e.tc.clk.Add(2 * time.Minute)
	wantPlan(t, e.step(t), ScaleNone, 0, "")

	// A new node: after the grace period, scaling up 3 → 4.
	e.kube.addNode("nina", nil)
	r = e.step(t)
	wantPlan(t, r, ScaleNone, 0, "")
	e.tc.clk.Add(2*time.Minute + time.Second)
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4}) {
		t.Fatalf("PUT scale: %v", got)
	}
	e.kube.reconcile()
	if p := e.kube.pods["egress-3"]; p.Spec.NodeName != "nina" {
		t.Fatalf("egress-3 on %s", p.Spec.NodeName)
	}
	// cordon of the node with the last instance: scaling down removes exactly it, the healthy ones are not touched.
	e.kube.updateNode("nina", func(n *kNode) { n.Spec.Unschedulable = true })
	wantPlan(t, e.step(t), ScaleNone, 0, "") // grace period
	e.tc.clk.Add(2*time.Minute + time.Second)
	r = e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4, 3}) {
		t.Fatalf("PUT scale: %v (%+v)", got, r.Scaling.Plan)
	}
	e.kube.reconcile()
	e.kube.deleteNode("nina")

	// cordon of the node with an instance in the middle (egress-1 on node-b),
	// the instance still runs: scaling down would remove the healthy egress-2,
	// a reshuffle with no gain.
	e.tc.clk.Add(5 * time.Minute)
	e.kube.reconcile()
	host1 := e.kube.pods["egress-1"].Spec.NodeName
	e.kube.updateNode(host1, func(n *kNode) { n.Spec.Unschedulable = true })
	e.step(t)
	e.tc.clk.Add(2*time.Minute + time.Second)
	r = e.step(t)
	wantPlan(t, r, ScaleDown, 2, BlockNoGain)
	// drain: the instance left the node and waits for a place: now the reshuffle is justified.
	e.kube.mu.Lock()
	e.kube.deletePodLocked("egress-1")
	e.kube.mu.Unlock()
	e.kube.reconcile()
	if e.kube.pods["egress-1"].Status.Phase != "Pending" {
		t.Fatalf("egress-1 must wait for a place: %+v", e.kube.pods["egress-1"].Status)
	}
	r = e.step(t)
	if hasIssue(r, IssueInstanceUnschedulable) == nil {
		t.Error("no instance_unschedulable")
	}
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{4, 3, 2}) || r.Scaling.LastAction == nil || !r.Scaling.LastAction.Replacement {
		t.Fatalf("PUT scale: %v, action %+v", got, r.Scaling.LastAction)
	}
	e.kube.reconcile()
	host2 := e.kube.pods["egress-1"].Spec.NodeName
	if host2 == "" || host2 == host1 || len(e.kube.podNames()) != 2 {
		t.Fatalf("after the reshuffle: egress-1 on %q, pods %v", host2, e.kube.podNames())
	}
}

// per-node: a node with an instance is lost (NotReady -> the pod hangs in
// Terminating): no scaling down: it would remove a healthy instance, and the
// stuck one would not go away.
func TestScalingPerNodeStuckTerminating(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: per-node\n  manage: true\n", []string{"node-a", "node-b", "node-c"})
	e.kube.reconcile()
	e.step(t)
	host := e.kube.pods["egress-1"].Spec.NodeName
	e.kube.updateNode(host, func(n *kNode) { setReady(n, false) })
	now := e.tc.clk.Now()
	e.kube.updatePod("egress-1", func(p *kPod) {
		p.Metadata.DeletionTimestamp = &now
		p.Status.Conditions = []kCondition{{Type: "Ready", Status: "False"}}
	})
	wantPlan(t, e.step(t), ScaleNone, 0, "") // grace period: the node still counts
	e.tc.clk.Add(3 * time.Minute)
	r := e.step(t)
	wantPlan(t, r, ScaleDown, 2, BlockNotReady)
	if is := hasIssue(r, IssueInstanceStuck); is == nil || is.Severity != SeverityDegraded {
		t.Fatalf("instance_stuck: %+v", is)
	}
	if len(e.kube.scalePuts()) != 0 {
		t.Fatal("scaled down with a stuck instance")
	}
}

// Nodes by taints/tolerations, node_selector, and the template's nodeSelector and nodeAffinity.
func TestNodeEligibility(t *testing.T) {
	node := func(f func(n *kNode)) *kNode {
		n := &kNode{Metadata: kMeta{Name: "n1", Labels: map[string]string{"node-role": "edge", "zone": "a", "gen": "5"}}}
		n.Status.Conditions = []kCondition{{Type: "Ready", Status: "True"}}
		if f != nil {
			f(n)
		}
		return n
	}
	var tmpl kPodSpecLite
	if ok, r := nodeEligibility(node(nil), tmpl, nil); !ok {
		t.Fatal(r)
	}
	tainted := node(func(n *kNode) { n.Spec.Taints = []kTaint{{Key: "dedicated", Value: "db", Effect: "NoSchedule"}} })
	if ok, _ := nodeEligibility(tainted, tmpl, nil); ok {
		t.Fatal("taint ignored")
	}
	for _, tl := range []kToleration{{Key: "dedicated", Operator: "Equal", Value: "db"}, {Key: "dedicated", Operator: "Exists"},
		{Operator: "Exists"}, {Key: "dedicated", Value: "db", Effect: "NoSchedule"}} {
		if ok, r := nodeEligibility(tainted, kPodSpecLite{Tolerations: []kToleration{tl}}, nil); !ok {
			t.Errorf("toleration %+v: %v", tl, r)
		}
	}
	for _, tl := range []kToleration{{Key: "dedicated", Value: "web"}, {Key: "dedicated", Operator: "Exists", Effect: "NoExecute"}, {Key: "other", Operator: "Exists"}} {
		if ok, _ := nodeEligibility(tainted, kPodSpecLite{Tolerations: []kToleration{tl}}, nil); ok {
			t.Errorf("toleration %+v must not match", tl)
		}
	}
	pref := node(func(n *kNode) { n.Spec.Taints = []kTaint{{Key: "x", Effect: "PreferNoSchedule"}} })
	if ok, _ := nodeEligibility(pref, tmpl, nil); !ok {
		t.Error("PreferNoSchedule must not matter")
	}
	cordon := node(func(n *kNode) {
		n.Spec.Unschedulable = true
		n.Spec.Taints = []kTaint{{Key: "node.kubernetes.io/unschedulable", Effect: "NoSchedule"}}
	})
	if ok, r := nodeEligibility(cordon, tmpl, nil); ok || len(r) != 1 {
		t.Errorf("cordon: %v", r)
	}
	if ok, _ := nodeEligibility(node(nil), tmpl, map[string]string{"node-role": "edge"}); !ok {
		t.Error("node_selector matches")
	}
	if ok, _ := nodeEligibility(node(nil), tmpl, map[string]string{"node-role": "core"}); ok {
		t.Error("node_selector does not match")
	}
	if ok, _ := nodeEligibility(node(nil), kPodSpecLite{NodeSelector: map[string]string{"zone": "b"}}, nil); ok {
		t.Error("template nodeSelector")
	}
	aff := func(terms ...kNodeSelectorTerm) kPodSpecLite {
		a := &kAffinity{}
		a.NodeAffinity = &struct {
			Required *struct {
				NodeSelectorTerms []kNodeSelectorTerm `json:"nodeSelectorTerms"`
			} `json:"requiredDuringSchedulingIgnoredDuringExecution,omitempty"`
		}{Required: &struct {
			NodeSelectorTerms []kNodeSelectorTerm `json:"nodeSelectorTerms"`
		}{NodeSelectorTerms: terms}}
		return kPodSpecLite{Affinity: a}
	}
	req := func(k, op string, v ...string) kNodeSelectorRequirement {
		return kNodeSelectorRequirement{Key: k, Operator: op, Values: v}
	}
	cases := []struct {
		terms []kNodeSelectorTerm
		want  bool
	}{
		{[]kNodeSelectorTerm{{MatchExpressions: []kNodeSelectorRequirement{req("zone", "In", "a", "b")}}}, true},
		{[]kNodeSelectorTerm{{MatchExpressions: []kNodeSelectorRequirement{req("zone", "NotIn", "a")}}}, false},
		{[]kNodeSelectorTerm{{MatchExpressions: []kNodeSelectorRequirement{req("zone", "NotIn", "a")}},
			{MatchExpressions: []kNodeSelectorRequirement{req("gen", "Gt", "4")}}}, true},
		{[]kNodeSelectorTerm{{MatchExpressions: []kNodeSelectorRequirement{req("gen", "Lt", "5")}}}, false},
		{[]kNodeSelectorTerm{{MatchExpressions: []kNodeSelectorRequirement{req("gpu", "DoesNotExist"), req("zone", "Exists")}}}, true},
		{[]kNodeSelectorTerm{{MatchFields: []kNodeSelectorRequirement{req("metadata.name", "In", "n1")}}}, true},
		{[]kNodeSelectorTerm{{MatchFields: []kNodeSelectorRequirement{req("metadata.name", "In", "n2")}}}, false},
		{[]kNodeSelectorTerm{{}}, false},
	}
	for i, c := range cases {
		if ok, r := nodeEligibility(node(nil), aff(c.terms...), nil); ok != c.want {
			t.Errorf("affinity %d: %v %v", i, ok, r)
		}
	}
	if ok, r := nodeEligibility(node(func(n *kNode) { setReady(n, false) }), tmpl, nil); ok || !strings.Contains(r[0].String(), "Ready=Unknown") {
		t.Errorf("NotReady: %v", r)
	}
}

// API failures: unavailable (the data goes stale: no scaling down), no
// permission (do nothing, show it), PUT scale error (recorded, with an
// issue).
func TestScalingAPIFailures(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: per-node\n  manage: true\n", []string{"node-a", "node-b", "node-c"})
	e.kube.reconcile()
	wantPlan(t, e.step(t), ScaleNone, 0, "")
	// The API is down: watches broken, new requests get 503; nodes would be "lost", but there is no data.
	e.kube.setDown(true)
	waitUntil(t, "list error visible", func() bool {
		v := e.tc.scale.view(e.tc.cfg.Load())
		return v.stsSt.err != nil && v.nodesSt.err != nil
	})
	e.tc.clk.Add(5 * time.Minute)
	e.tc.cycle(t.Context())
	e.tc.scale.step(t.Context())
	r := e.tc.Report()
	if is := hasIssue(r, IssueScalingAPIError); is == nil || is.Severity != SeverityDegraded {
		t.Fatalf("scaling_api_error: %+v", r.Issues)
	}
	if r.Scaling.API.OK || r.Scaling.API.Nodes.Fresh {
		t.Errorf("api: %+v", r.Scaling.API)
	}
	if len(e.kube.scalePuts()) != 0 {
		t.Fatal("change with the API unavailable")
	}
	e.kube.setDown(false)
	e.tc.clk.Add(time.Second)
	waitUntil(t, "lists recovered", func() bool {
		v := e.tc.scale.view(e.tc.cfg.Load())
		return v.stsSt.err == nil && v.nodesSt.err == nil && v.podsSt.err == nil
	})
	wantPlan(t, e.step(t), ScaleNone, 0, "")

	// No permission on pods: do nothing, show it.
	e.kube.setDeny("pods", true)
	e.kube.breakWatches()
	waitUntil(t, "403 visible", func() bool {
		_, st := e.tc.scale.pods.snapshot()
		return st.forbidden
	})
	e.reload(t, "  mode: fixed\n  count: 2\n  manage: true\n")
	e.tc.scale.step(t.Context())
	r = e.tc.Report()
	wantPlan(t, r, ScaleDown, 2, BlockForbidden)
	if is := hasIssue(r, IssueScalingForbidden); is == nil || is.Severity != SeverityDegraded {
		t.Fatalf("scaling_forbidden: %+v", r.Issues)
	}
	e.kube.setDeny("pods", false)
	e.tc.clk.Add(time.Second)
	waitUntil(t, "permission restored", func() bool {
		_, st := e.tc.scale.pods.snapshot()
		return !st.forbidden && st.err == nil
	})
	// No update permission on scale: the action is recorded with an error, an issue on the leader.
	// The attempt is a real request to the fake API server: on a loaded
	// machine it can fail before reaching it (a dial timeout on loopback was
	// seen with -race and CPU burners). Such an attempt is an error too, but
	// not the refusal under test: the controller tries again, and the test
	// waits for the attempt the server answered. Every attempt must fail.
	e.kube.setDeny("scale", true)
	waitUntil(t, "a refused PUT scale recorded", func() bool {
		e.tc.clk.Add(time.Minute)
		r = e.step(t)
		a := r.Scaling.LastAction
		if a == nil || a.Result != "error" {
			t.Fatalf("action: %+v", a)
		}
		return strings.Contains(a.Error, "403")
	})
	if hasIssue(r, IssueScalingFailed) == nil {
		t.Error("no scaling_failed")
	}
	if e.kube.replicas() != 3 {
		t.Fatal("the number changed without permission")
	}
}

// A refusal of the API is shown and blocks the change even while another
// list has a passing error. TestScalingAPIFailures failed in CI this way:
// breakWatches cut the StatefulSet watch too, and while it was reconnecting
// (a non-forbidden "unexpected EOF") the pods' 403 was not looked at: the
// plan went ahead unblocked, without scaling_forbidden. Here the
// StatefulSet's passing error is set directly, at the same point.
func TestScalingForbiddenNotMaskedByPassingError(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", []string{"node-a", "node-b", "node-c"})
	e.kube.reconcile()
	wantPlan(t, e.step(t), ScaleNone, 0, "")
	e.kube.setDeny("pods", true)
	e.kube.breakWatches()
	waitUntil(t, "403 visible", func() bool {
		_, st := e.tc.scale.pods.snapshot()
		return st.forbidden
	})
	e.reload(t, "  mode: fixed\n  count: 2\n  manage: true\n")
	e.tc.scale.sts.fail(errors.New("watch statefulset: unexpected EOF"))
	e.tc.scale.step(t.Context())
	r := e.tc.Report()
	wantPlan(t, r, ScaleDown, 2, BlockForbidden)
	if is := hasIssue(r, IssueScalingForbidden); is == nil {
		t.Fatalf("scaling_forbidden: %+v", r.Issues)
	}
	if len(e.kube.scalePuts()) != 0 {
		t.Fatal("scaled down while pods may not be read")
	}
}

// watch: a break means reconnection with resourceVersion (no new list); an
// expired resourceVersion (410) means a new list; token rotation.
func TestScalingWatchReconnect(t *testing.T) {
	e := newScaleEnv(t, 2, "  mode: fixed\n  count: 2\n", []string{"n1", "n2", "n3", "n4", "n5"})
	e.kube.reconcile()
	e.step(t)
	lists := e.kube.count("pods:get")
	e.kube.breakWatches()
	e.kube.updatePod("egress-1", func(p *kPod) { p.Metadata.Labels["x"] = "1" })
	e.step(t)
	if e.kube.count("pods:get") != lists {
		t.Errorf("after a break: a new list (%d → %d) instead of a watch with resourceVersion", lists, e.kube.count("pods:get"))
	}
	// The log is forgotten: 410 Gone -> list again, no changes lost.
	e.kube.compact()
	e.kube.updatePod("egress-0", func(p *kPod) { p.Metadata.Labels["x"] = "2" })
	e.step(t)
	_, st := e.tc.scale.pods.snapshot()
	if st.relists == 0 || e.kube.count("pods:get") == lists {
		t.Fatalf("no new list after 410: relists %d", st.relists)
	}
	// Token rotation: the previous one is no longer accepted, the client re-reads the file.
	e.kube.rotateToken("token-2")
	watchOps := []string{"statefulsets:watch", "pods:watch", "nodes:watch"}
	before := map[string]int{}
	for _, op := range watchOps {
		before[op] = e.kube.count(op)
	}
	e.kube.breakWatches()
	e.kube.updatePod("egress-0", func(p *kPod) { p.Metadata.Labels["x"] = "3" })
	// All watch streams are open again (reconnection after a break is with
	// backoff). A new accepted watch request per resource shows that the break
	// was noticed: without it the streams still look connected right after
	// the break and the step below may see the break error.
	waitUntil(t, "watches reconnected", func() bool {
		for _, op := range watchOps {
			if e.kube.count(op) == before[op] {
				return false
			}
		}
		s := e.tc.scale
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, st := range []refState{snapState(s.sts), snapState(s.pods), snapState(s.nodes)} {
			if st.err != nil || !st.connected {
				return false
			}
		}
		return true
	})
	r := e.step(t)
	if r.Scaling.API.Error != "" || !r.Scaling.API.OK {
		t.Fatalf("after token rotation: %+v", r.Scaling.API)
	}
	// The ServiceAccount token is never output: not in /status, the text view or the metrics.
	j, _ := json.Marshal(r)
	for _, out := range []string{string(j), RenderText(r), metricsText(t, e.tc.metrics.reg)} {
		if strings.Contains(out, "token-1") || strings.Contains(out, "token-2") {
			t.Fatal("ServiceAccount token in the controller output")
		}
	}
}

// Two controller replicas: the follower computes the same and shows it, but
// does not change anything; with a DNS error on the replicas (leader
// unknown) nobody changes anything.
func TestScalingFollower(t *testing.T) {
	res := &fakeResolver{}
	res.set([]string{"10.0.0.1", "10.0.0.2"}, nil)
	var leaderAddr string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "10.0.0.1:9090" {
			addr = leaderAddr
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 2\n  manage: true\nreplicas: {dns: egress-controller-headless, port: 9090}\n", []string{"n1", "n2", "n3", "n4", "n5"}, func(o *Options) {
		o.Resolver = res
		o.SelfIPs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.2")} }
		o.Client = &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
	})
	leader := httpHealthz(t)
	leaderAddr = leader
	e.kube.reconcile()
	r := e.step(t)
	wantPlan(t, r, ScaleDown, 2, BlockFollower)
	if r.Scaling.Leader || !strings.Contains(r.Scaling.LeaderNote, "10.0.0.1") || hasIssue(r, IssueScalingPending) != nil {
		t.Fatalf("follower: leader=%v %q; issues %+v", r.Scaling.Leader, r.Scaling.LeaderNote, r.Issues)
	}
	if len(e.kube.scalePuts()) != 0 {
		t.Fatal("the follower changed the number of instances")
	}
	// The replicas' DNS does not respond: for connections "this one is the leader", for the number of instances it is not.
	res.set(nil, fmt.Errorf("server misbehaving"))
	wantPlan(t, e.step(t), ScaleDown, 2, BlockLeaderUnknown)
	if len(e.kube.scalePuts()) != 0 {
		t.Fatal("the number of instances changed with the leader unknown")
	}
	// The leader is gone: this one becomes the leader and changes.
	res.set([]string{"10.0.0.2"}, nil)
	e.step(t)
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
}

func httpHealthz(t *testing.T) string {
	t.Helper()
	ls, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ls) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ls.Addr().String()
}

// Without a scaling block: no API calls, the behaviour is as before.
func TestScalingAbsentUnchanged(t *testing.T) {
	k := newFakeKube(t, time.Now)
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true})
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	tc.cycle(t.Context())
	tc.scale.step(t.Context())
	r := tc.Report()
	if r.Scaling.Enabled || r.Scaling.Plan.Action != ScaleNone || r.Summary.InstancesExpected != 1 {
		t.Fatalf("scaling: %+v", r.Scaling)
	}
	if len(k.calls) != 0 {
		t.Fatalf("API calls: %v", k.calls)
	}
	var b strings.Builder
	writeScalingIn(&b, r, i18n.RU)
	if b.Len() != 0 || strings.Contains(RenderText(r), "instances (") {
		t.Error("an instances line without the block")
	}
}

// Configuration check: contradictions are errors; former configurations work as before.
func TestScalingConfigValidation(t *testing.T) {
	base := "discovery: {static: [\"127.0.0.1:1\"]}\n"
	ok := []string{
		base,
		base + "expected_instances: 3\n",
		base + "scaling: {mode: fixed, count: 3}\n",
		base + "expected_instances: 3\nscaling: {mode: fixed, count: 3}\n",
		base + "scaling: {mode: per-node, min: 2, max: 5, node_selector: {node-role: edge}}\n",
	}
	for _, s := range ok {
		if _, err := ParseConfig([]byte(s)); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	bad := map[string]string{
		base + "expected_instances: 0\n":                                         "expected_instances",
		base + "expected_instances: 2\nscaling: {mode: fixed, count: 3}\n":       "contradicts scaling.count",
		base + "expected_instances: 3\nscaling: {mode: per-node}\n":              "contradicts scaling.mode per-node",
		base + "scaling: {mode: per-node, count: 2}\n":                           "count: only for fixed mode",
		base + "scaling: {mode: fixed}\n":                                        "count: required",
		base + "scaling: {mode: fixed, count: 2, node_selector: {a: b}}\n":       "node_selector: only",
		base + "scaling: {mode: per-node, min: 3, max: 2}\n":                     "max:",
		base + "scaling: {mode: fixed, count: 5, max: 4}\n":                      "is greater than max",
		base + "scaling: {mode: auto}\n":                                         "mode:",
		base + "scaling: {mode: per-node, change_interval: 1s}\n":                "change_interval",
		base + "scaling: {mode: per-node, kubernetes: {server: \"http://x\"}}\n": "kubernetes.server",
		base + "scaling: {mode: per-node, statefulset: egress}\naccounts: {cluster: c, instance_prefix: other, tls: {cert_file: a, key_file: b, ca_file: c}, servers: [{upstream: vpn-1, agent: \"https://a:1\"}]}\n": "must match",
		base + "scaling: {mode: per-node, bogus: 1}\n": "bogus",
	}
	for s, want := range bad {
		_, err := ParseConfig([]byte(s))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want an error with %q, got %v", s, want, err)
		}
	}
}

// The deploy/k8s example: the controller's permissions are exactly the needed
// ones (nothing more), the controller pod has a ServiceAccount and a token,
// the StatefulSet has no replicas.
func TestDeployRBACMinimal(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/k8s/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type rule struct {
		APIGroups     []string `yaml:"apiGroups"`
		Resources     []string `yaml:"resources"`
		ResourceNames []string `yaml:"resourceNames"`
		Verbs         []string `yaml:"verbs"`
	}
	got := map[string][]string{}
	var sa, automount string
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc struct {
			Kind     string                `yaml:"kind"`
			Metadata struct{ Name string } `yaml:"metadata"`
			Rules    []rule                `yaml:"rules"`
			Spec     struct {
				Template struct {
					Spec struct {
						ServiceAccountName string `yaml:"serviceAccountName"`
						Automount          *bool  `yaml:"automountServiceAccountToken"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); err != nil {
			break
		}
		for _, r := range doc.Rules {
			key := doc.Kind + " " + strings.Join(r.APIGroups, ",") + "/" + strings.Join(r.Resources, ",") + "@" + strings.Join(r.ResourceNames, ",")
			got[key] = append(got[key], r.Verbs...)
		}
		if doc.Kind == "Deployment" {
			sa = doc.Spec.Template.Spec.ServiceAccountName
			if a := doc.Spec.Template.Spec.Automount; a != nil {
				automount = fmt.Sprint(*a)
			}
		}
	}
	want := map[string][]string{
		"Role apps/statefulsets@watari":             {"list", "watch"},
		"Role apps/statefulsets/scale@watari":       {"get", "update"},
		"Role /pods@":                               {"list", "watch"},
		"Role /pods/eviction@":                      {"create"},
		"Role apps/daemonsets@watari-node":          {"list", "watch", "update", "delete"},
		"Role apps/daemonsets@":                     {"create"},
		"Role /configmaps@watari-controller-config": {"list", "watch"},
		"ClusterRole /nodes@":                       {"list", "watch"},
		// the marker the chart's admission policies recognize a controller by
		"Role watari.ifzenelse.space/egresses@": {"watari-controller"},
	}
	if len(got) != len(want) {
		t.Fatalf("rules: %v", got)
	}
	for k, v := range want {
		if !slices.Equal(got[k], v) {
			t.Errorf("%s: %v, want %v", k, got[k], v)
		}
	}
	if sa != "watari-controller" || automount != "true" {
		t.Errorf("controller pod: serviceAccountName %q, automountServiceAccountToken %q", sa, automount)
	}
	sts, err := os.ReadFile("../../deploy/k8s/statefulset.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Spec map[string]any `yaml:"spec"`
	}
	if err := yaml.Unmarshal(sts, &s); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Spec["replicas"]; ok {
		t.Error("statefulset.yaml has replicas: Flux would revert the number of instances")
	}
	if us, _ := s.Spec["updateStrategy"].(map[string]any); us["type"] != "OnDelete" {
		t.Errorf("updateStrategy: %v: the controller runs rollouts (OnDelete)", us)
	}
}

// An extra instance (ordinal >= replicas) on a lost node is not "stuck": the
// pod garbage collector removes it; an instance with ordinal < replicas on a
// lost node is stuck.
func TestPodsViewLostNode(t *testing.T) {
	now := time.Now()
	sts := kStatefulSet{}
	one := int32(1)
	sts.Spec.Replicas = &one
	pod := func(name string) kPod {
		p := kPod{Metadata: kMeta{Name: name, DeletionTimestamp: &now}}
		p.Spec.NodeName = "gone"
		p.Status.Phase = "Running"
		return p
	}
	in := scaleInput{now: now, sc: &Scaling{StatefulSet: "egress"}, pods: []kPod{pod("egress-0"), pod("egress-1")}}
	pods, _, stuck := podsView(in, &sts, []ScalingNode{{Name: "other", Present: true, Ready: true}})
	if !slices.Equal(stuck, []string{"egress-0"}) || pods[1].State != PodTerminating || !strings.Contains(pods[1].StatusMsg().String(), "extra") {
		t.Fatalf("stuck %v, pods %+v", stuck, pods)
	}
	if ru, en := pods[0].StatusMsg().In(i18n.RU), pods[0].StatusMsg().String(); ru == en || !strings.Contains(ru, "gone") {
		t.Fatalf("stuck status: en %q, ru %q", en, ru)
	}
}

func snapState[T any](r *reflector[T]) refState {
	if r == nil {
		return refState{}
	}
	_, st := r.snapshot()
	return st
}

// Scaling texts are Messages rendered in the reader's language: config
// errors, the plan relayed from the leader (codes survive JSON), the actions
// in memory and from the leader.
func TestScalingTextsBilingual(t *testing.T) {
	errs := (&Scaling{Mode: ScaleFixed, Min: 1, StatefulSet: "egress", DaemonSet: "egress-node"}).validate(0, false, nil)
	if len(errs) == 0 {
		t.Fatal("no errors for fixed without count")
	}
	if got, want := i18n.Text(i18n.RU, errs[0]), i18n.T(i18n.RU, "scaling.config.count_required"); got != want || errs[0].Error() == got {
		t.Fatalf("config error: en %q, ru %q, want ru %q", errs[0].Error(), got, want)
	}

	wait := i18n.M("scaling.config_wait.waiting", "peer", "b", "peer_desired", 2, "desired", 3,
		"elapsed", i18n.Age(30*time.Second), "wait", i18n.Age(2*time.Minute))
	reason := i18n.M("scaling.reason.up", "from", 2, "to", 3, "desired", i18n.M("scaling.desired.count", "setting", "scaling.count", "count", 3))
	var pl ScalingPlan
	pl.Reason, pl.ReasonCode, pl.ReasonParams = wireText(i18n.EN, reason)
	pl.ConfigWait, pl.ConfigWaitCode, pl.ConfigWaitParams = wireText(i18n.EN, wait)
	pl.BlockedText = "a text from an older leader"
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	var got ScalingPlan
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	ru := got.localized(i18n.RU)
	if ru.Reason != reason.In(i18n.RU) || ru.ConfigWait != wait.In(i18n.RU) || ru.Reason == pl.Reason {
		t.Fatalf("relayed plan: %q / %q", ru.Reason, ru.ConfigWait)
	}
	if ru.BlockedText != pl.BlockedText {
		t.Fatalf("a text without a code must stay as received: %q", ru.BlockedText)
	}

	a := newScalingAction(time.Now(), ScaleUp, 2, 3, reason, i18n.M("fleet.cause.switch_to", "mode", ScaleDaemonSet, "setting", "scaling.mode"), InitConfig, "c-0")
	a.setError(&apiError{Code: http.StatusForbidden, Reason: "Forbidden", Message: "denied"})
	if a.Reason != reason.String() || !strings.Contains(a.Error, "denied") {
		t.Fatalf("action in English: %+v", a)
	}
	local := a.localized(i18n.RU)
	if local.Reason != reason.In(i18n.RU) || local.Error != a.err.(i18n.Localizer).Localize(i18n.RU) || local.Error == a.Error {
		t.Fatalf("local action in Russian: %+v", local)
	}
	b, err = json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var relayed ScalingAction
	if err := json.Unmarshal(b, &relayed); err != nil {
		t.Fatal(err)
	}
	if r := relayed.localized(i18n.RU); r.Reason != local.Reason || r.Cause != local.Cause || r.Error != a.Error {
		t.Fatalf("relayed action in Russian: %+v", r)
	}
}

// An open watch is not a confirmation by itself: a connection that died
// silently looks open. Without an event, a bookmark or a regular reopening
// within stale_after the list is stale, and "the pod is certainly gone"
// (immediate slot deletion) is not concluded from it.
func TestOpenWatchWithoutConfirmationGoesStale(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	st := refState{synced: true, connected: true, lastGood: now}
	if !st.fresh(now.Add(90*time.Second), 90*time.Second) {
		t.Fatal("confirmed within stale_after, not fresh")
	}
	if st.fresh(now.Add(91*time.Second), 90*time.Second) {
		t.Fatal("an open watch without any confirmation for longer than stale_after counts as fresh")
	}
	for stale, want := range map[time.Duration]time.Duration{90 * time.Second: 45 * time.Second, 10 * time.Second: 5 * time.Second,
		30 * time.Second: 15 * time.Second, 10 * time.Minute: time.Minute} {
		if got := watchLife(stale); got != want || 2*got > max(stale, 10*time.Second) {
			t.Errorf("watchLife(%v) = %v, want %v", stale, got, want)
		}
	}

	e := newScaleEnv(t, 2, "  mode: fixed\n  count: 2\n", []string{"n1", "n2"})
	e.kube.reconcile()
	e.step(t)
	if e.tc.scale.sts.watchFor != 45*time.Second {
		t.Fatalf("watch timeout for stale_after 90s: %v", e.tc.scale.sts.watchFor)
	}
	// egress-2 is outside the desired set and has no pod: gone as planned.
	if !e.tc.scale.plannedGone("egress-2") {
		t.Fatal("with fresh lists egress-2 is gone as planned")
	}
	// The watches stay open, nothing arrives (as on a dead connection). The
	// pod list starts after the StatefulSet's, so its watch may not be open
	// yet when the step returns: wait for that (it failed so once in a
	// -count=5 run), then let the time pass.
	waitUntil(t, "the watches are open", func() bool {
		s := e.tc.scale
		s.mu.Lock()
		defer s.mu.Unlock()
		return snapState(s.sts).connected && snapState(s.pods).connected
	})
	e.tc.clk.Add(2 * time.Minute)
	if e.tc.scale.plannedGone("egress-2") {
		t.Fatal("immediate slot deletion decided from a watch that confirmed nothing for 2m")
	}
	if api := e.tc.Report().Scaling.API; api.Pods.Fresh || api.StatefulSet.Fresh || !api.Pods.Watching {
		t.Fatalf("lists: %+v", api)
	}
	// An event confirms the list again.
	e.kube.updatePod("egress-1", func(p *kPod) { p.Metadata.Labels["x"] = "1" })
	waitUntil(t, "pods confirmed by an event", func() bool {
		_, st := e.tc.scale.pods.snapshot()
		return st.fresh(e.tc.clk.Now(), 90*time.Second)
	})
}

// The API client could not be created at start (the CA file is not there
// yet): the scaler tries again with a growing pause, not only after a
// change of the settings.
func TestScalingClientRetried(t *testing.T) {
	e := newScaleEnv(t, 2, "  mode: fixed\n  count: 2\n", []string{"n1", "n2"})
	e.kube.reconcile()
	ca := e.kube.CAFile
	hidden := ca + ".hidden"
	if err := os.Rename(ca, hidden); err != nil {
		t.Fatal(err)
	}
	s := e.tc.scale
	s.step(t.Context())
	if r := e.tc.Report(); r.Scaling.API.Error == "" || r.Scaling.API.OK {
		t.Fatalf("api: %+v", r.Scaling.API)
	}
	if err := os.Rename(hidden, ca); err != nil {
		t.Fatal(err)
	}
	s.step(t.Context()) // the pause has not passed
	s.mu.Lock()
	early := s.kc != nil
	s.mu.Unlock()
	if early {
		t.Fatal("retried without a pause")
	}
	e.tc.clk.Add(kubeClientRetryMin)
	s.step(t.Context())
	s.mu.Lock()
	ok := s.kc != nil && s.kcErr == nil
	s.mu.Unlock()
	if !ok {
		t.Fatal("the API client was not created again after the CA file appeared")
	}
	r := e.step(t)
	if !r.Scaling.API.OK || r.Scaling.API.Error != "" {
		t.Fatalf("api after the retry: %+v", r.Scaling.API)
	}
}
