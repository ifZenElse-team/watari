package controller

import (
	"slices"
	"strings"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// The report: DaemonSet, mode switch, rollout.

// applyFleet fills scaling.daemonset, scaling.switch, the DaemonSet instances in scaling.pods and the issues[] entries (called
// from applyScaling), with the texts in in.lang.
func applyFleet(rep *Report, in buildInput) {
	sc := in.cfg.Scaling
	v := in.scale
	p := v.plan
	l := in.lang
	info := &rep.Scaling
	info.Switch = ScalingSwitch{NotReady: []string{}}
	if v.dsSt == nil {
		return
	}
	d := &ScalingDaemonSet{Name: sc.DaemonSet, Known: p.DS.Known, ExpectedNodes: nonNil(slices.Clone(p.DS.Expected)),
		Excluded: nonNil(slices.Clone(p.DS.Excluded)), BadNames: nonNil(slices.Clone(p.DS.BadNames)), Maintenance: []string{},
		TargetHash: p.DS.Desired.sourceHash, Error: oneline.Join(i18n.Text(l, p.DS.DesiredErr))}
	if o := p.DS.Obj; o != nil {
		d.Exists, d.Managed, d.Foreign = true, p.DS.Ours, p.DS.Foreign
		d.DesiredScheduled, d.CurrentScheduled = int(o.Status.DesiredNumberScheduled), int(o.Status.CurrentNumberScheduled)
		d.Ready, d.Available, d.UpdatedScheduled = int(o.Status.NumberReady), int(o.Status.NumberAvailable), int(o.Status.UpdatedNumberScheduled)
		d.Misscheduled, d.UpdateStrategy = int(o.Status.NumberMisscheduled), o.Spec.UpdateStrategy.Type
		d.TemplateHash, d.Synced = o.Metadata.Annotations[AnnTemplateHash], p.DS.Synced
		d.CreatedAt = ptrTimeP(o.Metadata.CreationTimestamp)
	}
	for _, n := range p.Nodes {
		if n.State == NodeMaintenance && slices.Contains(p.DS.Expected, n.Name) {
			d.Maintenance = append(d.Maintenance, n.Name)
		}
	}
	a := p.DSAction
	d.Plan = ScalingDSPlan{Action: a.Kind, Node: a.Node, Reason: a.Reason.In(l), BlockedBy: a.Blocked, BlockedText: a.BlockedText.In(l)}
	if a.Kind != "" && a.Blocked == "" && !info.Leader && !v.leadAt.IsZero() {
		d.Plan.BlockedBy, d.Plan.BlockedText = followerCode(v.lead), scaleLeaderNote(v.lead).In(l)
	}
	d.Plan.Blocked = d.Plan.BlockedBy != ""
	info.DaemonSet = d
	// The DaemonSet instances go to the common list of instances by the API
	// data.
	for _, c := range p.DS.Copies {
		c = localizePod(l, c)
		if tr, ok := v.planned.transit[c.Instance]; ok && v.planned.ok {
			c.Planned = tr.kind
		}
		info.Pods = append(info.Pods, c)
	}
	if sw := p.Switch; sw.Active {
		info.Switch = ScalingSwitch{InProgress: true, From: sw.From, To: sw.To, Text: sw.Text.In(l), NewReady: sw.NewReady, NewTotal: sw.NewTotal,
			OldLeft: sw.OldLeft, NotReady: renderAll(l, sw.NotReady)}
		if !v.swSince.IsZero() {
			info.Switch.Since = ptrTime(v.swSince)
			dl := v.swSince.Add(sc.SwitchGrace.D())
			info.Switch.Deadline = ptrTime(dl)
			info.Switch.Overdue = in.now.After(dl)
		}
	}
	if v.evalAt.IsZero() {
		return
	}
	sev := SeverityNote
	if sc.Manage {
		sev = SeverityDegraded
	}
	if sc.Mode == ScaleDaemonSet {
		switch {
		case p.DS.Foreign:
			rep.add(sev, IssueDaemonSetForeign, i18n.T(l, "fleet.issue.foreign", "name", sc.DaemonSet), nil, nil)
		case v.dsSt.err != nil:
			rep.add(sev, IssueScalingAPIError, i18n.T(l, "fleet.issue.ds_api", "error", oneline.SummaryIn(l, i18n.Text(l, v.dsSt.err))), nil, nil)
		}
		if len(p.DS.BadNames) > 0 {
			rep.add(SeverityWarning, IssueDaemonSetNodeName, i18n.T(l, "fleet.issue.bad_names", "nodes", strings.Join(p.DS.BadNames, ", "), "setting", sc.setting("node_selector")), nil, nil)
		}
		if p.DS.NodesKnown && len(p.DS.Expected) < max(1, sc.Min) && p.DS.Obj != nil {
			rep.add(SeverityWarning, IssueScalingCapacity, i18n.T(l, "fleet.issue.capacity", "n", len(p.DS.Expected), "setting", sc.setting("min"), "min", max(1, sc.Min)), nil, nil)
		}
	}
	if a.Kind != "" && a.Blocked != "" && a.Blocked != BlockDryRun && a.Blocked != BlockAPI && a.Blocked != BlockDaemonSetForeign && !info.Switch.InProgress {
		rep.add(SeverityNote, IssueScalingPending, i18n.T(l, "scaling.issue.pending", "reason", a.Reason,
			"why", oneline.SummaryIn(l, a.BlockedText.In(l))), nil, nil)
	}
	if info.Switch.InProgress && info.Switch.Overdue {
		why := oneline.SummaryIn(l, cmpOr(strings.Join(info.Switch.NotReady, "; "), cmpOr(a.BlockedText.In(l), p.BlockedText.In(l))))
		rep.add(SeverityDegraded, IssueModeSwitchStalled, i18n.T(l, "fleet.issue.switch_stalled", "from", info.Switch.From, "to", info.Switch.To,
			"grace", i18n.Age(sc.SwitchGrace.D()), "why", cmpOr(why, info.Switch.Text)), info.Switch.NotReady, nil)
	}
}

// rolloutNotKnown is the rollout block of a controller that has not
// evaluated yet (it has just started): the phase is not known, which is not
// the same as "off" (no rollouts).
func rolloutNotKnown() RolloutInfo {
	ri := RolloutInfo{Mode: RolloutUnknown, Phase: RolloutUnknown, Checks: []RolloutCheck{}, Copies: []RolloutCopyInfo{},
		History: []RolloutEvent{}, Source: SourceSelf}
	ri.msg.mode = i18n.M("rollout.mode.unknown")
	return ri
}

// applyRollout fills the rollout block and the rollout issues[] entries.
func applyRollout(rep *Report, in buildInput) {
	l := in.lang
	ri := RolloutInfo{Mode: "off", Phase: RolloutOff, Checks: []RolloutCheck{}, Copies: []RolloutCopyInfo{}, History: []RolloutEvent{}, Source: SourceSelf}
	if in.cfg.Scaling == nil {
		ri.ModeText = i18n.T(l, "fleet.rollout.no_scaling")
		rep.Rollout = ri
		return
	}
	v := in.scale
	if v.evalAt.IsZero() {
		ri = rolloutNotKnown()
	} else {
		ri = rolloutInfo(in.cfg, v.plan.RO, v.ro, v.health, in.now)
	}
	switch in.leadSource() {
	case SourceLeader:
		if lr := in.lead.state.Scaling.Rollout; lr != nil {
			ri = *lr
			ri.Source = SourceLeader
		}
	case SourceUnknown:
		ri.History = []RolloutEvent{}
		ri.Source = SourceUnknown
	}
	// Our own block and the leader's are both rendered in the report's
	// language (the leader's texts are rebuilt from their codes).
	ri = ri.In(l)
	rep.Rollout = ri
	if v.evalAt.IsZero() {
		return
	}
	switch ri.Phase {
	case RolloutStopped:
		rep.add(SeverityDegraded, IssueRolloutFailed, i18n.T(l, "fleet.issue.rollout_stopped", "why", ri.Stopped), []string{ri.Focus}, nil)
	case RolloutWaiting:
		rep.add(SeverityNote, IssueRolloutWaiting, i18n.T(l, "fleet.issue.rollout_waiting", "version", ri.Target.Version, "canary", ri.Canary,
			"hint", ri.PromoteHint), []string{ri.Canary}, nil)
	}
	if ri.Total == 1 && ri.Updated < ri.Total && ri.Mode == "controller" {
		rep.add(SeverityWarning, IssueRolloutSingleCopy, i18n.T(l, "fleet.issue.rollout_single"), nil, nil)
	}
	// A configuration problem of this replica's own view of the StatefulSet
	// (the same API data on both replicas).
	if sts := v.plan.StatefulSet; sts != nil && v.plan.RO.Blocked == BlockUpdateStrategy {
		typ := cmpOr(sts.Spec.UpdateStrategy.Type, "RollingUpdate")
		text := i18n.T(l, "rollout.issue.update_strategy", "name", sts.Metadata.Name, "type", typ)
		if part := sts.partition(); part > 0 {
			text = i18n.T(l, "rollout.issue.update_strategy_partition", "name", sts.Metadata.Name, "type", typ, "partition", part)
		}
		rep.add(SeverityWarning, IssueUpdateStrategy, text, nil, nil)
	}
}
