package controller

import (
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Node eligibility for an instance (the nodes view of every mode, the
// capacity in fixed): an instance can run on it. The same rules as the scheduler's for the pod template,
// except resources: Ready, not cordoned, no NoSchedule/NoExecute taint the
// template does not tolerate, labels match scaling.node_selector, and the
// template's nodeSelector and required nodeAffinity.

// System taints that repeat a reason already named (NotReady, cordon).
var conditionTaints = map[string]string{
	"node.kubernetes.io/not-ready":     "notready",
	"node.kubernetes.io/unreachable":   "notready",
	"node.kubernetes.io/unschedulable": "cordon",
}

// Kinds of reasons a node is not eligible: temporary (maintenance, NotReady)
// and permanent (labels, a taint the template does not tolerate, the
// control-plane role, nodeAffinity).
const (
	reasonDeleting = "deleting"
	reasonNotReady = "not_ready"
	reasonCordon   = "cordon"
	reasonMaint    = "maintenance_taint" // a maintenance taint (by key or value name)
	reasonTaint    = "taint"
	// reasonControlPlane is the standard taint of a control-plane node: the
	// node's role, permanent, never maintenance (whenever it appeared).
	reasonControlPlane = "control_plane"
	reasonSelector     = "selector"
	reasonAffinity     = "affinity"
)

type nodeReason struct {
	kind string
	text i18n.Message
}

// maintTaintRe matches a taint set for the time of maintenance (rather than
// a node role).
var maintTaintRe = regexp.MustCompile(`(?i)maint|drain|upgrade|reboot|cordon`)

// controlPlaneTaints are the standard taints of the control-plane role
// (master is the name before Kubernetes 1.24).
var controlPlaneTaints = map[string]bool{
	"node-role.kubernetes.io/control-plane": true,
	"node-role.kubernetes.io/master":        true,
}

// nodeEligibility tells whether a node is eligible and why not.
func nodeEligibility(n *kNode, tmpl kPodSpecLite, selector map[string]string) (bool, []i18n.Message) {
	rs := nodeReasons(n, tmpl, selector)
	out := make([]i18n.Message, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.text)
	}
	return len(rs) == 0, out
}

// nodeReasons returns why a node is not eligible, with the kind of each
// reason.
func nodeReasons(n *kNode, tmpl kPodSpecLite, selector map[string]string) []nodeReason {
	var reasons []nodeReason
	add := func(kind string, text i18n.Message) { reasons = append(reasons, nodeReason{kind, text}) }
	notReady, cordon := false, false
	if n.Metadata.DeletionTimestamp != nil {
		add(reasonDeleting, i18n.M("scaling.node.deleting"))
	}
	ready := ""
	for _, c := range n.Status.Conditions {
		if c.Type == "Ready" {
			ready = c.Status
		}
	}
	if ready != "True" {
		notReady = true
		st := "Unknown"
		if ready == "False" {
			st = "False"
		}
		add(reasonNotReady, i18n.M("scaling.node.not_ready", "status", st))
	}
	if n.Spec.Unschedulable {
		cordon = true
		add(reasonCordon, i18n.M("scaling.node.cordon"))
	}
	for _, t := range n.Spec.Taints {
		if t.Effect != "NoSchedule" && t.Effect != "NoExecute" {
			continue
		}
		if why, ok := conditionTaints[t.Key]; ok && (why == "notready" && notReady || why == "cordon" && cordon) {
			continue
		}
		if slices.ContainsFunc(tmpl.Tolerations, func(tl kToleration) bool { return tolerates(tl, t) }) {
			continue
		}
		if controlPlaneTaints[t.Key] {
			add(reasonControlPlane, i18n.M("scaling.node.control_plane", "taint", taintString(t)))
			continue
		}
		kind := reasonTaint
		if maintTaintRe.MatchString(t.Key) || maintTaintRe.MatchString(t.Value) {
			kind = reasonMaint
		}
		add(kind, i18n.M("scaling.node.taint", "taint", taintString(t)))
	}
	for _, k := range sortedKeysOf(selector) {
		if v, ok := n.Metadata.Labels[k]; !ok || v != selector[k] {
			add(reasonSelector, i18n.M("scaling.node.label_selector", "key", k, "value", selector[k]))
		}
	}
	for _, k := range sortedKeysOf(tmpl.NodeSelector) {
		if v, ok := n.Metadata.Labels[k]; !ok || v != tmpl.NodeSelector[k] {
			add(reasonSelector, i18n.M("scaling.node.label_pod", "key", k, "value", tmpl.NodeSelector[k]))
		}
	}
	if a := tmpl.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.Required != nil {
		terms := a.NodeAffinity.Required.NodeSelectorTerms
		if !slices.ContainsFunc(terms, func(t kNodeSelectorTerm) bool { return termMatches(t, n) }) {
			add(reasonAffinity, i18n.M("scaling.node.affinity"))
		}
	}
	return reasons
}

// classify, by the reasons: whether the node is under maintenance (cordon or
// a maintenance taint, while otherwise eligible) and whether it can take an
// instance once maintenance and NotReady are over (capacity in fixed mode).
// closed: the node is handled as under maintenance only because of a taint
// without maintenance markers; people are told "closed by a taint", since
// nothing says it is maintenance.
func classify(rs []nodeReason, wasEligible bool) (maint, capable, closed bool) {
	capable = true
	permanentTaint := false
	marked := false
	for _, r := range rs {
		switch r.kind {
		case reasonCordon, reasonMaint:
			maint, marked = true, true
		case reasonNotReady:
		case reasonTaint:
			permanentTaint = true
		default:
			capable = false
		}
	}
	// A taint without maintenance markers on a node that was eligible as far
	// as the controller remembers is handled as maintenance too (the node was
	// taken out); otherwise the node is simply not for instances. The
	// control-plane taint is not among them: it is the node's role.
	if permanentTaint {
		if wasEligible && capable {
			maint = true
		} else {
			capable = false
		}
	}
	maint = maint && capable
	return maint, capable, maint && !marked
}

func taintString(t kTaint) string {
	s := t.Key
	if t.Value != "" {
		s += "=" + t.Value
	}
	return s + ":" + t.Effect
}

// tolerates tells whether a toleration tolerates a taint (Kubernetes rules).
func tolerates(tl kToleration, t kTaint) bool {
	if tl.Effect != "" && tl.Effect != t.Effect {
		return false
	}
	if tl.Key == "" {
		return tl.Operator == "Exists" // an empty key with Exists tolerates everything
	}
	if tl.Key != t.Key {
		return false
	}
	switch tl.Operator {
	case "Exists":
		return true
	case "", "Equal":
		return tl.Value == t.Value
	}
	return false
}

// termMatches: all requirements of a nodeSelectorTerms term are met (an
// empty term matches nothing).
func termMatches(t kNodeSelectorTerm, n *kNode) bool {
	if len(t.MatchExpressions) == 0 && len(t.MatchFields) == 0 {
		return false
	}
	for _, r := range t.MatchExpressions {
		v, ok := n.Metadata.Labels[r.Key]
		if !requirementMatches(r, v, ok) {
			return false
		}
	}
	for _, r := range t.MatchFields {
		if r.Key != "metadata.name" || !requirementMatches(r, n.Metadata.Name, true) {
			return false
		}
	}
	return true
}

func requirementMatches(r kNodeSelectorRequirement, v string, has bool) bool {
	switch r.Operator {
	case "In":
		return has && slices.Contains(r.Values, v)
	case "NotIn":
		return !has || !slices.Contains(r.Values, v)
	case "Exists":
		return has
	case "DoesNotExist":
		return !has
	case "Gt", "Lt":
		if !has || len(r.Values) != 1 {
			return false
		}
		a, err1 := strconv.ParseInt(v, 10, 64)
		b, err2 := strconv.ParseInt(r.Values[0], 10, 64)
		if err1 != nil || err2 != nil {
			return false
		}
		if r.Operator == "Gt" {
			return a > b
		}
		return a < b
	}
	return false
}

// nodeTrack is the grace period of node eligibility: a change counts only
// if it lasts scaling.node_grace (a short NotReady causes no reshuffling).
type nodeTrack struct {
	effective bool           // eligibility taken into account
	raw       bool           // by the current data
	rawSince  time.Time      // since when raw != effective
	reasons   []i18n.Message // why not eligible, by the current data
	present   bool           // the node is in the API list
	gone      time.Time      // when it disappeared from the list
	// ever: the node was eligible at least once as far as the controller
	// remembers (a taint appearing on such a node is maintenance, not "the
	// node is not for instances").
	ever    bool
	maint   bool // under maintenance: cordon or a maintenance taint
	closed  bool // maint only because of a taint without maintenance markers
	capable bool // will take an instance once maintenance and NotReady are over (fixed capacity)
	ready   bool
}

// trackNodes updates the grace periods from a fresh node list. first is the
// first list after start: the state is accepted at once, without the grace
// period (otherwise a controller restart would look like "all nodes
// appeared").
func trackNodes(tracks map[string]*nodeTrack, nodes []kNode, tmpl kPodSpecLite, selector map[string]string,
	now time.Time, grace time.Duration, first bool) {
	seen := map[string]bool{}
	for i := range nodes {
		n := &nodes[i]
		name := n.Metadata.Name
		seen[name] = true
		rs := nodeReasons(n, tmpl, selector)
		ok := len(rs) == 0
		reasons := make([]i18n.Message, 0, len(rs))
		notReady := false
		for _, r := range rs {
			reasons = append(reasons, r.text)
			notReady = notReady || r.kind == reasonNotReady
		}
		tr, known := tracks[name]
		if !known {
			tr = &nodeTrack{effective: ok && first}
			tracks[name] = tr
		}
		tr.ever = tr.ever || ok
		tr.maint, tr.capable, tr.closed = classify(rs, tr.ever)
		tr.present, tr.gone, tr.reasons, tr.ready = true, time.Time{}, reasons, !notReady
		tr.step(ok, now, grace)
	}
	for name, tr := range tracks {
		if seen[name] {
			continue
		}
		if tr.present {
			tr.present, tr.gone = false, now
		}
		tr.reasons = []i18n.Message{i18n.M("scaling.node.absent")}
		tr.maint, tr.closed, tr.ready = false, false, false // capable stays as it was until the grace period ends: a lost node counts after node_grace
		tr.step(false, now, grace)
		if !tr.effective && now.Sub(tr.gone) >= grace {
			delete(tracks, name)
		}
	}
}

func (tr *nodeTrack) step(raw bool, now time.Time, grace time.Duration) {
	if raw != tr.raw || tr.rawSince.IsZero() {
		tr.raw, tr.rawSince = raw, now
	}
	if tr.raw != tr.effective && now.Sub(tr.rawSince) >= grace {
		tr.effective = tr.raw
	}
}

// changeAt is when the eligibility taken into account switches to the
// current one (nil: they already match).
func (tr *nodeTrack) changeAt(grace time.Duration) *time.Time {
	if tr.raw == tr.effective {
		return nil
	}
	t := tr.rawSince.Add(grace)
	return &t
}
