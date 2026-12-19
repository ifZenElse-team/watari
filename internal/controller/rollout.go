package controller

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Rollout run by the controller (docs/reference.md, "Rollout").
//
// git declares the version — the pod template of the egress StatefulSet (CI
// writes the image with its digest, Flux applies it). The controller sees the
// instances that are not on this version and runs the rollout the same way
// in both modes: canary → verification (ready, all tunnels, healthy on the
// other instances, healthy, connections registered, holds for soak) →
// promotion gate (rollout.promote) → the rest one by one with the same
// verification and pause. An instance is recreated by evicting its pod
// (Eviction API, honours the PDB); Kubernetes itself creates the new pod from
// the current template: the StatefulSet has updateStrategy OnDelete, the
// DaemonSet too (the controller sets it). The controller never rolls the
// image back by itself: a rollback is a revert in git, and the controller
// brings the already updated instances back in the same order (without the
// gate: the previous version is proven).
//
// Decisions are made from facts (which pods are on which version, whether
// the instances are healthy), so a controller restart or a leader change
// continues the rollout from the same point. The leader keeps only the
// history and the stage times in memory.
//
// Human-readable texts are kept as i18n messages (in the plan, in the
// leader's memory and in RolloutInfo) and rendered in the reader's language
// by RolloutInfo.In.

// Rollout phases (rollout.phase).
const (
	RolloutOff       = "off"               // the controller does not run rollouts (no scaling block, no StatefulSet)
	RolloutUnknown   = "unknown"           // not known yet: the controller has not read the StatefulSet (just started, API unavailable)
	RolloutIdle      = "idle"              // all instances are on the version from git
	RolloutDone      = "done"              // the rollout of this version is complete
	RolloutCanary    = "canary"            // the canary is being recreated
	RolloutVerify    = "verify"            // an updated instance is being verified
	RolloutWaiting   = "waiting_promotion" // the canary is healthy and awaits promotion
	RolloutPromoting = "promoting"         // the other instances one by one
	RolloutStopped   = "stopped"           // an updated instance did not become healthy in time
	RolloutBlocked   = "blocked"           // a rollout is needed but is not running now (mode switch, update strategy)
	// RolloutPending: a rollout is about to start: the instances' set is
	// still being brought to the new template (the StatefulSet controller
	// has not processed it, the DaemonSet is not updated yet). Nothing
	// blocks it; it was "blocked" before 1.10.0 (#71), and the operator
	// shows "blocked" of an older controller with these reasons as pending.
	RolloutPending = "pending"
)

// Rollout codes of issues[].
const (
	IssueRolloutWaiting    = "rollout_waiting"     // note: the canary is healthy and awaits promotion by a human
	IssueRolloutFailed     = "rollout_failed"      // degraded: the new version did not become healthy in time — rollout stopped
	IssueRolloutSingleCopy = "rollout_single_copy" // warning: a single instance — its update means an interruption
	IssueModeSwitchStalled = "mode_switch_stalled" // degraded: the mode switch did not finish within switch_grace
	IssueDaemonSetForeign  = "daemonset_foreign"   // degraded (manage) / note: a DaemonSet with this name belongs to someone else
	IssueDaemonSetNodeName = "daemonset_node_name" // warning: a node name is not usable as an instance name
	// IssueUpdateStrategy: warning: the StatefulSet's updateStrategy is not
	// OnDelete (a hand-written manifest with RollingUpdate, maybe with a
	// partition): the controller does not run the rollout, and Kubernetes
	// updates the instances by itself, without a canary or verification.
	IssueUpdateStrategy = "statefulset_update_strategy"
)

// BlockUpdateStrategy: the StatefulSet's updateStrategy is not OnDelete:
// the controller does not run the rollout (rollout.blocked_by). The
// previous scheme, where the StatefulSet ran the rollout by itself with
// RollingUpdate and partition, was removed in 1.9.0; partition is not
// followed.
const BlockUpdateStrategy = "update_strategy"

// BlockPDB: the eviction was rejected by a PodDisruptionBudget (429).
const BlockPDB = "pdb"

// pdbRetryAfter is the back-off after a PDB rejection.
const pdbRetryAfter = 15 * time.Second

// rolloutCopy is an instance in a rollout.
type rolloutCopy struct {
	Name     string // instance name
	Set      string
	Node     string
	Pod      *kPod
	Ordinal  int
	OnTarget bool
	Created  time.Time
}

// rolloutPlan is the computed rollout.
type rolloutPlan struct {
	Phase     string
	PhaseText i18n.Message
	Mode      string // controller | off | unknown
	ModeText  i18n.Message
	Set       string
	Key       string // set|hash
	Version   string
	Image     string
	Hash      string
	Build     string // the build of the image (AnnVersion; "" not known)
	From      string // the version the rollout started from (leader's memory or the instances' build)
	// fromEgress: the settings come from an Egress object; the texts do not
	// speak of git or of the configuration file.
	fromEgress bool

	Copies           []rolloutCopy
	Updated          int
	Total            int
	Canary           string
	CanaryBy         i18n.Message // selection rule
	Next             string
	Focus            string // the instance being verified now
	Checks           []RolloutCheck
	HealthyFor, Need time.Duration
	Deadline         time.Time

	GateNeeded  bool
	PromoteOK   bool
	PromotedBy  i18n.Message
	Stopped     i18n.Message // why the rollout stopped
	Blocked     string
	BlockedText i18n.Message
	MinAvail    int
	Single      bool

	Evict     string // pod to evict
	EvictUID  string // its UID: the eviction's precondition (a successor of the same name is not evicted, #102)
	EvictCopy string
	// Reason is the next action in words (ScalingAction.Reason).
	Reason i18n.Message

	proven []string // UIDs of pods that passed verification for the first time
}

func (p *rolloutPlan) block(code string, text i18n.Message) {
	if p.Blocked == "" {
		p.Blocked, p.BlockedText = code, text
	}
}

func (p *rolloutPlan) reason(m i18n.Message) { p.Reason = m }

func (p rolloutPlan) active() bool {
	switch p.Phase {
	case RolloutCanary, RolloutVerify, RolloutWaiting, RolloutPromoting, RolloutStopped, RolloutBlocked, RolloutPending:
		return true
	}
	return false
}

// rolloutMemView is the part of the leader's memory the computation needs.
type rolloutMemView struct {
	pdbAt    time.Time // last PDB rejection
	pdbErr   string
	active   string // key of the running (unfinished) rollout
	proven   map[string]bool
	seen     map[string]time.Time // pod (uid|name) → when this process first saw it
	lastDone map[string]string
	evicted  map[string]time.Time // instance → when it was evicted (pod not created yet)
	missing  map[string]time.Time // instance → since when this process sees it without a pod
}

// restarting handles a pod of the target version that is being deleted (a
// pod deleted by hand, a drain, an eviction): its replacement comes from the
// same template, so the instance is on the target version with its pod not
// there yet, exactly like an instance whose pod has not been created. It is
// not "outdated": counting it so turned an ordinary restart of an instance
// of the released version into a rollout ("promoting", then "verify").
func (c *rolloutCopy) restarting() {
	if c.Pod != nil && c.Pod.Metadata.DeletionTimestamp != nil {
		c.Pod, c.OnTarget, c.Created = nil, true, time.Time{}
	}
}

// decideRollout computes the rollout from the snapshot and the instance count plan.
func decideRollout(in scaleInput, p *scalePlan) rolloutPlan {
	rc := in.ro
	sts := p.StatefulSet
	r := rolloutPlan{Phase: RolloutOff, Mode: "off", Version: p.TargetVersion, Image: p.TargetImage, Hash: p.TargetHash, Build: p.TargetBuild,
		fromEgress: in.sc.fromEgress()}
	if sts == nil {
		if !in.stsSt.synced || in.kcErr != nil {
			// A controller that has just started (or cannot reach the API)
			// does not know yet whether a rollout is in progress: "off" would
			// read as "rollouts are switched off".
			r.Mode, r.Phase = RolloutUnknown, RolloutUnknown
			r.ModeText = i18n.M("rollout.mode.unknown")
			return r
		}
		r.ModeText = i18n.M("rollout.mode.no_statefulset")
		return r
	}
	v := p.DS
	dsOurs := v.Obj != nil && v.Ours
	set := SetStatefulSet
	switch {
	case p.Switch.Active:
		r.Mode, r.ModeText = "controller", i18n.M("rollout.mode.controller_short")
		r.Set = p.Switch.From
		if len(v.Outdated) > 0 || p.Rollout {
			r.Phase, r.PhaseText = RolloutBlocked, i18n.M("rollout.phase.mode_switch")
			r.block(BlockModeSwitch, r.PhaseText)
		} else {
			r.Phase = RolloutIdle
		}
		return r
	case in.sc.Mode == ScaleDaemonSet && dsOurs:
		set = SetDaemonSet
	}
	r.Set = set
	r.Mode, r.ModeText = "controller", i18n.M("rollout.mode.controller")
	if set == SetStatefulSet && sts.Spec.UpdateStrategy.Type != "OnDelete" {
		// A hand-written StatefulSet with RollingUpdate: the controller runs
		// rollouts only with OnDelete. It neither follows partition nor
		// evicts anything; the configuration problem is an issue
		// (applyRollout).
		r.Phase, r.PhaseText = RolloutBlocked, i18n.M("rollout.phase.update_strategy", "type", cmpOr(sts.Spec.UpdateStrategy.Type, "RollingUpdate"))
		r.block(BlockUpdateStrategy, r.PhaseText)
		return r
	}
	r.Key = set + "|" + r.Hash
	if in.podsOn && !in.podsSt.synced {
		// A controller that has just started has read the StatefulSet but
		// not the pods yet: with no pod known, every instance would count
		// as on the target ("idle", updated = all) in the middle of a
		// rollout, and the next evaluation would go back to it (#95). Not
		// known yet, as before the StatefulSet is read.
		r.Mode, r.Phase = RolloutUnknown, RolloutUnknown
		r.ModeText = i18n.M("rollout.mode.unknown")
		return r
	}
	podsFresh := in.podsOn && in.podsSt.fresh(in.now, in.sc.Kubernetes.StaleAfter.D())

	// The instances of the set and their version.
	switch set {
	case SetStatefulSet:
		if sts.Metadata.Generation != 0 && sts.Status.ObservedGeneration < sts.Metadata.Generation {
			r.Phase, r.PhaseText = RolloutPending, i18n.M("rollout.phase.sts_converging")
			r.block(BlockConverging, r.PhaseText)
			return r
		}
		pods := map[string]*kPod{}
		for i := range in.pods {
			pods[in.pods[i].Metadata.Name] = &in.pods[i]
		}
		for i := range p.Current {
			name := in.sc.StatefulSet + "-" + strconv.Itoa(i)
			c := rolloutCopy{Name: name, Set: set, Ordinal: i, Pod: pods[name], OnTarget: true}
			if pod := c.Pod; pod != nil {
				c.Node = pod.Spec.NodeName
				c.OnTarget = pod.Metadata.Labels["controller-revision-hash"] == sts.Status.UpdateRevision && pod.Metadata.DeletionTimestamp == nil
				if pod.Metadata.CreationTimestamp != nil {
					c.Created = *pod.Metadata.CreationTimestamp
				}
				if pod.Metadata.Labels["controller-revision-hash"] == sts.Status.UpdateRevision {
					c.restarting()
				}
			}
			r.Copies = append(r.Copies, c)
		}
	case SetDaemonSet:
		if !v.Synced {
			r.Phase, r.PhaseText = RolloutPending, i18n.M("rollout.phase.ds_converging")
			r.block(BlockConverging, r.PhaseText)
			return r
		}
		for _, node := range v.Expected {
			c := rolloutCopy{Name: node, Set: set, Node: node, Ordinal: -1, Pod: v.Pods[node], OnTarget: true}
			if pod := c.Pod; pod != nil {
				c.OnTarget = pod.Metadata.Annotations[AnnTemplateHash] == v.Desired.sourceHash && pod.Metadata.DeletionTimestamp == nil
				if pod.Metadata.CreationTimestamp != nil {
					c.Created = *pod.Metadata.CreationTimestamp
				}
				if pod.Metadata.Annotations[AnnTemplateHash] == v.Desired.sourceHash {
					c.restarting()
				}
			}
			r.Copies = append(r.Copies, c)
		}
	}
	r.Total = len(r.Copies)
	if r.Total == 0 {
		r.Phase = RolloutIdle
		return r
	}
	r.Single = r.Total == 1
	r.MinAvail = r.Total - 1
	if rc.MinAvailable > 0 {
		r.MinAvail = min(rc.MinAvailable, r.Total-1)
	}
	var updated, outdated []rolloutCopy
	for _, c := range r.Copies {
		if c.OnTarget {
			updated = append(updated, c)
		} else {
			outdated = append(outdated, c)
		}
	}
	r.Updated = len(updated)
	// The canary: by rule (fixed — the highest ordinal, daemonset — the last
	// by node name) or rollout.canary; if some instances are already updated,
	// the earliest of them (it was updated first).
	pick := func(cs []rolloutCopy) rolloutCopy {
		if rc.Canary != "" {
			for _, c := range cs {
				if c.Name == rc.Canary {
					return c
				}
			}
		}
		return cs[len(cs)-1]
	}
	r.CanaryBy = i18n.M("rollout.canary_rule.highest")
	if set == SetDaemonSet {
		r.CanaryBy = i18n.M("rollout.canary_rule.last_node")
	}
	if rc.Canary != "" {
		if r.fromEgress {
			r.CanaryBy = i18n.M("rollout.canary_rule.configured_egress", "canary", rc.Canary, "fallback", r.CanaryBy)
		} else {
			r.CanaryBy = i18n.M("rollout.canary_rule.configured", "canary", rc.Canary, "fallback", r.CanaryBy)
		}
	}
	r.Canary = pick(r.Copies).Name
	if len(outdated) == 0 && len(updated) > 0 && in.roMem.lastDone[set] == r.Hash {
		r.Phase = RolloutDone
	} else {
		r.Phase = RolloutIdle
	}
	if len(outdated) > 0 && len(updated) > 0 {
		first := slices.MinFunc(updated, func(a, b rolloutCopy) int {
			if a.Pod == nil || b.Pod == nil {
				return cmp.Compare(boolInt(a.Pod == nil), boolInt(b.Pod == nil))
			}
			return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.Name, b.Name))
		})
		r.Canary = first.Name
	}
	rollback := in.roMem.lastDone[set] != "" && in.roMem.lastDone[set] == r.Hash
	switch {
	case rc.Promote == PromoteAuto, promoteMatches(rc.Promote, r.Image, r.Hash), r.Build != "" && r.Version == r.Build && strings.TrimSpace(rc.Promote) == r.Build:
		r.PromoteOK, r.PromotedBy = true, rc.promotedBy()
	case rollback && r.fromEgress:
		r.PromoteOK, r.PromotedBy = true, i18n.M("rollout.promoted_by.revert_egress")
	case rollback:
		r.PromoteOK, r.PromotedBy = true, i18n.M("rollout.promoted_by.revert")
	}

	// Verification of the updated instances.
	healthyN := 0
	verdicts := map[string]copyVerdict{}
	for _, c := range r.Copies {
		vd := in.health.judge(c.Name, c.Pod, in.now)
		verdicts[c.Name] = vd
		if vd.ok {
			healthyN++
		}
	}
	slices.SortFunc(updated, func(a, b rolloutCopy) int { return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.Name, b.Name)) })
	// All instances are on the version from git and no rollout is in memory:
	// nothing to verify (an unhealthy instance in normal operation is not a
	// rollout failure).
	verifyList := updated
	if len(outdated) == 0 && in.roMem.active != r.Key {
		verifyList = nil
	}
	for _, c := range verifyList {
		vd := verdicts[c.Name]
		need := rc.Pause.D()
		if c.Name == r.Canary {
			need = rc.Soak.D()
		}
		uid := ""
		if c.Pod != nil {
			uid = c.Pod.Metadata.UID + "|" + c.Pod.Metadata.Name
		}
		healthyFor := time.Duration(0)
		if vd.ok {
			healthyFor = in.now.Sub(vd.since)
		}
		if vd.ok && healthyFor >= need {
			if uid != "" && !in.roMem.proven[uid] {
				r.proven = append(r.proven, uid)
			}
			continue
		}
		if uid != "" && in.roMem.proven[uid] && c.Pod != nil {
			// It passed verification before and is unhealthy now: the rollout
			// is not necessarily to blame, but nothing more is touched until
			// it is healthy.
			if r.Focus == "" {
				r.Focus, r.Checks, r.HealthyFor, r.Need = c.Name, vd.checks, healthyFor, need
				why := vd.why
				if vd.ok {
					why = i18n.M("rollout.verify.holds", "for", i18n.Age(healthyFor), "need", i18n.Age(need))
				}
				r.block(BlockNotReady, i18n.M("rollout.proven_unhealthy", "instance", c.Name, "why", why))
			}
			continue
		}
		created := c.Created
		if c.Pod == nil {
			// Its verification time counts from the eviction, or from when
			// this process first saw the instance without a pod: a pod that
			// is never created (admission, quota) keeps its deadline, and a
			// stopped rollout does not turn back to verify (#102).
			created = in.now
			if at, ok := in.roMem.evicted[c.Name]; ok && at.Before(created) {
				created = at
			}
			if at, ok := in.roMem.missing[c.Name]; ok && at.Before(created) {
				created = at
			}
		} else if seen, ok := in.roMem.seen[uid]; !ok || seen.After(created.Add(rc.VerifyTimeout.D())) {
			// This process first saw the pod when its verification time was
			// already over (the controller restarted in the middle of a
			// rollout): whether it had passed is not known here, so it is
			// verified again, with the time counted from the first sight,
			// instead of being declared failed at once.
			if !ok {
				seen = in.now
			}
			if seen.After(created.Add(rc.VerifyTimeout.D())) {
				created = seen
			}
		}
		deadline := created.Add(rc.VerifyTimeout.D())
		if r.Focus == "" || r.Phase != RolloutStopped && in.now.After(deadline) {
			r.Focus, r.Checks, r.HealthyFor, r.Need, r.Deadline = c.Name, vd.checks, healthyFor, need, deadline
		}
		if in.now.After(deadline) && len(outdated) > 0 || in.now.After(deadline) && !vd.ok {
			why := vd.why
			if vd.ok {
				why = i18n.M("rollout.verify.only", "for", i18n.Age(healthyFor), "need", i18n.Age(need))
			}
			if r.Phase != RolloutStopped {
				r.Phase = RolloutStopped
				r.Stopped = i18n.M("rollout.stopped", "instance", c.Name, "version", versionMsg(r.Version), "timeout", i18n.Age(rc.VerifyTimeout.D()), "why", why)
				r.Focus, r.Checks, r.HealthyFor, r.Need, r.Deadline = c.Name, vd.checks, healthyFor, need, deadline
			}
			continue
		}
		if r.Phase != RolloutStopped {
			r.Phase = RolloutVerify
		}
	}
	switch r.Phase {
	case RolloutStopped:
		if r.fromEgress {
			r.PhaseText = i18n.M("rollout.phase.stopped_egress", "version", versionMsg(r.Version), "reason", r.Stopped)
		} else {
			r.PhaseText = i18n.M("rollout.phase.stopped", "version", versionMsg(r.Version), "reason", r.Stopped)
		}
		return r
	case RolloutVerify:
		switch {
		case r.Focus == r.Canary && len(outdated) > 0:
			r.PhaseText = i18n.M("rollout.phase.verify_canary", "version", versionMsg(r.Version), "instance", r.Focus, "check", verifyText(r))
		case r.Updated > 1 || len(outdated) == 0:
			r.PhaseText = i18n.M("rollout.phase.verify_promoting", "version", versionMsg(r.Version), "updated", r.Updated, "total", r.Total,
				"instance", r.Focus, "check", verifyText(r))
		default:
			r.PhaseText = i18n.M("rollout.phase.verify", "version", versionMsg(r.Version), "instance", r.Focus, "check", verifyText(r))
		}
		return r
	}
	if len(outdated) == 0 {
		return r // idle / done
	}
	if r.Blocked != "" && len(updated) >= 1 && r.Total > 1 && !r.PromoteOK {
		// The gate is closed and a verified instance (the canary) is
		// unhealthy now: the rollout still waits for promotion, and says
		// what it waits for besides (#102: it showed "promoting").
		r.GateNeeded = true
		r.Phase = RolloutWaiting
		r.PhaseText = i18n.M("rollout.phase.with_wait", "phase", rc.waitingText(versionMsg(r.Version), r.Canary, r.HealthyFor, r.promoteName()),
			"why", r.BlockedText)
		return r
	}
	if r.Blocked != "" {
		r.Phase, r.PhaseText = RolloutPromoting, i18n.M("rollout.phase.blocked", "version", versionMsg(r.Version), "updated", r.Updated, "total", r.Total, "why", r.BlockedText)
		return r
	}
	// The gate: without promotion the controller touches no instance except
	// the canary (instances that got the new version otherwise — drain, a new
	// node — do not count as promotion).
	if len(updated) >= 1 && r.Total > 1 {
		r.GateNeeded = true
		if !r.PromoteOK {
			vd := verdicts[r.Canary]
			r.Phase = RolloutWaiting
			r.Focus, r.Checks = r.Canary, vd.checks
			if vd.ok {
				r.HealthyFor = in.now.Sub(vd.since)
			}
			r.PhaseText = rc.waitingText(versionMsg(r.Version), r.Canary, r.HealthyFor, r.promoteName())
			return r
		}
	}
	// The next instance.
	cand := pick(outdated)
	if len(updated) > 0 {
		cand = outdated[len(outdated)-1]
	}
	r.Next = cand.Name
	if len(updated) == 0 {
		r.Phase = RolloutCanary
		r.Canary = cand.Name
		r.reason(i18n.M("rollout.reason.canary", "instance", cand.Name, "version", versionMsg(r.Version)))
	} else {
		r.Phase = RolloutPromoting
		r.reason(i18n.M("rollout.reason.promote", "instance", cand.Name, "version", versionMsg(r.Version), "n", r.Updated+1, "total", r.Total))
	}
	others := healthyN
	if verdicts[cand.Name].ok {
		others--
	}
	switch {
	case cand.Pod == nil || cand.Pod.Metadata.DeletionTimestamp != nil:
		r.block(BlockConverging, i18n.M("rollout.block.recreating", "instance", cand.Name))
	case in.verdict == VerdictCritical || in.verdict == VerdictUnknown || in.verdict == "":
		r.block(BlockVerdict, i18n.M("rollout.block.verdict", "verdict", cmp.Or(in.verdict, VerdictUnknown)))
	case !podsFresh:
		if in.podsSt.err != nil {
			r.block(BlockAPI, i18n.M("rollout.block.api_error", "error", in.podsSt.err))
		} else {
			r.block(BlockAPI, i18n.M("rollout.block.api"))
		}
	case !in.stsSt.fresh(in.now, in.sc.Kubernetes.StaleAfter.D()):
		// The target is the StatefulSet's updateRevision (and the pod
		// template the DaemonSet is made from): a stale one may be an old
		// revision, and evicting by it would roll a new version out with
		// no canary (#102).
		r.block(BlockAPI, i18n.M("rollout.block.set_stale", "kind", "StatefulSet", "err", errSuffixMsg(in.stsSt.err)))
	case set == SetDaemonSet && (!in.dsOn || !in.dsSt.fresh(in.now, in.sc.Kubernetes.StaleAfter.D())):
		r.block(BlockAPI, i18n.M("rollout.block.set_stale", "kind", "DaemonSet", "err", errSuffixMsg(in.dsSt.err)))
	case others < r.MinAvail:
		if r.fromEgress {
			r.block(BlockNotReady, i18n.M("rollout.block.min_available_egress", "instance", cand.Name, "healthy", others, "need", r.MinAvail))
		} else {
			r.block(BlockNotReady, i18n.M("rollout.block.min_available", "instance", cand.Name, "healthy", others, "need", r.MinAvail))
		}
	}
	if !in.roMem.pdbAt.IsZero() && in.now.Sub(in.roMem.pdbAt) < pdbRetryAfter && r.Blocked == "" {
		// Not a retry every second: the reason is visible, the retry comes after the back-off.
		r.block(BlockPDB, i18n.M("rollout.block.pdb", "pod", cand.Pod.Metadata.Name, "ago", i18n.Age(in.now.Sub(in.roMem.pdbAt)),
			"retry", i18n.Age(pdbRetryAfter-in.now.Sub(in.roMem.pdbAt)), "error", truncate(in.roMem.pdbErr, 200)))
	}
	if !in.sc.Manage {
		r.block(BlockDryRun, i18n.M("rollout.block.dry_run", "setting", in.sc.setting("manage")))
	}
	if r.Blocked == "" {
		r.Evict, r.EvictUID, r.EvictCopy = cand.Pod.Metadata.Name, cand.Pod.Metadata.UID, cand.Name
	}
	switch r.Phase {
	case RolloutCanary:
		r.PhaseText = i18n.M("rollout.phase.canary", "version", versionMsg(r.Version), "instance", cand.Name)
	default:
		r.PhaseText = i18n.M("rollout.phase.promoting", "version", versionMsg(r.Version), "updated", r.Updated, "total", r.Total, "instance", cand.Name)
	}
	if r.Blocked != "" {
		r.PhaseText = i18n.M("rollout.phase.with_wait", "phase", r.PhaseText, "why", r.BlockedText)
	}
	return r
}

// verifyText is the state of the instance being verified: the first failed
// check with the deadline, or how long it has been healthy.
func verifyText(r rolloutPlan) i18n.Message {
	for _, c := range r.Checks {
		if !c.OK {
			return i18n.M("rollout.verify.waiting", "check", c.message(), "deadline", fmtUTC(r.Deadline))
		}
	}
	return i18n.M("rollout.verify.healthy", "for", i18n.Age(r.HealthyFor), "need", i18n.Age(r.Need))
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// promoteName is the version a person promotes the rollout with (the
// promotion hint): the image tag, or the build where the target is the
// build (targetVersion: the tag names another version), else the version
// label.
func (p *rolloutPlan) promoteName() string {
	if p.Build != "" && p.Version == p.Build {
		return p.Build
	}
	return cmp.Or(tagOf(p.Image), p.Version)
}

func tagOf(image string) string {
	t, _ := imageParts(image)
	return t
}

// ---- texts on the wire ----

// localizeWire renders a text field in language l and fills its code and
// parameters for transport (the leader's /v1/replica carries the rollout and
// the recent planned changes to the follower). m is the message when this
// process built the text; the zero message means the field was received from
// another process, and it is rebuilt from the code and parameters (without a
// code — an older leader — the text stays as received).
func localizeWire(m i18n.Message, l i18n.Lang, text, code *string, params *map[string]any) {
	if m.IsZero() {
		m = i18n.Decode(*code, *params, *text)
	}
	*text = m.In(l)
	*code, *params = i18n.Encode(m)
}

// ---- the leader's memory ----

// RolloutEvent is a finished (or interrupted) rollout.
type RolloutEvent struct {
	Version string `json:"version"`
	// From is the version the rollout started from: a version, or "build X"
	// (the build most instances reported).
	From       string         `json:"from"`
	FromCode   string         `json:"from_code,omitempty"`
	FromParams map[string]any `json:"from_params,omitempty"`
	Set        string         `json:"set"`
	Result     string         `json:"result"` // done | stopped | superseded | reverted
	Text       string         `json:"text"`
	TextCode   string         `json:"text_code,omitempty"`
	TextParams map[string]any `json:"text_params,omitempty"`
	Canary     string         `json:"canary"`
	PromotedBy string         `json:"promoted_by"`
	// PromotedByCode and PromotedByParams transport PromotedBy.
	PromotedByCode   string         `json:"promoted_by_code,omitempty"`
	PromotedByParams map[string]any `json:"promoted_by_params,omitempty"`
	StartedAt        *time.Time     `json:"started_at"`
	FinishedAt       time.Time      `json:"finished_at"`

	text, from, promotedBy i18n.Message // set by this process; zero when received
}

// In returns the event with its texts in language l.
func (e RolloutEvent) In(l i18n.Lang) RolloutEvent {
	localizeWire(e.text, l, &e.Text, &e.TextCode, &e.TextParams)
	localizeWire(e.from, l, &e.From, &e.FromCode, &e.FromParams)
	localizeWire(e.promotedBy, l, &e.PromotedBy, &e.PromotedByCode, &e.PromotedByParams)
	return e
}

func newRolloutEvent(e RolloutEvent, text, from, promotedBy i18n.Message) RolloutEvent {
	e.text, e.from, e.promotedBy = text, from, promotedBy
	return e.In(i18n.Default)
}

const maxRolloutHistory = 10

type rolloutMemory struct {
	key, set, hash, version string
	from                    i18n.Message
	started, canaryAt       time.Time
	provenAt, promotedAt    time.Time
	promotedBy              i18n.Message
	canary                  string
	stoppedAt               time.Time
	stopReason              i18n.Message
	finished                bool
	proven                  map[string]bool
	seen                    map[string]time.Time // pod (uid|name) → first seen by this process
	lastDone                map[string]string
	lastVersion             map[string]string
	evicted                 map[string]time.Time
	missing                 map[string]time.Time // instance → since when this process sees it without a pod
	history                 []RolloutEvent
	pdbAt                   time.Time // eviction rejected by a PDB (429)
	pdbErr                  string
}

func newRolloutMemory() rolloutMemory {
	return rolloutMemory{proven: map[string]bool{}, seen: map[string]time.Time{}, lastDone: map[string]string{}, lastVersion: map[string]string{},
		evicted: map[string]time.Time{}, missing: map[string]time.Time{}}
}

func (m *rolloutMemory) view() rolloutMemView {
	v := rolloutMemView{proven: cloneMap(m.proven), seen: cloneMap(m.seen), lastDone: cloneMap(m.lastDone), evicted: cloneMap(m.evicted),
		missing: cloneMap(m.missing), pdbAt: m.pdbAt, pdbErr: m.pdbErr}
	if !m.finished {
		v.active = m.key
	}
	return v
}

func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	out := make(map[K]V, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// snapshot is a copy for the report.
func (m *rolloutMemory) snapshot() rolloutMemory {
	c := *m
	c.history = slices.Clone(m.history)
	c.proven, c.seen, c.lastDone, c.lastVersion, c.evicted, c.missing = nil, nil, nil, nil, nil, nil
	return c
}

func (m *rolloutMemory) push(e RolloutEvent) {
	m.history = append([]RolloutEvent{e}, m.history...)
	if len(m.history) > maxRolloutHistory {
		m.history = m.history[:maxRolloutHistory]
	}
}

// update takes the computation into account (under s.mu): the start, the
// stages and the end of a rollout; fills in the times for display. build is
// the build most instances run (copiesVersion): the "from" of a rollout when
// the leader does not remember the last released version.
func (m *rolloutMemory) update(r *rolloutPlan, build string, now time.Time) {
	for _, uid := range r.proven {
		m.proven[uid] = true
	}
	live := map[string]bool{}
	podless := map[string]bool{} // instances without a pod
	names := map[string]bool{}
	for _, c := range r.Copies {
		names[c.Name] = true
		if c.Pod == nil {
			podless[c.Name] = true
			if _, ok := m.missing[c.Name]; !ok {
				m.missing[c.Name] = now
			}
			continue
		}
		delete(m.missing, c.Name)
		uid := c.Pod.Metadata.UID + "|" + c.Pod.Metadata.Name
		live[uid] = true
		if _, ok := m.seen[uid]; !ok {
			m.seen[uid] = now
		}
	}
	if len(r.Copies) > 0 {
		// Pods that are gone are forgotten: those first seen, those that
		// passed verification (#102: proven grew for ever), and instances
		// that are no longer in the set.
		for uid := range m.seen {
			if !live[uid] {
				delete(m.seen, uid)
			}
		}
		for uid := range m.proven {
			if !live[uid] {
				delete(m.proven, uid)
			}
		}
		for name := range m.missing {
			if !names[name] {
				delete(m.missing, name)
			}
		}
	}
	for name := range m.evicted {
		for _, c := range r.Copies {
			if c.Name == name && c.Pod != nil && c.OnTarget {
				delete(m.evicted, name)
			}
		}
		// Kept while the instance has no pod: its verification time counts
		// from the eviction (#102).
		if now.Sub(m.evicted[name]) > time.Hour && !podless[name] {
			delete(m.evicted, name)
		}
	}
	if r.Mode != "controller" {
		return
	}
	busy := r.active() && r.Phase != RolloutBlocked && r.Phase != RolloutPending
	if busy && m.key != r.Key {
		if m.key != "" && !m.finished {
			res, text := "superseded", i18n.M("rollout.history.superseded", "version", versionMsg(r.Version))
			if m.lastDone[m.set] == r.Hash {
				res, text = "reverted", i18n.M("rollout.history.reverted", "version", versionMsg(r.Version))
				if r.fromEgress {
					text = i18n.M("rollout.history.reverted_egress", "version", versionMsg(r.Version))
				}
			}
			m.push(newRolloutEvent(RolloutEvent{Version: m.version, Set: m.set, Result: res, Canary: m.canary,
				StartedAt: ptrTime(m.started), FinishedAt: now.UTC()}, text, m.from, m.promotedBy))
		}
		from := i18n.Plain(m.lastVersion[r.Set])
		if m.lastVersion[r.Set] == "" && build != "" {
			from = i18n.M("rollout.from_build", "build", build)
		}
		*m = rolloutMemory{key: r.Key, set: r.Set, hash: r.Hash, version: r.Version, from: from, started: now,
			proven: m.proven, seen: m.seen, lastDone: m.lastDone, lastVersion: m.lastVersion, evicted: m.evicted, missing: m.missing, history: m.history}
	}
	if m.key == r.Key && r.Key != "" {
		if r.Canary != "" && m.canary == "" && r.Updated > 0 {
			m.canary, m.canaryAt = r.Canary, now
		}
		if r.GateNeeded && r.Phase != RolloutWaiting && r.Phase != RolloutVerify && m.provenAt.IsZero() {
			m.provenAt = now
		}
		if r.Phase == RolloutWaiting && m.provenAt.IsZero() {
			m.provenAt = now
		}
		if r.Updated > 1 && m.promotedAt.IsZero() {
			m.promotedAt, m.promotedBy = now, r.PromotedBy
		}
		if r.Phase == RolloutStopped && m.stoppedAt.IsZero() {
			m.stoppedAt, m.stopReason = now, r.Stopped
			m.push(newRolloutEvent(RolloutEvent{Version: r.Version, Set: r.Set, Result: "stopped", Canary: m.canary,
				StartedAt: ptrTime(m.started), FinishedAt: now.UTC()}, r.Stopped, m.from, i18n.Message{}))
		}
		if r.Phase != RolloutStopped && !m.stoppedAt.IsZero() {
			m.stoppedAt, m.stopReason = time.Time{}, i18n.Message{} // the instance recovered — the rollout goes on
		}
		if (r.Phase == RolloutIdle || r.Phase == RolloutDone) && !m.finished {
			m.finished = true
			m.lastDone[r.Set], m.lastVersion[r.Set] = r.Hash, r.Version
			text := i18n.M("rollout.history.done", "version", versionMsg(r.Version), "updated", r.Total, "total", r.Total, "took", i18n.Age(now.Sub(m.started)))
			m.push(newRolloutEvent(RolloutEvent{Version: r.Version, Set: r.Set, Result: "done", Canary: m.canary,
				StartedAt: ptrTime(m.started), FinishedAt: now.UTC()}, text, m.from, m.promotedBy))
			r.Phase = RolloutDone
		}
	}
	seen := len(r.Copies) > 0 && !slices.ContainsFunc(r.Copies, func(c rolloutCopy) bool { return c.Pod == nil })
	if !busy && m.key != r.Key && r.Key != "" && (r.Phase == RolloutIdle || r.Phase == RolloutDone) && r.Hash != "" && seen {
		// The first computation after start: everything is already on the
		// version from git — that is the "last released" one. Only if the pods
		// of all instances are visible: an instance without a pod counts as
		// "on the version" (Kubernetes will create it from the current
		// template), and while the pods are not read yet (the controller has
		// just started — for example, together with a template change), "all
		// on the version" means "nothing is known": a remembered template
		// would turn the next rollout into a "revert" without the gate.
		if m.lastDone[r.Set] == "" {
			m.lastDone[r.Set], m.lastVersion[r.Set] = r.Hash, r.Version
		}
	}
}

// ---- in the report ----

// RolloutInfo is /status → rollout: the rollout of a version.
//
// Every human-readable field X has X_code and X_params next to it (the
// catalog key and its parameters): the follower shows the leader's rollout
// (ReplicaScaling.Rollout) and the operator reads it too; they re-render the
// text in their own language. Use In to get the texts in a language.
type RolloutInfo struct {
	Enabled        bool           `json:"enabled"` // the controller runs the rollout (OnDelete / DaemonSet)
	Mode           string         `json:"mode"`    // controller | off | unknown
	ModeText       string         `json:"mode_text"`
	ModeTextCode   string         `json:"mode_text_code,omitempty"`
	ModeTextParams map[string]any `json:"mode_text_params,omitempty"`
	Phase          string         `json:"phase"` // off | unknown | idle | pending | canary | verify | waiting_promotion | promoting | done | stopped | blocked
	PhaseText      string         `json:"phase_text"`
	PhaseTextCode  string         `json:"phase_text_code,omitempty"`
	// PhaseTextParams: parameters of PhaseTextCode.
	PhaseTextParams map[string]any `json:"phase_text_params,omitempty"`
	Set             string         `json:"set"` // statefulset | daemonset

	Target     RolloutVersion `json:"target"`
	From       string         `json:"from"` // the version the rollout started from (leader's memory or the instances' build)
	FromCode   string         `json:"from_code,omitempty"`
	FromParams map[string]any `json:"from_params,omitempty"`
	Updated    int            `json:"updated"`
	Total      int            `json:"total"`
	// Step is how many instances are updated (promotion i of N).
	Step int `json:"step"`

	Canary            string         `json:"canary"`      // the canary (in advance — which one it will be)
	CanaryRule        string         `json:"canary_rule"` // selection rule
	CanaryRuleCode    string         `json:"canary_rule_code,omitempty"`
	CanaryRuleParams  map[string]any `json:"canary_rule_params,omitempty"`
	Next              string         `json:"next"`  // the next instance
	Focus             string         `json:"focus"` // what is being verified now
	Checks            []RolloutCheck `json:"checks"`
	HealthyForSeconds *float64       `json:"healthy_for_seconds"`
	NeedSeconds       *float64       `json:"need_seconds"`
	Deadline          *time.Time     `json:"deadline"`

	Promote           string         `json:"promote"` // value of rollout.promote
	PromoteText       string         `json:"promote_text"`
	PromoteTextCode   string         `json:"promote_text_code,omitempty"`
	PromoteTextParams map[string]any `json:"promote_text_params,omitempty"`
	GateNeeded        bool           `json:"gate_needed"`
	Promoted          bool           `json:"promoted"`
	PromotedBy        string         `json:"promoted_by"`
	PromotedByCode    string         `json:"promoted_by_code,omitempty"`
	PromotedByParams  map[string]any `json:"promoted_by_params,omitempty"`
	PromoteHint       string         `json:"promote_hint"` // what to do to continue
	PromoteHintCode   string         `json:"promote_hint_code,omitempty"`
	PromoteHintParams map[string]any `json:"promote_hint_params,omitempty"`
	StartedAt         *time.Time     `json:"started_at"`
	CanaryAt          *time.Time     `json:"canary_at"`
	ProvenAt          *time.Time     `json:"proven_at"`
	PromotedAt        *time.Time     `json:"promoted_at"`
	WaitingSince      *time.Time     `json:"waiting_since"`

	Stopped           string         `json:"stopped"` // why the rollout stopped
	StoppedCode       string         `json:"stopped_code,omitempty"`
	StoppedParams     map[string]any `json:"stopped_params,omitempty"`
	BlockedBy         string         `json:"blocked_by"`
	BlockedText       string         `json:"blocked_text"`
	BlockedTextCode   string         `json:"blocked_text_code,omitempty"`
	BlockedTextParams map[string]any `json:"blocked_text_params,omitempty"`

	MinAvailable         int     `json:"min_available"`
	SoakSeconds          float64 `json:"soak_seconds"`
	PauseSeconds         float64 `json:"pause_seconds"`
	VerifyTimeoutSeconds float64 `json:"verify_timeout_seconds"`

	Copies  []RolloutCopyInfo `json:"copies"`
	History []RolloutEvent    `json:"history"`
	// Source is self or leader (a follower shows the leader's rollout: the
	// leader decides).
	Source string `json:"source"`

	msg  rolloutTexts // set by this process; zero when received
	lang i18n.Lang    // language of the texts (set by In)
}

// rolloutTexts are the messages behind the text fields of RolloutInfo.
type rolloutTexts struct {
	mode, phase, from, canaryRule, promoteText, promotedBy, promoteHint, stopped, blocked i18n.Message
}

// In returns the rollout block with its texts (including the instances and
// the history) in language l. It works both on a block built by this process
// and on one received from the leader (texts are rebuilt from their codes).
func (ri RolloutInfo) In(l i18n.Lang) RolloutInfo {
	m := ri.msg
	ri.lang = l
	localizeWire(m.mode, l, &ri.ModeText, &ri.ModeTextCode, &ri.ModeTextParams)
	localizeWire(m.phase, l, &ri.PhaseText, &ri.PhaseTextCode, &ri.PhaseTextParams)
	localizeWire(m.from, l, &ri.From, &ri.FromCode, &ri.FromParams)
	localizeWire(m.canaryRule, l, &ri.CanaryRule, &ri.CanaryRuleCode, &ri.CanaryRuleParams)
	localizeWire(m.promoteText, l, &ri.PromoteText, &ri.PromoteTextCode, &ri.PromoteTextParams)
	localizeWire(m.promotedBy, l, &ri.PromotedBy, &ri.PromotedByCode, &ri.PromotedByParams)
	localizeWire(m.promoteHint, l, &ri.PromoteHint, &ri.PromoteHintCode, &ri.PromoteHintParams)
	localizeWire(m.stopped, l, &ri.Stopped, &ri.StoppedCode, &ri.StoppedParams)
	localizeWire(m.blocked, l, &ri.BlockedText, &ri.BlockedTextCode, &ri.BlockedTextParams)
	if ri.Copies != nil {
		cs := make([]RolloutCopyInfo, len(ri.Copies))
		for i, c := range ri.Copies {
			localizeWire(c.text, l, &c.Text, &c.TextCode, &c.TextParams)
			cs[i] = c
		}
		ri.Copies = cs
	}
	if ri.History != nil {
		hs := make([]RolloutEvent, len(ri.History))
		for i, e := range ri.History {
			hs[i] = e.In(l)
		}
		ri.History = hs
	}
	ri.Checks = checksIn(ri.Checks, l)
	if ri.Target.label != "" {
		ri.Target.Version = versionMsg(ri.Target.label).In(l)
	}
	return ri
}

// RolloutVersion is the version from git.
type RolloutVersion struct {
	Version  string `json:"version"` // image tag (or the start of the digest)
	Image    string `json:"image"`
	Hash     string `json:"template_hash"`
	Revision string `json:"revision"` // StatefulSet updateRevision ("" for a DaemonSet)

	label string // Version as built by this process (In renders it in a language)
}

// RolloutCopyInfo is an instance in a rollout.
type RolloutCopyInfo struct {
	Name       string         `json:"name"`
	Set        string         `json:"set"`
	Node       string         `json:"node"`
	Pod        string         `json:"pod"`
	OnTarget   bool           `json:"on_target"`
	Version    string         `json:"version"` // build reported by the instance
	State      string         `json:"state"`   // updated | outdated | updating | canary
	Text       string         `json:"text"`
	TextCode   string         `json:"text_code,omitempty"`
	TextParams map[string]any `json:"text_params,omitempty"`

	text i18n.Message
}

func rolloutCopyState(r rolloutPlan, c rolloutCopy) (string, i18n.Message) {
	switch {
	case c.Pod == nil:
		return "updating", i18n.M("rollout.copy.updating")
	case c.OnTarget && c.Name == r.Canary && r.Updated < r.Total:
		return "canary", i18n.M("rollout.copy.canary")
	case c.OnTarget:
		return "updated", i18n.M("rollout.copy.updated")
	case c.Pod.Metadata.DeletionTimestamp != nil:
		return "updating", i18n.M("rollout.copy.stopping")
	}
	return "outdated", i18n.M("rollout.copy.outdated")
}

// rolloutInfo builds the rollout block from the plan and the memory, with
// texts in English; the report renders it in the request language with In.
func rolloutInfo(cfg *Config, r rolloutPlan, m rolloutMemory, hs healthSnap, now time.Time) RolloutInfo {
	rc := cfg.rollout()
	ri := RolloutInfo{Mode: r.Mode, Phase: r.Phase, Set: r.Set,
		Target: RolloutVersion{Version: r.Version, Image: r.Image, Hash: r.Hash, label: r.Version}, Updated: r.Updated, Total: r.Total, Step: r.Updated,
		Canary: r.Canary, Next: r.Next, Focus: r.Focus, Checks: nonNilChecks(r.Checks),
		Promote: rc.Promote, GateNeeded: r.GateNeeded, Promoted: r.PromoteOK && r.GateNeeded,
		BlockedBy: r.Blocked, MinAvailable: r.MinAvail,
		SoakSeconds: rc.Soak.D().Seconds(), PauseSeconds: rc.Pause.D().Seconds(), VerifyTimeoutSeconds: rc.VerifyTimeout.D().Seconds(),
		Copies: []RolloutCopyInfo{}, History: slices.Clone(m.history), Source: SourceSelf}
	ri.msg = rolloutTexts{mode: r.ModeText, phase: r.PhaseText, canaryRule: r.CanaryBy, promoteText: rc.promoteText(),
		promotedBy: r.PromotedBy, stopped: r.Stopped, blocked: r.BlockedText}
	if ri.History == nil {
		ri.History = []RolloutEvent{}
	}
	ri.Enabled = r.Mode == "controller"
	if r.Focus != "" && (r.Phase == RolloutVerify || r.Phase == RolloutWaiting || r.Phase == RolloutStopped || r.Blocked != "") {
		ri.HealthyForSeconds = ptrF(round1(r.HealthyFor.Seconds()))
		if r.Need > 0 && r.Phase != RolloutWaiting {
			ri.NeedSeconds = ptrF(r.Need.Seconds())
		}
	}
	if !r.Deadline.IsZero() && r.Phase != RolloutWaiting {
		ri.Deadline = ptrTime(r.Deadline)
	}
	if m.key == r.Key && r.Key != "" {
		ri.msg.from = m.from
		ri.StartedAt, ri.CanaryAt, ri.ProvenAt, ri.PromotedAt = ptrTime(m.started), ptrTime(m.canaryAt), ptrTime(m.provenAt), ptrTime(m.promotedAt)
		if !m.promotedBy.IsZero() {
			ri.msg.promotedBy = m.promotedBy
		}
		if r.Phase == RolloutWaiting {
			ri.WaitingSince = ptrTime(m.provenAt)
		}
	}
	if r.Phase == RolloutWaiting {
		ver := r.promoteName()
		ri.msg.promoteHint = i18n.M("rollout.promote_hint", "canary", r.Canary, "version", versionMsg(ver))
		if rc.fromEgress() {
			ri.msg.promoteHint = i18n.M("rollout.promote_hint_egress", "canary", r.Canary, "version", versionMsg(ver), "annotation", PromoteAnnotation)
		}
		if h := rc.PromoteHint; h != "" {
			// A hint from the configuration (the operator's kubectl command)
			// is not in the catalog: the same text in every language.
			ri.msg.promoteHint = i18n.Plain(strings.NewReplacer("{canary}", r.Canary, "{version}", ver).Replace(h))
		}
	}
	for _, c := range r.Copies {
		st, text := rolloutCopyState(r, c)
		ci := RolloutCopyInfo{Name: c.Name, Set: c.Set, Node: c.Node, OnTarget: c.OnTarget, State: st, text: text}
		if c.Pod != nil {
			ci.Pod = c.Pod.Metadata.Name
		}
		if h, ok := hs.copies[c.Name]; ok {
			ci.Version = h.Version
		}
		ri.Copies = append(ri.Copies, ci)
	}
	_ = now
	return ri.In(i18n.Default)
}

func nonNilChecks(c []RolloutCheck) []RolloutCheck {
	if c == nil {
		return []RolloutCheck{}
	}
	return slices.Clone(c)
}

// copiesVersion is the build most of the outdated instances run (for "from
// which version"); "" if unknown.
func copiesVersion(r rolloutPlan, hs healthSnap) string {
	count := map[string]int{}
	for _, c := range r.Copies {
		if c.OnTarget {
			continue
		}
		if h, ok := hs.copies[c.Name]; ok && h.Version != "" {
			count[h.Version]++
		}
	}
	best, n := "", 0
	for _, v := range sortedKeysOf(count) {
		if count[v] > n {
			best, n = v, count[v]
		}
	}
	return best
}

// rolloutStatusLine is the rollout line of the text view, in the language
// the block was rendered in (RolloutInfo.In).
func rolloutStatusLine(ri RolloutInfo) string {
	l := cmp.Or(ri.lang, i18n.Default)
	switch ri.Phase {
	case RolloutOff, RolloutUnknown, "":
		return ""
	case RolloutIdle, RolloutDone:
		return i18n.T(l, "rollout.status.idle", "version", ri.Target.Version)
	}
	return i18n.T(l, "rollout.status.phase", "text", strings.TrimPrefix(ri.PhaseText, i18n.T(l, "rollout.status.trim")))
}
