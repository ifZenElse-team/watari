package webui

import (
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The "Rollout" section (the rollout block of the report), the "awaiting
// promotion" strip in the header and the DaemonSet and mode switch details
// in "Instances and nodes".

type rolloutCopyView struct {
	C     controller.RolloutCopyInfo
	State stateView
}

type rolloutCheckView struct {
	C     controller.RolloutCheck
	State stateView
}

type rolloutEventView struct {
	E     controller.RolloutEvent
	State stateView
}

type rolloutView struct {
	R          *controller.RolloutInfo
	Show       bool // the controller runs rollouts, or the old scheme is used — there is something to show
	Phase      stateView
	Waiting    bool // the canary is healthy and awaits promotion by a person
	Copies     []rolloutCopyView
	Checks     []rolloutCheckView
	HealthyFor string // "healthy for 4m of 2m"
	History    []rolloutEventView
	Source     string
}

// rolloutPhaseState is the rollout phase: colour and label. Waiting for a
// person is neither a warning nor an error (info); stopped is warn (verdict
// degraded).
func rolloutPhaseState(l i18n.Lang, phase string, egress bool) stateView {
	s := func(key, icon, class string) stateView { return stateView{phase, i18n.T(l, key), icon, class} } // i18n:dynamic
	// i18n:keys ui.rollout.phase.idle ui.rollout.phase.done ui.rollout.phase.canary ui.rollout.phase.verify
	// i18n:keys ui.rollout.phase.waiting ui.rollout.phase.promoting ui.rollout.phase.stopped ui.rollout.phase.blocked
	// i18n:keys ui.rollout.phase.off ui.rollout.phase.idle_egress ui.rollout.phase.unknown ui.rollout.phase.pending
	switch phase {
	case controller.RolloutIdle:
		if egress {
			return s("ui.rollout.phase.idle_egress", "✓", "ok")
		}
		return s("ui.rollout.phase.idle", "✓", "ok")
	case controller.RolloutDone:
		return s("ui.rollout.phase.done", "✓", "ok")
	case controller.RolloutCanary:
		return s("ui.rollout.phase.canary", "⟳", "info")
	case controller.RolloutVerify:
		return s("ui.rollout.phase.verify", "⟳", "info")
	case controller.RolloutWaiting:
		return s("ui.rollout.phase.waiting", "⏸", "info")
	case controller.RolloutPromoting:
		return s("ui.rollout.phase.promoting", "⟳", "info")
	case controller.RolloutStopped:
		return s("ui.rollout.phase.stopped", "!", "warn")
	case controller.RolloutBlocked:
		return s("ui.rollout.phase.blocked", "⏸", "info")
	case controller.RolloutPending:
		return s("ui.rollout.phase.pending", "…", "info")
	case controller.RolloutUnknown:
		return s("ui.rollout.phase.unknown", "…", "muted")
	case controller.RolloutOff, "":
		return s("ui.rollout.phase.off", "–", "muted")
	}
	// A phase this version does not know (a leader of another version, such
	// as "partition" of 1.8.0): its code; the leader's phase_text says more.
	return stateView{phase, phase, "?", "muted"}
}

func buildRolloutView(l i18n.Lang, rep *controller.Report, egress bool) rolloutView {
	r := &rep.Rollout
	v := rolloutView{R: r, Show: r.Mode != "" && r.Mode != controller.RolloutOff && r.Mode != controller.RolloutUnknown, Phase: rolloutPhaseState(l, r.Phase, egress),
		Waiting: r.Phase == controller.RolloutWaiting}
	for _, c := range r.Copies {
		cv := rolloutCopyView{C: c}
		switch c.State {
		case "updated":
			cv.State = stateView{c.State, i18n.T(l, "ui.rollout.copy.updated"), "✓", "ok"}
		case "canary":
			cv.State = stateView{c.State, i18n.T(l, "ui.rollout.copy.canary"), "★", "info"}
		case "updating":
			cv.State = stateView{c.State, c.Text, "⟳", "info"}
		default:
			cv.State = stateView{c.State, i18n.T(l, "ui.rollout.copy.old"), "–", "muted"}
		}
		v.Copies = append(v.Copies, cv)
	}
	for _, c := range r.Checks {
		st := stateView{c.Name, i18n.T(l, "ui.rollout.check.passed"), "✓", "ok"}
		if !c.OK {
			st = stateView{c.Name, i18n.T(l, "ui.rollout.check.failed"), "…", "info"}
			if r.Phase == controller.RolloutStopped {
				st = stateView{c.Name, i18n.T(l, "ui.rollout.check.failed"), "✕", "bad"}
			}
		}
		v.Checks = append(v.Checks, rolloutCheckView{C: c, State: st})
	}
	if r.HealthyForSeconds != nil {
		healthy := fmtDur(l, time.Duration(*r.HealthyForSeconds*float64(time.Second)))
		if r.NeedSeconds != nil {
			v.HealthyFor = i18n.T(l, "ui.rollout.healthy_for_of", "d", healthy, "need", fmtDur(l, time.Duration(*r.NeedSeconds*float64(time.Second))))
		} else {
			v.HealthyFor = i18n.T(l, "ui.rollout.healthy_for", "d", healthy)
		}
	}
	for _, e := range r.History {
		ev := rolloutEventView{E: e}
		switch e.Result {
		case "done":
			ev.State = stateView{e.Result, i18n.T(l, "ui.rollout.result.done"), "✓", "ok"}
		case "stopped":
			ev.State = stateView{e.Result, i18n.T(l, "ui.rollout.result.stopped"), "!", "warn"}
		case "reverted":
			ev.State = stateView{e.Result, i18n.T(l, "ui.rollout.result.reverted"), "↩", "info"}
		case "superseded":
			ev.State = stateView{e.Result, i18n.T(l, "ui.rollout.result.superseded"), "↪", "info"}
		default:
			ev.State = stateView{e.Result, e.Result, "–", "muted"}
		}
		v.History = append(v.History, ev)
	}
	switch r.Source {
	case controller.SourceLeader, controller.SourceUnknown:
		v.Source = sourceText(l, r.Source, rep.Controller.LeaderState)
	}
	return v
}

// dsCardView is the DaemonSet and the mode switch for "Instances and nodes".
type dsCardView struct {
	D           *controller.ScalingDaemonSet
	Show        bool
	State       stateView
	Plan        stateView
	Blocked     string // why it does not act (the code in words)
	Switch      *controller.ScalingSwitch
	SwitchState stateView
	SwitchLeft  string
}

func buildDSCard(l i18n.Lang, rep *controller.Report) dsCardView {
	s := &rep.Scaling
	d := s.DaemonSet
	v := dsCardView{D: d, Show: d != nil && (d.Exists || s.Mode == controller.ScaleDaemonSet)}
	if !v.Show {
		return v
	}
	switch {
	case d.Foreign:
		v.State = stateView{"foreign", i18n.T(l, "ui.ds.foreign"), "✕", "bad"}
	case !d.Exists:
		v.State = stateView{"absent", i18n.T(l, "ui.ds.absent"), "–", "muted"}
	case d.Ready == d.DesiredScheduled && d.Synced:
		v.State = stateView{"ok", i18n.T(l, "ui.ds.all_ready", "n", d.Ready), "✓", "ok"}
	default:
		v.State = stateView{"changing", i18n.T(l, "ui.ds.ready_of", "ready", d.Ready, "total", d.DesiredScheduled), "⟳", "info"}
	}
	switch p := d.Plan; {
	case p.Action == "":
		v.Plan = stateView{"none", i18n.T(l, "ui.plan.none"), "✓", "ok"}
	case p.Blocked && p.BlockedBy == controller.BlockDryRun:
		v.Plan = stateView{"blocked", i18n.T(l, "ui.plan.would_dry"), "–", "muted"}
	case p.Blocked:
		v.Plan = stateView{"blocked", i18n.T(l, "ui.plan.would"), "!", "warn"}
	default:
		v.Plan = stateView{"acting", i18n.T(l, "ui.plan.acting"), "→", "ok"}
	}
	v.Blocked = blockedLabel(l, d.Plan.BlockedBy)
	if sw := s.Switch; sw.InProgress {
		v.Switch = &s.Switch
		v.SwitchState = stateView{"switch", i18n.T(l, "ui.ds.switching"), "⟳", "info"}
		if sw.Overdue {
			v.SwitchState = stateView{"overdue", i18n.T(l, "ui.ds.switch_overdue"), "!", "warn"}
		} else if sw.Deadline != nil {
			if left := sw.Deadline.Sub(rep.GeneratedAt); left > 0 {
				v.SwitchLeft = fmtDur(l, left)
			}
		}
	}
	return v
}
