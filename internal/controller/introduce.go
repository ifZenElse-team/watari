package controller

import (
	"slices"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Servers being introduced (#34).
//
// A server added to a working egress is registered at its agent, gets its
// slots and its tunnels come up on every instance: for a minute or two
// (much longer while a person has not registered the cluster at a new
// agent) it is down or partial everywhere, and that is the change being
// made, not a failure. While a server is being introduced its own problems
// (upstream_not_configured, upstream_down, upstream_partial,
// account_pending) are not raised: a planned_change note says what is
// going on instead, the report is "changing", and the verdict is what the
// other servers make it.
//
// A server is being introduced while it has never been healthy on all its
// instances, if
//
//   - it was added to the configuration while this controller runs, or
//   - it is a managed server at whose agent the cluster has never held a
//     slot (servers[].held, the operator's memory, and this replica's own
//     view): it cannot have been healthy, also across a controller restart,
//
// and either its agent does not let the cluster in yet (awaiting the
// registration: awaiting_registration tells it, for as long as it lasts) or
// less than the start grace has passed since it was added or since its
// agent began to let the cluster in. After the grace its problems are
// raised as usual. A server of a running egress that this controller
// finds unhealthy when it starts is not being introduced.
//
// An introduction starts only while some tunnel is healthy: a new egress,
// or one where nothing works, is not one a server is being added to. Once
// started it goes on if the other servers then go down too (an outage of
// theirs, reported as such): the server is still the one being added, and
// when it comes up on every instance the operator says it was introduced
// (ServerIntroduced). Ending the introduction for the outage used to drop
// that event: status.servers[].introducing went false while the server was
// still down, and its later recovery was no news.

// PlanKindServerAdded is planned.changes[].kind of a server being
// introduced.
const PlanKindServerAdded = "server_added"

// defaultIntroGrace is the start grace of a server being introduced
// without a scaling block (the default of scaling start_grace).
const defaultIntroGrace = 3 * time.Minute

// introGrace is the start grace of a server being introduced: the start
// grace of a new instance (scaling start_grace).
func introGrace(cfg *Config) time.Duration {
	if cfg.Scaling != nil && cfg.Scaling.StartGrace > 0 {
		return cfg.Scaling.StartGrace.D()
	}
	return defaultIntroGrace
}

// introRec is what the controller remembers of one server.
type introRec struct {
	since     time.Time // the grace counts from here
	addedLive bool      // added to the configuration while this controller runs
	healthy   bool      // has been healthy on all its instances
	working   bool      // reported as being introduced into a working egress
}

// introTracker follows the servers of the configuration across poll
// cycles.
type introTracker struct {
	mu      sync.Mutex
	started bool // the first cycle has been observed
	ups     map[string]introRec
}

// introView is a snapshot of the tracker for a report.
type introView struct {
	started bool
	ups     map[string]introRec
}

func (t *introTracker) view() introView {
	if t == nil {
		return introView{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	v := introView{started: t.started, ups: make(map[string]introRec, len(t.ups))}
	for k, r := range t.ups {
		v.ups[k] = r
	}
	return v
}

// observe takes the report of a completed poll cycle: which servers are
// configured, which are healthy everywhere, whose agent refuses the
// cluster.
func (t *introTracker) observe(cfg *Config, rep *Report, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ups == nil {
		t.ups = map[string]introRec{}
	}
	names := make([]string, 0, len(cfg.Upstreams))
	for _, u := range cfg.Upstreams {
		names = append(names, u.Name)
		if _, ok := t.ups[u.Name]; !ok {
			t.ups[u.Name] = introRec{since: now, addedLive: t.started}
		}
	}
	for name := range t.ups {
		if !slices.Contains(names, name) {
			delete(t.ups, name)
		}
	}
	for _, u := range rep.Upstreams {
		r, ok := t.ups[u.Name]
		if !ok {
			continue
		}
		if u.State == UpstreamHealthy {
			r.healthy = true
		}
		if u.Introducing {
			r.working = true
		}
		if u.Agent != nil && u.Agent.Refused != "" {
			r.since = now // the grace starts when the agent lets the cluster in
		}
		t.ups[u.Name] = r
	}
	t.started = true
}

// introState is how one server stands in its introduction.
type introState struct {
	since    time.Time
	deadline time.Time
	refused  bool // its agent does not let the cluster in yet
}

// introducing reports whether server up is being introduced now.
func (in buildInput) introducing(up string) (introState, bool) {
	v := in.intro
	if !v.started {
		return introState{}, false
	}
	r, ok := v.ups[up]
	if !ok {
		// Added since the last cycle: being introduced from now.
		r = introRec{since: in.now, addedLive: true}
	}
	if r.healthy {
		return introState{}, false
	}
	st := introState{since: r.since, deadline: r.since.Add(introGrace(in.cfg))}
	held := true
	if acc := in.cfg.Accounts; acc != nil {
		if i := slices.IndexFunc(acc.Servers, func(s AgentServer) bool { return s.Upstream == up }); i >= 0 {
			ss, seen := in.acc.servers[up]
			held = acc.Servers[i].Held || (seen && ss.held)
			st.refused = seen && ss.checked && !ss.reachable && ss.refusal != "" && acc.Servers[i].JoinTokenFile == ""
		}
	}
	if !r.addedLive && held {
		return introState{}, false
	}
	if st.refused {
		return st, true
	}
	return st, !in.now.After(st.deadline)
}

// introSuppressed are the issue kinds of a server being introduced that
// are not raised.
var introSuppressed = []string{IssueUpstreamNotConfigured, IssueUpstreamDown, IssueUpstreamPartial, IssueAccountPending}

// applyIntroduce marks the servers being introduced and takes their own
// problems out of the report: a planned_change note and a planned change
// (kind server_added) instead, unless the agent does not let the cluster in
// yet (awaiting_registration says so). Texts are in in.lang.
func applyIntroduce(rep *Report, in buildInput) {
	if in.cycles == 0 {
		return // a new egress: nothing is being added to a working one
	}
	// Nothing works: no introduction starts, one under way goes on.
	outage := rep.Summary.TunnelsHealthy == 0
	l := in.lang
	for i := range rep.Upstreams {
		u := &rep.Upstreams[i]
		st, ok := in.introducing(u.Name)
		if !ok || (outage && !in.intro.ups[u.Name].working) {
			continue
		}
		u.Introducing = true
		var removed []string
		rep.Issues = slices.DeleteFunc(rep.Issues, func(is Issue) bool {
			if slices.Contains(introSuppressed, is.Kind) && len(is.Upstreams) == 1 && is.Upstreams[0] == u.Name {
				if !slices.Contains(removed, is.Kind) {
					removed = append(removed, is.Kind)
				}
				return true
			}
			return false
		})
		if st.refused {
			continue
		}
		elapsed, elapsedText := elapsedIn(l, in.now, &st.since)
		text := i18n.T(l, "report.issue.introducing", "upstream", u.Name, "status", u.StatusText,
			"elapsed", i18n.Age(max(in.now.Sub(st.since), 0)), "limit", i18n.Age(st.deadline.Sub(st.since)))
		rep.add(SeverityNote, IssuePlannedChange, text, nil, []string{u.Name})
		rep.Planned.Changes = append(rep.Planned.Changes, PlannedChange{Kind: PlanKindServerAdded, Initiator: InitConfig,
			Cause: i18n.T(l, "report.cause.server_added", "upstream", u.Name), Instances: []string{}, Upstreams: []string{u.Name},
			Text: text, Since: ptrTime(st.since), Deadline: ptrTime(st.deadline), ElapsedSeconds: elapsed, ElapsedText: elapsedText,
			Suppressed: nonNil(removed)})
		rep.Planned.Changing = true
	}
}
