package operator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// engineReport is the part of the controller's GET /status that the operator
// needs (contract schema_version 3, docs/reference.md, "The GET /status
// contract"). Its texts are in the language the operator asked for (?lang=).
type engineReport struct {
	// Controller: who answered. ObjectUID — the Egress object the controller
	// serves (1.9.0-rc.5 and later; "" from an older one).
	Controller struct {
		ObjectUID string `json:"object_uid"`
	} `json:"controller"`
	Verdict  string `json:"verdict"`
	Reason   string `json:"reason"`
	Changing bool   `json:"changing"`
	Issues   []struct {
		Severity string `json:"severity"`
		Kind     string `json:"kind"`
		Text     string `json:"text"`
	} `json:"issues"`
	Summary struct {
		InstancesExpected int `json:"instances_expected"`
		InstancesVisible  int `json:"instances_visible"`
		InstancesReady    int `json:"instances_ready"`
		// InstancesExpectedPending: the controller has not read the lists
		// the expected number comes from yet (a 1.10.0 controller; false
		// from an older one).
		InstancesExpectedPending bool `json:"instances_expected_pending"`
	} `json:"summary"`
	Upstreams []struct {
		Name             string `json:"name"`
		State            string `json:"state"`
		HealthyInstances int    `json:"healthy_instances"`
		TotalInstances   int    `json:"total_instances"`
		// Introducing: the server is being added (a 1.9.0 controller).
		Introducing bool `json:"introducing"`
		// ConnStats: connection statistics (a 1.9.0 controller; null from
		// an older one, or when no instance reports them).
		ConnStats *struct {
			Last60m *struct {
				Established   uint64   `json:"established"`
				AbnormalRatio *float64 `json:"abnormal_ratio"`
				SlowRatio     *float64 `json:"slow_ratio"`
			} `json:"last_60m"`
		} `json:"conn_stats"`
		Exit struct {
			IP      string `json:"ip"`
			Country string `json:"country"`
		} `json:"exit"`
		Agent *struct {
			Reachable bool `json:"reachable"`
			// Refused: the agent answers but does not let this cluster in
			// (key | source); "" otherwise.
			Refused string `json:"refused"`
			// Slots: this cluster's slots at the agent by the last list.
			Slots int `json:"slots"`
			// SlotRefusals: the agent lets the cluster in but refuses
			// slots, by cause (the issue kind: agent_slot_limit…).
			SlotRefusals []struct {
				Kind      string   `json:"kind"`
				Code      string   `json:"code"`
				Instances []string `json:"instances"`
				Text      string   `json:"text"`
			} `json:"slot_refusals"`
			// LimitWarnings: a limit at the agent lower than what the
			// object may need (agent_slot_limit_low…), before it is hit.
			LimitWarnings []struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			} `json:"limit_warnings"`
			Join *struct {
				State string `json:"state"`
				Error string `json:"error"`
			} `json:"join"`
			// SlotsExpireAt: while the agent cannot be reached, when the
			// slots there expire unless it is (a controller of 1.9.0-rc.4
			// and later).
			SlotsExpireAt *time.Time `json:"slots_expire_at"`
		} `json:"agent"`
	} `json:"upstreams"`
	Accounts struct {
		Enabled              bool   `json:"enabled"`
		Servers              int    `json:"servers"`
		ServersReachable     int    `json:"servers_reachable"`
		ClientKeyFingerprint string `json:"client_key_fingerprint"`
		// ClientIdentityKind, ClientIdentity: how the agents recognise the
		// controller (key | uri | cn) and the URI SAN or CN; empty from a
		// controller older than 1.9.0 (then: by the key).
		ClientIdentityKind    string `json:"client_identity_kind"`
		ClientIdentity        string `json:"client_identity"`
		RegisterSlots         int    `json:"register_slots"`
		Decommission          bool   `json:"decommission"`
		Decommissioned        bool   `json:"decommissioned"`
		DecommissionRemaining int    `json:"decommission_remaining"`
		DecommissionText      string `json:"decommission_text"`
		// Leaving: servers taken out whose slots are being released (a
		// 1.9.0 controller; null from an older one).
		Leaving []struct {
			Upstream string `json:"upstream"`
			Slots    int    `json:"slots"`
			Released bool   `json:"released"`
			Outcome  string `json:"outcome"`
			Text     string `json:"text"`
		} `json:"leaving"`
	} `json:"accounts"`
	Scaling struct {
		Mode      string `json:"mode"`
		Requested *int   `json:"requested"` // fixed: the count asked for; null in the other modes
		// ConfigMounts: the ConfigMaps the pods of the object mount (a
		// controller of 1.9.2 and later; null from an older one).
		ConfigMounts *controller.ScalingConfigMounts `json:"config_mounts"`
	} `json:"scaling"`
	Planned struct {
		Changes []struct {
			Text string `json:"text"`
		} `json:"changes"`
		// Waiting: a change of the number of instances that is accepted
		// but waits (the leader's reason on a follower).
		Waiting []struct {
			Kind      string     `json:"kind"`
			From      *int       `json:"from"`
			To        *int       `json:"to"`
			Text      string     `json:"text"`
			BlockedBy string     `json:"blocked_by"`
			NotBefore *time.Time `json:"not_before"`
		} `json:"waiting"`
	} `json:"planned"`
	Rollout struct {
		Phase     string `json:"phase"`
		PhaseText string `json:"phase_text"`
		// BlockedBy: why the rollout waits (a code; "converging": the set
		// is still being brought to the new template).
		BlockedBy   string `json:"blocked_by"`
		Canary      string `json:"canary"`
		Updated     int    `json:"updated"`
		Total       int    `json:"total"`
		PromoteHint string `json:"promote_hint"`
		// Copies: the instances in the rollout; whether one runs the target
		// (on the target, with a pod) tells status.version (#92).
		Copies []struct {
			OnTarget bool   `json:"on_target"`
			Pod      string `json:"pod"`
		} `json:"copies"`
		Target *struct {
			Version string `json:"version"`
			Hash    string `json:"template_hash"` // hash of the pod template the instances are rolled out to
		} `json:"target"`
	} `json:"rollout"`
	Versions []struct {
		Version string `json:"version"`
	} `json:"versions"`
}

// rolloutPhase is the object's rollout phase for the controller's phase and
// its blocked_by code. A controller before 1.10.0 says "blocked" while the
// set is still being brought to the new template at the start of every
// rollout (blocked_by converging: the DaemonSet not updated yet, the
// StatefulSet controller not caught up); nothing blocks the rollout then,
// and a 1.10.0 controller says "pending" (#71).
func rolloutPhase(phase, blockedBy string) string {
	if phase == controller.RolloutBlocked && blockedBy == controller.BlockConverging {
		return controller.RolloutPending
	}
	return phase
}

// issueScalingCapacity is the controller issue kind "more instances requested
// than can be placed" (controller.IssueScalingCapacity; a test keeps them equal).
const issueScalingCapacity = "scaling_capacity"

// The controller issue kinds of a controller that has just started and does
// not know the state yet: no poll cycle has completed, or no instance has
// answered it yet (controller.IssueNoPollYet, controller.IssueNoAnswerYet; a
// test keeps them equal), or has found no instance yet.
const (
	issueNoPollYet   = "no_poll_yet"
	issueNoAnswerYet = "no_answer_yet"
	// issueListsPending: the controller has just started and reads its
	// lists (since 1.9.3): it does not know the state yet either.
	issueListsPending = "lists_pending"
	// issueDiscoveryPending: the controller has just started and its
	// discovery has not found an instance yet (since 1.10.0-rc.4, #82).
	issueDiscoveryPending = "discovery_pending"
)

// controllerQuietHold is how long the object keeps its last known state
// while the controller does not tell the state: it is restarting (not
// reachable) or has just started (see starting). A restart of the controller
// takes seconds and changes nothing in the egress itself, so it must not
// flip Ready or write events; a controller that stays silent longer is
// shown as before (Ready Unknown, ControllerUnreachable and the like).
const controllerQuietHold = time.Minute

// templatePending reports whether the instances' pod template (as the API
// holds it) is not the target the controller reports while the controller
// says its rollout is at rest (idle or done): the operator has written a
// new template that the controller has not taken yet (it evaluates on its
// next step, or it is being replaced itself). That is the start of a
// rollout, and its target version. The template hashes are compared; a
// controller that does not report the hash (before 1.9) is judged by the
// target version. A template that cannot be read is not judged.
func templatePending(r *engineReport, template json.RawMessage) (string, bool) {
	if r == nil || r.Rollout.Target == nil {
		return "", false
	}
	if ph := r.Rollout.Phase; ph != controller.RolloutIdle && ph != controller.RolloutDone {
		return "", false
	}
	return templateNotAt(template, r.Rollout.Target.Hash, r.Rollout.Target.Version)
}

// templateNotAt reports whether the template is not the one of a rollout at
// rest with this template hash or, without a hash, this target version;
// and the template's version.
func templateNotAt(template json.RawMessage, hash, version string) (string, bool) {
	tv, th := controller.TemplateTarget(template)
	switch {
	case th == "":
		return "", false
	case hash != "":
		return tv, th != hash
	}
	return tv, tv != "" && version != "" && tv != version
}

// keptTemplatePending reports whether a status that keeps the last known
// rollout (kept) is to say pending instead, and the target version: the
// controller does not tell its rollout now (it is not reachable, has just
// started or has not read the StatefulSet yet: an operator upgrade
// replaces the controllers together with the instances' template), the
// kept rollout is at rest (idle or done) and the instances' template is not
// the one it was at rest on. Which template that was: restHash, the
// template hash of the last report at rest this operator received; after
// an operator restart (no such report yet) the kept target version is
// compared with the template's version, so that a new version is pending
// at once, also when the first report the new operator gets is that of a
// controller that has just started (#85).
func keptTemplatePending(kept v1.RolloutStatus, restHash string, template json.RawMessage) (string, bool) {
	if kept.Phase != controller.RolloutIdle && kept.Phase != controller.RolloutDone {
		return "", false
	}
	return templateNotAt(template, restHash, kept.Target)
}

// restHash is the template hash of a report whose rollout is at rest (idle
// or done), "" for a report in another known phase; ok is false when the
// report does not tell (nil, just started, phase unknown or no hash): the
// operator then keeps what it knew.
func restHash(r *engineReport) (hash string, ok bool) {
	if _, starting := r.starting(); r == nil || starting || r.Rollout.Phase == controller.RolloutUnknown {
		return "", false
	}
	if r.Rollout.Target == nil || r.Rollout.Target.Hash == "" {
		return "", true
	}
	if ph := r.Rollout.Phase; ph == controller.RolloutIdle || ph == controller.RolloutDone {
		return r.Rollout.Target.Hash, true
	}
	return "", true
}

// pendingRollout is the rollout status "pending" of a new template the
// operator has written (#85).
func pendingRollout(version string, l i18n.Lang) v1.RolloutStatus {
	return v1.RolloutStatus{Phase: controller.RolloutPending, Target: version, Message: i18n.M("op.rollout_template_pending").In(l)}
}

// pendingHold is how long a pending rollout the operator has stored is
// shown at least before a later phase of the same rollout: a controller
// takes a new template within a second, and a reader that looks every
// second (kubectl get -w, a script) saw canary first (#95). The status is
// followed every statusFollow while a rollout is under way.
const pendingHold = 3 * time.Second

// rolloutRank orders the phases of one rollout: pending, then canary, then
// the rest (verify, waiting_promotion and promoting alternate; stopped);
// 0: no rollout under way (idle, done, off) or a phase that says nothing of
// its progress (unknown, blocked).
func rolloutRank(phase string) int {
	switch phase {
	case controller.RolloutPending:
		return 1
	case controller.RolloutCanary:
		return 2
	case controller.RolloutVerify, controller.RolloutWaiting, controller.RolloutPromoting, controller.RolloutStopped:
		return 3
	}
	return 0
}

// forwardRollout is the rollout status to show after prev, the stored one,
// given next, the one of this report: during a rollout the phase only moves
// forward (#95). Several writers take turns during an upgrade — the
// operator's own pending of a template it has just written (#85), the
// controller being replaced, each new controller with its own view — and
// the phase went canary → pending → canary. So:
//
//   - a rollout of the same target never goes back to an earlier phase:
//     the stored status stays (a pending from a report at rest of a
//     controller that has not seen the new template, after the leader's
//     canary);
//   - a rollout that starts (nothing under way before, or another target)
//     past pending shows pending first, in this write; the next one shows
//     the controller's phase. A controller that takes a new template within
//     a poll (or a write of the pending status that conflicted) left the
//     rollout without the pending phase it begins with.
//
// The rollout's end (idle, done), phases that tell nothing (unknown,
// blocked) and what follows a stopped rollout (the controller tries the
// canary again) pass as they are. kept: the stored status stays.
func forwardRollout(prev, next v1.RolloutStatus, l i18n.Lang) (st v1.RolloutStatus, kept bool) {
	pr, nr := rolloutRank(prev.Phase), rolloutRank(next.Phase)
	switch {
	case nr == 0 || prev.Phase == controller.RolloutStopped && prev.Target == next.Target:
		return next, false
	case pr == 0 || prev.Target != next.Target:
		if nr > 1 {
			return pendingRollout(next.Target, l), false
		}
		return next, false
	case nr < pr:
		return prev, true
	}
	return next, false
}

// runningVersion is status.version for a report: the version the instances
// run, not the target of a rollout (that is status.rollout.target). prev is
// the version of the last status ("": none).
//
//   - At rest (idle, done, off) every instance runs the target the
//     controller reports. A target the operator has just written and the
//     controller has not taken yet (templatePending) is not running: the
//     version stays the one the controller reports.
//   - While the controller does not know its rollout (phase unknown: it has
//     just started), the last version stays.
//   - In a rollout (pending, canary … promoting, stopped, blocked) the
//     version becomes the target once an instance runs it (a copy on the
//     target with its pod: the canary), and stays the previous one until
//     then. Once shown, the target stays for the rest of the rollout: the
//     version changes once per rollout and never goes back (#92).
//
// Without a previous version (a new object) the target is taken at once,
// as before; without a target, the single version the instances report.
func runningVersion(r *engineReport, prev string) string {
	target := ""
	if r.Rollout.Target != nil {
		target = r.Rollout.Target.Version
	}
	single := ""
	if len(r.Versions) == 1 {
		single = r.Versions[0].Version
	}
	switch r.Rollout.Phase {
	case controller.RolloutIdle, controller.RolloutDone, controller.RolloutOff, "":
		return cmp.Or(target, single, prev)
	case controller.RolloutUnknown:
		return cmp.Or(prev, target, single)
	}
	if target == "" {
		return cmp.Or(prev, single)
	}
	if prev == "" || prev == target || r.targetRuns() {
		return target
	}
	return prev
}

// targetRuns reports whether an instance of the rollout runs its target: a
// copy on the target with a pod (a copy on the target without one is still
// to be created).
func (r *engineReport) targetRuns() bool {
	for _, c := range r.Rollout.Copies {
		if c.OnTarget && c.Pod != "" {
			return true
		}
	}
	return false
}

// starting reports whether the controller says "unknown, I have just
// started", and its text for that.
func (r *engineReport) starting() (string, bool) {
	if r == nil || r.Verdict != "unknown" {
		return "", false
	}
	for _, is := range r.Issues {
		if is.Severity != "unknown" {
			continue
		}
		return is.Text, is.Kind == issueNoPollYet || is.Kind == issueNoAnswerYet || is.Kind == issueListsPending ||
			is.Kind == issueDiscoveryPending
	}
	return "", false
}

// knownState reports whether the status holds a state received from the
// controller (not "unknown").
func knownState(st *v1.EgressStatus) bool {
	if st == nil {
		return false
	}
	c := condition(st, v1.CondReady)
	return c != nil && (c.Status == "True" || c.Status == "False") && st.Verdict != "" && st.Verdict != "unknown"
}

// camel turns a controller issue kind (snake_case) into a machine-readable
// CamelCase reason.
func camel(kind string) string {
	var b strings.Builder
	for p := range strings.SplitSeq(kind, "_") {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]) + p[1:])
	}
	return b.String()
}

// statusInput is what the status is built from.
type statusInput struct {
	eg          *v1.Egress
	rep         *engineReport // nil: the controller state was not received
	pollErr     string
	ctlReady    int32
	statusURL   string
	applyReason string       // Reconciled or the reason of the apply error
	applyMsg    i18n.Message // its message
	peers       *v1.PeersStatus
	now         time.Time
	prev        *v1.EgressStatus
	lang        i18n.Lang // operator language of the messages
	// hold: the controller has been silent (unreachable or just started) for
	// less than controllerQuietHold, so the last known state is kept.
	hold bool
	// msgs, when not nil, receives the message of every condition set (by
	// condition type), for callers that need it in another language.
	msgs map[string]i18n.Message
	// template is the instances' pod template as the API holds it (nil:
	// not known); see templatePending.
	template json.RawMessage
	// restHash is the template hash of the last report at rest (idle or
	// done) the operator received ("": none since it started, or the
	// controller has been in a rollout since); see keptTemplatePending.
	restHash string
	// pendingSince: when this operator stored the pending rollout of prev
	// (zero: prev is not pending, or another replica stored it); a later
	// phase of the same target waits until pendingHold has passed since.
	pendingSince time.Time
	pendingHold  time.Duration
}

// buildStatus builds the object status from the controller state and the
// result of applying the objects.
func buildStatus(in statusInput) *v1.EgressStatus {
	st := &v1.EgressStatus{ObservedGeneration: in.eg.Metadata.Generation, Peers: in.peers}
	defer func() {
		// status.reason (the REASON column of kubectl get egress) is the
		// headline reason in every state: the Ready condition's, also when
		// a state is kept from an earlier status that had none.
		if c := condition(st, v1.CondReady); c != nil && c.Reason != "" && st.Reason != c.Reason {
			st.Reason, st.Message = c.Reason, c.Message
		}
		registerCommand(st.Peers, registerSlots(in.rep, in.prev))
	}()
	st.Controller = v1.ControllerStatus{ReadyReplicas: in.ctlReady, StatusURL: in.statusURL, PollError: in.pollErr}
	var prevConds []v1.Condition
	if in.prev != nil {
		prevConds = in.prev.Conditions
		st.Controller.LastPollTime = in.prev.Controller.LastPollTime
		st.FirstReadyTime = in.prev.FirstReadyTime
	}
	conds := prevConds
	set := func(typ, status, reason string, m i18n.Message) {
		conds = setCondition(conds, v1.Condition{Type: typ, Status: status, Reason: reason, Message: m.In(in.lang),
			ObservedGeneration: in.eg.Metadata.Generation}, in.now)
		if in.msgs != nil {
			in.msgs[typ] = m
		}
	}
	if in.applyReason == ReasonReconciled {
		set(v1.CondReconciled, "True", in.applyReason, in.applyMsg)
	} else {
		set(v1.CondReconciled, "False", in.applyReason, in.applyMsg)
	}
	r := in.rep
	startText, starting := r.starting()
	if in.hold && knownState(in.prev) && (r == nil || starting) {
		// A controller restart: for a short while it is not reachable, then
		// it has just started and does not know the state yet. The egress
		// itself is as it was, so the last known state stays (verdict, Ready
		// and Degraded with their reasons, the counters); only Progressing
		// says what is going on. No Ready transition, no events.
		reason, m := quietReason(in.pollErr, startText, starting)
		p := in.prev
		st.Verdict, st.Reason, st.Message, st.Changing = p.Verdict, p.Reason, p.Message, p.Changing
		st.Copies, st.Ready, st.Version, st.Rollout, st.Servers = p.Copies, p.Ready, p.Version, p.Rollout, p.Servers
		if version, ok := keptTemplatePending(st.Rollout, in.restHash, in.template); ok {
			st.Rollout = pendingRollout(version, in.lang)
		}
		keepPeers(st.Peers, p.Peers)
		set(v1.CondProgressing, "Unknown", reason, m)
		st.Conditions = conds
		return st
	}
	if r == nil {
		st.Verdict = "unknown"
		reason, m := quietReason(in.pollErr, "", false)
		st.Reason, st.Message = reason, m.In(in.lang)
		set(v1.CondReady, "Unknown", reason, m)
		set(v1.CondDegraded, "Unknown", reason, m)
		set(v1.CondProgressing, "Unknown", reason, m)
		if in.prev != nil { // keep the last known state
			st.Copies, st.Ready, st.Version, st.Rollout, st.Servers = in.prev.Copies, in.prev.Ready, in.prev.Version, in.prev.Rollout, in.prev.Servers
			if version, ok := keptTemplatePending(st.Rollout, in.restHash, in.template); ok {
				st.Rollout = pendingRollout(version, in.lang)
			}
			keepPeers(st.Peers, in.prev.Peers)
		}
		st.Conditions = conds
		return st
	}
	st.Controller.LastPollTime = in.now.UTC().Format(time.RFC3339)
	st.Verdict, st.Changing = r.Verdict, r.Changing
	st.Copies = v1.CopiesStatus{Mode: r.Scaling.Mode, Desired: int32(r.Summary.InstancesExpected),
		Total: int32(r.Summary.InstancesVisible), Ready: int32(r.Summary.InstancesReady)}
	if st.Copies.Mode == "" {
		st.Copies.Mode = in.eg.Spec.Copies.Mode
	}
	// Requested: what was asked for. In fixed mode the controller reports
	// it; it is more than desired while the nodes cannot take all the
	// instances. In daemonset mode it is the number of eligible nodes, that
	// is desired.
	st.Copies.Requested = st.Copies.Desired
	if q := r.Scaling.Requested; q != nil {
		st.Copies.Requested = int32(*q)
	}
	// The list (kubectl get) must not hide a shortage: ready out of the
	// requested number when that is more than the controller keeps. While
	// the number goes down the denominator stays the current one ("4/4",
	// then "3/3", never "4/3").
	if r.Summary.InstancesExpectedPending && in.prev != nil && in.prev.Copies.Desired > 0 {
		// A controller that has just started and has not read its lists
		// does not know how many instances there should be yet (#70): the
		// last known number stays until it does.
		st.Copies.Desired, st.Copies.Requested = in.prev.Copies.Desired, in.prev.Copies.Requested
	}
	st.Ready = fmt.Sprintf("%d/%d", st.Copies.Ready, max(st.Copies.Desired, st.Copies.Requested))
	st.Copies.Pending = pendingOf(r)
	prevVersion := ""
	if in.prev != nil {
		prevVersion = in.prev.Version
	}
	st.Version = runningVersion(r, prevVersion)
	st.Rollout = v1.RolloutStatus{Phase: rolloutPhase(r.Rollout.Phase, r.Rollout.BlockedBy), Canary: r.Rollout.Canary, Updated: int32(r.Rollout.Updated),
		Total: int32(r.Rollout.Total), Hint: r.Rollout.PromoteHint, Message: r.Rollout.PhaseText}
	if r.Rollout.Target != nil {
		st.Rollout.Target = r.Rollout.Target.Version
	}
	if r.Rollout.Phase == controller.RolloutUnknown && in.prev != nil && in.prev.Rollout.Phase != "" {
		// The controller has just started and has not read the StatefulSet
		// yet (an upgrade of the operator replaces it): the rollout is where
		// it was a moment ago, so the last known phase stays until the
		// controller tells it again.
		st.Rollout = in.prev.Rollout
		if version, ok := keptTemplatePending(st.Rollout, in.restHash, in.template); ok {
			st.Rollout = pendingRollout(version, in.lang)
		}
	}
	if version, ok := templatePending(r, in.template); ok {
		// The instances' template has just changed (this reconciliation
		// applied it, or the controller has not evaluated it yet): the
		// controller still reports the previous target at rest. The rollout
		// of the new one is pending until the controller takes it (#85).
		st.Rollout = pendingRollout(version, in.lang)
	}
	if in.prev != nil {
		var kept bool
		if st.Rollout, kept = forwardRollout(in.prev.Rollout, st.Rollout, in.lang); kept {
			st.Version = in.prev.Version // the report's view is behind the stored one
		} else if p := in.prev.Rollout; p.Phase == controller.RolloutPending && rolloutRank(st.Rollout.Phase) > 1 &&
			st.Rollout.Target == p.Target && !in.pendingSince.IsZero() && in.now.Sub(in.pendingSince) < in.pendingHold {
			// Pending was stored a moment ago: it stays long enough to be
			// seen (a reader that looks every second saw canary first, #95).
			st.Rollout, st.Version = p, in.prev.Version
		}
	}
	for _, u := range r.Upstreams {
		ss := v1.ServerStatus{Name: u.Name, State: u.State, Healthy: int32(u.HealthyInstances), Total: int32(u.TotalInstances),
			Introducing: u.Introducing}
		ss.ExitIP, ss.ExitCountry = u.Exit.IP, u.Exit.Country
		if cs := u.ConnStats; cs != nil && cs.Last60m != nil && cs.Last60m.Established >= connStatusMin {
			ss.AbnormalRatio, ss.SlowRatio = wholePercent(cs.Last60m.AbnormalRatio), wholePercent(cs.Last60m.SlowRatio)
		}
		if u.Agent != nil && r.Accounts.Enabled {
			ok := u.Agent.Reachable
			ss.AgentReachable = &ok
			if t := u.Agent.SlotsExpireAt; t != nil && !ok {
				ss.SlotsExpireAt = t.UTC().Format(time.RFC3339)
			}
			if j := u.Agent.Join; j != nil {
				ss.AgentJoin = j.State
				if j.State == joinFailed {
					ss.AgentJoinMessage = j.Error
				}
			}
		}
		st.Servers = append(st.Servers, ss)
	}
	if st.Peers != nil && r.Accounts.Enabled {
		st.Peers.Servers, st.Peers.ServersReachable = int32(r.Accounts.Servers), int32(r.Accounts.ServersReachable)
		if r.Accounts.ClientKeyFingerprint != "" {
			st.Peers.ClientKeyFingerprint = r.Accounts.ClientKeyFingerprint
			st.Peers.ClientIdentityKind, st.Peers.ClientIdentity = r.Accounts.ClientIdentityKind, r.Accounts.ClientIdentity
		}
		for _, u := range r.Upstreams {
			if u.Agent != nil && u.Agent.Refused != "" {
				st.Peers.Unregistered = append(st.Peers.Unregistered, u.Name)
			}
			if u.Agent != nil {
				for _, sr := range u.Agent.SlotRefusals {
					st.Peers.Refused = append(st.Peers.Refused, v1.PeersRefusal{Server: u.Name, Reason: camel(sr.Kind), Code: sr.Code,
						Instances: slices.Clone(sr.Instances), Message: sr.Text})
				}
				for _, w := range u.Agent.LimitWarnings {
					st.Peers.LimitWarnings = append(st.Peers.LimitWarnings, v1.PeersLimitWarning{Server: u.Name, Reason: camel(w.Kind), Message: w.Text})
				}
			}
			if u.Agent != nil && u.Agent.Slots > 0 && !slices.Contains(st.Peers.SlotsHeldAt, u.Name) {
				st.Peers.SlotsHeldAt = append(st.Peers.SlotsHeldAt, u.Name)
				slices.Sort(st.Peers.SlotsHeldAt)
			}
		}
	}
	// Ready / Degraded follow the verdict; the reason is the most important
	// issue. Its text comes from the controller, already in the operator
	// language.
	top := ""
	text := r.Reason
	for _, is := range r.Issues {
		if is.Severity == "critical" || is.Severity == "degraded" || is.Severity == "unknown" {
			top, text = is.Kind, is.Text
			break
		}
	}
	switch r.Verdict {
	case "ok":
		m := i18n.M("op.all_healthy", "ready", st.Copies.Ready, "desired", st.Copies.Desired)
		if st.Copies.Requested != st.Copies.Desired {
			// READY shows ready/requested: the message must not contradict
			// it ("3 of 3" next to "3/4").
			m = i18n.M("op.all_healthy_requested", "ready", st.Copies.Ready, "desired", st.Copies.Desired, "requested", st.Copies.Requested)
		}
		st.Reason, st.Message = ReasonAllHealthy, m.In(in.lang)
		if st.FirstReadyTime == "" {
			st.FirstReadyTime = in.now.UTC().Format(time.RFC3339)
		}
		set(v1.CondReady, "True", ReasonAllHealthy, m)
		set(v1.CondDegraded, "False", ReasonAllHealthy, m)
		if pc := st.Copies.Pending; pc != nil {
			// "2 of 2 ready" next to READY 2/3 says nothing about the third:
			// the message tells that it is accepted and waits, why and until
			// when.
			st.Message = i18n.M("op.with_pending", "message", m, "pending", pc.Message).In(in.lang)
		}
	default:
		reason := camel(top)
		if reason == "" {
			reason = ReasonVerdictDegraded
		}
		st.Reason, st.Message = reason, text
		status, degraded := "False", "True"
		switch {
		case waitingReasons[reason]:
			// Waiting for a person (the registration at an agent) or for
			// the first start of the tunnels: not ready, but nothing is
			// broken — not degraded, and the event is Normal
			// (transitionEvents).
			degraded = "False"
		case r.Verdict == "unknown":
			status, degraded = "Unknown", "Unknown"
		}
		set(v1.CondReady, status, reason, i18n.Plain(text))
		set(v1.CondDegraded, degraded, reason, i18n.Plain(text))
	}
	// CapacityLimited: a warning of the controller that does not change the
	// verdict (the egress works with fewer instances than requested), so
	// without a condition of its own it would be invisible in the object.
	capText := ""
	for _, is := range r.Issues {
		if is.Kind == issueScalingCapacity {
			capText = is.Text
			break
		}
	}
	if capText != "" {
		set(v1.CondCapacityLimited, "True", ReasonScalingCapacity, i18n.Plain(capText))
	} else {
		set(v1.CondCapacityLimited, "False", ReasonCapacityFits, i18n.M("op.capacity_fits"))
	}
	// Progressing: a rollout or a planned change.
	switch ph := st.Rollout.Phase; {
	case ph == "waiting_promotion":
		set(v1.CondProgressing, "True", ReasonRolloutWaiting, i18n.M("op.rollout_waiting", "version", st.Rollout.Target, "canary", st.Rollout.Canary, "hint", st.Rollout.Hint))
	case ph == "canary" || ph == "verify" || ph == "promoting" || ph == "blocked" || ph == controller.RolloutPending:
		set(v1.CondProgressing, "True", ReasonRolloutInProgress, i18n.M("op.rollout_in_progress", "version", st.Rollout.Target, "phase", st.Rollout.Message))
	case r.Changing:
		t := ""
		if len(r.Planned.Changes) > 0 {
			t = r.Planned.Changes[0].Text
		}
		set(v1.CondProgressing, "True", ReasonChangeInProgress, i18n.M("op.change_in_progress", "text", t))
	case st.Copies.Pending != nil && st.Copies.Pending.BlockedBy != blockedDryRun:
		set(v1.CondProgressing, "True", ReasonScalingPostponed, i18n.M("op.scaling_postponed", "text", st.Copies.Pending.Message))
	default:
		set(v1.CondProgressing, "False", ReasonStable, i18n.M("op.stable"))
	}
	st.Conditions = conds
	return st
}

// waitingReasons are the Ready reasons of an object that waits — for a
// person (the registration at an agent) or for its first start to complete
// (the tunnels coming up) — not of a failure: Ready False, Degraded False,
// Normal events (controller issue kinds through camel; a test keeps them
// equal).
var waitingReasons = map[string]bool{ReasonAwaitingRegistration: true, ReasonTunnelsStarting: true}

// blockedDryRun is the controller's blocked_by of a change that is not made
// because spec.copies.manage is false (controller.BlockDryRun; a test keeps
// them equal): it does not wait for anything.
const blockedDryRun = "dry_run"

// pendingOf is the change of the number of instances that the controller
// accepted but that waits (planned.waiting); nil when none.
func pendingOf(r *engineReport) *v1.PendingChange {
	for _, w := range r.Planned.Waiting {
		if w.From == nil || w.To == nil {
			continue
		}
		pc := &v1.PendingChange{From: int32(*w.From), To: int32(*w.To), BlockedBy: w.BlockedBy, Message: w.Text}
		if w.NotBefore != nil {
			pc.NotBefore = w.NotBefore.UTC().Format(time.RFC3339)
		}
		return pc
	}
	return nil
}

// registerCommand fills status.peers.registerCommand from the fingerprint,
// the identity and the cluster, whoever told them (the controller or the
// last status), and the slot limit (0: none known). A controller older than
// 1.9.0 does not tell the identity: the command registers the key, as
// before.
func registerCommand(p *v1.PeersStatus, slots int) {
	if p == nil {
		return
	}
	p.RegisterCommand = ""
	if p.ClientKeyFingerprint != "" && p.Cluster != "" {
		id := controller.ClientIdentity{Kind: controller.IdentityKey, Pin: p.ClientKeyFingerprint}
		if (p.ClientIdentityKind == controller.IdentityURI || p.ClientIdentityKind == controller.IdentityCN) && p.ClientIdentity != "" {
			id.Kind, id.Value = p.ClientIdentityKind, p.ClientIdentity
		}
		p.RegisterCommand = controller.RegisterCommandFor(id, p.Cluster, slots)
	}
}

// registerSlots is the slot limit of the registration: what the controller
// suggests (accounts.register_slots), held against the limit of the last
// status (controller.StableRegisterSlots: it only goes up while the object
// lives, so a controller restart, a node leaving or a passing scale-down
// does not lower the command; the status is the memory across controller
// restarts); while the controller does not tell, the limit of the last
// status.
func registerSlots(rep *engineReport, prev *v1.EgressStatus) int {
	held := 0
	if prev != nil && prev.Peers != nil {
		f := strings.Fields(prev.Peers.RegisterCommand)
		if i := slices.Index(f, "-max-slots"); i >= 0 && i+1 < len(f) {
			if n, err := strconv.Atoi(f[i+1]); err == nil {
				held = n
			}
		}
	}
	if rep != nil && rep.Accounts.RegisterSlots > 0 {
		return controller.StableRegisterSlots(held, rep.Accounts.RegisterSlots)
	}
	return held
}

// keepPeers copies what only the controller tells about the peers (the
// number of servers, how many are reachable, the client key fingerprint)
// from the previous status: a controller that is silent does not mean they
// are gone.
func keepPeers(st, prev *v1.PeersStatus) {
	if st == nil || prev == nil {
		return
	}
	st.Servers, st.ServersReachable, st.ClientKeyFingerprint = prev.Servers, prev.ServersReachable, prev.ClientKeyFingerprint
	st.ClientIdentityKind, st.ClientIdentity = prev.ClientIdentityKind, prev.ClientIdentity
	st.Unregistered = slices.Clone(prev.Unregistered)
	st.Refused = slices.Clone(prev.Refused)
	st.LimitWarnings = slices.Clone(prev.LimitWarnings)
}

// quietReason is the reason and the message for a controller that does not
// tell the state: its own text when it has just started, the poll error
// when it is not reachable, "starting" before the first poll.
func quietReason(pollErr, startText string, starting bool) (string, i18n.Message) {
	switch {
	case starting:
		return ReasonControllerStarting, i18n.Plain(startText)
	case pollErr != "":
		return ReasonControllerUnreachable, i18n.M("op.controller_unreachable", "error", pollErr)
	}
	return ReasonControllerStarting, i18n.M("op.controller_starting")
}

// setCondition sets a condition, keeping the transition time if the status
// has not changed.
func setCondition(conds []v1.Condition, c v1.Condition, now time.Time) []v1.Condition {
	c.LastTransitionTime = now.UTC().Format(time.RFC3339)
	out := make([]v1.Condition, 0, len(conds)+1)
	found := false
	for _, old := range conds {
		if old.Type != c.Type {
			out = append(out, old)
			continue
		}
		found = true
		if old.Status == c.Status {
			c.LastTransitionTime = old.LastTransitionTime
		}
		out = append(out, c)
	}
	if !found {
		out = append(out, c)
	}
	return out
}

// condition returns the condition of the given type (nil if none).
func condition(st *v1.EgressStatus, typ string) *v1.Condition {
	if st == nil {
		return nil
	}
	for i := range st.Conditions {
		if st.Conditions[i].Type == typ {
			return &st.Conditions[i]
		}
	}
	return nil
}

// Following the controller.
//
// The status is a copy of the controller's report, refreshed by a
// reconciliation: on every change of the object and on the regular resync
// (Options.Resync, 15 s). While the egress is steady that is enough, and a
// reconciliation (it applies every object) is not cheap. While something is
// moving towards its target (instances starting or not yet ready, a rollout
// step, a planned change, a verdict other than ok) the reader of `kubectl
// get egress` waits for exactly that change, so the object is reconciled
// again statusFollow after each reconciliation: the status lags the
// controller by at most that plus one reconciliation. A state that stays
// away from its target without any change of the status for statusFollowFor
// (a server that is down for hours, a cluster waiting for its registration
// at an agent) falls back to the resync, which still picks up the next
// change within its period.
const (
	statusFollow    = 5 * time.Second
	statusFollowFor = 10 * time.Minute
)

// atTarget reports whether the status describes an egress at its target:
// verdict ok, every requested instance there and ready, no rollout step or
// planned change in progress, a controller that tells its state. A rollout that waits for a promotion is at its
// target until a person acts (that may take hours).
func atTarget(st *v1.EgressStatus) bool {
	c := st.Copies
	want := max(c.Desired, c.Requested)
	switch st.Rollout.Phase {
	case "canary", "verify", "promoting", "blocked", controller.RolloutPending, controller.RolloutUnknown:
		return false
	}
	if p := condition(st, v1.CondProgressing); p != nil && p.Status == "Unknown" {
		return false // the controller is restarting: its state comes back soon
	}
	if c.Pending != nil && c.Pending.BlockedBy != blockedDryRun {
		return false // accepted and waiting: the change comes by itself
	}
	if st.Peers != nil && len(st.Peers.Leaving) > 0 {
		return false // the slots of a removed server are being released
	}
	return st.Verdict == "ok" && !st.Changing && c.Ready >= want && c.Total == c.Desired
}

// followAfter is when the object is to be reconciled again so that its
// status follows the controller (0: on the regular resync). changed: the
// status just built differs from the stored one.
func (o *Operator) followAfter(n names, st *v1.EgressStatus, changed bool) time.Duration {
	s := o.st(n)
	now := o.now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if atTarget(st) {
		s.followFrom = time.Time{}
		return 0
	}
	if changed || s.followFrom.IsZero() {
		s.followFrom = now
	}
	if now.Sub(s.followFrom) > statusFollowFor {
		return 0
	}
	return statusFollow
}

// connStatusMin is the least number of connections over the last hour for
// status.servers[] to show the shares of abnormal and slow ones (the
// controller's own minimum for its note).
const connStatusMin = 50

// wholePercent is a share as whole percent ("2%"; "": none). Whole percent
// keeps the object quiet: an hour's share rarely moves by a whole percent
// between two reconciliations, and the status is written only when it
// changes.
func wholePercent(p *float64) string {
	if p == nil {
		return ""
	}
	return strconv.Itoa(int(math.Round(*p*100))) + "%"
}
