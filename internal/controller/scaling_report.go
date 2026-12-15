package controller

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// Scaling issue codes in issues[] (docs/reference.md, table of codes).
const (
	IssueScalingAPIError       = "scaling_api_error"      // Kubernetes API unavailable / data stale (degraded with manage: true, else note)
	IssueScalingForbidden      = "scaling_forbidden"      // no permission in the API (401/403) (degraded with manage: true, else note)
	IssueScalingPending        = "scaling_pending"        // note: the number of instances differs from the desired one, the change is postponed (why: in the text)
	IssueScalingFailed         = "scaling_failed"         // note: the last change of the number of instances failed (on the leader)
	IssueInstanceUnschedulable = "instance_unschedulable" // note: an instance is Pending, no suitable node
	IssueInstanceStuck         = "instance_stuck"         // degraded: an instance is terminating on an unavailable node, the StatefulSet will not recreate it
	IssueScalingListsPending   = "scaling_lists_pending"  // note: the controller has just started and is reading its lists from the Kubernetes API (listsStarting)
)

// ScalingInfo is /status -> scaling: managing the number of instances.
//
// Human-readable texts are rendered in the language of the request. Texts a
// follower controller replica relays from the leader (/v1/replica) also
// carry <field>_code and <field>_params (i18n.Encode), so the follower can
// render them in its reader's language.
type ScalingInfo struct {
	Enabled     bool   `json:"enabled"` // the scaling block is in the configuration
	Mode        string `json:"mode"`    // fixed | daemonset | ""
	Manage      bool   `json:"manage"`  // false: dry run
	StatefulSet string `json:"statefulset"`
	Namespace   string `json:"namespace"`
	Leader      bool   `json:"leader"` // this controller replica may change the number of instances
	LeaderNote  string `json:"leader_note"`

	Desired           *int           `json:"desired"`        // null: not evaluated yet
	DesiredSource     string         `json:"desired_source"` // count | daemonset | ""
	DesiredText       string         `json:"desired_text"`
	DesiredTextCode   string         `json:"desired_text_code,omitempty"`
	DesiredTextParams map[string]any `json:"desired_text_params,omitempty"`
	Min               int            `json:"min"`
	Max               *int           `json:"max"` // null: no limit
	// Clamped (and its code): deprecated, always "" (the min/max limit of
	// the removed per-node mode); kept because /status fields are only added.
	Clamped       string         `json:"clamped"`
	ClampedCode   string         `json:"clamped_code,omitempty"`
	ClampedParams map[string]any `json:"clamped_params,omitempty"`
	EligibleNodes []string       `json:"eligible_nodes"` // nodes eligible now (after the grace period)
	// Capacity (fixed, respect_capacity): requested is the count setting;
	// capacity is how many nodes can take an instance under the "one
	// instance per node" rule (null: not taken into account or unknown, why:
	// capacity_text); desired is the min of them.
	Requested          *int           `json:"requested"`
	Capacity           *int           `json:"capacity"`
	CapacityNodes      []string       `json:"capacity_nodes"`
	CapacityText       string         `json:"capacity_text"`
	CapacityTextCode   string         `json:"capacity_text_code,omitempty"`
	CapacityTextParams map[string]any `json:"capacity_text_params,omitempty"`
	OnePerNode         bool           `json:"one_per_node"`      // pod template: required podAntiAffinity on hostname
	MaintenanceNodes   []string       `json:"maintenance_nodes"` // nodes under maintenance (cordon / maintenance taint)
	// ExpectedInstances is the expected number for the verdict
	// (= summary.instances_expected) and where it comes from: statefulset
	// (spec.replicas), desired, min.
	ExpectedInstances int    `json:"expected_instances"`
	ExpectedSource    string `json:"expected_source"`

	Actual  *ScalingReplicas `json:"actual"` // the StatefulSet by the API data; null: not read
	Pods    []ScalingPod     `json:"pods"`
	Nodes   []ScalingNode    `json:"nodes"` // the nodes (daemonset, fixed capacity); [] if not read
	Rollout ScalingRollout   `json:"rollout"`
	Plan    ScalingPlan      `json:"plan"`
	// PlanSource is whose plan this is: self (this replica) or leader (on a
	// follower: the plan of the leader, which decides; its age:
	// controller.leader_state).
	PlanSource string `json:"plan_source"`

	LastAction *ScalingAction  `json:"last_action"`
	Actions    []ScalingAction `json:"actions"` // the latest changes by the leader controller replica, newest first (up to 20)
	// ActionsSource is where last_action and actions come from: self, leader
	// (on a follower) or unknown (a follower whose leader did not respond:
	// the actions are unknown, not "none").
	ActionsSource string     `json:"actions_source"`
	API           ScalingAPI `json:"api"`
	EvalAt        *time.Time `json:"evaluated_at"`

	// DaemonSet is the instances' DaemonSet (daemonset mode and switching);
	// null: the DaemonSet list is not read (no scaling block).
	DaemonSet *ScalingDaemonSet `json:"daemonset"`
	// Switch is the mode switch fixed <-> daemonset.
	Switch ScalingSwitch `json:"switch"`
	// Deprecated: deprecated field, always "" (it named the deprecated mode
	// per-node, removed in 1.9.0); kept because /status fields are only added.
	Deprecated string `json:"deprecated"`
	// ConfigMounts: the ConfigMaps the pods of the object mount, by this
	// replica's own pod lists (since 1.9.2; without a scaling block nothing
	// is known).
	ConfigMounts *ScalingConfigMounts `json:"config_mounts"`
}

// ScalingConfigMounts is which ConfigMaps the pods of the object mount
// (configMap and projected volumes): every pod in the list, whatever its
// phase, a terminating one included (a pod leaves the list only once the
// kubelet has stopped it and unmounted its volumes). The operator deletes the
// configuration of an earlier generation only when no pod mounts it.
type ScalingConfigMounts struct {
	// InstancesKnown: the instances' pod list (the StatefulSet's selector:
	// StatefulSet and DaemonSet pods) is read and fresh; Instances are the
	// ConfigMaps its pods mount.
	InstancesKnown bool     `json:"instances_known"`
	Instances      []string `json:"instances"`
	// ControllersKnown: the list of the controller's own pods
	// (scaling.controller_selector) is read and fresh; Controllers are the
	// ConfigMaps they mount. Never known without the selector.
	ControllersKnown bool     `json:"controllers_known"`
	Controllers      []string `json:"controllers"`
}

// configMounts is the ConfigMaps the pods of a list mount (sorted, no repeats).
func configMounts(pods []kPod) []string {
	out := []string{}
	for i := range pods {
		for _, cm := range pods[i].configMaps() {
			if !slices.Contains(out, cm) {
				out = append(out, cm)
			}
		}
	}
	slices.Sort(out)
	return out
}

// ScalingDaemonSet is the instances' DaemonSet by the API data and what the
// controller does with it.
type ScalingDaemonSet struct {
	Name    string `json:"name"`
	Known   bool   `json:"known"`   // the DaemonSet list was received
	Exists  bool   `json:"exists"`  // the object exists
	Managed bool   `json:"managed"` // created by the controller (annotation watari.ifzenelse.space/owner)
	Foreign bool   `json:"foreign"` // exists, but not the controller's: not touched
	// ExpectedNodes are the nodes where an instance should run (the instance
	// name is the node).
	ExpectedNodes []string `json:"expected_nodes"`
	// Excluded are the nodes excluded from the DaemonSet (shrinking one at a
	// time when switching back); BadNames are nodes whose name cannot be an
	// instance name.
	Excluded []string `json:"excluded"`
	BadNames []string `json:"bad_names"`
	// The object's state: the DaemonSet status.
	DesiredScheduled int `json:"desired_scheduled"`
	CurrentScheduled int `json:"current_scheduled"`
	Ready            int `json:"ready"`
	Available        int `json:"available"`
	UpdatedScheduled int `json:"updated_scheduled"`
	Misscheduled     int `json:"misscheduled"`
	// Maintenance are the expected nodes under maintenance (the instance
	// runs until the node shuts down).
	Maintenance    []string      `json:"maintenance"`
	UpdateStrategy string        `json:"update_strategy"`
	TemplateHash   string        `json:"template_hash"` // the StatefulSet template the object was derived from
	TargetHash     string        `json:"target_hash"`   // the StatefulSet template hash now
	Synced         bool          `json:"synced"`        // the object matches the one derived from the template
	CreatedAt      *time.Time    `json:"created_at"`
	Error          string        `json:"error"` // cannot be derived from the template: why
	Plan           ScalingDSPlan `json:"plan"`
}

// ScalingDSPlan is what the controller would do with the DaemonSet.
type ScalingDSPlan struct {
	Action      string `json:"action"` // "" | create | update | exclude | delete
	Node        string `json:"node"`   // exclude: the node
	Reason      string `json:"reason"`
	Blocked     bool   `json:"blocked"`
	BlockedBy   string `json:"blocked_by"`
	BlockedText string `json:"blocked_text"`
}

// ScalingSwitch is the mode switch.
type ScalingSwitch struct {
	InProgress bool       `json:"in_progress"`
	From       string     `json:"from"` // statefulset | daemonset
	To         string     `json:"to"`
	Text       string     `json:"text"`
	NewReady   int        `json:"new_ready"` // healthy instances of the new set
	NewTotal   int        `json:"new_total"`
	OldLeft    int        `json:"old_left"` // instances of the old set left
	NotReady   []string   `json:"not_ready"`
	Since      *time.Time `json:"since"`
	Deadline   *time.Time `json:"deadline"`
	Overdue    bool       `json:"overdue"`
}

// ScalingReplicas is the StatefulSet by the API data.
type ScalingReplicas struct {
	Spec            int    `json:"spec"`      // spec.replicas
	Current         int    `json:"current"`   // status.replicas: pods created
	Ready           int    `json:"ready"`     // ready
	Available       int    `json:"available"` // ready longer than minReadySeconds
	Updated         int    `json:"updated"`   // on updateRevision
	CurrentRevision string `json:"current_revision"`
	UpdateRevision  string `json:"update_revision"`
	// Partition is informational: rollingUpdate.partition as read from the
	// StatefulSet (0 without one). The controller does not follow it: it
	// runs rollouts only with updateStrategy OnDelete.
	Partition           int    `json:"partition"`
	Generation          int64  `json:"generation"`
	ObservedGeneration  int64  `json:"observed_generation"`
	MinReadySeconds     int    `json:"min_ready_seconds"`
	PodManagementPolicy string `json:"pod_management_policy"`
}

// ScalingPod is an instance by the API data.
type ScalingPod struct {
	// Name is the pod name (for the StatefulSet also the instance name).
	Name string `json:"name"`
	// Instance is the instance name: for the StatefulSet the pod name, for
	// the DaemonSet the node name.
	Instance string `json:"instance"`
	// Set is the set of instances: statefulset | daemonset.
	Set        string `json:"set"`
	Ordinal    int    `json:"ordinal"`
	Node       string `json:"node"`
	Phase      string `json:"phase"`
	State      string `json:"state"` // ready | starting | unschedulable | pending | terminating | stuck | failed | missing
	StatusText string `json:"status_text"`
	Ready      bool   `json:"ready"`
	Available  bool   `json:"available"` // ready longer than minReadySeconds
	Revision   string `json:"revision"`
	// SchedulerMessage is the scheduler's raw text (Pending), as received
	// from Kubernetes; status_text says it in one clear line.
	SchedulerMessage string `json:"scheduler_message"`
	// Planned: the instance is in a planned transition: scale_up | rollout |
	// maintenance; "" if not.
	Planned string `json:"planned"`
	// Version is the pod template version (image tag); OnTarget: on the
	// version git declares (the StatefulSet template).
	Version  string `json:"version"`
	OnTarget bool   `json:"on_target"`

	status i18n.Message // StatusText before rendering
}

// StatusMsg is the instance's state in words (StatusText before rendering).
func (p ScalingPod) StatusMsg() i18n.Message {
	if p.status.IsZero() {
		return i18n.Plain(p.StatusText)
	}
	return p.status
}

// ScalingNode is a node (daemonset, fixed capacity).
type ScalingNode struct {
	Name        string     `json:"name"`
	Eligible    bool       `json:"eligible"`     // counted as eligible (after the grace period)
	EligibleNow bool       `json:"eligible_now"` // eligible by the current data
	ChangeAt    *time.Time `json:"change_at"`    // when eligible becomes eligible_now (grace in progress); null: they match
	Reasons     []string   `json:"reasons"`      // why not eligible by the current data
	Present     bool       `json:"present"`      // in the API list
	Ready       bool       `json:"ready"`
	Schedulable bool       `json:"schedulable"`
	Instances   []string   `json:"instances"` // instances on the node
	// State for people: eligible, maintenance (cordon or a maintenance
	// taint), not_ready, ineligible (not for instances: labels, a role
	// taint), absent (not in the cluster); StatusText says it in words.
	State      string `json:"state"`
	StatusText string `json:"status_text"`
	// Capable: can take an instance once maintenance and NotReady are over
	// (fixed capacity).
	Capable bool `json:"capable"`

	status  i18n.Message   // StatusText before rendering
	closed  bool           // maintenance only because of a taint without maintenance markers
	reasons []i18n.Message // Reasons before rendering
}

// ScalingRollout tells whether a rolling update of the StatefulSet is in
// progress.
type ScalingRollout struct {
	InProgress bool   `json:"in_progress"`
	Text       string `json:"text"`
}

// ScalingPlan is what the controller would do now and why it does not. It
// is relayed from the leader to a follower (/v1/replica): every text also
// has its _code and _params.
type ScalingPlan struct {
	Action            string         `json:"action"` // none | scale_up | scale_down
	From              *int           `json:"from"`
	To                *int           `json:"to"`
	Reason            string         `json:"reason"`
	ReasonCode        string         `json:"reason_code,omitempty"`
	ReasonParams      map[string]any `json:"reason_params,omitempty"`
	Replacement       bool           `json:"replacement"` // scaling down reshuffles an instance (a waiting one takes the freed node)
	Blocked           bool           `json:"blocked"`
	BlockedBy         string         `json:"blocked_by"` // code (docs/reference.md): dry_run, follower, rollout, interval, not_ready...
	BlockedText       string         `json:"blocked_text"`
	BlockedTextCode   string         `json:"blocked_text_code,omitempty"`
	BlockedTextParams map[string]any `json:"blocked_text_params,omitempty"`
	NextAllowed       *time.Time     `json:"next_allowed_at"` // change_interval
	LastChange        *time.Time     `json:"last_change_at"`  // the last change (managedFields or our own)
	// Cause, Initiator: why the change is needed and who initiated it:
	// config (a setting in git), node (a node), rollout, manual
	// (spec.replicas changed by someone else), controller.
	Cause       string         `json:"cause"`
	CauseCode   string         `json:"cause_code,omitempty"`
	CauseParams map[string]any `json:"cause_params,omitempty"`
	Initiator   string         `json:"initiator"`
	// ConfigWait: the controller replicas have different configurations:
	// waiting for the other replica (or the wait has expired).
	ConfigWait       string         `json:"config_wait"`
	ConfigWaitCode   string         `json:"config_wait_code,omitempty"`
	ConfigWaitParams map[string]any `json:"config_wait_params,omitempty"`
	// Waiting: why the change waits, for people (one sentence per
	// blocked_by code, the setting named as the person knows it); "" when
	// nothing waits. NotBefore: the earliest time it can be made, when that
	// is known in advance (change_interval); null otherwise.
	Waiting       string         `json:"waiting"`
	WaitingCode   string         `json:"waiting_code,omitempty"`
	WaitingParams map[string]any `json:"waiting_params,omitempty"`
	NotBefore     *time.Time     `json:"not_before"`
	// Manual: the count was edited after the previous change, so
	// change_interval does not apply to this change.
	Manual bool `json:"manual"`
}

// localized re-renders the plan's texts in l from their codes (a plan
// received from the leader); without a code a text stays as received.
func (p ScalingPlan) localized(l i18n.Lang) ScalingPlan {
	p.Reason = relayText(l, p.ReasonCode, p.ReasonParams, p.Reason)
	p.BlockedText = relayText(l, p.BlockedTextCode, p.BlockedTextParams, p.BlockedText)
	p.Cause = relayText(l, p.CauseCode, p.CauseParams, p.Cause)
	p.ConfigWait = relayText(l, p.ConfigWaitCode, p.ConfigWaitParams, p.ConfigWait)
	p.Waiting = relayText(l, p.WaitingCode, p.WaitingParams, p.Waiting)
	return p
}

// ScalingAction is a change of the number of instances (or of the
// DaemonSet, or an eviction). Actions are kept in memory with their texts
// as Messages and relayed from the leader to a follower: reason, cause and
// error also carry _code and _params.
type ScalingAction struct {
	At           time.Time      `json:"at"`
	Action       string         `json:"action"`
	From         int            `json:"from"`
	To           int            `json:"to"`
	Reason       string         `json:"reason"`
	ReasonCode   string         `json:"reason_code,omitempty"`
	ReasonParams map[string]any `json:"reason_params,omitempty"`
	Replacement  bool           `json:"replacement"`
	By           string         `json:"by"` // the controller replica (pod name)
	Result       string         `json:"result"`
	Error        string         `json:"error"`
	ErrorCode    string         `json:"error_code,omitempty"`
	ErrorParams  map[string]any `json:"error_params,omitempty"`
	Cause        string         `json:"cause"` // why (in words)
	CauseCode    string         `json:"cause_code,omitempty"`
	CauseParams  map[string]any `json:"cause_params,omitempty"`
	Initiator    string         `json:"initiator"` // config | node | rollout | manual | controller

	reason, cause i18n.Message // the texts before rendering (actions of this replica)
	err           error
}

// newScalingAction records a successful action; Reason and Cause are filled
// in English with their codes (the report renders them in the reader's
// language).
func newScalingAction(at time.Time, action string, from, to int, reason, cause i18n.Message, initiator, by string) ScalingAction {
	a := ScalingAction{At: at.UTC(), Action: action, From: from, To: to, By: by, Result: "ok", Initiator: initiator,
		reason: reason, cause: cause}
	a.Reason, a.ReasonCode, a.ReasonParams = wireText(i18n.Default, reason)
	a.Cause, a.CauseCode, a.CauseParams = wireText(i18n.Default, cause)
	return a
}

// setError marks the action as failed.
func (a *ScalingAction) setError(err error) {
	a.Result, a.err, a.Error = "error", err, err.Error()
	a.ErrorCode, a.ErrorParams = i18n.EncodeErr(err)
}

// ReasonMsg is the action's reason as a Message (also for an action
// received from the leader).
func (a ScalingAction) ReasonMsg() i18n.Message {
	if !a.reason.IsZero() {
		return a.reason
	}
	return i18n.Decode(a.ReasonCode, a.ReasonParams, a.Reason)
}

// CauseMsg is the action's cause as a Message.
func (a ScalingAction) CauseMsg() i18n.Message {
	if !a.cause.IsZero() {
		return a.cause
	}
	return i18n.Decode(a.CauseCode, a.CauseParams, a.Cause)
}

// ErrorMsg is the action's error as a Message (zero: no error).
func (a ScalingAction) ErrorMsg() i18n.Message {
	if a.err != nil {
		return i18n.ErrMessage(a.err)
	}
	return i18n.Decode(a.ErrorCode, a.ErrorParams, a.Error)
}

// localized returns the action with its texts rendered in l (the codes stay).
func (a ScalingAction) localized(l i18n.Lang) ScalingAction {
	a.Reason, a.Cause, a.Error = a.ReasonMsg().In(l), a.CauseMsg().In(l), a.ErrorMsg().In(l)
	return a
}

// wireText renders m in l and returns its transport form (code and params).
func wireText(l i18n.Lang, m i18n.Message) (text, code string, params map[string]any) {
	code, params = i18n.Encode(m)
	return m.In(l), code, params
}

// relayText re-renders in l a text received with its code; without a code
// (an older peer) or with an unknown one, the text is kept as received.
func relayText(l i18n.Lang, code string, params map[string]any, text string) string {
	if code == "" {
		return text
	}
	return i18n.Decode(code, params, text).In(l)
}

// ScalingAPI is the access to the Kubernetes API.
type ScalingAPI struct {
	OK bool `json:"ok"`
	// Pending: the controller has just started its lists and has not read
	// them yet (none has failed); not an error (since 1.9.3).
	Pending     bool        `json:"pending"`
	Error       string      `json:"error"`
	Forbidden   bool        `json:"forbidden"`
	StatefulSet ScalingList `json:"statefulset"`
	Pods        ScalingList `json:"pods"`
	Nodes       ScalingList `json:"nodes"` // not read in fixed without permission (used: false)
	DaemonSet   ScalingList `json:"daemonset"`
}

// ScalingList is the state of one list (list + watch).
type ScalingList struct {
	Used      bool       `json:"used"` // the list is being read
	Synced    bool       `json:"synced"`
	Fresh     bool       `json:"fresh"`
	Watching  bool       `json:"watching"`
	LastOKAt  *time.Time `json:"last_ok_at"`
	Error     string     `json:"error"`
	ErrorAt   *time.Time `json:"error_at"`
	Relists   uint64     `json:"relists"` // lists repeated after 410 Gone
	Forbidden bool       `json:"forbidden"`
}

// scalingView is the snapshot for the report.
type scalingView struct {
	enabled bool
	ns      string
	lead    leadership
	leadAt  time.Time
	plan    scalePlan
	evalAt  time.Time
	actions []ScalingAction
	stsSt   refState
	podsSt  refState
	nodesSt *refState
	dsSt    *refState
	kcErr   error
	expN    int
	expSrc  string
	// expPending: expN is not known yet: the lists it comes from have not
	// been started, read or evaluated (expectedPendingLocked).
	expPending bool
	stsN       int                  // expected number of StatefulSet instances (without the DaemonSet)
	created    map[string]time.Time // instance -> creation of its current pod
	// gaps: instances of a controller-run rollout whose pod is being
	// replaced by the fresh pod list (rolloutGapsLocked).
	gaps    map[string]transitRec
	planned plannedSnap
	ro      rolloutMemory
	health  healthSnap
	swSince time.Time
	// The ConfigMaps the pods mount and the state of the lists they come
	// from (nil: the list is not running).
	instMounts, ctlMounts []string
	instSt, ctlSt         *refState
	// listsPending: the lists the controller judges the instances by have
	// been started and are not read yet, and none of them has failed;
	// listsSince: when they were started (listsStarting).
	listsPending bool
	listsSince   time.Time
}

func (s *scaler) view(cfg *Config) scalingView {
	var v scalingView
	if cfg.Scaling != nil {
		v.expN, v.expSrc = s.c.expected(cfg)
		v.stsN = s.c.expectedForAccounts(cfg)
		v.created = s.podCreated(cfg)
		if n, ok := s.specReplicas(); ok {
			v.stsN = n
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v.ro = s.ro.snapshot()
	v.health, v.swSince = s.health, s.switchSince
	if s.ds != nil {
		_, st := s.ds.snapshot()
		v.dsSt = &st
	}
	v.enabled, v.ns, v.lead, v.leadAt, v.plan, v.evalAt, v.kcErr = s.enabled, s.ns, s.lead, s.leadAt, s.plan, s.evalAt, s.kcErr
	v.actions = slices.Clone(s.actions)
	v.planned = s.pl.snap(cfg.Scaling)
	v.gaps = s.rolloutGapsLocked(cfg, s.c.now())
	if exists, ours, ex := s.dsLiveLocked(); exists && ours && (cfg.Scaling == nil || cfg.Scaling.Mode != ScaleDaemonSet) {
		for _, n := range ex {
			if !slices.Contains(v.planned.prevDSExpected, n) {
				continue
			}
			v.planned.dsOut[n] = true // excluded just now: leaving
		}
	}
	if s.sts != nil {
		_, v.stsSt = s.sts.snapshot()
	}
	if s.pods != nil {
		var pods []kPod
		pods, v.podsSt = s.pods.snapshot()
		st := v.podsSt
		v.instMounts, v.instSt = configMounts(pods), &st
	}
	if s.ctlPods != nil {
		pods, st := s.ctlPods.snapshot()
		v.ctlMounts, v.ctlSt = configMounts(pods), &st
	}
	if s.nodes != nil {
		_, st := s.nodes.snapshot()
		v.nodesSt = &st
	}
	v.listsSince = s.listsSince
	// Read, but not evaluated with them yet (the planned changes they
	// show): pending as well.
	pending, failed := s.listsPendingLocked(cfg.Scaling)
	v.listsPending = s.kc != nil && !failed && (pending || !v.planned.ok)
	v.expPending = cfg.Scaling != nil && (v.listsPending || s.kc == nil && s.kcErr == nil)
	return v
}

// listsPendingLocked reports whether a list the controller needs to judge
// its instances has not been read yet (under s.mu): the StatefulSet, the
// instance pods (started once the StatefulSet is known) and, in daemonset
// mode, the DaemonSet and the nodes; failed: one of them has failed (that
// is an error, reported as such, not a start).
func (s *scaler) listsPendingLocked(sc *Scaling) (pending, failed bool) {
	if s.sts == nil || sc == nil {
		return false, false
	}
	items, st := s.sts.snapshot()
	sts := []refState{st}
	if st.synced && len(items) == 1 {
		if s.pods == nil {
			pending = true
		} else {
			_, ps := s.pods.snapshot()
			sts = append(sts, ps)
		}
	}
	if sc.Mode == ScaleDaemonSet {
		if s.ds != nil {
			_, ds := s.ds.snapshot()
			sts = append(sts, ds)
		}
		if s.nodes != nil {
			_, ns := s.nodes.snapshot()
			sts = append(sts, ns)
		}
	}
	for _, r := range sts {
		if r.err != nil {
			return false, true
		}
		pending = pending || !r.synced
	}
	return pending, false
}

// listsStarting reports whether the controller has just started (or
// restarted) its lists from the Kubernetes API and has not read them yet,
// and for how long: the lists are pending (none has failed, the API client
// works) and they were started at most startupGrace ago. The state the
// lists tell is then not known yet: the StatefulSet's data is not "stale"
// and the API is not "unavailable", and an instance that is stopping or not
// ready may be one of a planned change the lists will show. A list that
// fails, or lists that take longer than the window, are reported as
// before (scaling_api_error).
func listsStarting(in buildInput) (time.Duration, bool) {
	v := in.scale
	if in.cfg == nil || in.cfg.Scaling == nil || !v.listsPending || v.kcErr != nil || v.listsSince.IsZero() {
		return 0, false
	}
	age := in.now.Sub(v.listsSince)
	return age, age <= startupGrace(in.cfg)
}

func listInfo(l i18n.Lang, st refState, now time.Time, stale time.Duration) ScalingList {
	li := ScalingList{Used: true, Synced: st.synced, Fresh: st.fresh(now, stale), Watching: st.connected, LastOKAt: ptrTime(st.lastGood),
		Error: oneline.Join(i18n.Text(l, st.err)), Relists: st.relists, Forbidden: st.forbidden}
	if st.err != nil {
		li.ErrorAt = ptrTime(st.errAt)
	}
	return li
}

func intp(n int) *int { return &n }

// localizePod renders the instance's state in l.
func localizePod(l i18n.Lang, p ScalingPod) ScalingPod {
	p.StatusText = p.StatusMsg().In(l)
	p.Version = versionMsg(p.Version).In(l)
	return p
}

// localizeNode renders the node's state and reasons in l.
func localizeNode(l i18n.Lang, n ScalingNode) ScalingNode {
	if !n.status.IsZero() {
		n.StatusText = n.status.In(l)
	}
	if n.reasons != nil {
		n.Reasons = make([]string, 0, len(n.reasons))
		for _, r := range n.reasons {
			n.Reasons = append(n.Reasons, r.In(l))
		}
	}
	n.Reasons = nonNil(n.Reasons)
	return n
}

// applyScaling fills the scaling block and its issues[] entries, with the
// texts in in.lang.
func applyScaling(rep *Report, in buildInput) {
	sc := in.cfg.Scaling
	v := in.scale
	l := in.lang
	info := &rep.Scaling
	info.Pods, info.Nodes, info.Actions, info.EligibleNodes = []ScalingPod{}, []ScalingNode{}, []ScalingAction{}, []string{}
	info.CapacityNodes, info.MaintenanceNodes = []string{}, []string{}
	info.Plan.Action = ScaleNone
	info.ConfigMounts = &ScalingConfigMounts{Instances: []string{}, Controllers: []string{}}
	if sc == nil {
		return
	}
	now := in.now
	p := v.plan
	info.Enabled, info.Mode, info.Manage, info.StatefulSet, info.Namespace = true, sc.Mode, sc.Manage, sc.StatefulSet, v.ns
	info.Leader = v.lead.leader && v.lead.dnsErr == ""
	if !v.leadAt.IsZero() {
		info.LeaderNote = scaleLeaderNote(v.lead).In(l)
	}
	info.Min = sc.Min
	if sc.Max > 0 {
		info.Max = intp(sc.Max)
	}
	if p.DesiredKnown {
		info.Desired = intp(p.Desired)
	}
	info.DesiredSource = p.DesiredSource
	info.DesiredText, info.DesiredTextCode, info.DesiredTextParams = wireText(l, p.desired())
	info.EligibleNodes = nonNil(p.Eligible)
	if sc.Mode == ScaleFixed {
		info.Requested = intp(p.Requested)
	}
	if p.CapacityKnown {
		info.Capacity = intp(p.Capacity)
	}
	info.CapacityNodes, info.OnePerNode = nonNil(p.CapacityNodes), p.OnePerNode
	info.CapacityText, info.CapacityTextCode, info.CapacityTextParams = wireText(l, p.capacity())
	for _, n := range p.Nodes {
		if n.State == NodeMaintenance {
			info.MaintenanceNodes = append(info.MaintenanceNodes, n.Name)
		}
	}
	info.ExpectedInstances, info.ExpectedSource = v.expN, v.expSrc
	if s := p.StatefulSet; s != nil {
		info.Actual = &ScalingReplicas{Spec: s.replicas(), Current: int(s.Status.Replicas), Ready: int(s.Status.ReadyReplicas),
			Available: int(s.Status.AvailableReplicas), Updated: int(s.Status.UpdatedReplicas),
			CurrentRevision: s.Status.CurrentRevision, UpdateRevision: s.Status.UpdateRevision, Partition: s.partition(),
			Generation: s.Metadata.Generation, ObservedGeneration: s.Status.ObservedGeneration,
			MinReadySeconds: int(s.Spec.MinReadySeconds), PodManagementPolicy: s.Spec.PodManagementPolicy}
	}
	// The plan is shared with the evaluation: never change it in place.
	for _, pd := range p.Pods {
		info.Pods = append(info.Pods, localizePod(l, pd))
	}
	for _, n := range p.Nodes {
		info.Nodes = append(info.Nodes, localizeNode(l, n))
	}
	info.Rollout = ScalingRollout{InProgress: p.Rollout, Text: p.rolloutText().In(l)}
	pl := ScalingPlan{Action: p.Action, Replacement: p.Replacement, NextAllowed: ptrTime(p.NextAllowed), LastChange: ptrTime(p.LastChange),
		Initiator: p.Initiator, Manual: p.Manual}
	pl.Reason, pl.ReasonCode, pl.ReasonParams = wireText(l, p.Reason)
	pl.Cause, pl.CauseCode, pl.CauseParams = wireText(l, p.Cause)
	pl.ConfigWait, pl.ConfigWaitCode, pl.ConfigWaitParams = wireText(l, p.ConfigWait)
	var blockedText i18n.Message
	if p.Action != ScaleNone {
		pl.From, pl.To = intp(p.From), intp(p.To)
		pl.BlockedBy, blockedText = p.Blocked, p.BlockedText
		if pl.BlockedBy == "" && !info.Leader && !v.leadAt.IsZero() {
			pl.BlockedBy, blockedText = followerCode(v.lead), scaleLeaderNote(v.lead)
		}
		pl.Blocked = pl.BlockedBy != ""
	} else if p.Blocked != "" {
		// Nothing to do, but nothing can be computed either (no data): the
		// reason is visible.
		pl.Blocked, pl.BlockedBy, blockedText = true, p.Blocked, p.BlockedText
	}
	pl.BlockedText, pl.BlockedTextCode, pl.BlockedTextParams = wireText(l, blockedText)
	if p.Action != ScaleNone && pl.Blocked {
		pl.Waiting, pl.WaitingCode, pl.WaitingParams = wireText(l, waitingWhy(sc, pl.BlockedBy))
		pl.NotBefore = ptrTime(waitingNotBefore(&p, pl.BlockedBy))
	}
	info.Plan, info.PlanSource = pl, SourceSelf
	actions := v.actions
	info.ActionsSource = in.leadSource()
	switch info.ActionsSource {
	case SourceLeader:
		// A follower: the leader decides and acts: its plan, its actions and
		// its desired number (while the configuration reaches the replicas at
		// different times, both answer the same, by the leader).
		ls := in.lead.state.Scaling
		actions = ls.Actions
		if lp := ls.Plan; lp != nil {
			info.Plan, info.PlanSource = lp.localized(l), SourceLeader
		}
		if ls.Desired != nil {
			// The leader's texts are rebuilt from their codes and rendered in
			// the reader's language (an older leader without codes: the text
			// as received); the codes are passed on as they are.
			info.Desired, info.DesiredSource, info.Requested, info.Capacity = ls.Desired, ls.DesiredSource, ls.Requested, ls.Capacity
			info.DesiredText = relayText(l, ls.DesiredTextCode, ls.DesiredTextParams, ls.DesiredText)
			info.DesiredTextCode, info.DesiredTextParams = ls.DesiredTextCode, ls.DesiredTextParams
			info.CapacityText = relayText(l, ls.CapacityTextCode, ls.CapacityTextParams, ls.CapacityText)
			info.CapacityTextCode, info.CapacityTextParams = ls.CapacityTextCode, ls.CapacityTextParams
			info.CapacityNodes = nonNil(ls.CapacityNodes)
		}
	case SourceUnknown:
		actions = nil
	}
	info.Actions = make([]ScalingAction, 0, len(actions))
	for _, a := range actions {
		info.Actions = append(info.Actions, a.localized(l))
	}
	if len(info.Actions) > 0 {
		a := info.Actions[0]
		info.LastAction = &a
	}
	info.EvalAt = ptrTime(v.evalAt)
	stale := sc.Kubernetes.StaleAfter.D()
	info.API = ScalingAPI{StatefulSet: listInfo(l, v.stsSt, now, stale), Pods: listInfo(l, v.podsSt, now, stale)}
	if v.nodesSt != nil {
		info.API.Nodes = listInfo(l, *v.nodesSt, now, stale)
	}
	info.API.Error = oneline.Join(i18n.Text(l, p.APIError))
	if v.kcErr != nil {
		info.API.Error = oneline.Join(i18n.Text(l, v.kcErr))
	}
	info.API.Forbidden = p.Forbidden
	if v.dsSt != nil {
		info.API.DaemonSet = listInfo(l, *v.dsSt, now, stale)
	}
	info.API.OK = info.API.Error == "" && info.API.StatefulSet.Fresh &&
		(sc.Mode != ScaleDaemonSet || info.API.DaemonSet.Fresh && info.API.Nodes.Fresh)
	listsAge, listsAreStarting := listsStarting(in)
	info.API.Pending = listsAreStarting && info.API.Error == ""
	if v.instSt != nil && v.instSt.fresh(now, stale) {
		info.ConfigMounts.InstancesKnown, info.ConfigMounts.Instances = true, v.instMounts
	}
	if v.ctlSt != nil && v.ctlSt.fresh(now, stale) {
		info.ConfigMounts.ControllersKnown, info.ConfigMounts.Controllers = true, v.ctlMounts
	}
	applyFleet(rep, in)

	if v.evalAt.IsZero() {
		return // no evaluation yet
	}
	sev := SeverityNote
	if sc.Manage {
		sev = SeverityDegraded
	}
	switch {
	case p.Forbidden:
		rep.add(sev, IssueScalingForbidden, i18n.T(l, "scaling.issue.forbidden", "error", oneline.SummaryIn(l, i18n.Text(l, p.APIError))), nil, nil)
	case info.API.Error == "" && listsAreStarting:
		// Not read yet, not lost (#68).
		rep.add(SeverityNote, IssueScalingListsPending, i18n.T(l, "scaling.issue.lists_pending", "age", i18n.Age(listsAge),
			"limit", i18n.Age(startupGrace(in.cfg))), nil, nil)
	case info.API.Error != "" || !info.API.StatefulSet.Fresh:
		why := info.API.Error
		if why == "" {
			why = i18n.T(l, "scaling.issue.sts_stale")
		}
		rep.add(sev, IssueScalingAPIError, i18n.T(l, "scaling.issue.api", "error", oneline.SummaryIn(l, why)), nil, nil)
	}
	if p.Action != ScaleNone && p.Blocked != "" && p.Blocked != BlockAPI && p.Blocked != BlockForbidden && p.Blocked != BlockConfigWait {
		rep.add(SeverityNote, IssueScalingPending, i18n.T(l, "scaling.issue.pending", "reason", p.Reason,
			"why", oneline.SummaryIn(l, p.BlockedText.In(l))), nil, nil)
	}
	// More requested than can be placed: a warning about the settings, not
	// about the state of the service (the verdict does not change).
	if info.Requested != nil && info.Capacity != nil && info.Desired != nil && *info.Desired < *info.Requested {
		rep.add(SeverityWarning, IssueScalingCapacity, i18n.T(l, "scaling.issue.capacity", "desired_text", info.DesiredText,
			"setting", sc.setting("count"), "desired", *info.Desired, "excluded", capacityExcluded(p.Nodes)), nil, nil)
	}
	maintenanceNotes(rep, sc, p, l)
	if info.LastAction != nil && info.LastAction.Result == "error" && (info.Leader || info.ActionsSource == SourceLeader) {
		rep.add(SeverityNote, IssueScalingFailed, i18n.T(l, "scaling.issue.failed", "from", info.LastAction.From, "to", info.LastAction.To,
			"error", oneline.SummaryIn(l, info.LastAction.Error)), nil, nil)
	}
	for _, pd := range p.Pods {
		switch pd.State {
		case PodUnschedulable:
			rep.add(SeverityNote, IssueInstanceUnschedulable, pd.Name+" "+pd.StatusMsg().In(l), []string{pd.Name}, nil)
		}
		if tr, ok := v.planned.transit[pd.Name]; ok && v.planned.ok {
			for i := range info.Pods {
				if info.Pods[i].Name == pd.Name {
					info.Pods[i].Planned = tr.kind
				}
			}
		}
		switch pd.State {
		case PodStuck:
			rep.add(SeverityDegraded, IssueInstanceStuck, pd.Name+" "+pd.StatusMsg().In(l), []string{pd.Name}, nil)
		}
	}
}

// capacityExcludedMax is how many nodes the capacity warning names.
const capacityExcludedMax = 5

// capacityExcluded says which nodes of the cluster do not count towards
// capacity and why (". Not counted: cp-1 — control-plane node …"): next to
// "requested 4, fits 3" it answers "why not on the fourth node". The zero
// message: every node counts.
func capacityExcluded(nodes []ScalingNode) i18n.Message {
	var items []i18n.Message
	more := 0
	for _, n := range nodes {
		switch {
		case n.Capable || !n.Present:
		case len(items) == capacityExcludedMax:
			more++
		default:
			items = append(items, i18n.M("scaling.issue.capacity_node", "node", n.Name, "reasons", msgList{"; ", n.reasons}))
		}
	}
	switch {
	case len(items) == 0:
		return i18n.Message{}
	case more > 0:
		return i18n.M("scaling.issue.capacity_excluded_more", "nodes", msgList{"; ", items}, "more", more)
	}
	return i18n.M("scaling.issue.capacity_excluded", "nodes", msgList{"; ", items})
}

// maintenanceNotes adds the nodes under maintenance and what happens to the
// instances on them.
func maintenanceNotes(rep *Report, sc *Scaling, p scalePlan, l i18n.Lang) {
	free := []string{}
	for _, n := range p.Nodes {
		if n.State == NodeEligible && len(n.Instances) == 0 {
			free = append(free, n.Name)
		}
	}
	for _, n := range p.Nodes {
		if n.State != NodeMaintenance {
			continue
		}
		base := i18n.M("scaling.maint.base", "node", n.Name, "reasons", msgList{"; ", n.reasons})
		if n.closed {
			base = i18n.M("scaling.maint.base_closed", "node", n.Name, "reasons", msgList{"; ", n.reasons})
		}
		insts := strings.Join(n.Instances, ", ")
		var text i18n.Message
		switch {
		case len(n.Instances) == 0:
			text = i18n.M("scaling.maint.empty", "base", base)
		case sc.Mode == ScaleDaemonSet:
			text = i18n.M("scaling.maint.daemonset", "base", base, "instances", insts)
		case sc.Mode == ScaleFixed && len(free) > 0:
			text = i18n.M("scaling.maint.fixed_free", "base", base, "instances", insts, "free", strings.Join(free, ", "))
		case sc.Mode == ScaleFixed:
			text = i18n.M("scaling.maint.fixed_wait", "base", base, "instances", insts)
		default:
			text = i18n.M("scaling.maint.other", "base", base, "instances", insts)
		}
		rep.add(SeverityNote, IssueNodeMaintenance, text.In(l), n.Instances, nil)
	}
}

// writeScalingIn writes the text view in l: a line about the instances and
// nodes, the plan and the last action. The report's texts are already in
// the report's language; l is for the words of the view itself.
func writeScalingIn(b *strings.Builder, r Report, l i18n.Lang) {
	s := r.Scaling
	if !s.Enabled {
		return
	}
	mode := i18n.T(l, "scaling.text.mode_dry", "mode", s.Mode)
	if s.Manage {
		mode = i18n.T(l, "scaling.text.mode_manage", "mode", s.Mode)
	}
	role := i18n.T(l, "scaling.text.role_follower")
	if s.Leader {
		role = i18n.T(l, "scaling.text.role_leader")
	}
	desired := i18n.T(l, "scaling.text.unknown")
	if s.Desired != nil {
		desired = fmt.Sprintf("%d (%s)", *s.Desired, s.DesiredText)
	}
	actual := i18n.T(l, "scaling.text.sts_unread")
	if rp := s.Actual; rp != nil {
		actual = i18n.T(l, "scaling.text.sts", "spec", rp.Spec, "ready", rp.Ready)
	}
	rollout := i18n.T(l, "scaling.text.none")
	if s.Rollout.InProgress {
		rollout = s.Rollout.Text
	}
	b.WriteString("\n" + i18n.T(l, "scaling.text.header", "mode", mode, "role", role, "desired", desired, "actual", actual, "rollout", rollout) + "\n")
	if len(s.Nodes) > 0 {
		parts := make([]string, 0, len(s.Nodes))
		for _, n := range s.Nodes {
			icon := iconOK
			if !n.Eligible {
				icon = "⛔"
			}
			x := icon + " " + n.Name
			if len(n.Instances) > 0 {
				x += " — " + strings.Join(n.Instances, ", ")
			}
			if len(n.Reasons) > 0 {
				x += " (" + strings.Join(n.Reasons, "; ") + ")"
			}
			if n.ChangeAt != nil {
				x += " " + i18n.T(l, "scaling.text.grace_until", "at", fmtUTC(*n.ChangeAt))
			}
			parts = append(parts, x)
		}
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.nodes", "nodes", strings.Join(parts, " · ")))
	}
	for _, pd := range s.Pods {
		if pd.State != PodReady || !pd.Available {
			fmt.Fprintf(b, "  %s %s: %s\n", iconWarn, pd.Name, pd.StatusText)
		}
	}
	pl := s.Plan
	switch {
	case pl.Action == ScaleNone && pl.Blocked:
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.would_unknown", "why", shortText(l, pl.BlockedText)))
	case pl.Action == ScaleNone:
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.would_nothing", "reason", pl.Reason))
	case pl.Blocked:
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.would", "reason", pl.Reason, "why", shortText(l, pl.BlockedText)))
	default:
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.doing", "reason", pl.Reason))
	}
	if d := s.DaemonSet; d != nil && (d.Exists || s.Mode == ScaleDaemonSet) {
		state := i18n.T(l, "scaling.text.none")
		switch {
		case d.Foreign:
			state = i18n.T(l, "scaling.text.ds_foreign")
		case d.Exists:
			state = i18n.T(l, "scaling.text.ds_state", "current", d.CurrentScheduled, "ready", d.Ready, "nodes", joinComma(d.ExpectedNodes))
			if len(d.Excluded) > 0 {
				state = i18n.T(l, "scaling.text.ds_excluded", "state", state, "nodes", joinComma(d.Excluded))
			}
			if len(d.Maintenance) > 0 {
				state = i18n.T(l, "scaling.text.ds_maintenance", "state", state, "nodes", joinComma(d.Maintenance))
			}
		}
		fmt.Fprintf(b, "  DaemonSet %s: %s\n", d.Name, state)
		if d.Plan.Action != "" {
			if d.Plan.Blocked {
				fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.ds_would", "reason", d.Plan.Reason, "why", shortText(l, d.Plan.BlockedText)))
			} else {
				fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.ds_doing", "reason", d.Plan.Reason))
			}
		}
	}
	if s.Switch.InProgress {
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.switch", "text", s.Switch.Text))
	}
	if line := rolloutStatusLine(r.Rollout); line != "" {
		fmt.Fprintf(b, "  %s\n", line)
	}
	if a := s.LastAction; a != nil {
		res := i18n.T(l, "scaling.text.done")
		if a.Result != "ok" {
			res = i18n.T(l, "scaling.text.failed", "error", shortText(l, a.Error))
		}
		fmt.Fprintf(b, "  %s\n", i18n.T(l, "scaling.text.last", "at", fmtUTC(a.At), "from", a.From, "to", a.To, "result", res,
			"reason", shortText(l, a.Reason)))
	}
}

var (
	descScDesired = prometheus.NewDesc("watari_controller_scaling_desired",
		"Desired number of instances (no series: unknown).", nil, nil)
	descScReplicas = prometheus.NewDesc("watari_controller_scaling_replicas",
		"The instances' StatefulSet by the API data: kind=spec|current|ready|available|updated.", []string{"kind"}, nil)
	descScManage = prometheus.NewDesc("watari_controller_scaling_manage",
		"Scaling management is on (manage: true) (1/0).", nil, nil)
	descScLeader = prometheus.NewDesc("watari_controller_scaling_leader",
		"This controller replica may change the number of instances (leader) (1/0).", nil, nil)
	descScAPI = prometheus.NewDesc("watari_controller_scaling_api_up",
		"The Kubernetes API is available and the data is fresh (1/0).", nil, nil)
	descScBlocked = prometheus.NewDesc("watari_controller_scaling_blocked",
		"A change of the number of instances is needed but postponed (1 for the current reason): reason is the blocked_by code.", []string{"reason"}, nil)
	descScPending = prometheus.NewDesc("watari_controller_scaling_pending",
		"The desired number differs from spec.replicas (1/0).", nil, nil)
	descScNodes = prometheus.NewDesc("watari_controller_scaling_nodes",
		"daemonset: nodes kind=total|eligible.", []string{"kind"}, nil)
)

var descPlanned = prometheus.NewDesc("watari_controller_planned_changes",
	"Planned changes in progress within their deadline (docs/reference.md, \"Planned operations\"); overdue=1: the deadline has passed.", []string{"overdue"}, nil)

var (
	descRolloutPhase = prometheus.NewDesc("watari_controller_rollout_phase",
		"Rollout phase (1 for the current one): phase is rollout.phase.", []string{"phase"}, nil)
	descRolloutCopies = prometheus.NewDesc("watari_controller_rollout_copies",
		"Rollout: instances kind=updated|total.", []string{"kind"}, nil)
	descScSwitch = prometheus.NewDesc("watari_controller_scaling_switch_in_progress",
		"A mode switch fixed <-> daemonset is in progress (1/0).", nil, nil)
)

var scalingDescs = []*prometheus.Desc{descPlanned, descScDesired, descScReplicas, descScManage, descScLeader, descScAPI, descScBlocked,
	descScPending, descScNodes, descRolloutPhase, descRolloutCopies, descScSwitch}

func collectScaling(r Report, g func(d *prometheus.Desc, v float64, l ...string)) {
	if r.Planned.Enabled {
		n, o := 0, 0
		for _, ch := range r.Planned.Changes {
			if ch.Overdue {
				o++
			} else {
				n++
			}
		}
		g(descPlanned, float64(n), "0")
		g(descPlanned, float64(o), "1")
	}
	s := r.Scaling
	if !s.Enabled {
		return
	}
	if r.Rollout.Phase != "" {
		g(descRolloutPhase, 1, r.Rollout.Phase)
		g(descRolloutCopies, float64(r.Rollout.Updated), "updated")
		g(descRolloutCopies, float64(r.Rollout.Total), "total")
	}
	g(descScSwitch, b2f(s.Switch.InProgress))
	if s.Desired != nil {
		g(descScDesired, float64(*s.Desired))
	}
	if rp := s.Actual; rp != nil {
		g(descScReplicas, float64(rp.Spec), "spec")
		g(descScReplicas, float64(rp.Current), "current")
		g(descScReplicas, float64(rp.Ready), "ready")
		g(descScReplicas, float64(rp.Available), "available")
		g(descScReplicas, float64(rp.Updated), "updated")
	}
	g(descScManage, b2f(s.Manage))
	g(descScLeader, b2f(s.Leader))
	g(descScAPI, b2f(s.API.OK))
	g(descScPending, b2f(s.Plan.Action != ScaleNone))
	if s.Plan.Action != ScaleNone && s.Plan.BlockedBy != "" {
		g(descScBlocked, 1, s.Plan.BlockedBy)
	}
	if s.Mode == ScaleDaemonSet {
		g(descScNodes, float64(len(s.Nodes)), "total")
		g(descScNodes, float64(len(s.EligibleNodes)), "eligible")
	}
}
