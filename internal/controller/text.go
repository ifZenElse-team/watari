package controller

import (
	"cmp"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Icons of the text view.
const (
	iconOK      = "✅"
	iconBad     = "🔴"
	iconWarn    = "⚠️"
	iconUnknown = "❓"
	iconIntro   = "⏳" // a server being added
)

func verdictIcon(v string) string {
	switch v {
	case VerdictOK:
		return iconOK
	case VerdictDegraded:
		return iconWarn
	case VerdictUnknown:
		return iconUnknown
	}
	return iconBad
}

// cellIcon: healthy — ✅; unhealthy or tunnel not up — 🔴; the first probe
// has not completed, the instance has no such upstream, stale data — ⚠️.
func cellIcon(c Cell) string {
	switch {
	case c.Stale:
		return iconWarn
	case c.Healthy:
		return iconOK
	case c.State == "unhealthy" || c.State == "unavailable":
		return iconBad
	}
	return iconWarn
}

// RenderText renders a compact table: the verdict on top, instances as
// rows, upstreams as columns, the upstream summary and the problems below.
// The optional lang is the language of the table's own words; it defaults to
// the language the report was built in (ReportIn), which is what it should
// be: the report's texts are already rendered in that language.
func RenderText(r Report, lang ...i18n.Lang) string {
	l := r.Lang()
	if len(lang) > 0 && lang[0] != "" {
		l = lang[0]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s watari: %s — %s\n", verdictIcon(r.Verdict), strings.ToUpper(r.Verdict), r.Reason)
	s := r.Summary
	vers := make([]string, 0, len(r.Versions))
	for _, v := range r.Versions {
		vers = append(vers, fmt.Sprintf("%s×%d", v.Version, len(v.Instances)))
	}
	rollout := i18n.M("text.rolling_update.no")
	if r.RolloutInProgress {
		rollout = i18n.M("text.rolling_update.yes")
	}
	b.WriteString(i18n.T(l, "text.summary", "time", r.GeneratedAt.UTC().Format("2006-01-02 15:04:05 UTC"),
		"visible", s.InstancesVisible, "expected", s.InstancesExpected, "ready", s.InstancesReady,
		"versions", strings.Join(vers, ", "), "rolling_update", rollout) + "\n")
	if sel := r.Selection; sel != nil {
		what := strings.Trim(sel.Instance+" × "+sel.Upstream, " ×")
		b.WriteString(i18n.T(l, "text.selection", "what", what, "icon", verdictIcon(sel.Verdict),
			"verdict", strings.ToUpper(sel.Verdict), "reason", sel.Reason) + "\n")
	}
	b.WriteString("\n")

	head := []string{i18n.T(l, "text.col.instance"), i18n.T(l, "text.col.ready"), i18n.T(l, "text.col.version"), i18n.T(l, "text.col.data")}
	for _, u := range r.Upstreams {
		head = append(head, u.Name)
	}
	rows := [][]string{head}
	for _, in := range r.Instances {
		ready := iconBad
		switch {
		case in.Ready:
			ready = iconOK
		case in.State == InstanceGone:
			ready = "—"
		}
		age := "—"
		if in.DataAgeSeconds != nil {
			age = fmtAgeIn(l, time.Duration(*in.DataAgeSeconds*float64(time.Second)))
			if !in.Reachable {
				age += " " + iconWarn
			}
		}
		ver := in.Version
		if ver == "" {
			ver = "—"
		}
		line := []string{in.Name, ready, ver, age}
		cells := r.Matrix[in.Name]
		for _, u := range r.Upstreams {
			c, ok := cells[u.Name]
			if !ok {
				line = append(line, "—")
				continue
			}
			v := cellIcon(c)
			if c.Healthy && c.LatencyMs != nil {
				v += fmt.Sprintf(" %.0fms", *c.LatencyMs)
			}
			line = append(line, v)
		}
		rows = append(rows, line)
	}
	if len(r.Instances) == 0 {
		rows = append(rows, []string{i18n.T(l, "text.no_instances")})
	}
	writeTable(&b, rows)

	if len(r.Upstreams) > 0 {
		b.WriteString("\n" + i18n.T(l, "text.upstreams") + "\n")
		for _, u := range r.Upstreams {
			icon := map[string]string{UpstreamHealthy: iconOK, UpstreamPartial: iconWarn, UpstreamDown: iconBad}[u.State]
			status := u.StatusText
			if u.Introducing && u.State != UpstreamHealthy {
				// Being added: not an outage (#122).
				icon, status = iconIntro, i18n.T(l, "text.upstream.introducing", "status", status)
			}
			title := u.Name
			if u.Title != u.Name {
				title += " (" + u.Title + ")"
			}
			if u.Location != "" {
				title += ", " + u.Location
			}
			fmt.Fprintf(&b, "  %s %s: %s", icon, title, status)
			if u.LatencyAvgMs != nil {
				b.WriteString("; " + i18n.T(l, "text.upstream.latency",
					"avg", fmt.Sprintf("%.0f", *u.LatencyAvgMs), "max", fmt.Sprintf("%.0f", *u.LatencyMaxMs)))
			}
			if u.State != UpstreamHealthy && u.LastError != "" {
				b.WriteString("; " + i18n.T(l, "text.upstream.error", "instance", u.LastErrorInstance,
					"error", shortText(l, cmp.Or(u.lastErrSummary, u.LastError))))
			}
			b.WriteString("\n")
			writeConnStats(&b, l, u.ConnStats)
		}
	}
	shown := writeServers(&b, r, l)
	writeAgents(&b, r, l)
	writeScalingIn(&b, r, l)
	problems, notes := r.Problems, r.Notes
	if sel := r.Selection; sel != nil {
		problems, notes = sel.Problems, sel.Notes
	}
	if len(r.Warnings) > 0 {
		b.WriteString("\n" + i18n.T(l, "text.warnings") + "\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "  %s %s\n", iconWarn, w)
		}
	}
	if r.Planned.Enabled && (len(r.Planned.Changes) > 0 || len(r.Planned.Waiting) > 0 || len(r.Planned.Recent) > 0) {
		b.WriteString("\n" + i18n.T(l, "text.planned") + "\n")
		for _, ch := range r.Planned.Changes {
			mark := "⏳"
			if ch.Overdue {
				mark = iconWarn
			}
			fmt.Fprintf(&b, "  %s %s\n", mark, ch.Text)
		}
		for _, ch := range r.Planned.Waiting {
			fmt.Fprintf(&b, "  ⏸ %s\n", ch.Text)
		}
		for _, e := range r.Planned.Recent {
			fmt.Fprintf(&b, "  ✓ %s — %s\n", fmtUTC(e.At), e.Text)
		}
	}
	if len(problems) > 0 {
		b.WriteString("\n" + i18n.T(l, "text.problems") + "\n")
		for _, p := range problems {
			fmt.Fprintf(&b, "  - %s\n", p)
		}
	}
	var rest []string
	for _, n := range notes {
		if !shown[n] {
			rest = append(rest, n)
		}
	}
	if len(rest) > 0 {
		b.WriteString("\n" + i18n.T(l, "text.notes") + "\n")
		for _, p := range rest {
			fmt.Fprintf(&b, "  - %s\n", p)
		}
	}
	// Who answered (two controller replicas behind one Service), as the last line.
	if c := r.Controller; c.Replica != "" || c.Role != "" {
		line := i18n.T(l, "text.footer", "replica", cmpOr(c.Replica, "?"), "role", roleText(c.Role), "hash", shortHash(c.ConfigHash))
		if !c.ConfigConsistent {
			line += " · " + iconWarn + " " + i18n.T(l, "text.footer.config_split")
		}
		if ls := c.LeaderState; ls.Source == SourceUnknown {
			line += " · " + iconWarn + " " + i18n.T(l, "text.footer.leader_unknown", "error", shortText(l, ls.Error))
		}
		b.WriteString("\n" + line + "\n")
	}
	return b.String()
}

// writeAgents writes the "agents" block: the manager of managed connections
// and a line per bannin agent (reachable or not, version, slots, lease);
// tunnels on a managed key that are not active, as separate lines.
func writeAgents(b *strings.Builder, r Report, l i18n.Lang) {
	a := r.Accounts
	if !a.Enabled {
		return
	}
	role := i18n.M("text.agents.follower")
	if a.Leader {
		role = i18n.M("text.agents.leader")
	}
	sync := i18n.M("text.agents.no_sync")
	if a.LastSyncAt != nil {
		sync = i18n.M("text.agents.sync", "age", i18n.Age(r.GeneratedAt.Sub(*a.LastSyncAt)))
	}
	b.WriteString("\n" + i18n.T(l, "text.agents.header", "cluster", a.Cluster, "role", role, "sync", sync,
		"managed", a.TunnelsManaged, "active", a.TunnelsActive) + "\n")
	for _, u := range r.Upstreams {
		ag := u.Agent
		if ag == nil {
			continue
		}
		if !ag.Reachable {
			why := cmp.Or(ag.lastErrSummary, ag.LastError)
			if why == "" {
				why = i18n.T(l, "text.agents.not_polled")
			}
			if ag.RejectedKeyFingerprint != "" {
				why += " " + i18n.T(l, "text.agents.presented_key", "fingerprint", ag.RejectedKeyFingerprint)
			}
			line := "  🔴 " + i18n.T(l, "text.agents.unreachable", "upstream", u.Name, "url", ag.URL, "why", shortText(l, why))
			if ag.NextTryAt != nil {
				line += "; " + retryMsg(*ag.NextTryAt, r.GeneratedAt).In(l)
			}
			if ag.SlotsExpireAt != nil {
				line += "; " + i18n.T(l, "text.agents.slots_expire", "time", fmtUTC(*ag.SlotsExpireAt))
			}
			b.WriteString(line + "\n")
			continue
		}
		line := "  ✅ " + i18n.T(l, "text.agents.line", "upstream", u.Name, "url", ag.URL, "version", ag.Version,
			"trust", trustText(ag, l), "slots", ag.Slots)
		if n := len(ag.OrphanSlots); n > 0 {
			line += " " + i18n.T(l, "text.agents.orphans", "n", n)
		}
		if ag.LeaseExpiresAt != nil {
			line += ", " + i18n.T(l, "text.agents.lease", "time", fmtUTC(*ag.LeaseExpiresAt))
		}
		if ag.LastRenewAt != nil {
			line += ", " + i18n.T(l, "text.agents.renewed", "age", i18n.Age(r.GeneratedAt.Sub(*ag.LastRenewAt)))
		}
		if ag.RenewError != "" {
			line += ", " + i18n.T(l, "text.agents.renew_failed", "error", shortText(l, cmp.Or(ag.renewErrSummary, ag.RenewError)))
		}
		b.WriteString(line + "\n")
	}
	for _, t := range r.Tunnels {
		if t.Account == nil || t.Account.KeySource != "managed" || t.Account.State == AccountActive || t.Stale {
			continue
		}
		fmt.Fprintf(b, "  ⚠️ %s: %s\n", t.ID, shortText(l, t.Account.StatusText))
	}
}

// roleText describes the controller replica's role in words (a message
// parameter, rendered in the reader's language).
func roleText(role string) i18n.Message {
	switch role {
	case RoleSingle:
		return i18n.M("text.role.single")
	case RoleLeader:
		return i18n.M("text.role.leader")
	case RoleFollower:
		return i18n.M("text.role.follower")
	}
	return i18n.M("text.role.none")
}

// trustText tells how the agent was verified: by the pinned key
// (sha256:…), by the CA.
func trustText(ag *UpstreamAgent, l i18n.Lang) string {
	switch ag.VerifiedBy {
	case VerifiedPin:
		return i18n.T(l, "text.trust.pin", "fingerprint", shortPin(ag.KeyFingerprint))
	case VerifiedCA:
		if ag.TrustMode == TrustCAPin {
			return i18n.T(l, "text.trust.ca_unpinned", "fingerprint", shortPin(ag.KeyFingerprint))
		}
		return i18n.T(l, "text.trust.ca")
	}
	return i18n.T(l, "text.trust.other", "mode", ag.TrustMode)
}

// shortPin is "sha256:" and the first 12 characters (as in the peers logs).
func shortPin(p string) string {
	if len(p) > len("sha256:")+12 {
		return p[:len("sha256:")+12] + "…"
	}
	return p
}

// writeServers writes the "servers" block: the server address, the actual
// exit (address, country), hosting and city; discrepancies as separate
// lines. It returns the texts of the discrepancies shown (they are not
// repeated among the notes).
func writeServers(b *strings.Builder, r Report, l i18n.Lang) map[string]bool {
	shown := map[string]bool{}
	if len(r.Upstreams) == 0 {
		return shown
	}
	b.WriteString("\n" + i18n.T(l, "text.servers") + "\n")
	for _, u := range r.Upstreams {
		var parts []string
		if sv := u.Server; sv.Host != "" {
			srv := sv.Host
			port := ""
			if sv.Port != nil {
				port = strconv.Itoa(*sv.Port)
				srv += ":" + port
			}
			// Addresses without the port if it is the server's; an address equal to host is not repeated.
			var shown []string
			for _, a := range sv.Addresses {
				if h, p, err := net.SplitHostPort(a); err == nil && p == port {
					a = h
				}
				if a != sv.Host {
					shown = append(shown, a)
				}
			}
			if len(shown) > 0 {
				srv += " → " + strings.Join(shown, ", ")
			}
			parts = append(parts, i18n.T(l, "text.server", "server", srv))
		}
		if e := u.Exit; e.IP != "" {
			ex := strings.Join(e.IPs, ", ")
			var meta []string
			if len(e.Countries) > 0 {
				meta = append(meta, strings.Join(e.Countries, ", "))
			}
			if len(e.Colos) > 0 {
				meta = append(meta, strings.Join(e.Colos, ", "))
			}
			if e.AgeText != "" {
				meta = append(meta, i18n.T(l, "text.ago", "age", e.AgeText))
			}
			if len(meta) > 0 {
				ex += " (" + strings.Join(meta, ", ") + ")"
			}
			parts = append(parts, i18n.T(l, "text.exit", "exit", ex))
		} else {
			parts = append(parts, i18n.T(l, "text.exit.unknown"))
		}
		var place []string
		for _, x := range []string{u.Hosting, u.City} {
			if x != "" {
				place = append(place, x)
			}
		}
		if u.ExpectedCountry != "" {
			place = append(place, i18n.T(l, "text.expected", "country", u.ExpectedCountry))
		}
		if len(place) > 0 {
			parts = append(parts, strings.Join(place, ", "))
		}
		title := u.Name
		if u.Title != u.Name {
			title += " (" + u.Title + ")"
		}
		fmt.Fprintf(b, "  %s: %s\n", title, strings.Join(parts, "; "))
		for _, d := range u.Discrepancies {
			fmt.Fprintf(b, "    %s %s\n", iconWarn, d.Text)
			shown[d.Text] = true
		}
	}
	return shown
}

// writeTable aligns columns by visible width (icons take two cells).
func writeTable(b *strings.Builder, rows [][]string) {
	var widths []int
	for _, r := range rows {
		for i, c := range r {
			if i >= len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], displayWidth(c))
		}
	}
	for _, r := range rows {
		var line strings.Builder
		for i, c := range r {
			line.WriteString(c)
			if i < len(r)-1 {
				line.WriteString(strings.Repeat(" ", widths[i]-displayWidth(c)+2))
			}
		}
		b.WriteString(strings.TrimRight(line.String(), " "))
		b.WriteString("\n")
	}
}

// displayWidth is the width of a string in a monospace terminal: emoji
// icons take two cells, the variation selector (U+FE0F) zero, the rest one.
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		switch {
		case r == 0xFE0F:
		case r == 0x2705 || r == 0x26A0 || r == 0x2753 || r >= 0x1F300:
			w += 2
		default:
			w++
		}
	}
	return w
}
