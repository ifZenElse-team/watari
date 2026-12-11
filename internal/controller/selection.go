package controller

import (
	"slices"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Select returns the same report narrowed down to an instance and/or an
// upstream: the instances, upstreams, tunnels and matrix lists contain only
// the selection; the overall verdict, issues, problems, notes and summary
// stay overall, the selection's verdict is in selection. Empty parameters
// mean no selection (the report as is). The error (an unknown instance or
// upstream) is localizable: render it with i18n.Text in the report's
// language.
func (r Report) Select(instance, upstream string) (Report, error) {
	if instance == "" && upstream == "" {
		return r, nil
	}
	if instance != "" && !slices.ContainsFunc(r.Instances, func(i InstanceReport) bool { return i.Name == instance }) {
		return r, i18n.Errorf("selection.instance_not_found", "name", instance)
	}
	if upstream != "" && !slices.ContainsFunc(r.Upstreams, func(u UpstreamReport) bool { return u.Name == upstream }) {
		return r, i18n.Errorf("selection.upstream_not_found", "name", upstream)
	}
	out := r
	out.Instances, out.Upstreams, out.Tunnels = []InstanceReport{}, []UpstreamReport{}, []TunnelReport{}
	out.Matrix = map[string]map[string]Cell{}
	for _, in := range r.Instances {
		if instance == "" || in.Name == instance {
			out.Instances = append(out.Instances, in)
		}
	}
	for _, u := range r.Upstreams {
		if upstream == "" || u.Name == upstream {
			out.Upstreams = append(out.Upstreams, u)
		}
	}
	sel := &Selection{Instance: instance, Upstream: upstream, Issues: []Issue{}}
	for _, t := range r.Tunnels {
		if (instance == "" || t.Instance == instance) && (upstream == "" || t.Upstream == upstream) {
			out.Tunnels = append(out.Tunnels, t)
			if !t.Stale {
				sel.TunnelsTotal++
				if t.Healthy {
					sel.TunnelsHealthy++
				}
			}
		}
	}
	for name, cells := range r.Matrix {
		if instance != "" && name != instance {
			continue
		}
		row := map[string]Cell{}
		for up, c := range cells {
			if upstream == "" || up == upstream {
				row[up] = c
			}
		}
		out.Matrix[name] = row
	}
	for _, is := range r.Issues {
		if is.matches(instance, upstream) {
			sel.Issues = append(sel.Issues, is)
		}
	}
	sel.Problems, sel.Notes = splitIssues(sel.Issues)
	sel.Verdict, sel.Reason = selectionVerdict(r, out, instance, upstream)
	out.Selection = sel
	return out, nil
}

// matches reports whether the entry belongs to the selection. General ones
// (not bound to anything) do not, except unknown: if everything is unknown,
// so is the selection. An instance's problem also applies to its tunnels.
func (is Issue) matches(instance, upstream string) bool {
	if is.Severity == SeverityUnknown {
		return true
	}
	if len(is.Instances)+len(is.Upstreams) == 0 {
		return false
	}
	okI := instance == "" || slices.Contains(is.Instances, instance)
	okU := upstream == "" || slices.Contains(is.Upstreams, upstream) || len(is.Upstreams) == 0 && instance != ""
	return okI && okU
}

// selectionVerdict is the selection's verdict (r is the whole report, sel
// the narrowed one):
//   - overall verdict unknown — unknown (there is no data about anyone);
//   - a tunnel (instance and upstream): healthy — ok; the first probe or
//     stale data — degraded; otherwise (including the upstream missing on
//     the instance) — critical;
//   - an instance: ready, with healthy tunnels to all upstreams of the
//     report (upstreams from the controller's list that the instance lacks
//     count as unhealthy) — ok; ready — degraded; not ready, unreachable,
//     stopping, gone — critical;
//   - an upstream: healthy on all — ok; on some — degraded; on none —
//     critical.
func selectionVerdict(r, sel Report, instance, upstream string) (string, string) {
	if r.Verdict == VerdictUnknown {
		return VerdictUnknown, r.Reason
	}
	switch {
	case instance != "" && upstream != "":
		for _, t := range sel.Tunnels {
			switch {
			case t.Healthy && !t.Stale:
				return VerdictOK, t.StatusText
			case t.Stale || t.State == "unknown":
				return VerdictDegraded, t.StatusText
			default:
				return VerdictCritical, t.StatusText
			}
		}
		return VerdictCritical, i18n.T(r.Lang(), "selection.no_tunnel_data")
	case instance != "":
		in := sel.Instances[0]
		switch {
		case in.Ready && in.TunnelsHealthy == in.TunnelsTotal:
			return VerdictOK, in.StatusText
		case in.Ready:
			var bad []string
			for _, t := range sel.Tunnels {
				if !t.Healthy {
					bad = append(bad, t.Upstream+" — "+t.StatusText)
				}
			}
			return VerdictDegraded, i18n.T(r.Lang(), "selection.unhealthy", "status", in.StatusText, "list", joinReason(r.Lang(), bad))
		default:
			return VerdictCritical, in.StatusText
		}
	default:
		u := sel.Upstreams[0]
		switch u.State {
		case UpstreamHealthy:
			return VerdictOK, u.StatusText
		case UpstreamPartial:
			return VerdictDegraded, u.StatusText
		default:
			return VerdictCritical, u.StatusText
		}
	}
}
