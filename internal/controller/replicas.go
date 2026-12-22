package controller

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Controller replicas: the role of this replica as a single flag, and a
// consistent response.
//
// The leader (leader.go) makes the changes — it has the latest scaling
// actions, the errors of mutating calls to agents, lease renewal and the
// sending of the alert. The follower does none of this and used to answer
// without this information; requests through the shared Service reach one
// replica or the other, so the interface "flickered". Now, after every poll
// cycle, a replica queries the service endpoint GET /v1/replica of the other
// replicas (their addresses come from replicas.dns): the follower takes the
// missing state from the leader and puts it into its own response, marked
// with the source and age; all replicas compare the configuration version
// (the file hash). When the leader is unreachable or of an older version, the
// follower shows this information as "unknown" rather than empty.
//
// Human-readable texts of the leader's state travel with their catalog code
// (X_code, X_params next to the text field X): the follower renders them in
// the language of its own response. A leader of an older version sends
// texts only — they are shown as received.

// Source of the information that only the leader produces (the *_source
// fields of the report).
const (
	SourceSelf    = "self"    // this replica is the leader (or the only one): its own
	SourceLeader  = "leader"  // received from the leader replica (age — controller.leader_state)
	SourceUnknown = "unknown" // a follower whose leader did not answer — no information
)

// Roles of a controller replica (controller.role).
const (
	RoleSingle   = "single"   // the only replica (replicas.dns is not set)
	RoleLeader   = "leader"   // leader
	RoleFollower = "follower" // follower
	RoleUnknown  = "unknown"  // no election yet
)

// replicaPath — the service endpoint of a controller replica (the listen
// port, like /status).
const replicaPath = "/v1/replica"

// ReplicaState — the GET /v1/replica response: the replica's own state
// (without substitutions from other replicas). Small, without secrets: the
// same as in /status, only what this replica did.
type ReplicaState struct {
	Replica        string    `json:"replica"`
	Version        string    `json:"version"`
	ConfigHash     string    `json:"config_hash"`
	ConfigLoadedAt time.Time `json:"config_loaded_at"`
	Leader         bool      `json:"leader"`
	Role           string    `json:"role"`
	GeneratedAt    time.Time `json:"generated_at"`
	// ObjectUID: the Egress object the replica serves (its object_uid;
	// added in 1.9.0-rc.5, "" from an older one).
	ObjectUID string `json:"object_uid,omitempty"`

	Accounts ReplicaAccounts `json:"accounts"`
	Scaling  ReplicaScaling  `json:"scaling"`
	Alert    ReplicaAlert    `json:"alert"`
}

// ReplicaAccounts — errors of mutating calls per slot, and renewal per agent.
type ReplicaAccounts struct {
	Slots   []ReplicaSlot   `json:"slots"`
	Servers []ReplicaServer `json:"servers"`
}

// ReplicaSlot — the last registration or delivery error for a slot.
type ReplicaSlot struct {
	Upstream string `json:"upstream"`
	Instance string `json:"instance"`
	Op       string `json:"op"`
	Error    string `json:"error"`
	// ErrorCode, ErrorParams — the catalog code of Error and its parameters
	// (i18n.EncodeErr); absent for errors without a code (network errors)
	// and from older leaders.
	ErrorCode   string         `json:"error_code,omitempty"`
	ErrorParams map[string]any `json:"error_params,omitempty"`
	ErrorAt     time.Time      `json:"error_at"`
	// AgentCode, AgentLimit — the agent's error code of Error and the limit
	// of a slot_limit answer: the follower shows the refusal as the leader
	// does. Absent when the error is not an answer of the agent.
	AgentCode  string            `json:"agent_code,omitempty"`
	AgentLimit *client.SlotLimit `json:"agent_limit,omitempty"`
	Situation  string            `json:"-"`
}

// ReplicaServer — lease renewal at an agent.
type ReplicaServer struct {
	Upstream    string     `json:"upstream"`
	LastRenewAt *time.Time `json:"last_renew_at"`
	RenewError  string     `json:"renew_error"`
	// RenewErrorCode, RenewErrorParams — the catalog code of RenewError and
	// its parameters (see ReplicaSlot.ErrorCode).
	RenewErrorCode   string         `json:"renew_error_code,omitempty"`
	RenewErrorParams map[string]any `json:"renew_error_params,omitempty"`
	// Registration with a join token (the leader presents it): when the agent
	// registered the controller, or its last refusal — the agent's error code
	// (JoinCode), the text and its catalog code. Never the token.
	JoinedAt        *time.Time     `json:"joined_at,omitempty"`
	JoinCode        string         `json:"join_code,omitempty"`
	JoinError       string         `json:"join_error,omitempty"`
	JoinErrorCode   string         `json:"join_error_code,omitempty"`
	JoinErrorParams map[string]any `json:"join_error_params,omitempty"`
	JoinErrorAt     *time.Time     `json:"join_error_at,omitempty"`
}

// ReplicaScaling — the plan and actions of scaling.
type ReplicaScaling struct {
	Enabled bool            `json:"enabled"`
	Plan    *ScalingPlan    `json:"plan"`
	Actions []ScalingAction `json:"actions"`
	// The desired count according to the replica's own configuration: the
	// follower shows the leader's desired count (both answer the same), the
	// leader compares it with its own while the configuration reaches the
	// replicas at different times (config_wait).
	Desired       *int   `json:"desired"`
	DesiredSource string `json:"desired_source"`
	DesiredText   string `json:"desired_text"`
	// PlanConfigHash: a hash of the settings the DaemonSet and the rollout
	// are planned from (planConfigHash). The leader compares it with its own
	// while the replicas have different configurations (config_wait). Added
	// in 1.10.2, "" from an older replica.
	PlanConfigHash string `json:"plan_config_hash,omitempty"`
	// DesiredTextCode, ClampedCode, CapacityTextCode and their parameters —
	// the catalog codes of the texts (the follower renders them in the
	// language of its own reader; without a code, the text as received).
	DesiredTextCode    string         `json:"desired_text_code,omitempty"`
	DesiredTextParams  map[string]any `json:"desired_text_params,omitempty"`
	Clamped            string         `json:"clamped"`
	ClampedCode        string         `json:"clamped_code,omitempty"`
	ClampedParams      map[string]any `json:"clamped_params,omitempty"`
	Requested          *int           `json:"requested"`
	Capacity           *int           `json:"capacity"`
	CapacityNodes      []string       `json:"capacity_nodes"`
	CapacityText       string         `json:"capacity_text"`
	CapacityTextCode   string         `json:"capacity_text_code,omitempty"`
	CapacityTextParams map[string]any `json:"capacity_text_params,omitempty"`
	// Recent — completed planned changes (the leader releases the slots).
	Recent []PlannedEvent `json:"recent"`
	// Rollout — the leader's rollout (it decides; the history is in its memory).
	Rollout *RolloutInfo `json:"rollout"`
}

// ReplicaAlert — sending of the alert.
type ReplicaAlert struct {
	LastSentAt   *time.Time `json:"last_sent_at"`
	LastSentKind string     `json:"last_sent_kind"`
	LastPath     *AlertPath `json:"last_path"`
	LastError    string     `json:"last_error"`
	// LastErrorCode, LastErrorParams — the catalog code of LastError and its
	// parameters (see ReplicaSlot.ErrorCode).
	LastErrorCode   string         `json:"last_error_code,omitempty"`
	LastErrorParams map[string]any `json:"last_error_params,omitempty"`
	LastErrorAt     *time.Time     `json:"last_error_at"`
}

// lastErr — the leader's alert error, rebuilt from its code (or the text as
// received); nil if there is none.
func (a ReplicaAlert) lastErr() error {
	return i18n.DecodeErr(a.LastErrorCode, a.LastErrorParams, a.LastError)
}

// ReplicaInfo — controller.replicas[]: a controller replica as this one sees it.
type ReplicaInfo struct {
	Replica    string     `json:"replica"` // pod name; "" — did not answer
	Address    string     `json:"address"`
	Self       bool       `json:"self"`
	Leader     bool       `json:"leader"`
	Version    string     `json:"version"`
	ConfigHash string     `json:"config_hash"`
	OK         bool       `json:"ok"` // the last poll succeeded
	Error      string     `json:"error"`
	FetchedAt  *time.Time `json:"fetched_at"` // last successful response
	AgeSeconds *float64   `json:"age_seconds"`
}

// LeaderState — controller.leader_state: where the leader's information in
// this response comes from.
type LeaderState struct {
	Source     string     `json:"source"`  // self | leader | unknown
	Replica    string     `json:"replica"` // the leader (pod name); "" — this one or unknown
	Address    string     `json:"address"` // the leader's address; "" — this one
	FetchedAt  *time.Time `json:"fetched_at"`
	AgeSeconds *float64   `json:"age_seconds"`
	Error      string     `json:"error"`
	// Fields — which information in the response was taken from the leader.
	Fields []string `json:"fields"`
}

// leaderFields — what is substituted at the follower (docs/reference.md,
// "Two controller replicas").
var leaderFields = []string{
	"tunnels[].account.last_error", "upstreams[].agent.last_renew_at", "upstreams[].agent.renew_error", "upstreams[].agent.join",
	"scaling.plan", "scaling.last_action", "scaling.actions", "alert.last_sent_at", "alert.last_path", "alert.last_error",
}

type peerRec struct {
	addr      string
	ok        bool
	err       error
	fetchedAt time.Time // last successful response
	state     *ReplicaState
}

// replicaSync — polling of the other controller replicas.
type replicaSync struct {
	c *Controller

	mu     sync.Mutex
	lead   leadership
	leadAt time.Time
	peers  map[string]*peerRec // by address ip:port
	order  []string            // addresses of the last discovery
	dnsErr string
	// splitSince — since when the responding replicas have different
	// configurations (zero — the same).
	splitSince time.Time
}

func newReplicaSync(c *Controller) *replicaSync {
	return &replicaSync{c: c, peers: map[string]*peerRec{}}
}

// run — after every poll cycle of the instances.
func (r *replicaSync) run(ctx context.Context) {
	polled := r.c.changedCh() // replaced only when it has fired: a cycle during sync is not lost
	for {
		select {
		case <-ctx.Done():
			return
		case <-polled:
			polled = r.c.changedCh()
			r.sync(ctx)
		}
	}
}

// sync — leader election (the same leader.go) and polling of /v1/replica of the other replicas.
func (r *replicaSync) sync(ctx context.Context) {
	cfg := r.c.cfg.Load()
	lead := r.c.leader(ctx)
	rs := cfg.replicas()
	var addrs []string
	var dnsErr string
	if rs.DNS != "" {
		lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		ips, err := r.c.opt.Resolver.LookupHost(lctx, rs.DNS)
		cancel()
		if err != nil {
			dnsErr = err.Error()
		}
		self := r.c.selfIPs()
		for _, s := range ips {
			ip, err := netip.ParseAddr(s)
			if err != nil {
				continue
			}
			ip = ip.Unmap()
			if slices.Contains(self, ip) {
				continue
			}
			addrs = append(addrs, net.JoinHostPort(ip.String(), strconv.Itoa(rs.Port)))
		}
		slices.Sort(addrs)
	}
	timeout := max(min(cfg.Poll.Timeout.D(), 3*time.Second), r.c.pollTimeoutFloor)
	type res struct {
		addr string
		st   *ReplicaState
		err  error
	}
	out := make([]res, len(addrs))
	var wg sync.WaitGroup
	for i, a := range addrs {
		wg.Go(func() {
			fctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			st, err := r.fetch(fctx, a)
			out[i] = res{a, st, err}
		})
	}
	wg.Wait()
	now := r.c.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if lead.leader != r.lead.leader || r.leadAt.IsZero() {
		r.c.log.Info("controller replica role", "leader", lead.leader, "note", leaderNote(lead).String())
	}
	own := cfg.ObjectUID
	keep := map[string]bool{}
	order := addrs[:0:0]
	for _, x := range out {
		if x.st != nil && x.st.ObjectUID != "" && own != "" && x.st.ObjectUID != own {
			// A controller of another object of the same name (deleted and
			// created again, the previous one still terminating): not a
			// replica of this one.
			continue
		}
		order = append(order, x.addr)
		keep[x.addr] = true
		p := r.peers[x.addr]
		if p == nil {
			p = &peerRec{addr: x.addr}
			r.peers[x.addr] = p
		}
		if x.err != nil {
			p.ok, p.err = false, x.err
			continue
		}
		p.ok, p.err, p.fetchedAt, p.state = true, nil, now, x.st
	}
	r.lead, r.leadAt, r.order, r.dnsErr = lead, now, order, dnsErr
	for a := range r.peers {
		if !keep[a] {
			delete(r.peers, a)
		}
	}
	hash, _ := r.c.appliedConfig()
	split := false
	for _, p := range r.peers {
		if p.state != nil && now.Sub(p.fetchedAt) <= cfg.Poll.StaleAfter.D() && p.state.ConfigHash != "" && p.state.ConfigHash != hash {
			split = true
		}
	}
	switch {
	case !split:
		r.splitSince = time.Time{}
	case r.splitSince.IsZero():
		r.splitSince = now
	}
}

// splitPeer — a responding replica with a different configuration.
type splitPeer struct {
	name    string // pod name, or the address
	scaling ReplicaScaling
}

// splitInfo — the replicas have different configurations: since when, and
// the replicas that differ from this one.
func (r *replicaSync) splitInfo(cfg *Config, now time.Time) (time.Time, []splitPeer) {
	hash, _ := r.c.appliedConfig()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.splitSince.IsZero() {
		return time.Time{}, nil
	}
	var out []splitPeer
	for _, a := range r.order {
		p := r.peers[a]
		if p == nil || p.state == nil || now.Sub(p.fetchedAt) > cfg.Poll.StaleAfter.D() || p.state.ConfigHash == hash {
			continue
		}
		out = append(out, splitPeer{name: cmpOr(p.state.Replica, p.addr), scaling: p.state.Scaling})
	}
	return r.splitSince, out
}

// errOldReplica — the replica has no /v1/replica endpoint (an older version;
// a rolling update is in progress).
var errOldReplica error = i18n.Errorf("replicas.old_version", "path", replicaPath)

func (r *replicaSync) fetch(ctx context.Context, addr string) (*ReplicaState, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+replicaPath, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "watari-controller/"+r.c.opt.Version)
	resp, err := r.c.opt.Client.Do(req)
	if err != nil {
		return nil, shortErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errOldReplica
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var st ReplicaState
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&st); err != nil {
		return nil, i18n.Wrap(err, "replicas.bad_response")
	}
	return &st, nil
}

// replicasView — a snapshot for the report.
type replicasView struct {
	lead       leadership
	leadAt     time.Time
	peers      []peerRec
	dnsErr     string
	splitSince time.Time
}

func (r *replicaSync) view() replicasView {
	r.mu.Lock()
	defer r.mu.Unlock()
	v := replicasView{lead: r.lead, leadAt: r.leadAt, dnsErr: r.dnsErr, splitSince: r.splitSince}
	for _, a := range r.order {
		if p := r.peers[a]; p != nil {
			v.peers = append(v.peers, *p)
		}
	}
	return v
}

// leaderPeer — the leader's record among the polled replicas (nil — this
// replica is the leader, or the leader is not among the addresses).
func (v replicasView) leaderPeer(port int) (*peerRec, string) {
	if !v.lead.other.IsValid() {
		return nil, ""
	}
	addr := net.JoinHostPort(v.lead.other.String(), strconv.Itoa(port))
	for i := range v.peers {
		if v.peers[i].addr == addr {
			return &v.peers[i], addr
		}
	}
	return nil, addr
}

func (v replicasView) role() string {
	switch {
	case v.leadAt.IsZero():
		return RoleUnknown
	case v.lead.single:
		return RoleSingle
	case v.lead.leader:
		return RoleLeader
	}
	return RoleFollower
}

// leaderInput — the leader's information to substitute into the follower's
// response.
type leaderInput struct {
	source string // self | leader | unknown
	state  *ReplicaState
	// ls — controller.leader_state; ls.Error is filled in when the report is
	// rendered, from lsErr.
	ls    LeaderState
	lsErr i18n.Message
}

// leaderInputOf — what to substitute: its own (leader, single), from the
// leader (a fresh response — not older than poll.stale_after) or "unknown".
func leaderInputOf(v replicasView, cfg *Config, now time.Time) leaderInput {
	li := leaderInput{source: SourceSelf, ls: LeaderState{Source: SourceSelf, Fields: []string{}}}
	if v.role() != RoleFollower {
		return li
	}
	li.source = SourceUnknown
	p, addr := v.leaderPeer(cfg.replicas().Port)
	li.ls.Address = addr
	stale := cfg.Poll.StaleAfter.D()
	switch {
	case p == nil:
		li.lsErr = i18n.M("replicas.leader_not_polled", "address", addr)
	case p.state != nil && now.Sub(p.fetchedAt) <= stale:
		li.source, li.state = SourceLeader, p.state
		li.ls.Fields = slices.Clone(leaderFields)
		if !p.ok {
			li.lsErr = i18n.ErrMessage(p.err) // the last poll failed, but the response is still fresh
		}
	default:
		li.lsErr = i18n.ErrMessage(p.err)
		if p.state != nil {
			li.lsErr = i18n.M("replicas.leader_stale", "age", i18n.Age(stale), "error", p.err)
		}
	}
	li.ls.Error = li.lsErr.String()
	if p != nil && p.state != nil {
		li.ls.Replica = p.state.Replica
		li.ls.FetchedAt = ptrTime(p.fetchedAt)
		li.ls.AgeSeconds = ageSeconds(now, &p.fetchedAt)
	}
	li.ls.Source = li.source
	return li
}

// ownReplicaState — the own state for GET /v1/replica, with texts in the
// controller language.
func (c *Controller) ownReplicaState() ReplicaState { return c.ownReplicaStateIn(c.Lang()) }

// ownReplicaStateIn — the own state for GET /v1/replica with texts in
// language l. Every relayed text also carries its catalog code
// (i18n.EncodeErr), so a follower renders it in its own language.
func (c *Controller) ownReplicaStateIn(l i18n.Lang) ReplicaState {
	cfg := c.cfg.Load()
	v := c.replicas.view()
	hash, at := c.appliedConfig()
	st := ReplicaState{Replica: c.replica, Version: c.opt.Version, ConfigHash: hash, ConfigLoadedAt: at,
		Leader: v.lead.leader && !v.leadAt.IsZero(), Role: v.role(), GeneratedAt: c.now().UTC(), ObjectUID: cfg.ObjectUID,
		Accounts: ReplicaAccounts{Slots: []ReplicaSlot{}, Servers: []ReplicaServer{}}}
	av := c.acc.view()
	for _, k := range sortedKeysOf(av.slots) {
		ss := av.slots[k]
		if ss.lastErr == nil {
			continue
		}
		up, inst, _ := cutSlotKey(k)
		code, params := i18n.EncodeErr(ss.lastErr)
		st.Accounts.Slots = append(st.Accounts.Slots, ReplicaSlot{Upstream: up, Instance: inst, Op: ss.lastOp,
			Error: i18n.Text(l, ss.lastErr), ErrorCode: code, ErrorParams: params, ErrorAt: ss.lastErrAt.UTC(),
			AgentCode: ss.code, AgentLimit: ss.limit})
	}
	for _, up := range sortedKeysOf(av.servers) {
		s := av.servers[up]
		rs := ReplicaServer{Upstream: up, LastRenewAt: ptrTime(s.lastRenew)}
		if s.renewErr != nil {
			rs.RenewError = i18n.Text(l, s.renewErr)
			rs.RenewErrorCode, rs.RenewErrorParams = i18n.EncodeErr(s.renewErr)
		}
		rs.JoinedAt = ptrTime(s.join.joinedAt)
		if s.join.err != nil {
			rs.JoinCode, rs.JoinError, rs.JoinErrorAt = s.join.code, i18n.Text(l, s.join.err), ptrTime(s.join.errAt)
			rs.JoinErrorCode, rs.JoinErrorParams = i18n.EncodeErr(s.join.err)
		}
		st.Accounts.Servers = append(st.Accounts.Servers, rs)
	}
	if cfg.Scaling != nil {
		rep := Report{}
		in := buildInput{cfg: cfg, now: c.now(), scale: c.scale.view(cfg), lang: l}
		cc := *cfg
		cc.ExpectedInstances = in.scale.expN
		in.cfg = &cc
		applyScaling(&rep, in)
		pl := rep.Scaling.Plan
		sc := rep.Scaling
		// A leader that has not evaluated yet says "unknown" (the follower
		// shows the leader's block).
		ri := rolloutNotKnown().In(l)
		if !in.scale.evalAt.IsZero() {
			ri = rolloutInfo(cfg, in.scale.plan.RO, in.scale.ro, in.scale.health, in.now).In(l)
		}
		st.Scaling = ReplicaScaling{Enabled: true, Plan: &pl, Actions: sc.Actions, Desired: sc.Desired, DesiredSource: sc.DesiredSource,
			DesiredText: sc.DesiredText, PlanConfigHash: planConfigHash(cfg), DesiredTextCode: sc.DesiredTextCode, DesiredTextParams: sc.DesiredTextParams,
			Clamped: sc.Clamped, ClampedCode: sc.ClampedCode, ClampedParams: sc.ClampedParams, Requested: sc.Requested, Capacity: sc.Capacity,
			CapacityNodes: sc.CapacityNodes, CapacityText: sc.CapacityText, CapacityTextCode: sc.CapacityTextCode,
			CapacityTextParams: sc.CapacityTextParams, Recent: nonNilEvents(in.scale.planned.events), Rollout: &ri}
	} else {
		st.Scaling.Actions = []ScalingAction{}
		st.Scaling.Recent = []PlannedEvent{}
	}
	ai, aerr := c.alert.infoIn(l)
	st.Alert = ReplicaAlert{LastSentAt: ai.LastSentAt, LastSentKind: ai.LastSentKind, LastPath: ai.LastPath,
		LastError: ai.LastError, LastErrorAt: ai.LastErrorAt}
	st.Alert.LastErrorCode, st.Alert.LastErrorParams = i18n.EncodeErr(aerr)
	return st
}

func cutSlotKey(k string) (up, inst string, ok bool) {
	for i := range len(k) {
		if k[i] == '/' {
			return k[:i], k[i+1:], true
		}
	}
	return k, "", false
}

func hashText(h [32]byte) string { return "sha256:" + hex.EncodeToString(h[:]) }

// mergeLeaderAccounts — at the follower: errors of mutating calls per slot
// and lease renewal come from the leader (the follower makes none of its
// own). The snapshot v is a copy and may be changed. The leader's texts are
// rebuilt from their codes (i18n.DecodeErr) so that the report renders them
// in its own language; a leader of an older version sends no codes — its
// texts are shown as received.
func mergeLeaderAccounts(v accountsView, li leaderInput) accountsView {
	if li.source != SourceLeader {
		return v
	}
	for k, ss := range v.slots {
		ss.clearErr()
		v.slots[k] = ss
	}
	for _, sl := range li.state.Accounts.Slots {
		k := sl.Upstream + "/" + sl.Instance
		ss := v.slots[k]
		ss.lastErr, ss.lastErrAt, ss.lastOp = i18n.DecodeErr(sl.ErrorCode, sl.ErrorParams, sl.Error), sl.ErrorAt, sl.Op
		ss.code, ss.limit = sl.AgentCode, sl.AgentLimit
		v.slots[k] = ss
	}
	for _, sv := range li.state.Accounts.Servers {
		st, ok := v.servers[sv.Upstream]
		if !ok {
			continue
		}
		st.lastRenew, st.renewErr = time.Time{}, i18n.DecodeErr(sv.RenewErrorCode, sv.RenewErrorParams, sv.RenewError)
		if sv.LastRenewAt != nil {
			st.lastRenew = *sv.LastRenewAt
		}
		// The join token is presented by the leader: its outcome, keeping the
		// follower's own "waiting" observation.
		st.join = joinState{waiting: st.join.waiting}
		if sv.JoinedAt != nil {
			st.join.joinedAt = *sv.JoinedAt
		}
		if sv.JoinError != "" && sv.JoinErrorAt != nil {
			st.join.err, st.join.code = i18n.DecodeErr(sv.JoinErrorCode, sv.JoinErrorParams, sv.JoinError), sv.JoinCode
			st.join.errAt = *sv.JoinErrorAt
		}
		v.servers[sv.Upstream] = st
	}
	return v
}

// applyReplicasIn — controller.replica, the role, the configuration version,
// the controller replicas and where the leader's information comes from;
// texts in language l.
func (c *Controller) applyReplicasIn(rep *Report, v replicasView, li leaderInput, cfg *Config, now time.Time, l i18n.Lang) {
	ci := &rep.Controller
	ci.Replica, ci.Role = c.replica, v.role()
	ci.Leader = ci.Role == RoleSingle || ci.Role == RoleLeader
	if !v.leadAt.IsZero() {
		ci.LeaderNote = leaderNote(v.lead).In(l)
	} else {
		ci.LeaderNote = i18n.T(l, "replicas.role_unknown")
	}
	ci.ConfigHash, ci.ConfigLoadedAt = c.appliedConfig()
	ci.LeaderState = li.ls
	ci.LeaderState.Error = li.lsErr.In(l)
	self := ReplicaInfo{Replica: c.replica, Self: true, Leader: ci.Leader, Version: c.opt.Version, ConfigHash: ci.ConfigHash,
		OK: true, FetchedAt: ptrTime(now), AgeSeconds: ptrF(0)}
	ci.Replicas = []ReplicaInfo{self}
	stale := cfg.Poll.StaleAfter.D()
	_, leaderAddr := v.leaderPeer(cfg.replicas().Port)
	var differ []string
	for _, p := range v.peers {
		ri := ReplicaInfo{Address: p.addr, OK: p.ok, Error: flatText(l, p.err), Leader: p.addr == leaderAddr}
		if p.state != nil {
			ri.Replica, ri.Version, ri.ConfigHash = p.state.Replica, p.state.Version, p.state.ConfigHash
			ri.FetchedAt = ptrTime(p.fetchedAt)
			ri.AgeSeconds = ageSeconds(now, &p.fetchedAt)
			if now.Sub(p.fetchedAt) <= stale && p.state.ConfigHash != "" && p.state.ConfigHash != ci.ConfigHash {
				differ = append(differ, cmpOr(p.state.Replica, p.addr)+" "+shortHash(p.state.ConfigHash))
			}
		}
		ci.Replicas = append(ci.Replicas, ri)
	}
	ci.ConfigConsistent = len(differ) == 0
	if !ci.ConfigConsistent {
		self := i18n.M("replicas.this_replica")
		if c.replica != "" {
			self = i18n.Plain(c.replica)
		}
		ci.ConfigNote = i18n.T(l, "replicas.config_split", "self", self, "hash", shortHash(ci.ConfigHash), "others", joinComma(differ))
		text := ci.ConfigNote
		// With a scaling block this is a planned change: within config_wait
		// the leader waits for the second replica, and both answer with the
		// leader's desired count.
		if cfg.Scaling != nil && !v.splitSince.IsZero() {
			if addConfigWaitIn(rep, l, cfg.Scaling.ConfigWait.D(), v.splitSince, now) {
				if !rep.Changing && rep.Verdict == VerdictOK {
					rep.Reason += i18n.T(l, "replicas.planned_change_suffix")
				}
				rep.Changing = true
				text = i18n.T(l, "replicas.config_applying", "others", joinComma(differ),
					"waited", i18n.Age(now.Sub(v.splitSince)), "wait", i18n.Age(cfg.Scaling.ConfigWait.D()))
			}
		}
		rep.add(SeverityNote, IssueControllerConfigSplit, text, nil, nil)
		finishIssues(rep)
	}
}

// shortHash — "sha256:" and the first 12 characters (for texts and the header).
func shortHash(h string) string {
	if len(h) > len("sha256:")+12 {
		return h[:len("sha256:")+12]
	}
	return h
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func joinComma(l []string) string {
	out := ""
	for i, s := range l {
		if i > 0 {
			out += ", "
		}
		out += s
	}
	return out
}
