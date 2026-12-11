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

// A canary awaits promotion. A controller run from its own configuration
// file tells the person to edit that file; under the operator (the file is
// generated from an Egress object) the same texts name the annotation and the
// field of the object, in both languages, and never the configuration file,
// git or a CI job.
func TestPromotionWording(t *testing.T) {
	const ann = "watari.example.com/promote"
	defer func(old string) { PromoteAnnotation = old }(PromoteAnnotation)
	PromoteAnnotation = ann // the texts take the name from the code, not from the catalog

	const hint = "kubectl -n demo annotate egress demo " + ann + "={version} --overwrite"
	operator := func(promote, source string) string {
		return fixed3 + "  setting_names: egress\nrollout: {promote: " + promote + ", promote_source: " + source + ", promote_hint: '" + hint + "'}\n"
	}
	// ruTail is the instruction of a Russian "awaiting promotion" text: what
	// follows the changing "healthy for".
	ruTail := func(m i18n.Message) string {
		_, tail, _ := strings.Cut(m.In(i18n.RU), "\x00")
		return tail
	}
	// phase checks the "awaiting promotion" text around "healthy for".
	phase := func(r Report, prefix, suffix string) {
		t.Helper()
		ro := r.Rollout
		if ro.Phase != RolloutWaiting || !strings.HasPrefix(ro.PhaseText, prefix) || !strings.HasSuffix(ro.PhaseText, suffix) || suffix == "" {
			t.Errorf("phase %s:\n got  %s\n want %s…%s", ro.Phase, ro.PhaseText, prefix, suffix)
		}
		if w := hasIssue(r, IssueRolloutWaiting); w == nil || ro.PromoteHint == "" || !strings.HasSuffix(w.Text, ro.PromoteHint) {
			t.Errorf("the rollout_waiting note does not carry the hint %q: %+v", ro.PromoteHint, w)
		}
	}
	// leaks: no text names what the person under the operator does not have.
	leaks := func(r Report) {
		t.Helper()
		ro := r.Rollout
		texts := []string{ro.PhaseText, ro.PromoteText, ro.PromotedBy, ro.PromoteHint, ro.CanaryRule, ro.BlockedText}
		for _, i := range r.Issues {
			texts = append(texts, i.Text)
		}
		for _, c := range r.Planned.Changes {
			texts = append(texts, c.Text, c.Cause)
		}
		for _, h := range ro.History {
			texts = append(texts, h.Text, h.PromotedBy)
		}
		ruConfig := ruTail(i18n.M("rollout.phase.waiting", "version", "", "canary", "", "for", "\x00", "promote", "\x00"))
		_, ruConfig, _ = strings.Cut(ruConfig, "\x00") // "in the controller configuration", in Russian
		for _, s := range texts {
			for _, bad := range []string{" rollout.promote", "(rollout.promote", "rollout.canary", "rollout.min_available", "controller configuration", "git", "CI", ruConfig} {
				if bad != "" && strings.Contains(s, bad) {
					t.Errorf("%q in a text for the person who edits the Egress object: %s", bad, s)
				}
			}
		}
	}

	// Standalone: the configuration file.
	e := newRolloutEnv(t, "")
	e.setVersion("v2", fixAntiAffinity)
	e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	r := e.step()
	phase(r, "rollout v2: canary egress-2 healthy for ", `, awaiting promotion — rollout.promote: "v2" in the controller configuration`)
	if r.Rollout.PromoteText != "after the canary — wait for promotion (rollout.promote: <version> in git)" ||
		!strings.Contains(r.Rollout.PromoteHint, `rollout.promote: "v2" in the controller configuration`) {
		t.Errorf("standalone gate and hint: %q / %q", r.Rollout.PromoteText, r.Rollout.PromoteHint)
	}
	ru := e.tc.ReportIn(i18n.RU)
	phase(ru, "", ruTail(i18n.M("rollout.phase.waiting", "version", "", "canary", "", "for", "\x00", "promote", `"v2"`)))
	if s := r.Rollout.PhaseText + ru.Rollout.PhaseText; strings.Contains(s, "CI") || !strings.Contains(ru.Rollout.PhaseText, `rollout.promote: "v2"`) {
		t.Errorf("standalone texts: %s", s)
	}

	// Under the operator, nothing promoted yet (spec.rollout.promote: manual,
	// no annotation): the annotation or the field.
	e.reload(operator("manual", "spec"))
	r = e.step()
	phase(r, "rollout v2: canary egress-2 healthy for ",
		", awaiting promotion: annotate the Egress object with "+ann+`=v2 (or set spec.rollout.promote: "v2")`)
	if want := "after the canary — wait for promotion (annotation " + ann + "=<version> on the Egress object, or spec.rollout.promote)"; r.Rollout.PromoteText != want {
		t.Errorf("gate:\n got  %s\n want %s", r.Rollout.PromoteText, want)
	}
	if want := "kubectl -n demo annotate egress demo " + ann + "=v2 --overwrite"; r.Rollout.PromoteHint != want {
		t.Errorf("hint:\n got  %s\n want %s", r.Rollout.PromoteHint, want)
	}
	leaks(r)
	ru = e.tc.ReportIn(i18n.RU)
	tail := ruTail(i18n.M("rollout.phase.waiting_egress", "version", "", "canary", "", "for", "\x00", "annotation", ann, "tag", "v2", "promote", `"v2"`))
	if !strings.Contains(tail, ann+"=v2") || !strings.Contains(tail, `spec.rollout.promote: "v2"`) {
		t.Fatalf("ru catalog text: %s", tail)
	}
	phase(ru, "", tail)
	if !strings.Contains(ru.Rollout.PromoteText, ann+"=<") || !strings.Contains(ru.Rollout.PromoteText, "spec.rollout.promote") {
		t.Errorf("ru gate: %s", ru.Rollout.PromoteText)
	}
	leaks(ru)

	// The annotation is set to another version: it overrides the field, so
	// only the annotation is named.
	e.reload(operator("v9.9.9", "annotation"))
	r = e.step()
	phase(r, "rollout v2: canary egress-2 healthy for ",
		", awaiting promotion: set the annotation "+ann+"=v2 on the Egress object (it is v9.9.9 now and overrides spec.rollout.promote)")
	leaks(r)
	ru = e.tc.ReportIn(i18n.RU)
	tail = ruTail(i18n.M("rollout.phase.waiting_egress_annotation", "version", "", "canary", "", "for", "\x00", "annotation", ann, "tag", "v2", "current", "v9.9.9"))
	if !strings.Contains(tail, ann+"=v2") || !strings.Contains(tail, "v9.9.9") {
		t.Fatalf("ru catalog text: %s", tail)
	}
	phase(ru, "", tail)
	leaks(ru)

	// Promoted by the annotation: the report and the history say so.
	e.reload(operator("v2", "annotation"))
	r = e.run(60, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	const by = "promoted on the Egress object: annotation " + ann + "=v2"
	if len(r.Rollout.History) == 0 || r.Rollout.History[0].PromotedBy != by {
		t.Fatalf("promoted by: %+v", r.Rollout.History)
	}
	leaks(r)
	ru = e.tc.ReportIn(i18n.RU)
	want := i18n.T(i18n.RU, "rollout.promoted_by.egress", "source", i18n.M("rollout.promote_source.annotation", "annotation", ann, "value", "v2"))
	if got := ru.Rollout.History[0].PromotedBy; got != want || !strings.HasSuffix(got, ann+"=v2") || !strings.Contains(got, "Egress") {
		t.Errorf("ru promoted by:\n got  %s\n want %s", got, want)
	}
	leaks(ru)
}

// How the gate was passed, for every gate and every place it is set in.
func TestPromotedByWording(t *testing.T) {
	ann := PromoteAnnotation
	if !strings.HasSuffix(ann, "/promote") || strings.HasPrefix(ann, "/") {
		t.Fatalf("promote annotation: %q", ann)
	}
	for _, tt := range []struct {
		promote, source, en string
	}{
		{"v1.5.0", "", "promoted in git: rollout.promote: v1.5.0"},
		{"auto", "", "automatically (rollout.promote: auto)"},
		{"v1.5.0", PromoteSourceSpec, "promoted on the Egress object: spec.rollout.promote: v1.5.0"},
		{"v1.5.0", PromoteSourceAnnotation, "promoted on the Egress object: annotation " + ann + "=v1.5.0"},
		{"auto", PromoteSourceSpec, "automatically (spec.rollout.promote: auto)"},
		{"auto", PromoteSourceAnnotation, "automatically (annotation " + ann + "=auto)"},
	} {
		rc := Rollout{Promote: tt.promote, PromoteSource: tt.source}
		if got := rc.promotedBy().In(i18n.EN); got != tt.en {
			t.Errorf("%s from %q: %q, want %q", tt.promote, tt.source, got, tt.en)
		}
		ru := rc.promotedBy().In(i18n.RU)
		var place string
		switch tt.source {
		case "":
			place = "rollout.promote: " + tt.promote
		case PromoteSourceSpec:
			place = "spec.rollout.promote: " + tt.promote
		case PromoteSourceAnnotation:
			place = ann + "=" + tt.promote
		}
		if !strings.Contains(ru, place) || strings.Contains(ru, "git") != (tt.source == "" && tt.promote != "auto") {
			t.Errorf("ru %s from %q: %q", tt.promote, tt.source, ru)
		}
	}
	const base = "listen: ':8081'\nupstreams: [{name: vpn-1}]\ndiscovery: {static: ['127.0.0.1:1']}\nscaling: {mode: fixed, count: 3}\n"
	if _, err := ParseConfig([]byte(base + "rollout: {promote_source: git}\n")); err == nil || !strings.Contains(err.Error(), "promote_source") {
		t.Errorf("an unknown promote_source must be rejected: %v", err)
	}
	if cfg, err := ParseConfig([]byte(base + "rollout: {promote_source: annotation}\n")); err != nil || cfg.Rollout.PromoteSource != PromoteSourceAnnotation {
		t.Errorf("promote_source: annotation: %v", err)
	}
}
