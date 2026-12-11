package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

const cpTaint = "node-role.kubernetes.io/control-plane"

func nodeOf(r Report, name string) ScalingNode {
	for _, n := range r.Scaling.Nodes {
		if n.Name == name {
			return n
		}
	}
	return ScalingNode{}
}

// Four instances requested, three worker nodes and a control-plane node
// whose taint the template does not tolerate. The warning names the setting
// as the person who changes it knows it (the field of the Egress object
// under the operator, the key of the configuration file otherwise) and says
// which node does not count and why; the control-plane node is a node "not
// for instances", never one "under maintenance", even if the controller saw
// it without the taint before.
func TestCapacityWordingControlPlane(t *testing.T) {
	const fixed = "  mode: fixed\n  count: %s\n  manage: true\n"
	set := func(count, names string) string {
		return strings.Replace(fixed, "%s", count, 1) + names
	}
	// The control-plane node is eligible at first: the controller remembers it so.
	e := newPlannedEnv(t, 3, set("3", ""), "node-a", "node-b", "node-c", "cp-1")
	if r := e.step(); !nodeOf(r, "cp-1").Eligible {
		t.Fatalf("cp-1 before the taint: %+v", nodeOf(r, "cp-1"))
	}
	e.kube.updateNode("cp-1", func(n *kNode) { n.Spec.Taints = []kTaint{{Key: cpTaint, Effect: "NoSchedule"}} })
	e.step()
	e.tc.clk.Add(3 * time.Minute) // node_grace
	e.scaling(set("4", ""))
	r := e.step()

	s := r.Scaling
	if s.Desired == nil || *s.Desired != 3 || *s.Requested != 4 || *s.Capacity != 3 || r.Verdict != VerdictOK || len(e.kube.scalePuts()) != 0 {
		t.Fatalf("capacity: desired %v requested %v capacity %v, verdict %s, PUT %v", s.Desired, s.Requested, s.Capacity, r.Verdict, e.kube.scalePuts())
	}
	if n := nodeOf(r, "cp-1"); n.State != NodeIneligible || n.Capable || len(s.MaintenanceNodes) != 0 ||
		!slices.Equal(n.Reasons, []string{"control-plane node (taint " + cpTaint + ":NoSchedule, not tolerated by the pod template)"}) {
		t.Fatalf("cp-1: %+v, maintenance nodes %v", n, s.MaintenanceNodes)
	}
	if nm := hasIssue(r, IssueNodeMaintenance); nm != nil {
		t.Fatalf("a control-plane node is not under maintenance: %+v", nm)
	}

	const enFile = "scaling: requested 4, fits 3: 3 suitable nodes (node-a, node-b, node-c); reduce scaling.count to 3 or add a worker node. " +
		"Not counted: cp-1 — control-plane node (taint " + cpTaint + ":NoSchedule, not tolerated by the pod template)"
	if w := hasIssue(r, IssueScalingCapacity); w == nil || w.Severity != SeverityWarning || w.Text != enFile {
		t.Fatalf("standalone:\n got  %+v\n want %s", w, enFile)
	}

	// Under the operator the person edits the Egress object.
	e.scaling(set("4", "  setting_names: egress\n"))
	r = e.step()
	enEgress := strings.Replace(enFile, "scaling.count", "spec.copies.count", 1)
	if w := hasIssue(r, IssueScalingCapacity); w == nil || w.Text != enEgress {
		t.Fatalf("operator:\n got  %+v\n want %s", w, enEgress)
	}
	if got := r.Scaling.DesiredText; strings.Contains(got, "scaling.") {
		t.Errorf("desired_text names a configuration key: %q", got)
	}
	ru := e.tc.ReportIn(i18n.RU)
	w := hasIssue(ru, IssueScalingCapacity)
	if w == nil || !strings.Contains(w.Text, "spec.copies.count") || strings.Contains(w.Text, "scaling.count") ||
		!strings.Contains(w.Text, i18n.T(i18n.RU, "scaling.node.control_plane", "taint", cpTaint+":NoSchedule")) ||
		strings.Contains(w.Text, i18n.T(i18n.RU, "scaling.node.state.maintenance")) {
		t.Fatalf("ru: %+v", w)
	}
	if hasIssue(ru, IssueNodeMaintenance) != nil {
		t.Fatalf("ru: a maintenance note for the control-plane node")
	}
}

// The names of the settings in texts for people follow scaling.setting_names.
func TestSettingNames(t *testing.T) {
	file, egress := &Scaling{Mode: ScaleFixed, Count: 3}, &Scaling{Mode: ScaleFixed, Count: 3, SettingNames: SettingNamesEgress}
	for key, want := range map[string]string{
		"count": "spec.copies.count", "min": "spec.copies.min", "mode": "spec.copies.mode", "manage": "spec.copies.manage",
		"respect_capacity": "spec.copies.respectCapacity", "node_selector": "spec.copies.nodeSelector",
		"max": "scaling.max", // not in the Egress object
	} {
		if got := egress.setting(key); got != want {
			t.Errorf("egress %s: %q, want %q", key, got, want)
		}
		if got := file.setting(key); got != "scaling."+key {
			t.Errorf("file %s: %q", key, got)
		}
	}
	if got := (*Scaling)(nil).setting("count"); got != "scaling.count" {
		t.Errorf("no block: %q", got)
	}
	in := scaleInput{sc: egress}
	p := scalePlan{Action: ScaleUp}
	if m, _ := causeOf(in, &p); m.In(i18n.EN) != "spec.copies.count setting: 3 (Egress object)" {
		t.Errorf("cause under the operator: %q", m.In(i18n.EN))
	}
	in.sc = file
	if m, _ := causeOf(in, &p); m.In(i18n.EN) != "scaling.count setting: 3 (controller configuration)" {
		t.Errorf("cause from a file: %q", m.In(i18n.EN))
	}
	const base = "listen: ':8081'\nupstreams: [{name: vpn-1}]\ndiscovery: {static: ['http://127.0.0.1:1']}\n"
	if _, err := ParseConfig([]byte(base + "scaling: {mode: fixed, count: 3, setting_names: crd}\n")); err == nil ||
		!strings.Contains(err.Error(), "setting_names") {
		t.Errorf("an unknown setting_names must be rejected: %v", err)
	}
}

// Which taint means what: the control-plane taint is the node's role
// whenever it appeared; a maintenance taint is maintenance; any other taint
// on a node that used to be eligible is handled as maintenance, but people
// are told the node is closed by a taint.
func TestClassifyTaints(t *testing.T) {
	node := func(taints ...kTaint) *kNode {
		n := &kNode{Metadata: kMeta{Name: "n1"}}
		n.Status.Conditions = []kCondition{{Type: "Ready", Status: "True"}}
		n.Spec.Taints = taints
		return n
	}
	for _, tt := range []struct {
		name                   string
		taint                  kTaint
		ever                   bool
		maint, capable, closed bool
	}{
		{"control-plane", kTaint{Key: cpTaint, Effect: "NoSchedule"}, false, false, false, false},
		{"control-plane, was eligible", kTaint{Key: cpTaint, Effect: "NoSchedule"}, true, false, false, false},
		{"master (legacy), was eligible", kTaint{Key: "node-role.kubernetes.io/master", Effect: "NoSchedule"}, true, false, false, false},
		{"maintenance taint", kTaint{Key: "example.com/maintenance", Effect: "NoSchedule"}, false, true, true, false},
		{"custom taint, was eligible", kTaint{Key: "example.com/dedicated", Value: "db", Effect: "NoSchedule"}, true, true, true, true},
		{"custom taint, never eligible", kTaint{Key: "example.com/dedicated", Value: "db", Effect: "NoSchedule"}, false, false, false, false},
	} {
		maint, capable, closed := classify(nodeReasons(node(tt.taint), kPodSpecLite{}, nil), tt.ever)
		if maint != tt.maint || capable != tt.capable || closed != tt.closed {
			t.Errorf("%s: maint %v capable %v closed %v, want %v %v %v", tt.name, maint, capable, closed, tt.maint, tt.capable, tt.closed)
		}
	}
	// Cordon is maintenance, with or without a custom taint beside it.
	n := node(kTaint{Key: "example.com/dedicated", Effect: "NoSchedule"})
	n.Spec.Unschedulable = true
	if maint, capable, closed := classify(nodeReasons(n, kPodSpecLite{}, nil), true); !maint || !capable || closed {
		t.Errorf("cordon with a custom taint: maint %v capable %v closed %v", maint, capable, closed)
	}
	// A template that tolerates the control-plane taint may run there.
	tmpl := kPodSpecLite{Tolerations: []kToleration{{Key: cpTaint, Operator: "Exists"}}}
	if ok, why := nodeEligibility(node(kTaint{Key: cpTaint, Effect: "NoSchedule"}), tmpl, nil); !ok {
		t.Errorf("tolerated control-plane taint: %v", why)
	}
}

// A custom taint on a node that was eligible: the instance stays (the node
// is handled as under maintenance), and the note says "closed", not
// "maintenance".
func TestClosedByTaintNote(t *testing.T) {
	e := newPlannedEnv(t, 3, "  mode: fixed\n  count: 3\n  manage: true\n", "node-a", "node-b", "node-c")
	e.step()
	e.kube.updateNode("node-c", func(n *kNode) {
		n.Spec.Taints = []kTaint{{Key: "example.com/dedicated", Value: "db", Effect: "NoSchedule"}}
	})
	r := e.step()
	nm := hasIssue(r, IssueNodeMaintenance)
	if nm == nil || !strings.HasPrefix(nm.Text, "node node-c is closed for new instances (taint example.com/dedicated=db:NoSchedule (not tolerated by the pod template))") ||
		strings.Contains(nm.Text, "maintenance") {
		t.Fatalf("note: %+v", nm)
	}
	if n := nodeOf(r, "node-c"); n.State != NodeMaintenance || !n.Capable || !strings.HasPrefix(n.StatusText, "closed by a taint") {
		t.Fatalf("node: %+v", n)
	}
	if r.Verdict != VerdictOK || len(e.kube.scalePuts()) != 0 {
		t.Fatalf("the instance must stay: %s, PUT %v", r.Verdict, e.kube.scalePuts())
	}
	// Cordon reads as maintenance, as before.
	e.kube.updateNode("node-c", func(n *kNode) { n.Spec.Taints = nil; n.Spec.Unschedulable = true })
	r = e.step()
	if nm := hasIssue(r, IssueNodeMaintenance); nm == nil || !strings.HasPrefix(nm.Text, "node node-c is under maintenance (cordon (unschedulable))") {
		t.Fatalf("cordon note: %+v", nm)
	}
}
