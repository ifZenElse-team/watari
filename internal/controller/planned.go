package controller

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Planned operations (docs/reference.md, "Planned operations").
//
// Decreasing and increasing the instance count, a rollout (the StatefulSet
// updates pods one by one), a node under maintenance are routine operations,
// not failures. The controller knows they are in progress: from its own
// actions (a follower — from the leader's actions, /v1/replica) and from the
// state of the StatefulSet, pods and nodes in the Kubernetes API. Therefore:
//
//   - an instance whose ordinal is outside the desired set
//     (max(spec.replicas, desired)) is stopped normally: it leaves the table,
//     the counters and the tunnels at once instead of hanging around as
//     "gone"; its slots on the VPN servers are removed as soon as the API
//     says the pod is gone (without waiting for the handshake to go stale);
//   - transitional states of an instance caused by a planned change (start
//     after an increase, recreation in a rollout, waiting for a node while
//     its node is under maintenance) do not spoil the verdict within the time
//     limit: instead of degraded — a planned_change note and the changing
//     flag;
//   - the time limit is exceeded or a working instance is affected — a usual
//     degraded.
//
// Without the scaling block (no API access) the behaviour is unchanged.
//
// Texts are kept as i18n messages and rendered in the report language
// (buildInput.lang); completed events also travel to the follower
// (/v1/replica) with their codes.

// Codes of issues[] for planned operations and configuration warnings.
const (
	IssuePlannedChange   = "planned_change"   // note: a planned change is in progress (what, who initiated it, how long it takes)
	IssueNodeMaintenance = "node_maintenance" // note: a node is under maintenance (cordon/taint) or closed by a taint, what happens to the instance on it; never a control-plane node
	IssueAccountCleanup  = "account_cleanup"  // note: the slot of a normally stopped instance is being removed from a VPN server
	IssueScalingCapacity = "scaling_capacity" // warning: more instances requested than can be placed (fixed)
)

// Kinds of planned changes (planned.changes[].kind).
const (
	PlanKindScaleDown   = "scale_down"  // an instance stops after a decrease
	PlanKindScaleUp     = "scale_up"    // a new instance starts after an increase
	PlanKindRollout     = "rollout"     // rollout: an instance is recreated
	PlanKindMaintenance = "maintenance" // a node under maintenance: the instance is evicted or waits for a node
	PlanKindCleanup     = "cleanup"     // the slots of a stopped instance are removed from the VPN servers
	PlanKindConfig      = "config"      // a new configuration is reaching the controller replicas
)

// PlannedInfo is /status → planned: planned changes in progress and recent ones.
type PlannedInfo struct {
	// Enabled: the controller recognizes planned changes (the scaling block and fresh API data).
	Enabled bool   `json:"enabled"`
	Note    string `json:"note"` // why it does not ("" — it does)
	// Changing: at least one planned change is in progress within its time limit (= the top-level changing).
	Changing bool            `json:"changing"`
	Changes  []PlannedChange `json:"changes"` // in progress now
	// Waiting: accepted, but not started yet (a change of the number of
	// instances that waits: why in text and blocked_by, until when in
	// not_before). It does not make changing true.
	Waiting []PlannedChange `json:"waiting"`
	Recent  []PlannedEvent  `json:"recent"` // completed within recent_keep, newest first
	// RecentSource: whose recent events — self or leader (a follower shows the leader's: the leader removes the slots).
	RecentSource      string   `json:"recent_source"`
	StartGraceSeconds *float64 `json:"start_grace_seconds"`
	StopGraceSeconds  *float64 `json:"stop_grace_seconds"`
	RecentKeepSeconds *float64 `json:"recent_keep_seconds"`
}

// PlannedChange is a planned change in progress. Its texts are rendered in
// the report language.
type PlannedChange struct {
	Kind      string     `json:"kind"`      // scale_down | scale_up | rollout | maintenance | cleanup | config
	Initiator string     `json:"initiator"` // config | node | rollout | manual | controller
	Cause     string     `json:"cause"`     // why (in words): "scaling.count setting: 2", "node node-c is under maintenance"
	Instances []string   `json:"instances"`
	Upstreams []string   `json:"upstreams"`
	From      *int       `json:"from"` // instance count before / after (for scale_*; otherwise null)
	To        *int       `json:"to"`
	Text      string     `json:"text"` // one line for humans
	Since     *time.Time `json:"since"`
	// Deadline: until when the transition counts as planned; null — no limit.
	Deadline       *time.Time `json:"deadline"`
	ElapsedSeconds *float64   `json:"elapsed_seconds"`
	ElapsedText    string     `json:"elapsed_text"`
	// Overdue: the time limit is exceeded — the transition is no longer covered, its problems are in the verdict.
	Overdue bool `json:"overdue"`
	// Suppressed: issues[] codes not raised because of this change (within the time limit).
	Suppressed []string `json:"suppressed"`
	// BlockedBy, NotBefore (planned.waiting only): why the change waits
	// (the code of scaling.plan.blocked_by) and the earliest time it can be
	// made, when known (null otherwise).
	BlockedBy string     `json:"blocked_by,omitempty"`
	NotBefore *time.Time `json:"not_before,omitempty"`
}

// PlannedEvent is a completed planned change. The leader's events travel to
// the follower (/v1/replica → scaling.recent), so Text comes with TextCode
// and TextParams; In renders the text in a language.
type PlannedEvent struct {
	At         time.Time      `json:"at"`
	Kind       string         `json:"kind"` // instance_stopped | instance_started | instance_updated | slots_removed
	Instance   string         `json:"instance"`
	Upstreams  []string       `json:"upstreams"`
	Initiator  string         `json:"initiator"`
	Text       string         `json:"text"`
	TextCode   string         `json:"text_code,omitempty"`
	TextParams map[string]any `json:"text_params,omitempty"`

	text i18n.Message // set by this process; zero when received
}

// In returns the event with its text in language l.
func (e PlannedEvent) In(l i18n.Lang) PlannedEvent {
	localizeWire(e.text, l, &e.Text, &e.TextCode, &e.TextParams)
	return e
}

// localizeEvents renders the texts of events in language l (a new slice,
// never nil).
func localizeEvents(es []PlannedEvent, l i18n.Lang) []PlannedEvent {
	out := make([]PlannedEvent, len(es))
	for i, e := range es {
		out[i] = e.In(l)
	}
	return out
}

// sameEventWindow: two replicas record the same completed change a poll or
// two apart; events of the same kind and instance closer than this are one.
const sameEventWindow = 2 * time.Minute

// mergeEvents returns the events of lead completed with those of own that
// lead does not have (same kind and instance within sameEventWindow), newest
// first, at most maxPlannedEvents. A new slice, never nil.
func mergeEvents(lead, own []PlannedEvent) []PlannedEvent {
	out := slices.Clone(lead)
	for _, e := range own {
		dup := slices.ContainsFunc(lead, func(x PlannedEvent) bool {
			d := x.At.Sub(e.At)
			return x.Kind == e.Kind && x.Instance == e.Instance && d < sameEventWindow && d > -sameEventWindow
		})
		if !dup {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b PlannedEvent) int { return b.At.Compare(a.At) })
	if len(out) > maxPlannedEvents {
		out = out[:maxPlannedEvents]
	}
	return nonNilEvents(out)
}

// Kinds of completed changes.
const (
	EventInstanceStopped = "instance_stopped"
	EventInstanceStarted = "instance_started"
	EventInstanceUpdated = "instance_updated"
	EventSlotsRemoved    = "slots_removed"
)

const maxPlannedEvents = 30

// ---- capacity (fixed, respect_capacity) ----

// onePerNode reports whether the pod template requires "at most one instance
// per node": a required podAntiAffinity on kubernetes.io/hostname with a
// selector that matches the template's own labels.
func onePerNode(s *kStatefulSet) bool {
	a := s.Spec.Template.Spec.Affinity
	if a == nil || a.PodAntiAffinity == nil {
		return false
	}
	labels := s.Spec.Template.Metadata.Labels
	for _, t := range a.PodAntiAffinity.Required {
		if t.TopologyKey != "kubernetes.io/hostname" || t.LabelSelector == nil {
			continue
		}
		if selectorMatches(*t.LabelSelector, labels) {
			return true
		}
	}
	return false
}

// selectorMatches reports whether a labelSelector matches the labels (an empty selector matches all).
func selectorMatches(sel kLabelSelector, labels map[string]string) bool {
	for k, v := range sel.MatchLabels {
		if labels[k] != v {
			return false
		}
	}
	for _, e := range sel.MatchExpressions {
		v, has := labels[e.Key]
		if !requirementMatches(kNodeSelectorRequirement{Key: e.Key, Operator: e.Operator, Values: e.Values}, v, has) {
			return false
		}
	}
	return true
}

// capacityNodes returns the nodes able to take an instance: they match the
// template's labels, nodeAffinity and taints (a control-plane node whose
// taint the template does not tolerate is not among them); cordon, a
// maintenance taint and
// NotReady are temporary and do not reduce capacity (maintenance is no reason
// to remove an instance). A vanished node counts until node_grace runs out.
func capacityNodes(in scaleInput) []string {
	var out []string
	for _, name := range sortedKeysOf(in.tracks) {
		tr := in.tracks[name]
		if !tr.capable {
			continue
		}
		if !tr.present && in.now.Sub(tr.gone) >= in.sc.NodeGrace.D() {
			continue
		}
		out = append(out, name)
	}
	return out
}

// fixedCapacity applies capacity in fixed mode: the effective desired count
// is min(count, capacity) if the template requires "one instance per node"
// and respect_capacity is not switched off.
//
// It sets the plan's capacity text (why capacity is not taken into account)
// and, when capacity limits the count, the desired text.
func fixedCapacity(p *scalePlan, in scaleInput, sts *kStatefulSet) {
	sc := in.sc
	switch {
	case !sc.respectCapacity():
		p.setCapacity(i18n.M("planned.capacity.ignored", "setting", sc.setting("respect_capacity")))
		return
	case sts == nil:
		return
	case !onePerNode(sts):
		p.OnePerNode = false
		p.setCapacity(i18n.M("planned.capacity.no_anti_affinity"))
		return
	}
	p.OnePerNode = true
	if !in.nodesSt.synced {
		if in.nodesSt.err != nil {
			p.setCapacity(i18n.M("planned.capacity.no_nodes_error", "error", in.nodesSt.err))
		} else {
			p.setCapacity(i18n.M("planned.capacity.no_nodes"))
		}
		return
	}
	nodes := capacityNodes(in)
	p.CapacityKnown, p.Capacity, p.CapacityNodes = true, len(nodes), nonNil(nodes)
	if p.Capacity >= sc.Count {
		return
	}
	d := max(p.Capacity, sc.Min)
	p.Desired = d
	p.DesiredSource = "count"
	p.setDesired(i18n.M("planned.capacity.desired", "requested", sc.Count, "fits", d, "nodes", capacityText(nodes)))
}

func capacityText(nodes []string) i18n.Message {
	if len(nodes) == 0 {
		return i18n.M("planned.capacity.nodes_none")
	}
	return i18n.M("planned.capacity.nodes", "n", len(nodes), "list", strings.Join(nodes, ", "))
}

// causeOf returns why the change is needed and who initiated it.
func causeOf(in scaleInput, p *scalePlan) (i18n.Message, string) {
	sc := in.sc
	if p.Action == ScaleNone {
		return i18n.Message{}, ""
	}
	if p.DS.Obj != nil && p.DS.Ours && sc.Mode != ScaleDaemonSet && p.Action == ScaleUp {
		return i18n.M("planned.cause.mode_switch_from_ds", "mode", sc.Mode, "setting", sc.setting("mode")), InitConfig
	}
	// fixed (daemonset does not change spec.replicas this way).
	if p.CapacityKnown && p.Desired < p.Requested {
		if p.Action == ScaleUp {
			return i18n.M("planned.cause.node_fits", "capacity", capacityText(p.CapacityNodes), "requested", p.Requested), InitNode
		}
		return i18n.M("planned.cause.fewer_nodes", "capacity", capacityText(p.CapacityNodes), "requested", p.Requested), InitNode
	}
	p.ByCount = true
	if sc.fromEgress() {
		return i18n.M("planned.cause.count_egress", "setting", sc.setting("count"), "count", sc.Count), InitConfig
	}
	return i18n.M("planned.cause.count", "setting", sc.setting("count"), "count", sc.Count), InitConfig
}

// ---- tracking planned transitions (in the scaler, under s.mu) ----

type departRec struct {
	since, stoppedAt time.Time
	podSeen          bool
	ds               bool // a DaemonSet instance (the name is the node)
	from, to         int
	cause            i18n.Message
	initiator        string
	slots            []string
}

// transitRec is an instance in a planned transition.
type transitRec struct {
	kind string
	// phase and cause of the transition in words (rendered in the reader's
	// language).
	phase, cause    i18n.Message
	since, deadline time.Time
	initiator       string
	from, to        int
	podReady        bool
}

// newTransit builds a transition record.
func newTransit(kind string, phase, cause i18n.Message, since, deadline time.Time, initiator string) transitRec {
	r := transitRec{kind: kind, since: since, deadline: deadline, initiator: initiator}
	r.setPhase(phase)
	r.setCause(cause)
	return r
}

// newRolloutTransit is the transition of an instance the controller has
// just evicted in a rollout: "being recreated", cause "rollout of <version>".
func newRolloutTransit(version string, since, deadline time.Time) transitRec {
	return newTransit(PlanKindRollout, i18n.M("planned.phase.recreating"), i18n.M("planned.cause.rollout_version", "version", versionMsg(version)),
		since, deadline, InitRollout)
}

func (r *transitRec) setPhase(m i18n.Message) { r.phase = m }
func (r *transitRec) setCause(m i18n.Message) { r.cause = m }

// phaseText is the phase of the transition in words.
func (r transitRec) phaseText() i18n.Message { return r.phase }

// causeText is the cause of the transition in words.
func (r transitRec) causeText() i18n.Message { return r.cause }

type plannedTracker struct {
	ok       bool
	note     i18n.Message
	prefix   string
	limit    int // ordinal ≥ limit — the instance is outside the desired set (stopped normally)
	spec     int
	specAt   time.Time
	specFrom int // -1 — unknown (the first list after start)
	depart   map[string]*departRec
	transit  map[string]transitRec
	events   []PlannedEvent
	maint    []string // nodes under maintenance (present, cordon/maintenance taint)
	prevPods map[string]bool

	// DaemonSet instances (planned_ds.go).
	prevDS                      map[string]bool      // nodes with a DaemonSet pod in the previous computation
	dsOut                       map[string]bool      // DaemonSet instances outside the expected set (leaving / left)
	dsSeen                      map[string]time.Time // when the node first became expected (a new node)
	dsMaintAt                   map[string]time.Time // the node is under maintenance and not ready — since then
	dsTracked                   bool
	dsExpected                  []string
	switchSince, switchDeadline time.Time
	switchToDS                  bool          // the mode switch in progress goes to the DaemonSet
	rolloutGrace                time.Duration // the controller runs the rollout: verify_timeout

	startGrace, stopGrace, maintGrace, keep time.Duration
}

func newPlannedTracker() plannedTracker {
	return plannedTracker{depart: map[string]*departRec{}, transit: map[string]transitRec{}, specFrom: -1,
		prevDS: map[string]bool{}, dsOut: map[string]bool{}, dsSeen: map[string]time.Time{}, dsMaintAt: map[string]time.Time{}}
}

// stopGraceOf is the time limit of a normal stop: stop_grace or terminationGracePeriodSeconds + 30s.
func stopGraceOf(sc *Scaling, sts *kStatefulSet) time.Duration {
	if sc.StopGrace > 0 {
		return sc.StopGrace.D()
	}
	tgp := int64(30)
	if sts != nil && sts.Spec.Template.Spec.TerminationGracePeriodSeconds != nil {
		tgp = *sts.Spec.Template.Spec.TerminationGracePeriodSeconds
	}
	return time.Duration(tgp)*time.Second + 30*time.Second
}

// actionFor returns the last successful action that added (up) or removed
// (down) the instance with ordinal ord.
func actionFor(actions []ScalingAction, kind string, ord int) *ScalingAction {
	for i := range actions {
		a := &actions[i]
		if a.Result != "ok" || a.Action != kind {
			continue
		}
		if kind == ScaleDown && ord >= a.To && ord < a.From || kind == ScaleUp && ord >= a.From && ord < a.To {
			return a
		}
	}
	return nil
}

// actionCause returns the cause of an action (its reason if it has none)
// and who initiated it. An action received from the leader is rebuilt from
// its codes (without them, the text as received).
func actionCause(a ScalingAction) (i18n.Message, string) {
	c := a.CauseMsg()
	if c.IsZero() {
		c = a.ReasonMsg()
	}
	return c, cmp.Or(a.Initiator, InitController)
}

// addEvent records a completed planned change with its text.
func (t *plannedTracker) addEvent(e PlannedEvent, text i18n.Message) {
	e.text = text
	e = e.In(i18n.Default)
	e.Upstreams = nonNil(e.Upstreams)
	t.events = append([]PlannedEvent{e}, t.events...)
	if len(t.events) > maxPlannedEvents {
		t.events = t.events[:maxPlannedEvents]
	}
}

// update recomputes from the API snapshot, the plan and the actions (its own
// on the leader, the leader's on a follower). It returns true if some
// instance has just stopped for good (time to remove its slots).
func (t *plannedTracker) update(in scaleInput, p scalePlan, actions []ScalingAction, switchSince time.Time) bool {
	sc, now := in.sc, in.now
	t.keep, t.startGrace, t.maintGrace = sc.RecentKeep.D(), sc.StartGrace.D(), sc.MaintenanceGrace.D()
	t.switchSince, t.switchDeadline = switchSince, time.Time{}
	if !switchSince.IsZero() {
		t.switchDeadline = switchSince.Add(sc.SwitchGrace.D())
	}
	t.switchToDS = p.Switch.Active && p.Switch.To == SetDaemonSet
	t.rolloutGrace = 0
	if p.RO.Mode == "controller" {
		t.rolloutGrace = in.ro.VerifyTimeout.D()
	}
	for len(t.events) > 0 && now.Sub(t.events[len(t.events)-1].At) > t.keep {
		t.events = t.events[:len(t.events)-1]
	}
	sts := p.StatefulSet
	podsFresh := in.podsOn && in.podsSt.fresh(now, sc.Kubernetes.StaleAfter.D())
	if sts == nil || !podsFresh || !in.stsSt.fresh(now, sc.Kubernetes.StaleAfter.D()) {
		t.ok = false
		t.note = i18n.M("planned.note.stale_api")
		return false
	}
	t.ok, t.note, t.prefix = true, i18n.Message{}, sc.StatefulSet

	t.stopGrace = stopGraceOf(sc, sts)
	spec := sts.replicas()
	switch {
	case t.spec == 0:
		t.specFrom, t.specAt = -1, p.LastChange
	case spec != t.spec:
		t.specFrom, t.specAt = t.spec, now
	}
	t.spec = spec
	t.limit = spec
	if p.DesiredKnown && p.Desired > t.limit {
		t.limit = p.Desired
	}
	t.maint = t.maint[:0]
	for _, name := range sortedKeysOf(in.tracks) {
		if tr := in.tracks[name]; tr.present && tr.maint {
			t.maint = append(t.maint, name)
		}
	}
	pods := map[string]*kPod{}
	for i := range in.pods {
		if ordinal(t.prefix, in.pods[i].Metadata.Name) >= 0 {
			pods[in.pods[i].Metadata.Name] = &in.pods[i]
		}
	}
	podView := map[string]ScalingPod{}
	for _, pd := range p.Pods {
		podView[pd.Name] = pd
	}

	// Instances outside the desired set: stopping / stopped normally.
	stopped := false
	for name, pod := range pods {
		ord := ordinal(t.prefix, name)
		if ord < t.limit {
			continue
		}
		r := t.depart[name]
		if r == nil {
			r = &departRec{since: now, from: max(t.specFrom, ord+1), to: spec}
			if pod.Metadata.DeletionTimestamp != nil && pod.Metadata.DeletionTimestamp.Before(now) {
				r.since = *pod.Metadata.DeletionTimestamp
			}
			if a := actionFor(actions, ScaleDown, ord); a != nil {
				r.cause, r.initiator = actionCause(*a)
				r.from, r.to = a.From, a.To
			} else {
				r.cause, r.initiator = i18n.M("planned.cause.manual_replicas", "replicas", spec), InitManual
			}
			t.depart[name] = r
		}
		r.podSeen = true
	}
	// The pod vanished between two computations (deleted at once, without a visible "terminating").
	for name := range t.prevPods {
		if _, ok := pods[name]; ok || t.depart[name] != nil || ordinal(t.prefix, name) < t.limit {
			continue
		}
		r := &departRec{since: now, from: max(t.specFrom, ordinal(t.prefix, name)+1), to: spec, podSeen: true}
		if a := actionFor(actions, ScaleDown, ordinal(t.prefix, name)); a != nil {
			r.cause, r.initiator = actionCause(*a)
			r.from, r.to = a.From, a.To
		} else {
			r.cause, r.initiator = i18n.M("planned.cause.manual_replicas", "replicas", spec), InitManual
		}
		t.depart[name] = r
	}
	t.prevPods = map[string]bool{}
	for name := range pods {
		t.prevPods[name] = true
	}
	for name, r := range t.depart {
		if r.ds {
			continue
		}
		ord := ordinal(t.prefix, name)
		if ord < t.limit {
			delete(t.depart, name) // in the desired set again
			continue
		}
		if _, ok := pods[name]; ok {
			continue
		}
		if r.stoppedAt.IsZero() {
			r.stoppedAt = now
			stopped = true
			if r.podSeen {
				t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStopped, Instance: name, Initiator: r.initiator},
					i18n.M("planned.event.stopped", "instance", name, "from", r.from, "to", r.to, "cause", r.cause, "took", i18n.Age(now.Sub(r.since))))
			}
		}
		if now.Sub(r.stoppedAt) > t.keep {
			delete(t.depart, name)
		}
	}

	// Instances in the desired set: planned transitions.
	freeCapable := 0
	busy := map[string]bool{}
	for _, pd := range p.Pods {
		if pd.Node != "" {
			busy[pd.Node] = true
		}
	}
	for _, name := range sortedKeysOf(in.tracks) {
		tr := in.tracks[name]
		if tr.present && tr.capable && !tr.maint && tr.ready && !busy[name] && tr.effective {
			freeCapable++
		}
	}
	next := map[string]transitRec{}
	for i := range spec {
		name := fmt.Sprintf("%s-%d", t.prefix, i)
		pod := pods[name]
		pv := podView[name]
		prev, was := t.transit[name]
		scaledUp := t.specFrom >= 0 && i >= t.specFrom && now.Sub(t.specAt) < t.startGrace
		if t.specFrom < 0 && !t.specAt.IsZero() && now.Sub(t.specAt) < t.startGrace && pod != nil &&
			pod.Metadata.CreationTimestamp != nil && !pod.Metadata.CreationTimestamp.Before(t.specAt.Add(-5*time.Second)) {
			scaledUp = true // after a controller restart: the pod was created after the instance count changed
		}
		upRec := func(phase i18n.Message) transitRec {
			cause, init := i18n.M("planned.cause.manual_replicas", "replicas", spec), InitManual
			from, to := max(t.specFrom, 0), spec
			if a := actionFor(actions, ScaleUp, i); a != nil {
				cause, init = actionCause(*a)
				from, to = a.From, a.To
			}
			r := newTransit(PlanKindScaleUp, phase, cause, t.specAt, t.specAt.Add(t.startGrace), init)
			r.from, r.to = from, to
			if was && prev.kind == PlanKindScaleUp {
				r.since, r.deadline = prev.since, prev.deadline
			}
			if p.Switch.Active && p.Switch.To == SetStatefulSet && t.switchDeadline.After(r.deadline) {
				r.deadline = t.switchDeadline // mode switch: its own time limit
			}
			return r
		}
		keep := func(phase i18n.Message) (transitRec, bool) {
			if !was || now.After(prev.deadline) && prev.kind != PlanKindMaintenance {
				return transitRec{}, false
			}
			r := prev
			r.setPhase(phase)
			return r, true
		}
		rolloutCause := i18n.M("planned.cause.rollout_detail", "detail", p.rolloutText())
		var r transitRec
		ok := false
		switch {
		case pod == nil:
			switch {
			case scaledUp:
				r, ok = upRec(i18n.M("planned.phase.creating")), true
			case p.Rollout:
				r, ok = newTransit(PlanKindRollout, i18n.M("planned.phase.recreating"), rolloutCause, now,
					now.Add(max(t.stopGrace+t.startGrace, t.rolloutGrace)), InitRollout), true
				if was && prev.kind == PlanKindRollout {
					r.since, r.deadline = prev.since, prev.deadline
				}
			default:
				r, ok = keep(i18n.M("planned.phase.creating"))
			}
		case pod.Metadata.DeletionTimestamp != nil:
			del := *pod.Metadata.DeletionTimestamp
			nodeMaint := slices.Contains(t.maint, pod.Spec.NodeName)
			switch {
			case p.Rollout && pv.Revision != sts.Status.UpdateRevision:
				r, ok = newTransit(PlanKindRollout, i18n.M("planned.phase.stopping_update"), rolloutCause, del,
					del.Add(max(t.stopGrace+t.startGrace, t.rolloutGrace)), InitRollout), true
			case nodeMaint:
				r, ok = newTransit(PlanKindMaintenance, i18n.M("planned.phase.evicting", "node", pod.Spec.NodeName),
					i18n.M("planned.node.maintenance", "node", pod.Spec.NodeName), del, del.Add(t.stopGrace+t.maintGrace), InitNode), true
			default:
				r, ok = keep(i18n.M("planned.phase.stopping"))
			}
		case pv.State == PodUnschedulable:
			switch {
			case sc.Mode == ScaleFixed && len(t.maint) > 0 && freeCapable == 0:
				since := now
				if pod.Metadata.CreationTimestamp != nil {
					since = *pod.Metadata.CreationTimestamp
				}
				if was {
					since = prev.since
				}
				nodes := strings.Join(t.maint, ", ")
				r, ok = newTransit(PlanKindMaintenance, i18n.M("planned.phase.waiting_node", "nodes", nodes),
					i18n.M("planned.node.maintenance", "node", nodes), since, since.Add(t.maintGrace), InitNode), true
			case scaledUp:
				r, ok = upRec(i18n.M("planned.phase.pending")), true
			default:
				r, ok = keep(i18n.M("planned.phase.pending"))
			}
		case pv.State == PodReady:
			if was && !prev.podReady {
				took := i18n.Age(now.Sub(prev.since))
				switch prev.kind {
				case PlanKindScaleUp:
					t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStarted, Instance: name, Initiator: prev.initiator},
						i18n.M("planned.event.started", "instance", name, "from", prev.from, "to", prev.to, "cause", prev.causeText(), "took", took))
				case PlanKindRollout:
					t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceUpdated, Instance: name, Initiator: prev.initiator},
						i18n.M("planned.event.updated", "instance", name, "cause", prev.causeText(), "took", took))
				default:
					t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStarted, Instance: name, Initiator: prev.initiator},
						i18n.M("planned.event.back", "instance", name, "cause", prev.causeText(), "took", took))
				}
				// The pod is ready: registration and the first probes take no longer than start_grace.
				r, ok = prev, true
				r.podReady = true
				r.setPhase(i18n.M("planned.phase.checking"))
				r.deadline = now.Add(t.startGrace)
				if prev.kind != PlanKindMaintenance {
					r.deadline = minTime(prev.deadline, r.deadline)
				}
				if prev.kind == PlanKindRollout && t.rolloutGrace > 0 {
					r.deadline = prev.deadline // the controller runs the rollout: the verification limit is verify_timeout
				}
			} else if was && !now.After(prev.deadline) && !in.health.judge(name, pod, now).ok {
				r, ok = prev, true // once ready and healthy the transition is over: a failure is no longer covered
			} else if !was && scaledUp {
				// Already ready the first time it is seen (it started between
				// two computations): the scale-up completed all the same.
				r, ok = upRec(i18n.M("planned.phase.checking")), true
				r.podReady = true
				since := r.since // when the new count was seen; the change itself may be older
				if a := actionFor(actions, ScaleUp, i); a != nil && a.At.Before(since) {
					since = a.At
				}
				t.addEvent(PlannedEvent{At: now.UTC(), Kind: EventInstanceStarted, Instance: name, Initiator: r.initiator},
					i18n.M("planned.event.started", "instance", name, "from", r.from, "to", r.to, "cause", r.causeText(), "took", i18n.Age(now.Sub(since))))
			}
		default: // starting, not ready yet
			created := now
			if pod.Metadata.CreationTimestamp != nil {
				created = *pod.Metadata.CreationTimestamp
			}
			switch {
			case scaledUp:
				r, ok = upRec(i18n.M("planned.phase.starting")), true
			case p.Rollout && pv.Revision == sts.Status.UpdateRevision && now.Sub(created) < max(t.startGrace, t.rolloutGrace):
				r, ok = newTransit(PlanKindRollout, i18n.M("planned.phase.starting_updated"), rolloutCause, created,
					created.Add(max(t.startGrace, t.rolloutGrace)), InitRollout), true
				if was && prev.kind == PlanKindRollout {
					r.since = prev.since
					r.deadline = maxTime(prev.deadline, r.deadline)
				}
			default:
				r, ok = keep(i18n.M("planned.phase.starting"))
				if ok {
					r.deadline = maxTime(r.deadline, created.Add(t.startGrace))
				}
			}
		}
		if ok {
			next[name] = r
		}
	}
	for k, r := range t.transit {
		if ordinal(t.prefix, k) < 0 {
			next[k] = r // DaemonSet instances are tracked by updateDS
		}
	}
	t.transit = next
	if t.updateDS(in, p, now) {
		stopped = true
	}
	return stopped
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// slotsRemoved records that the leader removed the slot of instance name from upstream.
func (t *plannedTracker) slotsRemoved(name, upstream string, now time.Time) {
	r := t.depart[name]
	if r == nil {
		return
	}
	if !slices.Contains(r.slots, upstream) {
		r.slots = append(r.slots, upstream)
		slices.Sort(r.slots)
	}
	ev := PlannedEvent{At: now.UTC(), Kind: EventSlotsRemoved, Instance: name, Upstreams: slices.Clone(r.slots), Initiator: r.initiator}
	text := i18n.M("planned.event.slots_removed", "instance", name, "upstreams", strings.Join(r.slots, ", "))
	for i := range t.events {
		if t.events[i].Kind == EventSlotsRemoved && t.events[i].Instance == name {
			t.events = slices.Delete(t.events, i, i+1)
			break
		}
	}
	t.addEvent(ev, text)
}

// plannedSnap is a snapshot for the report.
type plannedSnap struct {
	enabled bool
	ok      bool
	note    i18n.Message
	prefix  string
	limit   int
	spec    int // spec.replicas at the last computation
	depart  map[string]departRec
	transit map[string]transitRec
	events  []PlannedEvent
	maint   []string
	dsOut   map[string]bool
	// prevDSExpected: the expected DaemonSet instances of the last computation.
	prevDSExpected []string
	// dsPods: the DaemonSet instances (nodes) whose pod the last computation saw.
	dsPods map[string]bool

	switchSince, switchDeadline time.Time
	// switchToDS: the mode switch in progress goes to the DaemonSet;
	// switchCause is its cause for the instances it creates.
	switchToDS  bool
	switchCause i18n.Message

	startGrace, stopGrace, keep, configWait time.Duration
}

func (t *plannedTracker) snap(sc *Scaling) plannedSnap {
	ps := plannedSnap{enabled: sc != nil, ok: t.ok, note: t.note, prefix: t.prefix, limit: t.limit, spec: t.spec,
		depart: map[string]departRec{}, transit: maps.Clone(t.transit), events: slices.Clone(t.events), maint: slices.Clone(t.maint),
		dsOut: maps.Clone(t.dsOut), dsPods: maps.Clone(t.prevDS), prevDSExpected: slices.Clone(t.dsExpected), switchSince: t.switchSince, switchDeadline: t.switchDeadline,
		startGrace: t.startGrace, stopGrace: t.stopGrace, keep: t.keep}
	if sc != nil {
		ps.configWait = sc.ConfigWait.D()
		ps.switchToDS = t.switchToDS && !t.switchSince.IsZero()
		ps.switchCause = i18n.M("planned.cause.ds_switch_to", "setting", sc.setting("mode"))
	}
	for k, v := range t.depart {
		ps.depart[k] = *v
	}
	return ps
}

// departing reports whether instance name is outside the desired set:
// stopped or stopping normally (it is removed from the report).
func (ps plannedSnap) departing(name string) bool {
	if !ps.ok {
		return false
	}
	if ps.dsOut[name] {
		return true
	}
	ord := ordinal(ps.prefix, name)
	return ord >= 0 && ord >= ps.limit
}

// stopped reports whether instance name stopped normally and its pod is gone
// (the row of the old address does not turn into "gone", even if the ordinal
// is in the desired set again — until a new instance with this name appears).
func (ps plannedSnap) stopped(name string) bool {
	r, ok := ps.depart[name]
	return ps.ok && ok && !r.stoppedAt.IsZero()
}

// ---- in the report ----

// suppressible are the codes a planned transition of an instance does not raise within its time limit.
var suppressible = []string{IssueInstanceNeverAnswered, IssueInstanceNotReady, IssueInstanceStopping, IssueInstanceUnreachable,
	IssueInstanceGone, IssueUpstreamPartial, IssueAccountPending, IssueInstanceUnschedulable}

// plannedTransit returns the instances in a planned transition within its
// time limit at now. expected is spec.replicas from a fresh snapshot: if it
// grew after the last computation (the controller has just increased the
// instance count), the new names are already starting, not "instances
// missing" for a second until the next computation. created maps the
// instances to the creation of their pods, also from a fresh snapshot: the
// same holds for the DaemonSet instances of a mode switch. The controller
// creates the DaemonSet, Kubernetes starts its pods at once, and the poll
// cycle may see the new instances ("not ready: no healthy tunnels") before
// the next computation gives them a transition; they belong to the switch
// from their first appearance.
//
// gaps are the instances of a controller-run rollout whose pod is being
// replaced according to a fresh pod list (the pod is terminating or gone,
// its successor not there yet): the tracker sees that on its next
// evaluation, but a replica that did not evict the pod itself (a follower,
// or the leader after a restart) would meanwhile count the instance as
// missing. Without a transition of its own they are recreated by the
// rollout, the rule the tracker applies too.
func plannedTransit(ps plannedSnap, now time.Time, expected int, actions []ScalingAction, created map[string]time.Time,
	gaps map[string]transitRec) map[string]transitRec {
	out := map[string]transitRec{}
	if !ps.ok {
		// No computation yet (a controller that has just started) or a
		// stale one: the gaps come from fresh lists and need none.
		for name, r := range gaps {
			if ps.transit != nil && !now.After(r.deadline) {
				ps.transit[name] = r
				out[name] = r
			}
		}
		return out
	}
	for name, r := range gaps {
		if _, ok := ps.transit[name]; !ok {
			ps.transit[name] = r
		}
	}
	if ps.switchToDS {
		for name := range created {
			if ordinal(ps.prefix, name) >= 0 || ps.dsOut[name] {
				continue // a StatefulSet instance; a DaemonSet instance that is leaving
			}
			if _, ok := ps.transit[name]; ok || ps.dsPods[name] {
				continue // the last computation has seen its pod and decided
			}
			ps.transit[name] = newTransit(PlanKindModeSwitch, i18n.M("planned.phase.starting"), ps.switchCause, ps.switchSince, ps.switchDeadline, InitConfig)
		}
	}
	for i := ps.spec; ps.spec > 0 && i < expected; i++ {
		name := fmt.Sprintf("%s-%d", ps.prefix, i)
		if _, ok := ps.transit[name]; ok {
			continue
		}
		r := newTransit(PlanKindScaleUp, i18n.M("planned.phase.creating"), i18n.M("planned.cause.replicas", "replicas", expected),
			now, now.Add(ps.startGrace), InitManual)
		r.from, r.to = ps.spec, expected
		if a := actionFor(actions, ScaleUp, i); a != nil {
			cause, init := actionCause(*a)
			r.setCause(cause)
			r.initiator = init
			r.from, r.to, r.since = a.From, a.To, a.At
			r.deadline = a.At.Add(ps.startGrace)
		}
		ps.transit[name] = r
	}
	for n, r := range ps.transit {
		if !now.After(r.deadline) {
			out[n] = r
		}
	}
	return out
}

// kindText is the kind of a planned change in words.
func kindText(kind string) i18n.Message {
	switch kind {
	case PlanKindScaleUp, PlanKindScaleDown:
		return i18n.M("planned.kind.count")
	case PlanKindRollout:
		return i18n.M("planned.kind.rollout")
	case PlanKindMaintenance:
		return i18n.M("planned.kind.maintenance")
	}
	return i18n.Plain(kind)
}

// plannedText is instances[].planned_text: what is happening to an instance
// in a planned transition and its time limit, in language l.
func plannedText(l i18n.Lang, tr transitRec, now time.Time) string {
	return i18n.T(l, "planned.instance_text", "kind", kindText(tr.kind), "phase", tr.phaseText(), "cause", tr.causeText(),
		"elapsed", i18n.Age(now.Sub(tr.since)), "limit", i18n.Age(tr.deadline.Sub(tr.since)))
}

// elapsedIn is ageOf with the text in language l.
func elapsedIn(l i18n.Lang, now time.Time, t *time.Time) (*float64, string) {
	if t == nil || t.IsZero() {
		return nil, ""
	}
	d := max(now.Sub(*t), 0)
	return ptrF(round1(d.Seconds())), i18n.FormatDuration(l, d, i18n.StyleAge)
}

// applyPlanned fills the planned block and the planned_change notes, removes
// the problems caused by planned transitions within their time limit and
// sets the changing flag. Texts are in in.lang. visible: which names are in
// discovery; transit: instances in a transition within the time limit; done:
// transitions finished early (the instance is ready and healthy).
func applyPlanned(rep *Report, in buildInput, visible map[string]bool, transit map[string]transitRec, done map[string]bool) {
	ps := in.scale.planned
	now := in.now
	l := cmp.Or(in.lang, i18n.Default)
	pi := &rep.Planned
	pi.Changes, pi.Waiting, pi.Recent, pi.RecentSource = []PlannedChange{}, []PlannedChange{}, []PlannedEvent{}, SourceSelf
	if rep.Scaling.Enabled {
		// The plan is the leader's on a follower: its reason is the one
		// that matters.
		if ch, ok := waitingChange(l, rep.Scaling.Plan, rep.Scaling.Desired); ok {
			pi.Waiting = append(pi.Waiting, ch)
		}
	}
	if !ps.enabled {
		pi.Note = i18n.T(l, "planned.note.disabled")
		return
	}
	pi.Enabled = ps.ok
	pi.Note = ps.note.In(l)
	pi.StartGraceSeconds, pi.StopGraceSeconds, pi.RecentKeepSeconds = secp(ps.startGrace), secp(ps.stopGrace), secp(ps.keep)
	pi.Recent = localizeEvents(ps.events, l)
	if src := in.leadSource(); src == SourceLeader {
		// The leader's list first (only it removes slots), completed with
		// what this replica saw itself: a leader that started or took over
		// after a change has not seen it, and the follower's own record must
		// not be hidden behind its empty list.
		pi.Recent = mergeEvents(localizeEvents(in.lead.state.Scaling.Recent, l), pi.Recent)
		pi.RecentSource = SourceLeader
	} else if src == SourceUnknown {
		pi.RecentSource = SourceSelf // the leader did not answer — our own (without slot removal)
	}
	if !ps.ok {
		if len(transit) == 0 {
			return
		}
		// No computation of its own yet: only what the fresh lists show
		// (plannedTransit), nothing remembered from an older computation.
		ps.transit, ps.depart = transit, nil
	}
	// Instances whose slot an agent refuses are not "starting": waiting does
	// not help them (the cause is on the server), so their phase says so
	// and the start grace no longer covers their problems.
	refused := refusedPhases(rep)
	if len(refused) > 0 {
		transit = maps.Clone(transit)
		for name := range refused {
			delete(transit, name)
		}
	}

	// Stopping normally (the pod still exists).
	type grp struct {
		ch    PlannedChange
		cause i18n.Message // ch.Cause
		text  i18n.Message // a ready text (mode switch, rollout)
		ds    bool         // a leaving DaemonSet instance
		since time.Time
		dl    time.Time
	}
	groups := map[string]*grp{}
	var order []string
	group := func(key string, ch PlannedChange, cause i18n.Message, since, dl time.Time) *grp {
		g := groups[key]
		if g == nil {
			g = &grp{ch: ch, cause: cause, since: since, dl: dl}
			g.ch.Instances, g.ch.Suppressed, g.ch.Upstreams = []string{}, []string{}, []string{}
			groups[key] = g
			order = append(order, key)
		}
		if since.Before(g.since) {
			g.since = since
		}
		if dl.After(g.dl) {
			g.dl = dl
		}
		return g
	}
	// The mode switch and the rollout are one line each (the instances in
	// transition are in its list).
	var swG, roG *grp
	if sw := rep.Scaling.Switch; sw.InProgress {
		since, dl := now, time.Time{}
		if sw.Since != nil {
			since = *sw.Since
		}
		if sw.Deadline != nil {
			dl = *sw.Deadline
		}
		swG = group("switch", PlannedChange{Kind: PlanKindModeSwitch, Initiator: InitConfig}, i18n.Plain(in.cfg.Scaling.setting("mode")+": "+in.cfg.Scaling.Mode), since, dl)
		swG.text = i18n.Plain(sw.Text)
		swG.ch.Overdue = sw.Overdue
	}
	if ro := rep.Rollout; ro.Mode == "controller" && ro.Phase != RolloutIdle && ro.Phase != RolloutDone && ro.Phase != RolloutOff && ro.Phase != RolloutUnknown && ro.Phase != RolloutBlocked && ro.Phase != RolloutPending {
		since, dl := now, time.Time{}
		if ro.StartedAt != nil {
			since = *ro.StartedAt
		}
		if ro.Deadline != nil && ro.Phase != RolloutWaiting {
			dl = *ro.Deadline
		}
		cause := i18n.M("planned.cause.rollout_git", "version", ro.Target.Version)
		if in.cfg.Scaling.fromEgress() {
			cause = i18n.M("planned.cause.rollout_egress", "version", ro.Target.Version)
		}
		roG = group("rollout", PlannedChange{Kind: PlanKindRollout, Initiator: InitRollout}, cause, since, dl)
		// The rollout block keeps its messages: its phase in the report language.
		roG.text = i18n.Plain(ro.In(l).PhaseText)
		roG.ch.Overdue = ro.Phase == RolloutStopped
		for _, n := range []string{ro.Focus, ro.Next} {
			if n != "" && !slices.Contains(roG.ch.Instances, n) && (n == ro.Focus || ro.Phase == RolloutCanary || ro.Phase == RolloutPromoting) {
				roG.ch.Instances = append(roG.ch.Instances, n)
			}
		}
	}
	for _, name := range sortedKeysOf(ps.depart) {
		r := ps.depart[name]
		if !r.stoppedAt.IsZero() {
			continue
		}
		if r.ds && swG != nil {
			swG.ch.Instances = append(swG.ch.Instances, name)
			continue
		}
		g := group(fmt.Sprintf("down|%d|%d|%s", r.from, r.to, r.cause), PlannedChange{Kind: PlanKindScaleDown, Initiator: r.initiator,
			From: intp(r.from), To: intp(r.to)}, r.cause, r.since, r.since.Add(ps.stopGrace))
		g.ch.Instances = append(g.ch.Instances, name)
		if r.ds {
			g.ds = true // the text is built below
		}
	}
	// The slots of stopped instances are being removed.
	for _, up := range rep.Upstreams {
		if up.Agent == nil {
			continue
		}
		for _, sl := range up.Agent.OrphanSlots {
			if !sl.Planned {
				continue
			}
			inst := sl.Slot[strings.LastIndex(sl.Slot, "/")+1:]
			r := ps.depart[inst]
			since := now
			if !r.stoppedAt.IsZero() {
				since = r.stoppedAt
			}
			g := group("cleanup|"+inst, PlannedChange{Kind: PlanKindCleanup, Initiator: cmp.Or(r.initiator, InitController),
				Instances: []string{inst}}, i18n.M("planned.cause.stopped", "instance", inst), since, time.Time{})
			if !slices.Contains(g.ch.Instances, inst) {
				g.ch.Instances = append(g.ch.Instances, inst)
			}
			g.ch.Upstreams = append(g.ch.Upstreams, up.Name)
		}
	}
	// Transitions of instances in the desired set.
	for _, name := range sortedKeysOf(ps.transit) {
		r := ps.transit[name]
		if done[name] {
			continue
		}
		switch {
		case swG != nil && (r.kind == PlanKindModeSwitch || r.kind == PlanKindScaleUp && rep.Scaling.Switch.To == SetStatefulSet):
			if !slices.Contains(swG.ch.Instances, name) {
				swG.ch.Instances = append(swG.ch.Instances, name)
			}
			continue
		case roG != nil && r.kind == PlanKindRollout:
			if !slices.Contains(roG.ch.Instances, name) {
				roG.ch.Instances = append(roG.ch.Instances, name)
			}
			continue
		}
		key := fmt.Sprintf("%s|%s", r.kind, r.causeText())
		ch := PlannedChange{Kind: r.kind, Initiator: r.initiator}
		if r.kind == PlanKindScaleUp && ordinal(ps.prefix, name) >= 0 {
			ch.From, ch.To = intp(r.from), intp(r.to) // a DaemonSet instance has no instance count
			key += fmt.Sprintf("|%d|%d", r.from, r.to)
		}
		g := group(key, ch, r.causeText(), r.since, r.deadline)
		g.ch.Instances = append(g.ch.Instances, name)
		if _, ok := transit[name]; !ok {
			g.ch.Overdue = true
		}
	}

	// Remove the problems caused by transitions within their time limit.
	suppressed := map[string][]string{} // name → codes
	missingOK := 0
	for name := range transit {
		if !visible[name] {
			missingOK++
		}
	}
	keepIssues := rep.Issues[:0:0]
	for _, is := range rep.Issues {
		switch {
		case is.Kind == IssueInstancesMissing && rep.Summary.InstancesMissing <= missingOK:
			for name := range transit {
				if !visible[name] {
					suppressed[name] = append(suppressed[name], is.Kind)
				}
			}
			continue
		case slices.Contains(suppressible, is.Kind) && len(is.Instances) > 0:
			rest := slices.DeleteFunc(slices.Clone(is.Instances), func(n string) bool { _, ok := transit[n]; return ok })
			for _, n := range is.Instances {
				if _, ok := transit[n]; ok {
					suppressed[n] = append(suppressed[n], is.Kind)
				}
			}
			if len(rest) == 0 {
				continue
			}
			if len(rest) < len(is.Instances) && is.Kind == IssueUpstreamPartial && len(is.Upstreams) == 1 {
				is.Instances = rest
				is.Text = i18n.T(l, "report.issue.upstream_partial", "upstream", is.Upstreams[0], "names", strings.Join(rest, ", "))
			}
		}
		keepIssues = append(keepIssues, is)
	}
	rep.Issues = keepIssues

	// Texts of the changes.
	for _, key := range order {
		g := groups[key]
		ch := g.ch
		ch.Cause = g.cause.In(l)
		ch.Since = ptrTime(g.since)
		if !g.dl.IsZero() {
			ch.Deadline = ptrTime(g.dl)
		}
		ch.ElapsedSeconds, ch.ElapsedText = elapsedIn(l, now, &g.since)
		var codes []string
		for _, n := range ch.Instances {
			codes = append(codes, suppressed[n]...)
		}
		slices.Sort(codes)
		ch.Suppressed = nonNil(slices.Compact(codes))
		slices.Sort(ch.Upstreams)
		ch.Upstreams = slices.Compact(ch.Upstreams)
		insts := strings.Join(ch.Instances, ", ")
		var elapsed any = ch.ElapsedText
		allRefused := len(ch.Instances) > 0 && !slices.ContainsFunc(ch.Instances, func(n string) bool { _, ok := refused[n]; return !ok })
		if ch.Deadline != nil && !allRefused {
			// (an instance the agent refuses does not count against the
			// time limit: waiting does not bring its slot)
			elapsed = i18n.M("planned.elapsed_limit", "elapsed", ch.ElapsedText, "limit", i18n.Age(g.dl.Sub(g.since)))
		}
		var text i18n.Message
		switch {
		case ch.Kind == PlanKindModeSwitch, key == "rollout":
			text = g.text // the text comes from the switch / the rollout
		case ch.Kind == PlanKindScaleDown && g.ds:
			text = i18n.M("planned.change.ds_down", "instances", insts, "cause", g.cause, "elapsed", ch.ElapsedText)
		case ch.Kind == PlanKindScaleDown:
			text = i18n.M("planned.change.scale_down", "from", *ch.From, "to", *ch.To, "cause", g.cause, "instances", insts, "elapsed", ch.ElapsedText)
		case ch.Kind == PlanKindScaleUp && ch.From != nil:
			text = i18n.M("planned.change.scale_up", "from", *ch.From, "to", *ch.To, "cause", g.cause, "instances", insts,
				"phases", phases(ps, ch.Instances, refused, l), "elapsed", elapsed)
		case ch.Kind == PlanKindScaleUp:
			text = i18n.M("planned.change.ds_up", "cause", g.cause, "instances", insts, "phases", phases(ps, ch.Instances, refused, l), "elapsed", elapsed)
		case ch.Kind == PlanKindRollout:
			text = i18n.M("planned.change.rollout", "instances", insts, "phases", phases(ps, ch.Instances, refused, l), "elapsed", elapsed)
		case ch.Kind == PlanKindMaintenance:
			text = i18n.M("planned.change.maintenance", "cause", g.cause, "instances", insts, "phases", phases(ps, ch.Instances, refused, l), "elapsed", elapsed)
		case ch.Kind == PlanKindCleanup:
			text = i18n.M("planned.change.cleanup", "instances", insts, "upstreams", strings.Join(ch.Upstreams, ", "))
		}
		if ch.Overdue && ch.Kind != PlanKindModeSwitch && key != "rollout" {
			text = i18n.M("planned.change.overdue", "text", text, "limit", i18n.Age(g.dl.Sub(g.since)))
		}
		ch.Text = text.In(l)
		pi.Changes = append(pi.Changes, ch)
	}
	for _, ch := range pi.Changes {
		if !ch.Overdue {
			pi.Changing = true
		}
		rep.add(SeverityNote, IssuePlannedChange, i18n.T(l, "planned.issue", "text", ch.Text), ch.Instances, ch.Upstreams)
	}
}

// phases are the phases of the instances in words, in language l:
// "starting", "waiting for a node: …"; refused: the phase of an instance
// whose slot an agent refuses.
func phases(ps plannedSnap, names []string, refused map[string]i18n.Message, l i18n.Lang) string {
	var out []string
	for _, n := range names {
		ph := ps.transit[n].phaseText().In(l)
		if m, ok := refused[n]; ok {
			ph = m.In(l)
		}
		if !slices.Contains(out, ph) {
			out = append(out, ph)
		}
	}
	return strings.Join(out, "; ")
}

// refusedPhases is the phase of every instance whose slot an agent refuses
// for a cause that waiting does not remove (not the passing busy): "the
// agent at vpn-1 refuses its slot: the slot limit … is reached".
func refusedPhases(rep *Report) map[string]i18n.Message {
	out := map[string]i18n.Message{}
	id := ClientIdentity{Kind: rep.Accounts.ClientIdentityKind, Value: rep.Accounts.ClientIdentity}
	for _, t := range rep.Tunnels {
		a := t.Account
		if a == nil || a.Refused == "" || a.Refused == IssueAgentBusy {
			continue
		}
		if _, ok := out[t.Instance]; ok {
			continue
		}
		code := ""
		for _, u := range rep.Upstreams {
			if u.Name != t.Upstream || u.Agent == nil {
				continue
			}
			for _, r := range u.Agent.SlotRefusals {
				if r.Kind == a.Refused {
					code = r.Code
				}
			}
		}
		out[t.Instance] = i18n.M("planned.phase.refused", "upstream", t.Upstream, "why", refusalShort(a.Refused, code, id))
	}
	return out
}

// addConfigWaitIn records that a new configuration is reaching the
// controller replicas: within scaling.config_wait this is a planned change.
// Texts are in language l.
func addConfigWaitIn(rep *Report, l i18n.Lang, wait time.Duration, since time.Time, now time.Time) bool {
	if since.IsZero() || wait == 0 {
		return false
	}
	el := now.Sub(since)
	ch := PlannedChange{Kind: PlanKindConfig, Initiator: InitConfig, Cause: i18n.T(l, "planned.cause.config"),
		Instances: []string{}, Upstreams: []string{}, Suppressed: []string{}, Since: ptrTime(since), Deadline: ptrTime(since.Add(wait))}
	ch.ElapsedSeconds, ch.ElapsedText = elapsedIn(l, now, &since)
	ch.Text = i18n.T(l, "planned.change.config_wait", "elapsed", i18n.Age(el), "wait", i18n.Age(wait))
	if el > wait {
		ch.Overdue = true
		ch.Text = i18n.T(l, "planned.change.config_overdue", "wait", i18n.Age(wait))
	}
	rep.Planned.Changes = append(rep.Planned.Changes, ch)
	if !ch.Overdue {
		rep.Planned.Changing = true
	}
	return !ch.Overdue
}

func secp(d time.Duration) *float64 {
	if d == 0 {
		return nil
	}
	return ptrF(d.Seconds())
}

func nonNilEvents(e []PlannedEvent) []PlannedEvent {
	if e == nil {
		return []PlannedEvent{}
	}
	return slices.Clone(e)
}
