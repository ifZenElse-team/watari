package webui

import (
	"strconv"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The "Instances and nodes" section (the scaling block of the report) and
// the controller replica details. The model is built in advance: no block
// (scaling disabled), the StatefulSet not read, no nodes — the templates do
// not fail.

type nodeView struct {
	N     controller.ScalingNode
	State stateView
}

type podView struct {
	P     controller.ScalingPod
	State stateView
}

type actionView struct {
	A     controller.ScalingAction
	State stateView
	Text  string
}

type scaleView struct {
	S        *controller.ScalingInfo
	Enabled  bool
	ModeText string
	Manage   stateView // scaling on / dry run
	Desired  string    // a number or "unknown"
	Count    stateView // spec against desired
	Nodes    []nodeView
	Pods     []podView
	Plan     stateView // nothing to do / acting / would act, but does not
	PlanHead string    // what exactly
	Blocked  string    // why it does not act (the code in words)
	Actions  []actionView
	API      stateView
	// Source of the plan and the actions (on a follower — from the leader):
	// label and the "unknown" flag.
	PlanFrom       string
	ActionsFrom    string
	ActionsUnknown bool
	// Short — more instances requested than can be placed (fixed, respect_capacity).
	Short     bool
	Requested int
}

// blockedLabel is the plan.blocked_by code in words (docs/reference.md,
// blocked_by codes).
func blockedLabel(l i18n.Lang, code string) string {
	var key string
	switch code {
	case controller.BlockDryRun:
		key = "ui.blocked.dry_run"
	case controller.BlockFollower:
		key = "ui.blocked.follower"
	case controller.BlockLeaderUnknown:
		key = "ui.blocked.leader_unknown"
	case controller.BlockAPI:
		key = "ui.blocked.api"
	case controller.BlockForbidden:
		key = "ui.blocked.forbidden"
	case controller.BlockNoStatefulSet:
		key = "ui.blocked.no_statefulset"
	case controller.BlockNodesUnknown:
		key = "ui.blocked.nodes_unknown"
	case controller.BlockNodesStale:
		key = "ui.blocked.nodes_stale"
	case controller.BlockRollout:
		key = "ui.blocked.rollout"
	case controller.BlockConverging:
		key = "ui.blocked.converging"
	case controller.BlockInterval:
		key = "ui.blocked.interval"
	case controller.BlockVerdict:
		key = "ui.blocked.verdict"
	case controller.BlockNotReady:
		key = "ui.blocked.not_ready"
	case controller.BlockNoGain:
		key = "ui.blocked.no_gain"
	case controller.BlockConfigWait:
		key = "ui.blocked.config_wait"
	case controller.BlockSwitchWait:
		key = "ui.blocked.switch_wait"
	case controller.BlockDaemonSetForeign:
		key = "ui.blocked.ds_foreign"
	case controller.BlockModeSwitch:
		key = "ui.blocked.mode_switch"
	case controller.BlockDaemonSetError:
		key = "ui.blocked.ds_error"
	case controller.BlockAffinity:
		key = "ui.blocked.affinity"
	case controller.BlockPDB:
		key = "ui.blocked.pdb"
	case "":
		return ""
	default:
		return code
	}
	// i18n:keys ui.blocked.dry_run ui.blocked.follower ui.blocked.leader_unknown ui.blocked.api ui.blocked.forbidden
	// i18n:keys ui.blocked.no_statefulset ui.blocked.nodes_unknown ui.blocked.nodes_stale ui.blocked.rollout
	// i18n:keys ui.blocked.converging ui.blocked.interval ui.blocked.verdict ui.blocked.not_ready ui.blocked.no_gain
	// i18n:keys ui.blocked.config_wait ui.blocked.switch_wait ui.blocked.ds_foreign ui.blocked.mode_switch
	// i18n:keys ui.blocked.ds_error ui.blocked.affinity ui.blocked.pdb
	return i18n.T(l, key) // i18n:dynamic
}

func actionText(l i18n.Lang, a controller.ScalingAction) string {
	key := "ui.action.change"
	switch a.Action {
	case controller.ScaleUp:
		key = "ui.action.up"
	case controller.ScaleDown:
		key = "ui.action.down"
	case controller.ActionDSCreate:
		return i18n.T(l, "ui.action.ds_create", "n", a.To)
	case controller.ActionDSUpdate:
		return i18n.T(l, "ui.action.ds_update")
	case controller.ActionDSExclude:
		return i18n.T(l, "ui.action.ds_exclude", "from", a.From, "to", a.To)
	case controller.ActionDSDelete:
		return i18n.T(l, "ui.action.ds_delete")
	case controller.ActionEvict:
		return i18n.T(l, "ui.action.evict", "from", a.From, "to", a.To)
	}
	// i18n:keys ui.action.change ui.action.up ui.action.down
	s := i18n.T(l, key, "from", a.From, "to", a.To) // i18n:dynamic
	if a.Replacement {
		s += " " + i18n.T(l, "ui.action.replacement")
	}
	return s
}

// sourceText tells where the data comes from: own, "from the leader …, N s
// ago", "unknown".
func sourceText(l i18n.Lang, src string, ls controller.LeaderState) string {
	switch src {
	case controller.SourceLeader:
		who := ls.Replica
		if who == "" {
			who = ls.Address
		}
		if ls.AgeSeconds != nil {
			return i18n.T(l, "ui.source.leader_age", "who", who, "age", fmtSecs(l, ls.AgeSeconds))
		}
		return i18n.T(l, "ui.source.leader", "who", who)
	case controller.SourceUnknown:
		if ls.Error != "" {
			return i18n.T(l, "ui.source.unknown_error", "error", ls.Error)
		}
		return i18n.T(l, "ui.source.unknown")
	}
	return ""
}

func buildScaleView(l i18n.Lang, rep *controller.Report) scaleView {
	s := &rep.Scaling
	v := scaleView{S: s, Enabled: s.Enabled}
	if !s.Enabled {
		return v
	}
	switch s.Mode {
	case controller.ScaleFixed:
		v.ModeText = i18n.T(l, "ui.mode.fixed")
	case controller.ScalePerNode:
		v.ModeText = i18n.T(l, "ui.mode.per_node")
	case controller.ScaleDaemonSet:
		name := s.StatefulSet + "-node"
		if s.DaemonSet != nil {
			name = s.DaemonSet.Name
		}
		v.ModeText = i18n.T(l, "ui.mode.daemonset", "name", name)
	default:
		v.ModeText = s.Mode
	}
	if s.Manage {
		v.Manage = stateView{"manage", i18n.T(l, "ui.summary.manage_on"), "✓", "ok"}
	} else {
		v.Manage = stateView{"dry_run", i18n.T(l, "ui.scaling.dry_run"), "–", "muted"}
	}
	v.Desired = i18n.T(l, "ui.common.unknown")
	if s.Desired != nil {
		v.Desired = strconv.Itoa(*s.Desired)
	}
	if s.Requested != nil && s.Desired != nil && *s.Desired < *s.Requested && s.Capacity != nil {
		v.Short, v.Requested = true, *s.Requested
	}
	switch a := s.Actual; {
	case a == nil:
		v.Count = stateView{"unknown", i18n.T(l, "ui.scaling.sts_unread"), "?", "warn"}
	case s.Desired != nil && a.Spec == *s.Desired && a.Ready == a.Spec:
		v.Count = stateView{"ok", i18n.T(l, "ui.scaling.count_ok"), "✓", "ok"}
	case s.Desired != nil && a.Spec != *s.Desired:
		v.Count = stateView{"differs", i18n.T(l, "ui.scaling.count_differs"), "!", "warn"}
	default:
		v.Count = stateView{"not_ready", i18n.T(l, "ui.scaling.count_not_ready"), "!", "warn"}
	}
	for _, n := range s.Nodes {
		nv := nodeView{N: n}
		switch {
		case n.State != "":
			nv.State = stateOf(l, "node", n.State)
		case n.Eligible:
			nv.State = stateView{"eligible", i18n.T(l, "ui.state.node.eligible"), "✓", "ok"}
		case !n.Present:
			nv.State = stateView{"absent", i18n.T(l, "ui.nodes.not_in_api"), "–", "muted"}
		default:
			nv.State = stateView{"ineligible", i18n.T(l, "ui.nodes.ineligible"), "✕", "muted"}
		}
		if n.ChangeAt != nil {
			nv.State.Label = i18n.T(l, "ui.nodes.settling", "state", nv.State.Label)
		}
		v.Nodes = append(v.Nodes, nv)
	}
	for _, p := range s.Pods {
		pv := podView{P: p}
		switch p.State {
		case controller.PodReady:
			pv.State = stateView{p.State, i18n.T(l, "ui.pods.ready"), "✓", "ok"}
			if !p.Available {
				pv.State = stateView{p.State, i18n.T(l, "ui.pods.ready_not_available"), "!", "warn"}
			}
		case controller.PodStarting, controller.PodPending, controller.PodTerminating:
			pv.State = stateView{p.State, p.StatusText, "!", "warn"}
		default:
			pv.State = stateView{p.State, p.StatusText, "✕", "bad"}
		}
		if pv.State.Label == "" {
			pv.State.Label = p.State
		}
		if p.Planned != "" && p.State != controller.PodReady {
			pv.State = stateOf(l, "planned", p.Planned)
		}
		v.Pods = append(v.Pods, pv)
	}
	pl := s.Plan
	switch {
	case pl.Action == controller.ScaleNone && pl.Blocked:
		v.Plan, v.PlanHead = stateView{"unknown", i18n.T(l, "ui.plan.cannot"), "?", "warn"}, pl.BlockedText
		v.Blocked = blockedLabel(l, pl.BlockedBy)
	case pl.Action == controller.ScaleNone:
		v.Plan, v.PlanHead = stateView{"none", i18n.T(l, "ui.plan.none"), "✓", "ok"}, pl.Reason
	case pl.Blocked:
		v.Plan, v.PlanHead = stateView{"blocked", i18n.T(l, "ui.plan.would"), "!", "warn"}, pl.Reason
		v.Blocked = blockedLabel(l, pl.BlockedBy)
		if pl.BlockedBy == controller.BlockDryRun {
			v.Plan.Class = "muted"
		}
		if pl.BlockedBy == controller.BlockConfigWait {
			v.Plan = stateView{"config_wait", i18n.T(l, "ui.plan.config_wait"), "⟳", "info"}
		}
		if s.Switch.InProgress && (pl.BlockedBy == controller.BlockInterval || pl.BlockedBy == controller.BlockSwitchWait || pl.BlockedBy == controller.BlockConverging) {
			v.Plan = stateView{"switch", i18n.T(l, "ui.plan.switch"), "⟳", "info"}
		}
	default:
		v.Plan, v.PlanHead = stateView{"acting", i18n.T(l, "ui.plan.acting"), "→", "ok"}, pl.Reason
	}
	v.PlanFrom = sourceText(l, s.PlanSource, rep.Controller.LeaderState)
	v.ActionsFrom = sourceText(l, s.ActionsSource, rep.Controller.LeaderState)
	v.ActionsUnknown = s.ActionsSource == controller.SourceUnknown
	for _, a := range s.Actions {
		av := actionView{A: a, Text: actionText(l, a), State: stateView{"ok", i18n.T(l, "ui.action.done"), "✓", "ok"}}
		if a.Result != "ok" {
			av.State = stateView{"error", i18n.T(l, "ui.action.failed"), "✕", "bad"}
		}
		v.Actions = append(v.Actions, av)
	}
	switch {
	case s.API.Forbidden:
		v.API = stateView{"forbidden", i18n.T(l, "ui.api.forbidden"), "✕", "bad"}
	case s.API.OK:
		v.API = stateView{"ok", i18n.T(l, "ui.api.ok"), "✓", "ok"}
	default:
		v.API = stateView{"error", i18n.T(l, "ui.api.error"), "✕", "bad"}
	}
	return v
}

// trustLabel tells how the controller verifies the agent and what verified it.
func trustLabel(l i18n.Lang, a *controller.UpstreamAgent) stateView {
	switch {
	case a.TrustMode == "":
		return stateView{"", "—", "–", "muted"}
	case a.TrustMode == controller.TrustNone:
		return stateView{a.TrustMode, i18n.T(l, "ui.trust.none"), "✕", "bad"}
	case a.VerifiedBy == controller.VerifiedPin:
		return stateView{a.VerifiedBy, i18n.T(l, "ui.trust.pin"), "✓", "ok"}
	case a.VerifiedBy == controller.VerifiedCA && a.TrustMode == controller.TrustCAPin:
		return stateView{a.VerifiedBy, i18n.T(l, "ui.trust.ca_pin"), "!", "warn"}
	case a.VerifiedBy == controller.VerifiedCA:
		return stateView{a.VerifiedBy, i18n.T(l, "ui.trust.ca"), "✓", "ok"}
	}
	return stateView{a.TrustMode, i18n.T(l, "ui.trust.not_yet", "mode", a.TrustMode), "?", "warn"}
}
