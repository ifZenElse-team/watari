package webui

import (
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Planned changes and configuration warnings: the model of the sections
// "Configuration warnings" (the strip above the verdict) and "Planned changes".

// warningView is a configuration warning with an explanation shown on click.
type warningView struct {
	issueView
	ID      string   // id of the expandable block (its open state survives live updates)
	Title   string   // short, in the strip
	Details []string // what is wrong and why
	Fix     []string // what to do to make the warning go away
	Fine    string   // what it means for the service
}

// egress: the configuration is generated from an Egress object, so the
// settings are named by its fields only (spec.copies.count), as in the other
// scaling texts (scaling.setting_names).
func warningOf(l i18n.Lang, rep *controller.Report, iv issueView, egress bool) warningView {
	w := warningView{issueView: iv, ID: "w-" + anchorRe.ReplaceAllString(strings.ToLower(iv.Kind), "_"), Title: iv.Text,
		Fine: i18n.T(l, "ui.warn.fine")}
	if iv.Kind != controller.IssueScalingCapacity {
		return w
	}
	s := rep.Scaling
	if s.Requested == nil || s.Desired == nil {
		return w
	}
	req, got := *s.Requested, *s.Desired
	w.Title = i18n.T(l, "ui.warn.capacity.title", "requested", req, "placed", got)
	count := i18n.T(l, "ui.warn.capacity.count", "requested", req, "placed", got)
	if egress {
		count = i18n.T(l, "ui.warn.capacity.count_egress", "requested", req, "placed", got)
	}
	w.Details = append(w.Details, count, i18n.T(l, "ui.warn.capacity.rule"))
	if len(s.CapacityNodes) > 0 {
		w.Details = append(w.Details, i18n.T(l, "ui.warn.capacity.nodes", "n", len(s.CapacityNodes), "nodes", strings.Join(s.CapacityNodes, ", ")))
	} else {
		w.Details = append(w.Details, i18n.T(l, "ui.warn.capacity.no_nodes"))
	}
	var other []string
	for _, n := range s.Nodes {
		if n.Capable {
			continue
		}
		why := strings.Join(n.Reasons, "; ")
		if why == "" {
			why = n.StatusText
		}
		other = append(other, n.Name+" — "+why)
	}
	if len(other) > 0 {
		w.Details = append(w.Details, i18n.T(l, "ui.warn.capacity.other", "nodes", strings.Join(other, "; ")))
	}
	w.Details = append(w.Details, i18n.T(l, "ui.warn.capacity.keeps", "placed", got, "requested", req))
	fixCount := i18n.T(l, "ui.warn.capacity.fix_count", "placed", got)
	if egress {
		fixCount = i18n.T(l, "ui.warn.capacity.fix_count_egress", "placed", got)
	}
	w.Fix = []string{fixCount, i18n.T(l, "ui.warn.capacity.fix_node")}
	return w
}

// plannedChangeView is a planned change in progress.
type plannedChangeView struct {
	C         controller.PlannedChange
	State     stateView
	Initiator string
	Left      string // time left until the deadline
}

type plannedEventView struct {
	E         controller.PlannedEvent
	Initiator string
}

type plannedView struct {
	P       *controller.PlannedInfo
	Changes []plannedChangeView
	Waiting []plannedChangeView // accepted, not started yet
	Recent  []plannedEventView
	Keep    string
	From    string // on a follower: recent events come from the leader
}

// initiatorLabel tells who initiated a change.
func initiatorLabel(l i18n.Lang, code string, egress bool) string {
	switch code {
	case controller.InitConfig:
		if egress {
			return i18n.T(l, "ui.initiator.config_egress")
		}
		return i18n.T(l, "ui.initiator.config")
	case controller.InitNode:
		return i18n.T(l, "ui.initiator.node")
	case controller.InitRollout:
		return i18n.T(l, "ui.initiator.rollout")
	case controller.InitManual:
		return i18n.T(l, "ui.initiator.manual")
	case controller.InitController:
		return i18n.T(l, "ui.initiator.controller")
	}
	return code
}

func buildPlannedView(l i18n.Lang, rep *controller.Report, egress bool) plannedView {
	p := &rep.Planned
	v := plannedView{P: p}
	if p.RecentKeepSeconds != nil {
		v.Keep = fmtDur(l, time.Duration(*p.RecentKeepSeconds)*time.Second)
	}
	if p.RecentSource == controller.SourceLeader {
		v.From = i18n.T(l, "ui.planned.from_leader")
	}
	for _, c := range p.Changes {
		cv := plannedChangeView{C: c, Initiator: initiatorLabel(l, c.Initiator, egress), State: stateView{"changing", i18n.T(l, "ui.planned.state_running"), "⟳", "info"}}
		if c.Overdue {
			cv.State = stateView{"overdue", i18n.T(l, "ui.planned.state_overdue"), "!", "warn"}
		} else if c.Deadline != nil {
			if left := c.Deadline.Sub(rep.GeneratedAt); left > 0 {
				cv.Left = fmtDur(l, left)
			}
		}
		v.Changes = append(v.Changes, cv)
	}
	for _, c := range p.Waiting {
		st := stateView{"waiting", i18n.T(l, "ui.planned.state_waiting"), "⏸", "info"}
		if c.BlockedBy == controller.BlockDryRun {
			st = stateView{"not_done", i18n.T(l, "ui.planned.state_not_done"), "–", "muted"}
		}
		v.Waiting = append(v.Waiting, plannedChangeView{C: c, Initiator: initiatorLabel(l, c.Initiator, egress), State: st})
	}
	for _, e := range p.Recent {
		v.Recent = append(v.Recent, plannedEventView{E: e, Initiator: initiatorLabel(l, e.Initiator, egress)})
	}
	return v
}

// fmtDur is "2m 5s" in the reader's language (hours and minutes, never days).
func fmtDur(l i18n.Lang, d time.Duration) string {
	return i18n.FormatDuration(l, d, i18n.StyleHM)
}
