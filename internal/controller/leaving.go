package controller

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Servers taken out of the egress (#43).
//
// A server removed from the Egress object leaves the instances' configuration
// at once (the instances stop using its tunnel as soon as the kubelet
// refreshes their file), while the operator keeps it in accounts.leaving with
// what the controller needs to reach its agent (address, name, fingerprints,
// held). For such a server the controller registers and renews nothing; it
// lists the cluster's slots there and, once no instance reports the upstream
// any more (at most leaveUseWait after the server was taken out: an instance
// whose configuration has not been refreshed by then keeps an upstream that
// is gone from the object), releases them all, as the decommission of the
// whole object does. /status accounts.leaving tells how far it is; released
// means nothing of the cluster is left there that this controller could
// release, and the operator then drops the entry. Until then it is a planned
// change (kind server_removed): the verdict does not change.
//
// An entry whose upstream is back in servers (the server was added back
// before the release finished) is a server again: its slots are kept. An
// entry whose agent is the agent of a server (the server was renamed) is
// released at once without touching the agent: the slots are named after the
// cluster and the instance, not the server, so they are the renamed server's
// slots.

// PlanKindServerRemoved is planned.changes[].kind of a server whose slots
// are being released after it was taken out of the egress.
const PlanKindServerRemoved = "server_removed"

// Outcomes of a leaving server (accounts.leaving[].outcome).
const (
	LeaveReleased  = "released"     // the agent listed no slot of the cluster any more
	LeaveNotClient = "not_client"   // the agent does not know this controller's key: the key holds nothing there
	LeaveNeverHeld = "never_held"   // the agent does not answer, and the cluster has never had a slot there
	LeaveShared    = "shared_agent" // the agent is the agent of a server (renamed): its slots are in use
)

// leaveUseWait — how long the release waits for the instances to stop
// reporting the upstream: the kubelet refreshes their mounted file within
// about 90 s, and they re-read it within 5 s.
const leaveUseWait = 3 * time.Minute

// LeavingInfo — /status accounts.leaving[]: a server taken out of the
// egress whose slots are being released.
type LeavingInfo struct {
	Upstream string `json:"upstream"`
	Agent    string `json:"agent"`
	// Since — when the server was taken out (the operator's time, else when
	// this controller first saw it).
	Since     *time.Time `json:"since"`
	Reachable bool       `json:"reachable"`
	// Slots — this cluster's slots at the agent by the last list.
	Slots int `json:"slots"`
	// Instances — instances that still report the upstream: the release
	// waits for them (at most leaveUseWait).
	Instances []string `json:"instances"`
	// Released — nothing of the cluster is left there that this controller
	// can release (Outcome says why); the operator drops the server.
	Released bool   `json:"released"`
	Outcome  string `json:"outcome"`
	Text     string `json:"text"`
}

// markLeaving takes the leaving servers of the configuration into the state
// (under m.mu) and returns those whose slots are to be released: a server
// added back stops leaving, keeping its slots; a server that starts leaving
// is asked at once, whatever its backoff.
func (m *accountsManager) markLeaving(acc *Accounts, now time.Time) []AgentServer {
	for _, s := range acc.Servers {
		if st, ok := m.servers[s.Upstream]; ok && st.leaving {
			m.c.log.Info("server added back while its slots were being released: the release is cancelled, the slots are kept", "upstream", s.Upstream)
			st.leaving, st.leaveSince, st.leaveTried, st.leaveAt, st.leaveUsers = false, time.Time{}, false, time.Time{}, nil
		}
	}
	var out []AgentServer
	for _, l := range acc.leavingActive() {
		if acc.sharedAgent(l) != "" {
			continue
		}
		st := m.server(l.AgentServer)
		if !st.leaving {
			st.leaving, st.leaveTried, st.leaveAt, st.leaveUsers = true, false, time.Time{}, nil
			st.leaveSince = now
			if t := l.since(); !t.IsZero() && t.Before(now) {
				st.leaveSince = t
			}
			st.backoff, st.nextTry = 0, time.Time{}
			m.c.log.Info("server taken out: its slots are released at its agent once the instances stop using it", "upstream", l.Upstream,
				"agent", l.Agent, "since", st.leaveSince.UTC(), "wait_at_most", leaveUseWait)
		}
		out = append(out, l.AgentServer)
	}
	return out
}

// leave — the slots of a leaving server: once no instance reports the
// upstream (or leaveUseWait is over), the leader releases all of the
// cluster's slots there; the follower only shows how many are left.
func (m *accountsManager) leave(ctx context.Context, acc *Accounts, srv AgentServer, cl *client.Client,
	call func(func(context.Context) error) error, leader bool, st *serverState, places map[string]client.Peer, in accInput) {
	var users []string
	for _, inst := range sortedInsts(in.insts) {
		if us := inst.ups[srv.Upstream]; us != nil && us.KeySource == config.KeySourceManaged {
			users = append(users, inst.name)
		}
	}
	now := m.c.now()
	m.mu.Lock()
	since := st.leaveSince
	m.mu.Unlock()
	if len(users) > 0 && len(places) > 0 && now.Sub(since) < leaveUseWait {
		m.mu.Lock()
		st.leaveAt, st.leaveUsers = now, users
		st.orphans = map[string]*orphanState{}
		st.places = st.places[:0:0]
		for _, name := range sortedKeysOf(places) {
			st.places = append(st.places, places[name])
		}
		m.mu.Unlock()
		return
	}
	if len(users) > 0 && len(places) > 0 && leader {
		m.c.log.Warn("releasing the slots of a server taken out although instances still report it: the wait is over",
			"upstream", srv.Upstream, "instances", users, "waited", now.Sub(since).Round(time.Second))
	}
	m.decommission(ctx, acc, srv, cl, call, leader, st, places)
	m.mu.Lock()
	st.leaveAt, st.leaveUsers = now, users
	m.mu.Unlock()
}

// decomServers — the agents a decommission releases the slots at: the
// servers and the leaving servers (not those whose agent a server has).
func (a *Accounts) decomServers() []AgentServer {
	out := slices.Clone(a.Servers)
	for _, l := range a.leavingActive() {
		if a.sharedAgent(l) == "" {
			out = append(out, l.AgentServer)
		}
	}
	return out
}

// applyLeaving — /status accounts.leaving and, for every server whose
// release goes on, a planned change (server_removed) with a planned_change
// note. Texts are in in.lang.
func applyLeaving(rep *Report, in buildInput) {
	acc := in.cfg.Accounts
	if acc == nil {
		return
	}
	l := in.lang
	now := in.now
	rep.Accounts.Leaving = []LeavingInfo{}
	for _, ls := range acc.leavingActive() {
		li := leavingInfo(acc, ls, in.acc, now, l)
		rep.Accounts.Leaving = append(rep.Accounts.Leaving, li)
		if li.Released || acc.Decommission || in.cycles == 0 {
			continue
		}
		since := now
		if li.Since != nil {
			since = *li.Since
		}
		elapsed, elapsedText := elapsedIn(l, now, li.Since)
		text := i18n.T(l, "accounts.leaving.planned", "upstream", ls.Upstream, "state", li.Text, "elapsed", i18n.Age(max(now.Sub(since), 0)))
		rep.add(SeverityNote, IssuePlannedChange, text, nil, []string{ls.Upstream})
		rep.Planned.Changes = append(rep.Planned.Changes, PlannedChange{Kind: PlanKindServerRemoved, Initiator: InitConfig,
			Cause: i18n.T(l, "accounts.leaving.cause", "upstream", ls.Upstream), Instances: slices.Clone(li.Instances),
			Upstreams: []string{ls.Upstream}, Text: text, Since: li.Since, ElapsedSeconds: elapsed, ElapsedText: elapsedText,
			Suppressed: []string{}})
		rep.Planned.Changing = true
	}
}

// leavingInfo — the state of one leaving server.
func leavingInfo(acc *Accounts, ls LeavingServer, v accountsView, now time.Time, l i18n.Lang) LeavingInfo {
	up := ls.Upstream
	li := LeavingInfo{Upstream: up, Agent: ls.Agent, Instances: []string{}}
	since := ls.since()
	st, ok := v.servers[up]
	if ok && st.leaving {
		since = st.leaveSince
	}
	li.Since = ptrTime(since)
	if other := acc.sharedAgent(ls); other != "" {
		li.Released, li.Outcome = true, LeaveShared
		li.Text = i18n.T(l, "accounts.leaving.shared", "upstream", up, "other", other)
		return li
	}
	if !ok || !st.leaving {
		li.Text = i18n.T(l, "accounts.leaving.not_asked", "upstream", up)
		return li
	}
	li.Reachable = st.reachable
	held := st.held || ls.Held
	failed := st.leaveTried && !st.reachable && st.lastErr != nil
	switch {
	case !st.leaveAt.IsZero() && st.reachable:
		li.Slots, li.Instances = len(st.places), append(li.Instances, st.leaveUsers...)
		switch {
		case len(st.places) == 0:
			li.Released, li.Outcome = true, LeaveReleased
			li.Text = i18n.T(l, "accounts.leaving.released", "upstream", up, "cluster", acc.Cluster)
		case len(st.leaveUsers) > 0 && now.Sub(since) < leaveUseWait:
			li.Text = i18n.T(l, "accounts.leaving.waiting", "upstream", up, "slots", len(st.places), "instances", strings.Join(st.leaveUsers, ", "),
				"left", i18n.Age(leaveUseWait-now.Sub(since)))
		case st.decomErr != nil:
			li.Text = i18n.T(l, "accounts.leaving.release_failed", "upstream", up, "slots", len(st.places), "error", st.decomErr)
		default:
			li.Text = i18n.T(l, "accounts.leaving.releasing", "upstream", up, "slots", len(st.places))
		}
	case failed && st.refusal == refusalKey && held:
		li.Released, li.Outcome = true, LeaveNotClient
		li.Text = i18n.T(l, "accounts.decommission.not_client_held", "upstream", up, "cluster", acc.Cluster, "command", DeleteSlotsCommand(acc.Cluster))
	case failed && st.refusal == refusalKey:
		li.Released, li.Outcome = true, LeaveNotClient
		li.Text = i18n.T(l, "accounts.decommission.not_client", "upstream", up)
	case failed && !held:
		li.Released, li.Outcome = true, LeaveNeverHeld
		li.Text = i18n.T(l, "accounts.decommission.never_held", "upstream", up, "error", st.lastErr)
	case failed:
		li.Slots = len(st.places)
		li.Text = i18n.T(l, "accounts.decommission.left", "upstream", up, "error", st.lastErr, "slots", decomSlots(st.places),
			"command", DeleteSlotsCommand(acc.Cluster))
	default:
		li.Text = i18n.T(l, "accounts.leaving.not_asked", "upstream", up)
	}
	return li
}
