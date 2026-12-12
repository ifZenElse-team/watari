package controller

import (
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// A change of the number of instances that is accepted but waits: why, in
// words for people, and until when (scaling.plan.waiting / not_before,
// planned.waiting[], the Egress status.copies.pending). blocked_by stays the
// machine code; blocked_text keeps the technical detail.

// waitingWhy is why a change of the number of instances waits, for people:
// one sentence per blocked_by code, naming the setting as the person knows
// it (the field of the Egress object under the operator). The zero Message:
// nothing waits.
func waitingWhy(sc *Scaling, code string) i18n.Message {
	switch code {
	case "":
		return i18n.Message{}
	case BlockInterval:
		return i18n.M("scaling.waiting.interval", "interval", i18n.Age(sc.ChangeInterval.D()), "setting", sc.setting("change_interval"))
	case BlockConfigWait:
		return i18n.M("scaling.waiting.config_wait", "wait", i18n.Age(sc.ConfigWait.D()))
	case BlockRollout:
		return i18n.M("scaling.waiting.rollout")
	case BlockConverging:
		return i18n.M("scaling.waiting.converging")
	case BlockVerdict:
		return i18n.M("scaling.waiting.verdict")
	case BlockNotReady:
		return i18n.M("scaling.waiting.not_ready")
	case BlockNoGain:
		return i18n.M("scaling.waiting.no_gain")
	case BlockDryRun:
		return i18n.M("scaling.waiting.dry_run", "setting", sc.setting("manage"))
	case BlockFollower:
		return i18n.M("scaling.waiting.follower")
	case BlockLeaderUnknown:
		return i18n.M("scaling.waiting.leader_unknown")
	case BlockAPI:
		return i18n.M("scaling.waiting.api_unavailable")
	case BlockForbidden:
		return i18n.M("scaling.waiting.forbidden")
	case BlockNoStatefulSet:
		return i18n.M("scaling.waiting.statefulset_not_found", "name", sc.StatefulSet)
	case BlockNodesUnknown:
		return i18n.M("scaling.waiting.nodes_unknown")
	case BlockNodesStale:
		return i18n.M("scaling.waiting.nodes_stale")
	case BlockAffinity:
		return i18n.M("scaling.waiting.affinity_conflict")
	case BlockSwitchWait:
		return i18n.M("scaling.waiting.switch_wait")
	case BlockModeSwitch:
		return i18n.M("scaling.waiting.mode_switch")
	case BlockDaemonSetForeign:
		return i18n.M("scaling.waiting.daemonset_foreign", "name", sc.DaemonSet)
	case BlockDaemonSetError:
		return i18n.M("scaling.waiting.daemonset_error")
	case BlockPDB:
		return i18n.M("scaling.waiting.pdb")
	}
	return i18n.M("scaling.waiting.other", "code", code)
}

// waitingNotBefore is the earliest time the change can be made, when it is
// known in advance (change_interval); zero otherwise.
func waitingNotBefore(p *scalePlan, code string) time.Time {
	if code == BlockInterval {
		return p.NextAllowed
	}
	return time.Time{}
}

// clockUTC is a time of day for texts: "14:02:10 UTC" (a wait is minutes
// long, the date adds nothing).
func clockUTC(t time.Time) string { return t.UTC().Format("15:04:05 UTC") }

// waitingChange is the planned.waiting entry for a plan that waits: the
// change, why and until when, in language l. ok is false when nothing
// waits.
func waitingChange(l i18n.Lang, pl ScalingPlan, desired *int) (PlannedChange, bool) {
	if pl.Action == ScaleNone || pl.Action == "" || !pl.Blocked || pl.BlockedBy == "" || pl.From == nil || pl.To == nil {
		return PlannedChange{}, false
	}
	ch := PlannedChange{Kind: pl.Action, Initiator: pl.Initiator, Cause: pl.Cause, Instances: []string{}, Upstreams: []string{},
		Suppressed: []string{}, From: pl.From, To: pl.To, BlockedBy: pl.BlockedBy, NotBefore: pl.NotBefore}
	why := pl.Waiting
	if why == "" {
		why = pl.BlockedText
	}
	var target i18n.Message
	if desired != nil && *desired != *pl.To {
		target = i18n.M("planned.waiting.target", "desired", *desired)
	}
	switch {
	case pl.BlockedBy == BlockDryRun:
		ch.Text = i18n.T(l, "planned.waiting.not_done", "from", *pl.From, "to", *pl.To, "target", target, "why", why)
	case pl.NotBefore != nil:
		ch.Text = i18n.T(l, "planned.waiting.until", "from", *pl.From, "to", *pl.To, "target", target, "at", clockUTC(*pl.NotBefore), "why", why)
	default:
		ch.Text = i18n.T(l, "planned.waiting.text", "from", *pl.From, "to", *pl.To, "target", target, "why", why)
	}
	return ch, true
}
