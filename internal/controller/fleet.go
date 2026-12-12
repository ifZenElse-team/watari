package controller

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Two sets of instances: StatefulSet (fixed, per-node) and DaemonSet
// (daemonset). A mode switch (docs/reference.md, "Switching modes") happens
// without an egress outage, with one edit of scaling.mode, both ways:
//
//	fixed -> daemonset: create the DaemonSet (instances on all eligible
//	  nodes, next to the StatefulSet instances); once all DaemonSet instances
//	  are ready and all their tunnels and connections are healthy, scale the
//	  StatefulSet down one at a time to zero;
//	daemonset -> fixed: scale the StatefulSet up to count; once all its
//	  instances are healthy, exclude nodes from the DaemonSet one at a time
//	  (matchFields NotIn), then delete the empty DaemonSet.
//
// The transition's state is not stored: every evaluation sees which
// instances exist and which are healthy and takes the next step; a
// controller restart or a change of leader continues from the same place,
// and editing the mode back reverses the transition.

// Sets of instances (scaling.pods[].set).
const (
	SetStatefulSet = "statefulset"
	SetDaemonSet   = "daemonset"
)

// More blocked_by codes.
const (
	BlockSwitchWait       = "switch_wait"       // mode switch: waiting for the new instances to be healthy
	BlockDaemonSetForeign = "daemonset_foreign" // a DaemonSet with this name was not created by the controller: not touched
	BlockModeSwitch       = "mode_switch"       // a mode switch is in progress: the rollout waits
	BlockDaemonSetError   = "daemonset_error"   // the DaemonSet cannot be derived from the template (no containers...)
)

// BlockAffinity: the StatefulSet template's anti-affinity selects the
// DaemonSet pods: the transition is impossible.
const BlockAffinity = "affinity_conflict"

// antiAffinityConflict: the required podAntiAffinity of the StatefulSet
// template also selects the DaemonSet pods (they have the same labels plus
// the set label): then during the transition instances of the two sets
// cannot share a node (the scheduler checks anti-affinity of running pods
// too). The zero Message: no conflict.
func antiAffinityConflict(sts *kStatefulSet) i18n.Message {
	a := sts.Spec.Template.Spec.Affinity
	if a == nil || a.PodAntiAffinity == nil {
		return i18n.Message{}
	}
	labels := map[string]string{LabelCopies: CopiesDaemonSet}
	for k, v := range sts.Spec.Template.Metadata.Labels {
		labels[k] = v
	}
	for _, t := range a.PodAntiAffinity.Required {
		if t.LabelSelector != nil && selectorMatches(*t.LabelSelector, labels) {
			return i18n.M("fleet.affinity_conflict", "label", LabelCopies)
		}
	}
	return i18n.Message{}
}

// DaemonSet actions.
const (
	DSCreate  = "create"
	DSUpdate  = "update"
	DSExclude = "exclude" // exclude a node (shrink by one instance)
	DSDelete  = "delete"
)

// dsView is the instances' DaemonSet by the API data.
type dsView struct {
	Known   bool        // the DaemonSet list was received (permission granted)
	Obj     *kDaemonSet // nil: none
	Ours    bool
	Foreign bool
	// Expected are the nodes where an instance should run (the desired
	// state: in daemonset all eligible nodes; when switching back, without
	// the excluded ones).
	Expected   []string
	NodesKnown bool
	Placement  map[string]dsPlacement
	Pods       map[string]*kPod // our pods by node (a running one wins over a terminating one)
	AllPods    []*kPod
	Copies     []ScalingPod
	BadNames   []string // nodes excluded because of their name
	Excluded   []string // excluded now (object annotation)
	Desired    dsDesired
	DesiredErr error
	Synced     bool // the object's spec matches the desired one
	Outdated   []string
}

// dsAction is what to do with the DaemonSet.
type dsAction struct {
	Kind        string // "" | create | update | exclude | delete
	Node        string // exclude: which node
	Reason      i18n.Message
	Blocked     string
	BlockedText i18n.Message
	desired     dsDesired
}

// block records why the action is not done; the first reason wins.
func (a *dsAction) block(code string, text i18n.Message) {
	if a.Blocked == "" {
		a.Blocked, a.BlockedText = code, text
	}
}

// switchPlan is the mode switch.
type switchPlan struct {
	Active   bool
	From, To string // statefulset | daemonset
	Text     i18n.Message
	NewReady int
	NewTotal int
	OldLeft  int
	NotReady []i18n.Message // "instance: why"
}

// buildDSView returns the DaemonSet, its pods and the nodes where an
// instance should run.
func buildDSView(in scaleInput, sts *kStatefulSet, p *scalePlan) dsView {
	sc := in.sc
	v := dsView{Known: in.dsOn && in.dsSt.synced, Pods: map[string]*kPod{}, Placement: map[string]dsPlacement{},
		Expected: []string{}, BadNames: []string{}, Excluded: []string{}, Copies: []ScalingPod{}, Outdated: []string{}}
	if len(in.dsList) == 1 {
		d := in.dsList[0]
		v.Obj = &d
		v.Ours = d.ours()
		v.Foreign = !v.Ours
		if v.Ours {
			v.Excluded = d.excluded()
		}
	}
	if v.Obj != nil && v.Ours {
		for i := range in.pods {
			pod := &in.pods[i]
			if !ownedBy(pod, "DaemonSet", v.Obj.Metadata.Name, v.Obj.Metadata.UID) {
				continue
			}
			v.AllPods = append(v.AllPods, pod)
			node := podNodeIntent(pod)
			if node == "" {
				continue
			}
			if cur, ok := v.Pods[node]; ok && cur.Metadata.DeletionTimestamp == nil {
				continue
			}
			v.Pods[node] = pod
		}
	}
	if sts == nil {
		return v
	}
	// Exclusions: in daemonset only the nodes with unusable names; when
	// switching back, what is already recorded in the object.
	excluded := v.Excluded
	toDS := sc.Mode == ScaleDaemonSet
	if toDS {
		excluded = nil
	}
	tmpl := sts.Spec.Template.Spec
	v.NodesKnown = in.nodesSt.synced
	if !toDS && (v.Obj == nil || !v.Ours) {
		return v // fixed without a DaemonSet: no DaemonSet instances, none expected
	}
	if v.NodesKnown {
		for i := range in.nodes {
			n := &in.nodes[i]
			pl := dsPlace(n, tmpl, sc.NodeSelector, excluded, sc.StatefulSet)
			name := n.Metadata.Name
			onlyName := len(pl.reasons) > 0 && !slices.ContainsFunc(pl.reasons, func(r nodeReason) bool { return r.kind != reasonName })
			if onlyName {
				v.BadNames = append(v.BadNames, name)
			}
			v.Placement[name] = pl
			if pl.place || pl.keep && v.Pods[name] != nil && v.Pods[name].Metadata.DeletionTimestamp == nil {
				v.Expected = append(v.Expected, name)
			}
		}
		slices.Sort(v.Expected)
		slices.Sort(v.BadNames)
	} else if v.Obj != nil && v.Ours {
		// Without the node list, by the pods (no list nodes permission, or
		// not received yet).
		for node, pod := range v.Pods {
			if pod.Metadata.DeletionTimestamp == nil {
				v.Expected = append(v.Expected, node)
			}
		}
		slices.Sort(v.Expected)
	}
	ex := excluded
	if toDS {
		ex = v.BadNames
	}
	v.Desired, v.DesiredErr = deriveOrErr(sc.DaemonSet, in, sts, ex)
	if v.Obj != nil && v.Ours && v.DesiredErr == nil {
		v.Synced = v.Obj.Metadata.Annotations[AnnSpecHash] == v.Desired.specHash
	}
	// DaemonSet instances for the report: the expected nodes and the nodes
	// with pods.
	names := slices.Clone(v.Expected)
	for node := range v.Pods {
		if !slices.Contains(names, node) {
			names = append(names, node)
		}
	}
	slices.Sort(names)
	nk := nodeKnowledge(p.Nodes)
	minReady := int(sts.Spec.MinReadySeconds)
	if v.Obj != nil {
		minReady = int(v.Obj.Spec.MinReadySeconds)
	}
	for _, node := range names {
		pod := v.Pods[node]
		expected := slices.Contains(v.Expected, node)
		var sp ScalingPod
		if pod == nil {
			sp = ScalingPod{Name: "", Instance: node, Node: node, State: PodMissing, status: i18n.M("fleet.pod.missing")}
			if v.Obj == nil {
				sp.status = i18n.M("fleet.pod.missing_no_ds")
			}
		} else {
			sp = podStateOf(in, pod, node, minReady, nk, p.Nodes, !expected)
			sp.Node = node
			sp.Revision = pod.Metadata.Annotations[AnnTemplateHash]
			sp.Version = versionOfHash(sp.Revision, v.Desired.sourceHash, p.TargetVersion)
			sp.OnTarget = v.Desired.sourceHash != "" && sp.Revision == v.Desired.sourceHash
			if !sp.OnTarget && pod.Metadata.DeletionTimestamp == nil {
				v.Outdated = append(v.Outdated, node)
			}
		}
		sp.Set, sp.Ordinal = SetDaemonSet, -1
		if !expected && pod != nil {
			sp.status = i18n.M("fleet.pod.leaving", "status", sp.status)
		}
		v.Copies = append(v.Copies, sp)
	}
	return v
}

func deriveOrErr(name string, in scaleInput, sts *kStatefulSet, excluded []string) (dsDesired, error) {
	return deriveDaemonSet(name, in.ns, sts, excluded, in.sc.NodeSelector)
}

func versionOfHash(h, target, targetVersion string) string {
	switch {
	case h == "":
		return ""
	case h == target && targetVersion != "":
		return targetVersion
	}
	return labelTemplate + h[:min(8, len(h))]
}

// expectedCount is how many DaemonSet instances are expected (for the
// verdict).
func (v dsView) expectedCount() int {
	if v.Obj == nil || !v.Ours {
		return 0
	}
	if v.NodesKnown {
		return len(v.Expected)
	}
	return int(v.Obj.Status.DesiredNumberScheduled)
}

// decideDaemonSetTarget: daemonset mode, the StatefulSet side: scale down one
// at a time to zero, but only when all DaemonSet instances are ready and
// healthy.
func decideDaemonSetTarget(p *scalePlan, in scaleInput, sts *kStatefulSet, podsFresh bool) {
	sc := in.sc
	p.From = p.Current
	if p.Current == 0 {
		p.Reason = i18n.M("fleet.reason.sts_empty", "daemonset", sc.DaemonSet)
		return
	}
	p.Action, p.To = ScaleDown, p.Current-1
	p.Reason = i18n.M("fleet.reason.sts_down", "from", p.Current, "to", p.To)
	p.Cause, p.Initiator = i18n.M("fleet.cause.switch_to", "mode", ScaleDaemonSet, "setting", sc.setting("mode")), InitConfig
	gen := sts.Metadata.Generation != 0 && sts.Status.ObservedGeneration < sts.Metadata.Generation
	extra := []string{}
	for _, pd := range p.Pods {
		if pd.Ordinal >= p.Current && pd.State != PodMissing {
			extra = append(extra, pd.Name)
		}
	}
	switch {
	case gen:
		p.block(BlockConverging, convergingGen(sts))
	case int(sts.Status.Replicas) != p.Current || len(extra) > 0:
		p.block(BlockConverging, notConverged(p.Current, int(sts.Status.Replicas), extra))
	}
	if !p.LastChange.IsZero() {
		p.NextAllowed = p.LastChange.Add(sc.ChangeInterval.D())
		if in.now.Before(p.NextAllowed) {
			p.block(BlockInterval, intervalText(in.now.Sub(p.LastChange), p.NextAllowed.Sub(in.now), sc.ChangeInterval.D()))
		}
	}
	switch {
	case in.verdict == VerdictCritical || in.verdict == VerdictUnknown || in.verdict == "":
		p.block(BlockVerdict, i18n.M("scaling.block.verdict_down", "verdict", cmp.Or(in.verdict, VerdictUnknown)))
	case !podsFresh:
		p.block(BlockAPI, i18n.M("scaling.block.pods_stale_down", "err", errSuffixMsg(in.podsSt.err)))
	}
	ok, text := dsGate(in, p.DS)
	if !ok {
		p.block(BlockSwitchWait, text)
	}
}

// dsGate: all DaemonSet instances are ready and healthy (the StatefulSet
// instances may be removed).
func dsGate(in scaleInput, v dsView) (bool, i18n.Message) {
	need := max(1, in.sc.Min)
	switch {
	case !v.Known:
		return false, i18n.M("fleet.gate.ds_unknown", "err", errSuffixMsg(in.dsSt.err))
	case v.Foreign:
		return false, i18n.M("fleet.gate.ds_foreign", "name", in.sc.DaemonSet)
	case v.Obj == nil:
		return false, i18n.M("fleet.gate.ds_missing", "name", in.sc.DaemonSet)
	case !v.Synced:
		return false, i18n.M("fleet.gate.ds_outdated")
	case !v.NodesKnown:
		return false, i18n.M("fleet.gate.nodes_unknown", "err", errSuffixMsg(in.nodesSt.err))
	case len(v.Expected) < need:
		return false, i18n.M("fleet.gate.few_nodes", "n", len(v.Expected), "need", need, "setting", in.sc.setting("min"))
	}
	ok, good, bad := in.health.setVerdict(v.Expected, v.Pods, in.now)
	if ok {
		return true, i18n.Message{}
	}
	return false, i18n.M("fleet.gate.ds_waiting", "good", good, "total", len(v.Expected), "bad", joinMsgs(bad, "; "))
}

// stsGate: all StatefulSet instances (0...desired-1) exist and are healthy
// (the DaemonSet instances may be removed).
func stsGate(in scaleInput, p *scalePlan) (bool, i18n.Message) {
	if !p.DesiredKnown || p.StatefulSet == nil {
		return false, i18n.M("fleet.gate.desired_unknown")
	}
	if p.Current != p.Desired || int(p.StatefulSet.Status.Replicas) != p.Current {
		return false, i18n.M("fleet.gate.sts_not_up", "desired", p.Desired, "spec", p.Current, "pods", p.StatefulSet.Status.Replicas)
	}
	if p.Current < max(1, in.sc.Min) {
		return false, i18n.M("fleet.gate.no_sts")
	}
	pods := map[string]*kPod{}
	names := []string{}
	for i := range in.pods {
		pods[in.pods[i].Metadata.Name] = &in.pods[i]
	}
	for i := range p.Current {
		names = append(names, fmt.Sprintf("%s-%d", in.sc.StatefulSet, i))
	}
	ok, good, bad := in.health.setVerdict(names, pods, in.now)
	if ok {
		return true, i18n.Message{}
	}
	return false, i18n.M("fleet.gate.sts_waiting", "good", good, "total", len(names), "bad", joinMsgs(bad, "; "))
}

// decideDS decides what to do with the DaemonSet (in all modes).
func decideDS(p *scalePlan, in scaleInput) {
	sc := in.sc
	v := &p.DS
	a := &p.DSAction
	sts := p.StatefulSet
	if sts == nil || !in.dsOn {
		return
	}
	toDS := sc.Mode == ScaleDaemonSet
	if !v.Known {
		if toDS {
			a.Kind = DSCreate
			a.block(BlockAPI, i18n.M("fleet.gate.ds_unknown", "err", errSuffixMsg(in.dsSt.err)))
		}
		return
	}
	if v.Foreign {
		if toDS {
			a.Kind = DSCreate
			a.block(BlockDaemonSetForeign, i18n.M("fleet.block.foreign", "name", sc.DaemonSet, "annotation", AnnOwner))
		}
		return
	}
	switch {
	case toDS && v.Obj == nil:
		a.Kind, a.desired = DSCreate, v.Desired
		a.Reason = i18n.M("fleet.reason.create", "name", sc.DaemonSet, "nodes", joinComma(v.Expected))
		if v.DesiredErr != nil {
			a.block(BlockDaemonSetError, i18n.M("fleet.block.derive", "error", v.DesiredErr))
		}
		if c := antiAffinityConflict(p.StatefulSet); !c.IsZero() && p.Current > 0 {
			a.block(BlockAffinity, c)
		}
		if p.Rollout {
			a.block(BlockRollout, i18n.M("fleet.block.sts_rollout", "rollout", p.rolloutText()))
		}
	case toDS && !v.Synced:
		a.Kind, a.desired = DSUpdate, v.Desired
		a.Reason = i18n.M("fleet.reason.update", "name", sc.DaemonSet)
		if len(v.Excluded) != len(v.BadNames) {
			a.Reason = i18n.M("fleet.reason.update_restore", "name", sc.DaemonSet)
		}
		if v.DesiredErr != nil {
			a.block(BlockDaemonSetError, i18n.M("fleet.block.derive", "error", v.DesiredErr))
		}
	case toDS:
		return
	case v.Obj == nil:
		return
	default:
		decideDSShrink(p, in)
	}
	dsRetry(a, in)
	if !sc.Manage {
		a.block(BlockDryRun, i18n.M("scaling.block.dry_run", "setting", sc.setting("manage")))
	}
}

// dsRetryAfter is the backoff after a failed DaemonSet change.
const dsRetryAfter = 30 * time.Second

// dsRetry: the previous DaemonSet change failed: do not retry on every
// evaluation but after a backoff; the error goes to the plan.
func dsRetry(a *dsAction, in scaleInput) {
	if a.Kind == "" || in.dsErrAt.IsZero() || in.now.Sub(in.dsErrAt) >= dsRetryAfter {
		return
	}
	a.block(BlockInterval, i18n.M("fleet.block.retry", "ago", i18n.Age(in.now.Sub(in.dsErrAt)),
		"retry", i18n.Age(dsRetryAfter-in.now.Sub(in.dsErrAt)), "error", truncatedErr{in.dsErr, 300}))
}

// truncatedErr is an error rendered in the reader's language and cut to n
// characters (a parameter value).
type truncatedErr struct {
	err error
	n   int
}

func (t truncatedErr) Localize(l i18n.Lang) string { return truncate(i18n.Text(l, t.err), t.n) }

func (t truncatedErr) String() string { return t.Localize(i18n.Default) }

// decideDSShrink: fixed mode (per-node) with a live DaemonSet: the DaemonSet
// instances leave one at a time once all StatefulSet instances are healthy.
func decideDSShrink(p *scalePlan, in scaleInput) {
	sc := in.sc
	v := &p.DS
	a := &p.DSAction
	if v.DesiredErr == nil && !v.Synced && v.Desired.sourceHash != v.Obj.Metadata.Annotations[AnnTemplateHash] {
		// The template changed in the middle of the transition: it goes first
		// (with the same exclusions).
		a.Kind, a.desired = DSUpdate, v.Desired
		a.Reason = i18n.M("fleet.reason.update", "name", sc.DaemonSet)
		return
	}
	var left, onExcluded []string
	for node, pod := range v.Pods {
		if pod.Metadata.DeletionTimestamp != nil {
			onExcluded = append(onExcluded, node)
			continue
		}
		if slices.Contains(v.Excluded, node) {
			onExcluded = append(onExcluded, node)
			continue
		}
		left = append(left, node)
	}
	slices.Sort(left)
	slices.Sort(onExcluded)
	ok, why := stsGate(in, p)
	if len(left) == 0 {
		a.Kind = DSDelete
		a.Reason = i18n.M("fleet.reason.delete", "name", sc.DaemonSet, "mode", sc.Mode)
		if len(onExcluded) > 0 {
			a.block(BlockConverging, i18n.M("fleet.block.ds_terminating", "nodes", strings.Join(onExcluded, ", ")))
		}
		if !ok {
			a.block(BlockSwitchWait, why)
		}
		return
	}
	next := left[len(left)-1]
	ex := append(slices.Clone(v.Excluded), next)
	d, err := deriveOrErr(sc.DaemonSet, in, p.StatefulSet, ex)
	a.Kind, a.Node, a.desired = DSExclude, next, d
	a.Reason = i18n.M("fleet.reason.exclude", "node", next, "mode", sc.Mode, "left", len(left))
	if err != nil {
		a.block(BlockDaemonSetError, i18n.M("fleet.block.derive", "error", err))
	}
	if len(onExcluded) > 0 {
		a.block(BlockConverging, i18n.M("fleet.block.prev_terminating", "nodes", strings.Join(onExcluded, ", ")))
	}
	if !in.dsChangeAt.IsZero() && in.now.Sub(in.dsChangeAt) < sc.ChangeInterval.D() {
		a.block(BlockInterval, intervalText(in.now.Sub(in.dsChangeAt), in.dsChangeAt.Add(sc.ChangeInterval.D()).Sub(in.now), sc.ChangeInterval.D()))
	}
	if in.verdict == VerdictCritical || in.verdict == VerdictUnknown || in.verdict == "" {
		a.block(BlockVerdict, i18n.M("fleet.block.verdict", "verdict", cmp.Or(in.verdict, VerdictUnknown)))
	}
	if !ok {
		a.block(BlockSwitchWait, why)
	}
}

// switchOf tells whether a mode switch is in progress and at which step.
func switchOf(p *scalePlan, in scaleInput) switchPlan {
	sc := in.sc
	v := p.DS
	var sp switchPlan
	if p.StatefulSet == nil || !v.Known {
		return sp
	}
	stsCopies := p.Current
	if p.StatefulSet != nil && int(p.StatefulSet.Status.Replicas) > stsCopies {
		stsCopies = int(p.StatefulSet.Status.Replicas)
	}
	dsOurs := v.Obj != nil && v.Ours
	switch {
	case sc.Mode == ScaleDaemonSet && stsCopies > 0 && (dsOurs || p.DSAction.Kind == DSCreate && p.DSAction.Blocked == "" && sc.Manage):
		sp.Active, sp.From, sp.To = true, SetStatefulSet, SetDaemonSet
		sp.NewTotal = len(v.Expected)
		_, sp.NewReady, sp.NotReady = in.health.setVerdict(v.Expected, v.Pods, in.now)
		sp.OldLeft = stsCopies
		switch {
		case !dsOurs:
			sp.Text = i18n.M("fleet.switch.creating", "name", sc.DaemonSet)
		case sp.NewReady < sp.NewTotal || sp.NewTotal == 0:
			sp.Text = i18n.M("fleet.switch.ds_rising", "ready", sp.NewReady, "total", sp.NewTotal, "sts", stsCopies)
		default:
			sp.Text = i18n.M("fleet.switch.ds_ready", "total", sp.NewTotal, "sts", stsCopies)
		}
	case sc.Mode != ScaleDaemonSet && dsOurs:
		sp.Active, sp.From, sp.To = true, SetDaemonSet, SetStatefulSet
		names := []string{}
		pods := map[string]*kPod{}
		for i := range in.pods {
			pods[in.pods[i].Metadata.Name] = &in.pods[i]
		}
		if p.DesiredKnown {
			for i := range p.Desired {
				names = append(names, fmt.Sprintf("%s-%d", sc.StatefulSet, i))
			}
		}
		sp.NewTotal = len(names)
		_, sp.NewReady, sp.NotReady = in.health.setVerdict(names, pods, in.now)
		left := 0
		for _, pod := range v.Pods {
			if pod.Metadata.DeletionTimestamp == nil {
				left++
			}
		}
		sp.OldLeft = left
		switch {
		case sp.NewReady < sp.NewTotal || sp.NewTotal == 0:
			sp.Text = i18n.M("fleet.switch.sts_rising", "mode", sc.Mode, "ready", sp.NewReady, "total", sp.NewTotal, "left", left)
		case left > 0:
			sp.Text = i18n.M("fleet.switch.sts_ready", "mode", sc.Mode, "total", sp.NewTotal, "left", left)
		default:
			sp.Text = i18n.M("fleet.switch.ds_deleting", "mode", sc.Mode, "name", sc.DaemonSet)
		}
	}
	return sp
}

// dsNodesView: daemonset mode: nodes with room for a DaemonSet instance
// (instead of per-node eligibility). The maintenance state is as in all
// modes.
func dsNodesView(p *scalePlan) {
	v := p.DS
	if !v.NodesKnown {
		return
	}
	p.Eligible = slices.Clone(v.Expected)
	p.eligibleN, p.eligibleKnown = len(v.Expected), true
	for i := range p.Nodes {
		n := &p.Nodes[i]
		pl, ok := v.Placement[n.Name]
		if !ok {
			continue
		}
		exp := slices.Contains(v.Expected, n.Name)
		n.Eligible, n.EligibleNow, n.ChangeAt = exp, exp, nil
		n.reasons = []i18n.Message{}
		for _, r := range pl.reasons {
			n.reasons = append(n.reasons, r.text)
		}
		if !n.Ready && n.Present {
			n.reasons = append(n.reasons, i18n.M("scaling.node.state.not_ready"))
		}
		if !n.Schedulable && n.Present {
			n.reasons = append(n.reasons, i18n.M("scaling.node.cordon"))
		}
		switch {
		case !n.Present:
		case n.State == NodeMaintenance && exp:
			n.status = i18n.M("fleet.node.maintenance")
		case exp && !n.Ready:
			n.State, n.status = NodeNotReady, i18n.M("fleet.node.not_ready")
		case exp:
			n.State, n.status = NodeEligible, i18n.M("scaling.node.state.eligible")
		case slices.ContainsFunc(pl.reasons, func(r nodeReason) bool { return r.kind == reasonName }):
			n.State, n.status = NodeIneligible, i18n.M("fleet.node.bad_name")
		case n.State != NodeMaintenance:
			n.State, n.status = NodeIneligible, i18n.M("scaling.node.state.ineligible")
		}
	}
}

// expectedDSNames are the DaemonSet instance names whose slots are protected
// from cleanup (the first max(spec, desired) StatefulSet names are counted
// elsewhere): the expected nodes and the nodes where a pod still exists.
func (p *scalePlan) expectedDSNames() []string {
	if p.DS.Obj == nil || !p.DS.Ours {
		return nil
	}
	out := slices.Clone(p.DS.Expected)
	for node := range p.DS.Pods {
		if !slices.Contains(out, node) {
			out = append(out, node)
		}
	}
	slices.Sort(out)
	return out
}
