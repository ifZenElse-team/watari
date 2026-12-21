package webui

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The page model: everything the templates need is collected from the
// report in advance, so the templates do not fail on missing blocks (an
// empty report, unknown, an older instance version). Every human text of the
// model is in the page language.

// serverInfo tells which controller replica answers.
type serverInfo struct {
	Replica  string `json:"replica"`   // pod name (controller.replica of the report)
	Version  string `json:"version"`   // controller version
	Role     string `json:"role"`      // leader | follower | single | unknown
	RoleText string `json:"role_text"` // for people, in the page language
	RoleNote string `json:"role_note"` // why
	// ConfigHash is the configuration version of the answering replica (file
	// hash); ConfigSplit — the controller replicas have different ones (the
	// text says why).
	ConfigHash  string `json:"config_hash"`
	ConfigSplit string `json:"config_split"`
	// ConfigSplitPlanned — the configurations differ within config_wait (planned).
	ConfigSplitPlanned bool `json:"config_split_planned"`
	// LeaderData — the leader's data in the response: "own", "from the
	// leader …" or "unknown …".
	LeaderData    string `json:"leader_data"`
	LeaderUnknown bool   `json:"leader_unknown"`
}

// stateView is a state for display: code, label, icon and colour class.
// Colour is never the only signal: the icon and the label are always there.
type stateView struct {
	Code  string
	Label string
	Icon  string
	Class string // ok | warn | bad | muted | info | notice
}

type cellView struct {
	Anchor   string
	Upstream string
	State    stateView
	Latency  *float64
	Stale    bool
	Hint     string
	// Connections over the last hour that ended abnormally or got their
	// first byte later than 8 s (0: none, or no statistics).
	ConnAbnormal uint64
	ConnSlow     uint64
}

type matrixRow struct {
	Inst  controller.InstanceReport
	State stateView
	Cells []cellView
}

type tunnelView struct {
	T      controller.TunnelReport
	Anchor string
	State  stateView
	Acc    stateView
}

type upstreamView struct {
	U        controller.UpstreamReport
	State    stateView
	Mismatch bool // the actual exit country is not the expected one
}

type instanceView struct {
	I     controller.InstanceReport
	State stateView
}

type issueView struct {
	controller.Issue
	State stateView
}

type pageView struct {
	Lang i18n.Lang
	// Egress: the controller configuration is generated from an Egress object
	// (the operator runs the installation). The labels then do not speak of
	// git or of the configuration file: the person edits the object.
	Egress    bool
	Langs     []langLink
	Title     string
	Rep       *controller.Report
	Server    serverInfo
	Verdict   stateView
	Upstreams []upstreamView
	Instances []instanceView
	Rows      []matrixRow
	Tunnels   []tunnelView
	Problems  []issueView
	Notes     []issueView
	Config    []treeNode
	Scale     scaleView
	// Warnings are configuration warnings (severity: warning) with an explanation.
	Warnings []warningView
	Planned  plannedView
	Rollout  rolloutView
	DS       dsCardView
	// Changing — a planned change is in progress (a calm sign in the header) and what it is.
	Changing     stateView
	ChangingText string

	// Only for the whole page (not for the sections in messages).
	LogoutCSRF string
	Protocol   int
	Initial    any
	Dict       json.RawMessage // ui.js.* catalog entries for app.js
}

var anchorRe = regexp.MustCompile(`[^a-z0-9-]+`)

// tunnelAnchor is the element id of the tunnel "instance/upstream" for links from the table.
func tunnelAnchor(inst, up string) string {
	return "t-" + anchorRe.ReplaceAllString(strings.ToLower(inst), "_") + "--" + anchorRe.ReplaceAllString(strings.ToLower(up), "_")
}

// serverInfoOf tells which controller replica answered and its role — from
// the report (controller.replica, controller.role); replica is the fallback
// name for a report without these fields (an older controller version).
func serverInfoOf(l i18n.Lang, rep *controller.Report, replica string) serverInfo {
	c := rep.Controller
	if c.Replica != "" {
		replica = c.Replica
	}
	si := serverInfo{Replica: replica, Version: c.Version, ConfigHash: c.ConfigHash}
	if c.ConfigHash != "" && !c.ConfigConsistent {
		si.ConfigSplit = c.ConfigNote
	}
	switch c.LeaderState.Source {
	case controller.SourceLeader:
		si.LeaderData = sourceText(l, c.LeaderState.Source, c.LeaderState)
	case controller.SourceUnknown:
		si.LeaderData, si.LeaderUnknown = sourceText(l, c.LeaderState.Source, c.LeaderState), true
	}
	if c.Role != "" {
		si.Role, si.RoleNote = c.Role, c.LeaderNote
		switch c.Role {
		case controller.RoleSingle:
			si.RoleText = i18n.T(l, "ui.role.single")
		case controller.RoleLeader:
			si.RoleText = i18n.T(l, "ui.role.leader")
		case controller.RoleFollower:
			si.RoleText = i18n.T(l, "ui.role.follower")
		default:
			si.Role, si.RoleText = "unknown", i18n.T(l, "ui.role.not_chosen")
		}
		return si
	}
	// A report without controller.role: the role follows the connection
	// manager, otherwise the alert (as before).
	si.Role, si.RoleText, si.RoleNote = "unknown", i18n.T(l, "ui.role.not_elected"), i18n.T(l, "ui.role.not_elected_note")
	switch {
	case rep.Accounts.Enabled:
		si.RoleNote = rep.Accounts.LeaderNote
		if rep.Accounts.Leader {
			si.Role, si.RoleText = "leader", i18n.T(l, "ui.role.leader")
		} else {
			si.Role, si.RoleText = "follower", i18n.T(l, "ui.role.follower")
		}
	case rep.Alert.Enabled:
		si.RoleNote = rep.Alert.SenderNote
		if rep.Alert.Sender {
			si.Role, si.RoleText = "leader", i18n.T(l, "ui.role.leader_alert")
		} else {
			si.Role, si.RoleText = "follower", i18n.T(l, "ui.role.follower")
		}
	}
	if si.RoleNote == "" && si.Role == "leader" && !rep.Accounts.Enabled {
		si.RoleNote = i18n.T(l, "ui.role.alert_sender")
	}
	return si
}

// buildView builds the page model in language l.
func buildView(l i18n.Lang, rep *controller.Report, title, replica string, cfg []treeNode, egress bool) *pageView {
	v := &pageView{Egress: egress, Lang: l, Langs: langLinks(l), Title: title, Rep: rep, Server: serverInfoOf(l, rep, replica), Config: cfg, Scale: buildScaleView(l, rep)}
	v.Verdict = stateOf(l, "verdict", rep.Verdict)

	for _, u := range rep.Upstreams {
		uv := upstreamView{U: u, State: stateOf(l, "upstream", u.State)}
		if u.Introducing && u.State != controller.UpstreamHealthy {
			// A server being added reads "down (being added)", not as an
			// outage (#122); the state code stays.
			uv.State.Label = i18n.T(l, "ui.state.upstream.introducing", "state", uv.State.Label)
			uv.State.Icon, uv.State.Class = "…", "info"
		}
		for _, c := range u.Exit.Countries {
			if u.ExpectedCountry != "" && c != "" && !strings.EqualFold(c, u.ExpectedCountry) {
				uv.Mismatch = true
			}
		}
		v.Upstreams = append(v.Upstreams, uv)
	}
	for _, in := range rep.Instances {
		v.Instances = append(v.Instances, instanceView{I: in, State: stateOf(l, "instance", in.State)})
	}

	stale := func(st stateView) stateView {
		return stateView{Code: st.Code, Label: i18n.T(l, "ui.state.stale", "state", st.Label), Icon: "?", Class: "warn"}
	}
	byID := make(map[string]*controller.TunnelReport, len(rep.Tunnels))
	for i := range rep.Tunnels {
		byID[rep.Tunnels[i].ID] = &rep.Tunnels[i]
	}
	for _, in := range rep.Instances {
		row := matrixRow{Inst: in, State: stateOf(l, "instance", in.State)}
		cells := rep.Matrix[in.Name]
		for _, u := range rep.Upstreams {
			c, ok := cells[u.Name]
			cv := cellView{Anchor: tunnelAnchor(in.Name, u.Name), Upstream: u.Name}
			if !ok {
				cv.State = stateOf(l, "cell", "")
				cv.Hint = i18n.T(l, "ui.state.no_data")
			} else {
				cv.State = stateOf(l, "cell", c.State)
				cv.Latency, cv.Stale = c.LatencyMs, c.Stale
				if c.Stale {
					cv.State = stale(cv.State)
				}
			}
			if t := byID[in.Name+"/"+u.Name]; t != nil && t.StatusText != "" {
				cv.Hint = in.Name + " → " + u.Name + ": " + t.StatusText
			} else if cv.Hint == "" {
				cv.Hint = in.Name + " → " + u.Name + ": " + cv.State.Label
			}
			if ok && c.Conn != nil && !c.Stale {
				cv.ConnAbnormal, cv.ConnSlow = c.Conn.Abnormal, c.Conn.SlowFirstByte
				cv.Hint += "; " + i18n.T(l, "connstats.ui.cell_hint", "established", i18n.Number(c.Conn.Established),
					"abnormal", i18n.Number(c.Conn.Abnormal), "slow", i18n.Number(c.Conn.SlowFirstByte))
			}
			row.Cells = append(row.Cells, cv)
		}
		v.Rows = append(v.Rows, row)
	}

	// Tunnels in the order of the report's instances and upstreams; unknown
	// ones at the end.
	order := map[string]int{}
	for i, u := range rep.Upstreams {
		order[u.Name] = i
	}
	inOrder := map[string]int{}
	for i, in := range rep.Instances {
		inOrder[in.Name] = i
	}
	ts := slices.Clone(rep.Tunnels)
	slices.SortStableFunc(ts, func(a, b controller.TunnelReport) int {
		if d := rank(inOrder, a.Instance) - rank(inOrder, b.Instance); d != 0 {
			return d
		}
		return rank(order, a.Upstream) - rank(order, b.Upstream)
	})
	for _, t := range ts {
		tv := tunnelView{T: t, Anchor: tunnelAnchor(t.Instance, t.Upstream), State: stateOf(l, "cell", t.State)}
		if t.Stale {
			tv.State = stale(tv.State)
		}
		if t.Account != nil {
			tv.Acc = stateOf(l, "account", t.Account.State)
		}
		v.Tunnels = append(v.Tunnels, tv)
	}

	for _, is := range rep.Issues {
		iv := issueView{Issue: is, State: stateOf(l, "severity", is.Severity)}
		switch is.Severity {
		case controller.SeverityNote:
			v.Notes = append(v.Notes, iv)
		case controller.SeverityWarning:
			v.Warnings = append(v.Warnings, warningOf(l, rep, iv, egress))
		default:
			v.Problems = append(v.Problems, iv)
		}
	}
	v.Planned = buildPlannedView(l, rep, egress)
	v.Rollout = buildRolloutView(l, rep, egress)
	v.DS = buildDSCard(l, rep)
	if rep.Changing {
		v.Changing = stateView{"changing", i18n.T(l, "ui.planned.in_progress"), "⟳", "info"}
		var texts []string
		for _, c := range rep.Planned.Changes {
			if c.Overdue {
				continue
			}
			texts = append(texts, c.Text)
			if c.Kind == controller.PlanKindConfig {
				v.Server.ConfigSplitPlanned = true
			}
		}
		if len(texts) > 0 {
			v.ChangingText = texts[0]
			if len(texts) > 1 {
				v.ChangingText += " · " + i18n.T(l, "ui.planned.and_more", "n", len(texts)-1)
			}
		}
	}
	// Instances in a planned transition are shown in a calm colour, not as
	// "not ready" / "?".
	planned := map[string]string{}
	for _, in := range rep.Instances {
		if in.Planned != "" {
			planned[in.Name] = in.Planned
		}
	}
	for i := range v.Rows {
		k, ok := planned[v.Rows[i].Inst.Name]
		if !ok {
			continue
		}
		st := stateOf(l, "planned", k)
		v.Rows[i].State = st
		for j := range v.Rows[i].Cells {
			c := &v.Rows[i].Cells[j]
			if c.State.Class != "ok" {
				c.State = stateView{c.State.Code, st.Label, st.Icon, "info"}
				c.Latency = nil
			}
			c.Hint = v.Rows[i].Inst.Name + ": " + v.Rows[i].Inst.PlannedText
		}
	}
	for i := range v.Instances {
		if k, ok := planned[v.Instances[i].I.Name]; ok {
			v.Instances[i].State = stateOf(l, "planned", k)
		}
	}
	for i := range v.Tunnels {
		if k, ok := planned[v.Tunnels[i].T.Instance]; ok && !v.Tunnels[i].T.Healthy {
			st := stateOf(l, "planned", k)
			v.Tunnels[i].State = stateView{v.Tunnels[i].State.Code, st.Label, st.Icon, "info"}
		}
	}
	return v
}

func rank(m map[string]int, k string) int {
	if i, ok := m[k]; ok {
		return i
	}
	return len(m) + 1
}

// stateOf is the label, icon and colour of a state of the given kind, in
// language l. The code itself (a machine value) is never translated.
func stateOf(l i18n.Lang, kind, code string) stateView {
	ok := func(key string) stateView { return stateView{code, i18n.T(l, key), "✓", "ok"} }            // i18n:dynamic
	warn := func(key string) stateView { return stateView{code, i18n.T(l, key), "!", "warn"} }        // i18n:dynamic
	bad := func(key string) stateView { return stateView{code, i18n.T(l, key), "✕", "bad"} }          // i18n:dynamic
	muted := func(key string) stateView { return stateView{code, i18n.T(l, key), "–", "muted"} }      // i18n:dynamic
	unk := func(key string) stateView { return stateView{code, i18n.T(l, key), "?", "warn"} }         // i18n:dynamic
	info := func(key, icon string) stateView { return stateView{code, i18n.T(l, key), icon, "info"} } // i18n:dynamic
	// i18n:keys ui.state.verdict.ok ui.state.verdict.degraded ui.state.verdict.critical ui.common.unknown
	// i18n:keys ui.state.severity.critical ui.state.severity.degraded ui.state.severity.warning ui.state.severity.note
	// i18n:keys ui.state.planned.scale_up ui.state.planned.rollout ui.state.planned.maintenance ui.state.planned.scale_down
	// i18n:keys ui.state.planned.mode_switch ui.state.planned.other
	// i18n:keys ui.state.node.eligible ui.state.node.maintenance ui.state.node.not_ready ui.state.node.ineligible ui.state.node.absent
	// i18n:keys ui.state.upstream.healthy ui.state.upstream.partial ui.state.upstream.down ui.state.upstream.introducing
	// i18n:keys ui.state.instance.ready ui.state.instance.not_ready ui.state.instance.stopping ui.state.instance.unreachable ui.state.instance.gone
	// i18n:keys ui.state.cell.healthy ui.state.cell.unhealthy ui.state.cell.unavailable ui.state.cell.unknown ui.state.cell.absent ui.state.no_data
	// i18n:keys ui.state.account.active ui.state.account.file ui.state.account.pending_registration ui.state.account.pending_delivery
	// i18n:keys ui.state.account.rejected
	switch kind {
	case "verdict":
		switch code {
		case controller.VerdictOK:
			return ok("ui.state.verdict.ok")
		case controller.VerdictDegraded:
			return warn("ui.state.verdict.degraded")
		case controller.VerdictCritical:
			return bad("ui.state.verdict.critical")
		}
		return unk("ui.common.unknown")
	case "severity":
		switch code {
		case controller.SeverityCritical:
			return bad("ui.state.severity.critical")
		case controller.SeverityDegraded:
			return warn("ui.state.severity.degraded")
		case controller.SeverityUnknown:
			return unk("ui.common.unknown")
		case controller.SeverityWarning:
			return stateView{code, i18n.T(l, "ui.state.severity.warning"), "!", "notice"}
		}
		return muted("ui.state.severity.note")
	case "planned":
		switch code {
		case controller.PlanKindScaleUp:
			return info("ui.state.planned.scale_up", "⟳")
		case controller.PlanKindRollout:
			return info("ui.state.planned.rollout", "⟳")
		case controller.PlanKindMaintenance:
			return info("ui.state.planned.maintenance", "⏸")
		case controller.PlanKindScaleDown:
			return info("ui.state.planned.scale_down", "⏹")
		case controller.PlanKindModeSwitch:
			return info("ui.state.planned.mode_switch", "⇄")
		}
		return info("ui.state.planned.other", "⟳")
	case "node":
		switch code {
		case controller.NodeEligible:
			return ok("ui.state.node.eligible")
		case controller.NodeMaintenance:
			return info("ui.state.node.maintenance", "⏸")
		case controller.NodeNotReady:
			return warn("ui.state.node.not_ready")
		case controller.NodeIneligible:
			return muted("ui.state.node.ineligible")
		case controller.NodeAbsent:
			return muted("ui.state.node.absent")
		}
	case "upstream":
		switch code {
		case controller.UpstreamHealthy:
			return ok("ui.state.upstream.healthy")
		case controller.UpstreamPartial:
			return warn("ui.state.upstream.partial")
		case controller.UpstreamDown:
			return bad("ui.state.upstream.down")
		}
	case "instance":
		switch code {
		case controller.InstanceReady:
			return ok("ui.state.instance.ready")
		case controller.InstanceNotReady:
			return bad("ui.state.instance.not_ready")
		case controller.InstanceStopping:
			return warn("ui.state.instance.stopping")
		case controller.InstanceUnreachable:
			return bad("ui.state.instance.unreachable")
		case controller.InstanceGone:
			return muted("ui.state.instance.gone")
		}
	case "cell":
		switch code {
		case "healthy":
			return ok("ui.state.cell.healthy")
		case "unhealthy":
			return bad("ui.state.cell.unhealthy")
		case "unavailable":
			return bad("ui.state.cell.unavailable")
		case "unknown":
			return unk("ui.state.cell.unknown")
		case controller.CellAbsent:
			return muted("ui.state.cell.absent")
		case "":
			return unk("ui.state.no_data")
		}
	case "account":
		switch code {
		case controller.AccountActive:
			return ok("ui.state.account.active")
		case controller.AccountFile:
			return muted("ui.state.account.file")
		case controller.AccountPendingRegistration:
			return warn("ui.state.account.pending_registration")
		case controller.AccountPendingDelivery:
			return warn("ui.state.account.pending_delivery")
		case controller.AccountRejected:
			return bad("ui.state.account.rejected")
		case controller.AccountUnknown:
			return unk("ui.common.unknown")
		}
	}
	if code == "" {
		return stateView{code, "—", "–", "muted"}
	}
	return stateView{code, code, "?", "warn"}
}
