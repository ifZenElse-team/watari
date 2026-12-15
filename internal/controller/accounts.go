package controller

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/filestamp"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/managed"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// The connection manager (the accounts block of the configuration).
//
// Each reconciliation (accounts.interval), for every bannin agent in
// accounts.servers:
//  1. GET /v1/peers — this cluster's slots and the fingerprint of the server
//     parameters; the fingerprint changed — GET /v1/server;
//  2. for every instance with fresh data whose upstream is managed
//     (key_source: managed), the slot "<cluster>/<instance>" must be
//     registered with the instance's current public key (otherwise PUT) and
//     the server parameters must be delivered to the instance (otherwise PUT
//     /v1/tunnels/<upstream> to the instance's service port at the pod
//     address);
//  3. the lease of slots in use is renewed (POST /v1/renew) every
//     renew_interval;
//  4. surplus slots are cleaned up (see orphanReason).
//
// Mutating calls (PUT, DELETE, renew, delivery to instances) are made only by
// the leader controller replica (leader.go). The other replica only reads and
// computes the same state: slot lists on every reconciliation, an instance's
// slot is read from the agent with GET when, from its point of view, the
// connection is not in order (its list may be stale while the leader was
// registering), and after every poll cycle if the instance's /status changed
// (the leader delivered parameters) — see refresh. All calls are idempotent:
// running them twice while the leader changes breaks nothing. An unreachable
// agent or instance does not touch working tunnels: the error goes into the
// state and issues[], and the call is retried with backoff. The backoff is
// bound to the situation: when the situation changes, the attempt is made
// immediately.

// Operations (the op label of the metrics).
const (
	accOpList     = "list"
	accOpServer   = "server"
	accOpRegister = "register"
	accOpDeliver  = "deliver"
	accOpRenew    = "renew"
	accOpDelete   = "delete"
	accOpGet      = "get"
)

type accMetrics struct {
	ops *prometheus.CounterVec
}

type accountsManager struct {
	c        *Controller
	m        accMetrics
	identity string // name of this controller replica (pod), for the instances' logs

	kick chan struct{} // an instance was stopped as planned — reconcile now

	mu       sync.Mutex
	enabled  bool
	lead     leadership
	leadAt   time.Time
	lastSync time.Time
	syncs    uint64
	servers  map[string]*serverState // by upstream
	slots    map[string]*slotState   // by "upstream/instance"
	conns    map[string]*agentConn   // by upstream
	trust    map[string]*agentTrust  // by upstream: how the agent was verified in handshakes
	pinsFile pinsFileState           // tls.server_pins_file
	cliCert  clientCertInfo          // the controller's own key pair (fingerprint, expiry)
	// decomSince — since when accounts.decommission has been in effect (zero — not in effect).
	decomSince time.Time
	// noAwaiting — instances ("name@version") that do not take the
	// awaiting-registration word (older than 1.9.0, accounts_awaiting.go).
	noAwaiting map[string]bool
	// stepInsts — the instances (with fresh data) the last full
	// reconciliation saw, by name: their identity (instIdentity); a poll
	// cycle that brings one it did not see — a new name, or a pod of the
	// same name recreated (another address or key: the canary of a
	// rollout) — reconciles at once (newInstance).
	stepInsts map[string]string
	// afterTick — set by tests only (before run starts): called after
	// every turn of the loop.
	afterTick func()
	// agentMet — the agents' metrics the leader re-exposes (agentmetrics.go).
	agentMet agentMetricsStore
}

// infoRefresh — the server information (GET /v1/server: agent version, lease
// term) is re-read at least this often, and also when the parameter
// fingerprint changes and on every new connection to the agent (an updated
// agent restarts, so the connection is new).
const infoRefresh = 5 * time.Minute

// liveRefresh — "live" slot data (handshakes, awg show at the agent) is read in
// the full list no more often than this (for display); for the decision to
// delete a slot it is read separately, at the moment of the decision.
const liveRefresh = 5 * time.Minute

// serverState — what is known about the agent of one server.
type serverState struct {
	upstream, agent string
	checked         bool // at least one attempt was made
	reachable       bool
	lastOK          time.Time
	lastErr         error
	lastErrAt       time.Time
	// refusal — the agent answers but does not let this controller in
	// (refusalSource, refusalKey; "" — it answers, or cannot be reached at
	// all): see agentRefusal.
	refusal string
	// acceptedSince — since when the agent has let this controller in, not
	// refusing it since (zero while it refuses, and before it first let the
	// controller in; an agent that cannot be reached does not reset it). A
	// wait of the instances for their parameters is counted from it
	// (account_pending): before, the wait is the agent's refusal, a
	// person's to resolve, and its own issue says so.
	acceptedSince time.Time
	nextTry       time.Time
	backoff       time.Duration
	// fast — nextTry is a refusal retry (refusalRetry), not a backoff;
	// retryRanAt — the last loop turn that ran for refusal retries of this
	// upstream (tick); cand — a failure class waiting for confirmation
	// (settleRefusal).
	fast       bool
	retryRanAt time.Time
	cand       refusalCand
	errSit     string // situation of the last error (agent address, TLS files): changed — attempt now
	// toldAt — when the waiting instances were last told that the cluster
	// awaits its registration (accounts_awaiting.go).
	toldAt time.Time
	// The current outage (zero while the agent answers): since when it has
	// not answered, how many attempts have failed, and when a failed attempt
	// was last logged (the log is rate-limited, see serverErr).
	downSince   time.Time
	attempts    int
	downLogAt   time.Time
	info        *client.ServerInfo
	fingerprint string              // from the last list
	infoAt      time.Time           // when info was read (GET /v1/server or a PUT response)
	infoHS      uint64              // handshake counter at the last GET /v1/server
	listAt      time.Time           // last successful slot list
	gen         uint64              // number of the successful slot list (grows with every reconciliation)
	liveAt      time.Time           // last slot list with live data
	live        map[string]liveSeen // by instance name: last known handshake of the slot
	places      []client.Peer
	// limits — this controller's registration at the agent and the slot
	// limits with their use, by the last list (nil: an agent older than
	// 1.8.0-rc.17); readOnly — the agent creates no slots (read_only).
	limits    *client.ClientLimits
	readOnly  bool
	foreign   int // slots of other clusters in the response (should be none)
	lastRenew time.Time
	renewErr  error
	orphans   map[string]*orphanState // by instance name
	// decomAt — last slot list in decommission mode (accounts.decommission);
	// decomErr — error of the last deletion; decomTried — the agent has
	// been asked since decommission was switched on (lastErr then tells
	// how that went, when it failed).
	decomAt    time.Time
	decomErr   error
	decomTried bool
	// join — registration with a join token (accounts_join.go).
	join joinState
	// held — this controller replica has seen a slot of its cluster at the
	// agent (a list) or created one (a registration). On decommission an
	// agent that does not answer is waited for only when it may hold slots
	// of the cluster: held, or servers[].held (the operator remembers what
	// earlier replicas saw).
	held bool
	// The server is leaving (accounts.leaving, leaving.go): since when (the
	// wait for the instances counts from here), whether the agent has been
	// asked since, the last slot list while leaving, the instances that
	// still reported the upstream then.
	leaving    bool
	leaveSince time.Time
	leaveTried bool
	leaveAt    time.Time
	leaveUsers []string
}

// liveSeen — the slot's handshake according to the agent's live data, and
// when it was read.
type liveSeen struct {
	hs  *time.Time
	at  time.Time
	gen uint64 // number of the slot list (serverState.gen) in whose reconciliation it was read
}

type orphanState struct {
	fast     bool // the instance was stopped as planned and has no pod — removed at once (no orphan_after, no handshake check)
	since    time.Time
	reason   i18n.Message
	blocked  i18n.Message // why it is not deleted (zero — not blocked)
	deleteAt time.Time
	hs       *time.Time
}

// slotState — the leader's actions on one slot (upstream × instance).
type slotState struct {
	registeredAt time.Time // last successful PUT by this controller replica
	deliveredAt  time.Time // last successful delivery of parameters to the instance
	lastErr      error
	lastErrAt    time.Time
	lastOp       string
	// code — the agent's error code of lastErr ("" — not an agent answer);
	// limit — the limit of a slot_limit answer (nil when it does not say).
	// The report turns them into a refusal (slotRefusalKind).
	code  string
	limit *client.SlotLimit
	// refusedAt — the last time the agent refused this slot for a cause of
	// its own (slotRefusalKind: a slot limit, a cluster not allowed…); a
	// wait for the parameters is counted from after it (account_pending).
	refusedAt time.Time
	nextTry   time.Time
	backoff   time.Duration
	// fast — nextTry is a refusal retry (refusalRetry), not a backoff;
	// logAt — when lastErr was last logged.
	fast  bool
	logAt time.Time
	// errSit — the situation lastErr and the backoff refer to (slotSituation):
	// slot, public key and pod address of the instance, its version, server
	// fingerprint, kind of operation. When it changes, the backoff no longer
	// applies.
	errSit string
	// seen — what the follower saw in the instance's /status at the last check
	// of the slot (refresh): changed — re-read the slot from the agent.
	seen string
}

// slotSituation — the situation of an action on a slot, to bind the backoff to.
func slotSituation(op, slot, pub, addr, version, fingerprint string) string {
	return op + "|" + slot + "|" + pub + "|" + addr + "|" + version + "|" + fingerprint
}

// clearErr clears the slot's error and backoff (under m.mu).
func (ss *slotState) clearErr() {
	ss.lastErr, ss.lastErrAt, ss.lastOp, ss.errSit = nil, time.Time{}, "", ""
	ss.code, ss.limit = "", nil
	ss.backoff, ss.nextTry, ss.fast, ss.logAt = 0, time.Time{}, false, time.Time{}
}

// accountActive — the connection is in order: the slot has the instance's
// current key, and the instance has this slot's parameters and the current
// server fingerprint and DNS. The report uses the same condition (registered
// && delivered). info: the server parameters, when known.
func accountActive(place *client.Peer, ms *managed.Status, fp string, info *client.ServerInfo) bool {
	return place != nil && ms != nil && place.PublicKey == ms.PublicKey && ms.State == managed.StateReady &&
		ms.Address == place.Address && ms.ServerFingerprint == fp && serverDNSMatches(ms, info)
}

// serverDNSMatches reports whether the instance has the server's DNS. The
// fingerprint does not cover what the sender of the parameters claims, so a
// delivery to the unauthenticated service port that changes only the DNS
// keeps it, and with spec.tunnels.dnsFromServer the tunnel uses that DNS.
// True when it cannot be told: the server parameters are not known yet, or
// the instance is older and does not report server_dns (nil).
func serverDNSMatches(ms *managed.Status, info *client.ServerInfo) bool {
	return info == nil || ms.ServerDNS == nil || slices.Equal(ms.ServerDNS, info.Client.DNS)
}

// observed — what the instance's /status says about its connection.
func observed(ms *managed.Status) string {
	var at string
	if ms.ParamsReceivedAt != nil {
		at = ms.ParamsReceivedAt.UTC().Format(time.RFC3339Nano)
	}
	return ms.PublicKey + "|" + ms.State + "|" + ms.Slot + "|" + ms.Address + "|" + ms.ServerFingerprint + "|" + at
}

type clientPeer = client.Peer

type agentConn struct {
	key     string
	cl      *client.Client
	created time.Time
}

// reconnectEvery — the agent client is recreated (new connection and TLS
// handshake) at least this often: a change of the key or certificate on the
// agent's side shows up in the report (verified_by, key_fingerprint) without
// restarting the agent, and the agent's key is re-verified instead of living
// forever in one connection.
const reconnectEvery = infoRefresh

func newAccountsManager(c *Controller) *accountsManager {
	return &accountsManager{
		c: c, identity: c.replica, kick: make(chan struct{}, 1),
		servers: map[string]*serverState{}, slots: map[string]*slotState{}, conns: map[string]*agentConn{},
		trust: map[string]*agentTrust{},
		m: accMetrics{ops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_controller_accounts_operations_total",
			Help: "Calls made by the connection manager: op=list|server|register|deliver|renew|delete|get|join|metrics, result=ok|error.",
		}, []string{"upstream", "op", "result"})},
	}
}

var fromRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func fromSafe(s string) bool {
	if s == "" || len(s) > 80 {
		return false
	}
	return fromRe.MatchString(s)
}

func (m *accountsManager) registerMetrics(reg prometheus.Registerer) {
	reg.MustRegister(m.m.ops, &agentCollector{m: m})
}

func (m *accountsManager) op(upstream, op string, err error) {
	r := "ok"
	if err != nil {
		r = "error"
	}
	m.m.ops.WithLabelValues(upstream, op, r).Inc()
}

// errEN is the English text of err ("" for nil): for comparing errors and
// for logs.
func errEN(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// peersErr turns an error of a bannin agent into a localizable one. The agent
// answers {"error": {"code", "message"}} with the message in its own
// language: a known code gets our own catalog text, an unknown code (a newer
// agent) keeps the agent's message as received. The code and the HTTP status
// stay in the text. Other errors are returned unchanged.
func peersErr(err error) error {
	var ce *client.Error
	if !errors.As(err, &ce) {
		return err
	}
	return i18n.Errorf("peers.error", "status", ce.Status, "code", ce.Code, "message", peersCodeText(ce))
}

// peersCodeText — our text for a peers API error code; an unknown code — the
// agent's message as is.
func peersCodeText(ce *client.Error) i18n.Message {
	switch ce.Code {
	case client.CodeBadRequest:
		return i18n.M("peers.code.bad_request")
	case client.CodeInvalidSlot:
		return i18n.M("peers.code.invalid_slot")
	case client.CodeInvalidPublicKey:
		return i18n.M("peers.code.invalid_public_key")
	case client.CodeInvalidPSK:
		return i18n.M("peers.code.invalid_preshared_key")
	case client.CodeInvalidLabel:
		return i18n.M("peers.code.invalid_label")
	case client.CodeBodyTooLarge:
		return i18n.M("peers.code.body_too_large")
	case client.CodeUnauthenticated:
		return i18n.M("peers.code.unauthenticated")
	case client.CodeForbiddenSource:
		return i18n.M("peers.code.forbidden_source")
	case client.CodeForbiddenCluster:
		return i18n.M("peers.code.forbidden_cluster")
	case client.CodeNotFound:
		return i18n.M("peers.code.not_found")
	case client.CodeMethodNotAllowed:
		return i18n.M("peers.code.method_not_allowed")
	case client.CodePublicKeyInUse:
		return i18n.M("peers.code.public_key_in_use")
	case client.CodeSlotLimit:
		return i18n.M("peers.code.slot_limit")
	case client.CodeAddressExhausted:
		return i18n.M("peers.code.address_pool_exhausted")
	case client.CodeReadOnly:
		return i18n.M("peers.code.read_only")
	case client.CodeServerUnavailable:
		return i18n.M("peers.code.server_unavailable")
	case client.CodeServerState:
		return i18n.M("peers.code.server_state_invalid")
	case client.CodeRateLimited:
		return i18n.M("peers.code.rate_limited")
	case client.CodeBusy:
		return i18n.M("peers.code.busy")
	case client.CodeInternal:
		return i18n.M("peers.code.internal")
	case client.CodeInvalidJoinToken:
		return i18n.M("peers.code.invalid_join_token")
	case client.CodeAlreadyRegistered:
		return i18n.M("peers.code.already_registered")
	case client.CodeJoinConflict:
		return i18n.M("peers.code.join_conflict")
	case client.CodeJoinUnavailable:
		return i18n.M("peers.code.join_unavailable")
	}
	return i18n.Plain(ce.Message)
}

// stateErr — the error as kept in the state and shown in the report: without
// the repeated method and address (shortErr), agent errors and instance
// refusals as localizable errors (so that they can also travel to the
// follower with a code).
func stateErr(err error) error {
	err = shortErr(err)
	var de *deliverError
	if errors.As(err, &de) && de == err {
		return de.asError()
	}
	return peersErr(err)
}

// run — the reconciliation loop until ctx is cancelled. Without an accounts
// block, it checks every reload.interval whether one has appeared.
func (m *accountsManager) run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	stepped := false // a reconciliation has run with the instances' data
	var fullAt time.Time
	// polled is replaced only when it has fired, before the instances are
	// read: a poll cycle that finishes while a reconciliation runs closes
	// the channel held here, and the next turn sees it. (Taking the current
	// channel at the top of every turn lost such a cycle — it had closed
	// the channel of the turn before — and a new instance it brought waited
	// for the next full reconciliation, up to accounts.interval.)
	polled := m.c.changedCh()
	for {
		force := false
		select {
		case <-ctx.Done():
			return
		case <-polled:
			polled = m.c.changedCh()
			m.refresh(ctx) // a poll cycle of the instances has finished
			if stepped && !m.newInstance() {
				continue
			}
			// The first poll cycle, or a new instance (a pod created by
			// scaling up, the second instance of a new object, a pod
			// recreated): reconcile now rather than at the next full
			// reconciliation (up to accounts.interval later), so that it
			// gets its slot and parameters within a poll cycle. After the
			// first poll cycle the agents are asked (and a refusal is
			// known) as soon as the instances are.
			t.Stop()
			force = true
		case <-m.kick:
			t.Stop()
			force = true
		case <-t.C:
		}
		var wait time.Duration
		var done bool
		fullAt, wait, done = m.tick(ctx, fullAt, force)
		if m.afterTick != nil {
			m.afterTick()
		}
		stepped = stepped || done
		t.Reset(wait)
	}
}

// newInstance reports whether the last poll cycle has an instance with
// fresh data that the last full reconciliation did not see.
func (m *accountsManager) newInstance() bool {
	cfg := m.c.cfg.Load()
	if cfg.Accounts == nil {
		return false
	}
	in, ok := m.c.accountsInput(cfg, m.c.now())
	if !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for name, ai := range in.insts {
		if id, ok := m.stepInsts[name]; !ok || id != instIdentity(ai) {
			return true
		}
	}
	return false
}

// instIdentity tells a pod of an instance from an earlier pod of the same
// name (recreated: the canary of a rollout, an evicted pod): its address and
// the public keys of its managed upstreams.
func instIdentity(ai accInstance) string {
	var b strings.Builder
	b.WriteString(ai.addr)
	for _, name := range slices.Sorted(maps.Keys(ai.ups)) {
		if us := ai.ups[name]; us.KeySource == config.KeySourceManaged && us.Managed != nil {
			b.WriteString("|" + name + "=" + us.Managed.PublicKey)
		}
	}
	return b.String()
}

// minFastWait — the loop never wakes for refusal retries more often than this.
const minFastWait = time.Second

// tick is one turn of the loop: a full reconciliation when forced or when
// it is due (fullAt), otherwise only the agents whose refusal retry is due
// (refusalRetry). It returns when the next full reconciliation is due, how
// long to wait for the next turn, and whether a reconciliation ran with
// the instances' data.
func (m *accountsManager) tick(ctx context.Context, fullAt time.Time, force bool) (time.Time, time.Duration, bool) {
	now := m.c.now()
	done := false
	if force || !now.Before(fullAt) {
		done = m.stepOnly(ctx, nil)
		cfg := m.c.cfg.Load()
		next := cfg.Reload.Interval.D()
		switch {
		case cfg.Accounts != nil && !done:
			next = cfg.Poll.Interval.D() // no poll yet — do not wait a whole interval
		case cfg.Accounts != nil:
			next = cfg.Accounts.Interval.D()
		}
		fullAt = m.c.now().Add(next)
	} else if due := m.dueRetries(now); len(due) > 0 {
		done = m.stepOnly(ctx, due)
		// A retry the step did not make (the slot's instance is gone, this
		// replica is not the leader) does not wake the loop again.
		m.mu.Lock()
		for up := range due {
			if st := m.servers[up]; st != nil {
				st.retryRanAt = now
			}
		}
		m.mu.Unlock()
	}
	after := m.c.now()
	wait := fullAt.Sub(after)
	if at, ok := m.nextRetry(); ok && at.Sub(after) < wait {
		wait = max(at.Sub(after), minFastWait)
	}
	return fullAt, max(wait, 0), done
}

// dueRetries — the upstreams with a refusal retry due at now: the agent, or
// a slot at it.
func (m *accountsManager) dueRetries(now time.Time) map[string]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]bool{}
	m.eachRetryLocked(func(up string, at time.Time) {
		if !now.Before(at) {
			out[up] = true
		}
	})
	return out
}

// eachRetryLocked calls f with every pending refusal retry: of an agent, or
// of a slot at it (under m.mu). A retry planned before the last turn that
// ran for its upstream has had its chance (retryRanAt).
func (m *accountsManager) eachRetryLocked(f func(up string, at time.Time)) {
	for up, st := range m.servers {
		if st.fast && st.nextTry.After(st.retryRanAt) {
			f(up, st.nextTry)
		}
	}
	for k, ss := range m.slots {
		up := k[:strings.LastIndex(k, "/")]
		if st := m.servers[up]; st != nil && ss.fast && ss.nextTry.After(st.retryRanAt) {
			f(up, ss.nextTry)
		}
	}
}

// nextRetry — the earliest refusal retry planned (ok false: none).
func (m *accountsManager) nextRetry() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var at time.Time
	m.eachRetryLocked(func(_ string, t time.Time) {
		if at.IsZero() || t.Before(at) {
			at = t
		}
	})
	return at, !at.IsZero()
}

// accInstance — an instance with fresh data (a snapshot for reconciliation).
type accInstance struct {
	name, addr, version string
	ups                 map[string]*upstreamStatus
}

// accInput — a snapshot of the observations at the time of reconciliation.
type accInput struct {
	insts   map[string]accInstance // by name: only fresh ones present in discovery
	visible map[string]bool        // names in discovery (including those without fresh data)
	discOK  bool                   // the last discovery succeeded
}

func (c *Controller) accountsInput(cfg *Config, now time.Time) (accInput, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	in := accInput{insts: map[string]accInstance{}, visible: map[string]bool{}, discOK: c.disc.err == ""}
	if c.cycles == 0 {
		return in, false
	}
	stale := cfg.Poll.StaleAfter.D()
	best := map[string]time.Time{}
	stopping := map[string]bool{}
	for _, t := range c.targets {
		name := t.displayName()
		if name == "" || !t.inDiscovery {
			continue
		}
		in.visible[name] = true
		if t.status == nil || now.Sub(t.lastOK) > stale {
			continue
		}
		// Two pods of one name (a DaemonSet pod replaced on its node, the
		// old one still terminating): the one that is not stopping, else
		// the fresher — not one or the other by the order of answers, which
		// would make the instance look new at every poll cycle
		// (newInstance) and register the stopping pod's key.
		if _, dup := in.insts[name]; dup && (t.status.Stopping && !stopping[name] ||
			t.status.Stopping == stopping[name] && t.lastOK.Before(best[name])) {
			continue
		}
		best[name], stopping[name] = t.lastOK, t.status.Stopping
		ai := accInstance{name: name, addr: t.addr, version: t.status.Version, ups: map[string]*upstreamStatus{}}
		for i := range t.status.Upstreams {
			u := t.status.Upstreams[i]
			ai.ups[u.Name] = &u
		}
		in.insts[name] = ai
	}
	return in, true
}

// step — one reconciliation; false — there was none (no poll cycle yet).
func (m *accountsManager) step(ctx context.Context) bool { return m.stepOnly(ctx, nil) }

// stepOnly — a reconciliation with the agents of the upstreams in only (nil:
// all of them, a full reconciliation).
func (m *accountsManager) stepOnly(ctx context.Context, only map[string]bool) bool {
	cfg := m.c.cfg.Load()
	acc := cfg.Accounts
	if acc == nil {
		m.mu.Lock()
		m.enabled = false
		m.decomSince = time.Time{}
		m.mu.Unlock()
		return true
	}
	now := m.c.now()
	m.mu.Lock()
	switch {
	case acc.Decommission && m.decomSince.IsZero():
		m.decomSince = now
		m.c.log.Warn("decommission: releasing the cluster's slots at all agents; registration and renewal stopped", "cluster", acc.Cluster)
		// Every agent is asked now, whatever its backoff: the release (or
		// the finding that there is nothing to release) must not wait for a
		// retry planned before.
		for _, st := range m.servers {
			st.backoff, st.nextTry, st.decomTried = 0, time.Time{}, false
		}
	case !acc.Decommission:
		m.decomSince = time.Time{}
		for _, st := range m.servers {
			st.decomTried = false
		}
	}
	m.mu.Unlock()
	in, ok := m.c.accountsInput(cfg, now)
	m.mu.Lock()
	m.enabled = true
	m.reloadTrustFiles(acc, now)
	m.mu.Unlock()
	if !ok {
		return false // no poll cycle yet — no instances visible
	}
	if only == nil {
		seen := make(map[string]string, len(in.insts))
		for name, ai := range in.insts {
			seen[name] = instIdentity(ai)
		}
		m.mu.Lock()
		m.stepInsts = seen
		m.mu.Unlock()
	}
	lead := m.c.leader(ctx)
	m.mu.Lock()
	if lead.leader != m.lead.leader || m.leadAt.IsZero() {
		m.c.log.Info("connection manager: controller replica role", "leader", lead.leader, "note", leaderNote(lead).String())
	}
	m.lead, m.leadAt = lead, now
	// Upstreams removed from accounts.servers are forgotten, unless they are
	// leaving (their slots are being released, leaving.go).
	leaving := m.markLeaving(acc, now)
	for up := range m.servers {
		if !slices.ContainsFunc(acc.Servers, func(s AgentServer) bool { return s.Upstream == up }) &&
			!slices.ContainsFunc(leaving, func(s AgentServer) bool { return s.Upstream == up }) {
			delete(m.servers, up)
			delete(m.conns, up)
			delete(m.trust, up)
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, srv := range acc.Servers {
		if only == nil || only[srv.Upstream] {
			wg.Go(func() { m.syncServer(ctx, cfg, acc, srv, false, lead.leader, in) })
		}
	}
	for _, srv := range leaving {
		if only == nil || only[srv.Upstream] {
			wg.Go(func() { m.syncServer(ctx, cfg, acc, srv, true, lead.leader, in) })
		}
	}
	wg.Wait()
	if only == nil {
		m.mu.Lock()
		m.lastSync = m.c.now()
		m.syncs++
		m.mu.Unlock()
	}
	return true
}

// poke — reconcile as soon as possible (an instance was stopped as planned —
// release its slots).
func (m *accountsManager) poke() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// leaderNote explains the role of this controller replica.
func leaderNote(l leadership) i18n.Message {
	switch {
	case l.single:
		return i18n.M("replicas.leader.single")
	case l.dnsErr != "":
		return i18n.M("replicas.leader.dns_error", "error", l.dnsErr)
	case !l.leader:
		return i18n.M("replicas.leader.follower", "other", l.other.String())
	}
	return i18n.M("replicas.leader.lowest")
}

func (m *accountsManager) server(srv AgentServer) *serverState {
	st, ok := m.servers[srv.Upstream]
	if !ok {
		st = &serverState{upstream: srv.Upstream, orphans: map[string]*orphanState{}, live: map[string]liveSeen{}}
		m.servers[srv.Upstream] = st
	}
	st.agent = srv.Agent
	return st
}

func (m *accountsManager) slot(upstream, inst string) *slotState {
	k := upstream + "/" + inst
	ss, ok := m.slots[k]
	if !ok {
		ss = &slotState{}
		m.slots[k] = ss
	}
	return ss
}

func nextBackoff(prev time.Duration, acc *Accounts) time.Duration {
	return min(max(prev*2, acc.Interval.D()), acc.RetryMax.D())
}

// refusalRetry — an agent that answers but refuses for a cause a person
// fixes on the server (the cluster is not registered there yet or any more,
// its address is not admitted; a slot limit, a cluster not allowed, a
// read-only agent) is asked again this often, for as long as it refuses,
// without backoff: the person who has just run `bannin client add` (or
// raised the limit) sees the slots within seconds, however long the object
// has waited. It is one TLS connection attempt; the agent rate-limits its
// log of refusals. An agent that does not answer at all keeps the backoff.
const refusalRetry = 10 * time.Second

// refusalRetryOf is refusalRetry, or the reconciliation interval when that
// is shorter.
func refusalRetryOf(acc *Accounts) time.Duration { return min(refusalRetry, acc.Interval.D()) }

// fixedOnServer reports whether a refusal of a slot is one a person fixes
// on the server (refusalRetry applies).
func fixedOnServer(kind string) bool {
	switch kind {
	case IssueNotRegisteredAtAgent, IssueSourceNotAdmitted, IssueAgentClusterNotAllowed, IssueAgentSlotLimit,
		IssueAgentServerFull, IssueAgentAddressExhausted, IssueAgentReadOnly:
		return true
	}
	return false
}

// reloadTrustFiles re-reads the agents' fingerprint file and the information
// about the controller's own key pair if they changed (under m.mu).
func (m *accountsManager) reloadTrustFiles(acc *Accounts, now time.Time) {
	changed, err := m.pinsFile.reload(acc.TLS.ServerPinsFile, now)
	switch {
	case err != nil && m.pinsFile.loaded:
		m.c.log.Warn("new agent fingerprint file not applied; the previous fingerprints stay in effect", "error", err)
	case err != nil:
		m.c.log.Warn("agent fingerprint file not read: servers without other means of verification are unreachable", "error", err)
	case changed && acc.TLS.ServerPinsFile != "":
		m.c.log.Info("agent fingerprint file read", "file", acc.TLS.ServerPinsFile, "upstreams", sortedKeysOf(m.pinsFile.byUp))
	}
	if st := filestamp.Of(acc.TLS.CertFile); st != m.cliCert.stamp {
		prev := m.cliCert.pin
		m.cliCert = readClientCert(acc.TLS.CertFile)
		if m.cliCert.pin != "" && m.cliCert.pin != prev {
			m.c.log.Info("controller client certificate for agents", "key_fingerprint", m.cliCert.pin,
				"not_after", m.cliCert.notAfter, "self_signed", m.cliCert.selfSign)
		}
	}
}

// spec — what the server's agent is verified with now (do not call under m.mu).
func (m *accountsManager) spec(acc *Accounts, srv AgentServer) trustSpec {
	m.mu.Lock()
	defer m.mu.Unlock()
	return serverTrust(acc, srv, m.pinsFile.byUp)
}

func (m *accountsManager) trustOf(upstream string) *agentTrust {
	m.mu.Lock()
	defer m.mu.Unlock()
	tr, ok := m.trust[upstream]
	if !ok {
		tr = &agentTrust{}
		m.trust[upstream] = tr
	}
	return tr
}

// client — the agent client; recreated when the address, name, file paths,
// the CA file itself or the server fingerprints change (the client re-reads
// its own key pair by itself).
func (m *accountsManager) client(acc *Accounts, srv AgentServer, spec trustSpec) (*client.Client, error) {
	key := clientKey(acc, srv, spec)
	m.mu.Lock()
	if ac, ok := m.conns[srv.Upstream]; ok && ac.key == key && m.c.now().Sub(ac.created) < reconnectEvery {
		m.mu.Unlock()
		return ac.cl, nil
	}
	m.mu.Unlock()
	tr := m.trustOf(srv.Upstream)
	tc, err := buildAgentTLS(acc, srv, spec, tr, m.c.now, func(err error) {
		m.c.log.Warn("bannin agent: TLS file not applied, the previous one stays in use", "upstream", srv.Upstream, "error", err)
	})
	if err != nil {
		return nil, err
	}
	cl, err := client.New(srv.Agent, tc)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.conns[srv.Upstream] = &agentConn{key: key, cl: cl, created: m.c.now()}
	m.mu.Unlock()
	return cl, nil
}

func clientKey(acc *Accounts, srv AgentServer, spec trustSpec) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s", srv.Agent, srv.ServerName, acc.TLS.CertFile, acc.TLS.KeyFile, acc.TLS.CAFile,
		filestamp.Of(acc.TLS.CAFile), strings.Join(spec.strings(), ","))
}

// serverSituation — the situation of a call to the agent, to bind the backoff
// to: the agent's address and name, the TLS files and their state. A secret
// with the certificate appeared, the address changed — attempt now, not after
// the accumulated backoff.
func serverSituation(acc *Accounts, srv AgentServer, spec trustSpec) string {
	return clientKey(acc, srv, spec) + "|" + filestamp.Of(acc.TLS.CertFile) + "|" + filestamp.Of(acc.TLS.KeyFile)
}

// renewEvery — the lease renewal interval: renew_interval, but at least a
// quarter of the agent's lease term (lease_ttl_seconds from GET /v1/server;
// not known yet — renew_interval), and no more often than reconciliation.
func renewEvery(acc *Accounts, info *client.ServerInfo) time.Duration {
	d := acc.RenewInterval.D()
	if info != nil && info.LeaseTTLSeconds > 0 {
		if q := time.Duration(info.LeaseTTLSeconds) * time.Second / 4; q < d {
			d = max(q, acc.Interval.D())
		}
	}
	return d
}

// retryLogEvery — failed attempts of an outage are logged at most this often
// once the backoff has stopped growing. With the defaults the attempts are
// retry_max (1m) apart there, so every one of them is logged; the limit only
// matters when retry_max is set close to interval.
const retryLogEvery = time.Minute

// serverErr — the agent did not answer: the error goes into the state, retry
// with backoff.
//
// The log shows that the retries go on: the first failure of an outage (and a
// change of the error during it) is a WARN — the state changed; every further
// failed attempt is an INFO "still unreachable" with the attempt number, the
// length of the outage and the time until the next attempt. A repeat is not a
// new event, so it is not a WARN: an outage of any length stays one warning,
// and what a person or an alert rule counts at that level does not grow with
// its duration. The repeats are spaced by the backoff itself; at its cap they
// are additionally limited to one per retryLogEvery.
func (m *accountsManager) serverErr(st *serverState, acc *Accounts, sit, op string, err error, handshook bool) {
	now := m.c.now()
	e := stateErr(err)
	m.mu.Lock()
	// A refusal is the same news whatever the transport says this time (a
	// connection closed before TLS reads as EOF, a reset or a broken pipe).
	ref := m.settleRefusal(st, agentRefusal(err, handshook))
	first := st.reachable || !st.checked || ref != st.refusal || ref == "" && st.cand.ref == "" && errEN(st.lastErr) != errEN(e)
	if st.downSince.IsZero() {
		st.downSince, st.attempts = now, 0
	}
	st.attempts++
	st.checked, st.reachable = true, false
	st.lastErr, st.lastErrAt = e, now
	st.refusal = ref
	if st.refusal != "" {
		st.acceptedSince = time.Time{}
	}
	// A refusal waiting for its confirmation is asked again soon too.
	fast := st.refusal != "" || st.cand.ref != ""
	if st.errSit != sit || st.fast != fast {
		st.backoff = 0
	}
	st.errSit = sit
	prev := st.backoff
	st.fast = fast
	if st.fast {
		// It answers and refuses: asked again soon, without backoff
		// (refusalRetry).
		st.backoff = refusalRetryOf(acc)
	} else {
		st.backoff = nextBackoff(st.backoff, acc)
	}
	st.nextTry = now.Add(st.backoff)
	// A repeat is logged while the backoff is still growing (a handful of
	// lines) and then no more often than retryLogEvery.
	repeat := !first && (st.backoff > prev || now.Sub(st.downLogAt) >= retryLogEvery)
	if first || repeat {
		st.downLogAt = now
	}
	attempt, since, retryIn, refusal := st.attempts, st.downSince, st.backoff, st.refusal
	m.mu.Unlock()
	m.op(st.upstream, op, err)
	switch {
	case first:
		m.c.log.Warn("bannin agent unreachable", "upstream", st.upstream, "agent", st.agent, "op", op, "error", err, "retry_in", retryIn,
			"attempt", attempt, "since", since.UTC(), "refused", refusal)
	case repeat:
		m.c.log.Info("bannin agent still unreachable", "upstream", st.upstream, "agent", st.agent, "op", op, "error", err, "retry_in", retryIn,
			"attempt", attempt, "since", since.UTC(), "unreachable_for", now.Sub(since).Round(time.Second), "refused", refusal)
	}
}

// refusalCand — a class of failure (a refusal kind, "" — unreachable) other
// than the one reported, seen on the last attempts.
type refusalCand struct {
	ref string
	n   int
}

// settleRefusal returns the failure class to report for an attempt of class
// ref (under m.mu). Changing from one failing class to another needs it on
// two consecutive attempts: with an attempt every refusalRetry, a single odd
// one (a transport form not recognised, an agent restarting) must not flip
// the reason and the events of the object. The first failure after the
// agent let the controller in is reported as it is, and so is the recovery.
func (m *accountsManager) settleRefusal(st *serverState, ref string) string {
	if !st.checked || st.reachable || ref == st.refusal {
		st.cand = refusalCand{}
		return ref
	}
	if st.cand.ref != ref || st.cand.n == 0 {
		st.cand = refusalCand{ref: ref}
	}
	st.cand.n++
	if st.cand.n < 2 {
		m.c.log.Info("bannin agent: a failure of another kind than before; the reason changes if the next attempt confirms it",
			"upstream", st.upstream, "reported", cmp.Or(st.refusal, "unreachable"), "seen", cmp.Or(ref, "unreachable"))
		return st.refusal
	}
	st.cand = refusalCand{}
	return ref
}

// syncServer — reconciliation with one agent; leaving — the server is
// leaving (accounts.leaving): its slots are released, nothing is registered.
func (m *accountsManager) syncServer(ctx context.Context, cfg *Config, acc *Accounts, srv AgentServer, leaving, leader bool, in accInput) {
	spec := m.spec(acc, srv)
	sit := serverSituation(acc, srv, spec)
	m.mu.Lock()
	st := m.server(srv)
	wait := m.c.now().Before(st.nextTry)
	if wait && st.errSit != sit {
		m.c.log.Info("bannin agent: situation changed (address, TLS files); retrying now without backoff", "upstream", srv.Upstream)
		wait = false
	}
	if !wait && acc.Decommission {
		st.decomTried = true
	}
	if !wait && leaving {
		st.leaveTried = true
	}
	m.mu.Unlock()
	if wait {
		return
	}
	cl, err := m.client(acc, srv, spec)
	if err != nil {
		m.serverErr(st, acc, sit, accOpList, i18n.Wrap(err, "accounts.agent_client"), false)
		return
	}
	tr := m.trustOf(srv.Upstream)
	call := func(f func(ctx context.Context) error) error {
		cctx, cancel := context.WithTimeout(ctx, acc.RequestTimeout.D())
		defer cancel()
		return f(cctx)
	}
	// Frequent reconciliation is done without live data (the agent does not
	// run awg show); with it — once per liveRefresh to show handshakes, and
	// for the decision to delete a slot it is read separately (handleOrphan).
	m.mu.Lock()
	wantLive := m.c.now().Sub(st.liveAt) >= liveRefresh
	m.mu.Unlock()
	var listOpts []client.ListOption
	if !wantLive {
		listOpts = append(listOpts, client.WithoutLive())
	}
	var list *client.PeerList
	// handshook: a handshake reached the agent during the call (agentRefusal).
	var hs0 uint64
	handshook := func() bool { return tr.view().handshakes > hs0 }
	doList := func() error {
		hs0 = tr.view().handshakes
		return call(func(ctx context.Context) (e error) { list, e = cl.List(ctx, listOpts...); return })
	}
	err = doList()
	// Decommission registers nothing, a join included: a key the agent does
	// not know holds no slots there.
	if err != nil && leader && !acc.Decommission && !leaving && m.tryJoin(ctx, acc, srv, cl, call, st, err) {
		// The agent has just registered this controller: go on at once.
		m.op(srv.Upstream, accOpList, err)
		err = doList()
	}
	if err != nil {
		m.joinWaiting(srv, st, err)
		m.serverErr(st, acc, sit, accOpList, err, handshook())
		m.mu.Lock()
		// The same condition as the awaiting_registration issue
		// (accounts_report.go): the agent refuses a cluster that has never
		// held a slot there, and no join token registers it.
		awaiting := st.refusal != "" && !st.held && !srv.Held && srv.JoinTokenFile == ""
		next := st.nextTry
		// The word holds well past the next attempt (awaitingMargin): with
		// the short refusal retry it is repeated once per interval, not on
		// every attempt.
		tell := awaiting && leader && !acc.Decommission && !leaving && m.c.now().Sub(st.toldAt) >= acc.Interval.D()
		if tell {
			st.toldAt = m.c.now()
		}
		m.mu.Unlock()
		if tell {
			m.tellAwaiting(ctx, acc, srv, in, next)
		}
		return
	}
	m.op(srv.Upstream, accOpList, nil)
	m.mu.Lock()
	hs := tr.view().handshakes
	// The server information (agent version, lease term) is re-read even
	// without a fingerprint change: after a new connection (the agent was
	// restarted — for example, updated) and at least every infoRefresh.
	// Previously the version was kept until the fingerprint changed, and after
	// the agents were updated the old one was shown.
	needInfo := st.info == nil || st.info.Fingerprint != list.ServerFingerprint || st.infoHS != hs ||
		m.c.now().Sub(st.infoAt) >= infoRefresh
	m.mu.Unlock()
	if needInfo {
		var info *client.ServerInfo
		hs0 = tr.view().handshakes
		err := call(func(ctx context.Context) (e error) { info, e = cl.Server(ctx); return })
		m.op(srv.Upstream, accOpServer, err)
		if err != nil {
			m.serverErr(st, acc, sit, accOpServer, err, handshook())
			return
		}
		m.mu.Lock()
		if st.info != nil && st.info.Fingerprint != info.Fingerprint {
			m.c.log.Info("server parameters changed (agent fingerprint)", "upstream", srv.Upstream,
				"from", st.info.Fingerprint, "to", info.Fingerprint)
		}
		if st.info != nil && st.info.AgentVersion != info.AgentVersion {
			m.c.log.Info("bannin agent version changed", "upstream", srv.Upstream, "from", st.info.AgentVersion, "to", info.AgentVersion)
		}
		st.info, st.infoAt, st.infoHS = info, m.c.now(), tr.view().handshakes
		m.mu.Unlock()
	}
	if leader && !leaving {
		m.fetchAgentMetrics(ctx, srv.Upstream, cl, call)
	}
	now := m.c.now()
	places := map[string]client.Peer{}
	foreign := 0
	for _, p := range list.Peers {
		if p.Slot.Cluster != acc.Cluster {
			foreign++
			continue
		}
		places[p.Slot.Instance] = p
	}
	m.mu.Lock()
	if !st.reachable && st.checked {
		// The connection is back: the backoffs of this upstream's slots were
		// accumulating while the agent did not answer — do not wait for them.
		m.c.log.Info("bannin agent reachable again", "upstream", srv.Upstream, "agent", srv.Agent,
			"unreachable_for", now.Sub(st.downSince).Round(time.Second), "since", st.downSince.UTC(), "failed_attempts", st.attempts)
		for k, ss := range m.slots {
			if strings.HasPrefix(k, srv.Upstream+"/") {
				ss.backoff, ss.nextTry = 0, time.Time{}
			}
		}
	}
	if st.acceptedSince.IsZero() {
		st.acceptedSince = now
	}
	st.checked, st.reachable, st.lastOK, st.lastErr, st.lastErrAt = true, true, now, nil, time.Time{}
	st.refusal = ""
	st.backoff, st.nextTry, st.errSit, st.fast, st.cand = 0, time.Time{}, "", false, refusalCand{}
	st.downSince, st.attempts, st.downLogAt, st.toldAt = time.Time{}, 0, time.Time{}, time.Time{}
	// The agent knows this controller: a refusal of a join token is history.
	st.join.err, st.join.code, st.join.errAt, st.join.waiting = nil, "", time.Time{}, false
	if st.listAt.After(time.Time{}) && (st.readOnly != list.ReadOnly || !reflect.DeepEqual(st.limits, list.Limits)) {
		// The registration or the limits at the agent changed (a client
		// updated with -update, peers.max_slots raised, read_only cleared,
		// a slot freed): the slots it refused are asked for again now,
		// not after their backoff.
		for k, ss := range m.slots {
			if strings.HasPrefix(k, srv.Upstream+"/") && ss.code != "" {
				ss.backoff, ss.nextTry = 0, time.Time{}
			}
		}
	}
	st.limits, st.readOnly = list.Limits, list.ReadOnly
	st.fingerprint, st.foreign, st.listAt = list.ServerFingerprint, foreign, now
	st.held = st.held || len(places) > 0
	st.gen++
	if wantLive {
		st.liveAt = now
		for _, p := range list.Peers {
			if p.Slot.Cluster == acc.Cluster && p.Live != nil {
				st.live[p.Slot.Instance] = liveSeen{hs: p.Live.LatestHandshake, at: now, gen: st.gen}
			}
		}
	}
	for name := range st.live {
		if _, ok := places[name]; !ok {
			delete(st.live, name)
		}
	}
	every := renewEvery(acc, st.info)
	m.mu.Unlock()

	if acc.Decommission {
		m.decommission(ctx, acc, srv, cl, call, leader, st, places)
		return
	}
	if leaving {
		m.leave(ctx, acc, srv, cl, call, leader, st, places, in)
		return
	}

	// Instances that need this upstream on a managed key, and instances that
	// explicitly do not use it (key file, or the upstream is not in their
	// configuration).
	notUsing := map[string]bool{}
	for _, inst := range sortedInsts(in.insts) {
		us := inst.ups[srv.Upstream]
		switch {
		case us == nil || us.KeySource == config.KeySourceFile:
			notUsing[inst.name] = true
		case us.KeySource == config.KeySourceManaged && us.Managed != nil:
			p, ok := m.reconcileSlot(ctx, acc, srv, cl, call, leader, inst, us.Managed, places)
			if ok {
				places[inst.name] = p
			} else {
				delete(places, inst.name) // the follower's GET: there is no slot
			}
		}
		// Empty key_source — an instance of an older version: do nothing.
	}

	// Slots in use are renewed; surplus ones go to cleanup.
	expected := map[string]bool{}
	for i := range m.c.expectedForAccounts(cfg) {
		expected[acc.InstancePrefix+"-"+strconv.Itoa(i)] = true
	}
	for _, n := range m.c.expectedDSNames() {
		expected[n] = true // DaemonSet instances: the name is the node
	}
	var renew []client.Slot
	var minExp time.Time
	for _, name := range sortedKeysOf(places) {
		p := places[name]
		// The instance was stopped as planned and has no pod according to the
		// API: its address may stay in DNS for a few more seconds, but the
		// instance is already gone.
		visible := in.visible[name] && !m.c.scale.plannedGone(name)
		reason := orphanReason(name, expected[name], visible, notUsing[name])
		if reason.IsZero() {
			m.mu.Lock()
			delete(st.orphans, name)
			m.mu.Unlock()
			renew = append(renew, p.Slot)
			if minExp.IsZero() || p.ExpiresAt.Before(minExp) {
				minExp = p.ExpiresAt
			}
			continue
		}
		if m.handleOrphan(ctx, acc, srv, cl, call, leader, in, visible, st, p, reason) {
			delete(places, name)
		}
	}
	m.mu.Lock()
	for name := range st.orphans {
		if _, ok := places[name]; !ok {
			delete(st.orphans, name) // the slot is already gone (deleted, expired)
		}
	}
	dueRenew := leader && len(renew) > 0 && (now.Sub(st.lastRenew) >= every ||
		!minExp.IsZero() && minExp.Sub(now) < every)
	m.mu.Unlock()
	if dueRenew {
		var rr *client.RenewResponse
		err := call(func(ctx context.Context) (e error) { rr, e = cl.Renew(ctx, renew...); return })
		m.op(srv.Upstream, accOpRenew, err)
		if err == nil {
			for _, it := range rr.Results {
				if it.Result != client.ResultRenewed {
					m.c.log.Warn("slot not renewed", "upstream", srv.Upstream, "slot", it.Slot.String(), "result", it.Result)
					continue
				}
				if p, ok := places[it.Slot.Instance]; ok && it.ExpiresAt != nil {
					p.ExpiresAt = *it.ExpiresAt
					p.ConfirmedAt = now
					places[it.Slot.Instance] = p
				}
			}
			m.c.log.Info("slot leases renewed", "upstream", srv.Upstream, "slots", len(renew))
		} else {
			m.c.log.Warn("slot leases not renewed", "upstream", srv.Upstream, "error", err)
		}
		m.mu.Lock()
		if err == nil {
			st.lastRenew, st.renewErr = now, nil
			if rr.ServerFingerprint != st.fingerprint {
				st.info = nil // the server parameters changed — re-read on the next reconciliation
			}
		} else {
			st.renewErr = stateErr(err)
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	st.places = st.places[:0:0]
	for _, name := range sortedKeysOf(places) {
		st.places = append(st.places, places[name])
	}
	m.mu.Unlock()
}

// decommission — taking the cluster out of service (accounts.decommission):
// the leader releases all of its cluster's slots at the agent and registers
// and renews nothing; the follower only shows how many are left.
func (m *accountsManager) decommission(ctx context.Context, acc *Accounts, srv AgentServer, cl *client.Client,
	call func(func(context.Context) error) error, leader bool, st *serverState, places map[string]client.Peer) {
	var lastErr error
	if leader {
		for _, name := range sortedKeysOf(places) {
			p := places[name]
			err := call(func(ctx context.Context) error { _, e := cl.Delete(ctx, p.Slot); return e })
			m.op(srv.Upstream, accOpDelete, err)
			if err != nil {
				lastErr = stateErr(err)
				m.c.log.Warn("slot release failed", "slot", p.Slot.String(), "upstream", srv.Upstream, "error", err)
				continue
			}
			m.c.log.Info("slot released at the agent", "slot", p.Slot.String(), "upstream", srv.Upstream)
			delete(places, name)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	st.decomAt, st.decomErr = m.c.now(), lastErr
	st.orphans = map[string]*orphanState{}
	st.places = st.places[:0:0]
	for _, name := range sortedKeysOf(places) {
		st.places = append(st.places, places[name])
	}
}

// orphanReason — why a slot is not in use (zero Message — it is in use):
//   - the name is outside the expected set (<prefix>-0…N-1) and no instance
//     with this name is visible in discovery;
//   - the instance is visible and reports that this upstream is on a key file
//     or is not configured at all (the upstream was moved back to a file or
//     removed).
//
// The slot of an expected instance that is merely unreachable is in use: we
// leave it alone (if the cluster disappears entirely, the agent's lease will
// remove the slot).
func orphanReason(name string, expected, visible, notUsing bool) i18n.Message {
	switch {
	case notUsing:
		return i18n.M("accounts.orphan.not_using")
	case !expected && !visible:
		return i18n.M("accounts.orphan.unknown")
	}
	return i18n.Message{}
}

// handleOrphan — tracking and cleanup of a surplus slot. Returns true if the
// slot was deleted.
func (m *accountsManager) handleOrphan(ctx context.Context, acc *Accounts, srv AgentServer, cl *client.Client,
	call func(func(context.Context) error) error, leader bool, in accInput, visible bool, st *serverState, p client.Peer, reason i18n.Message) bool {
	now := m.c.now()
	name := p.Slot.Instance
	// The instance was stopped as planned (its number is outside the desired
	// set) and, according to fresh API data, has no pod — there is certainly
	// no live process with this key: the slot is released at once, without
	// orphan_after and without waiting for the handshake to become stale (that
	// protects a live connection, and there is none here).
	fast := !visible && m.c.scale.plannedGone(name)
	m.mu.Lock()
	o, ok := st.orphans[name]
	if !ok || o.reason.Key != reason.Key || o.fast != fast {
		o = &orphanState{since: now, reason: reason, fast: fast}
		st.orphans[name] = o
		if fast {
			m.c.log.Info("slot of an instance stopped as planned; releasing at once (no pod)", "upstream", srv.Upstream, "slot", p.Slot.String())
		} else {
			m.c.log.Info("slot not in use; will be deleted if this persists", "upstream", srv.Upstream,
				"slot", p.Slot.String(), "reason", reason.String(), "after", acc.OrphanAfter.D())
		}
	}
	o.deleteAt = o.since.Add(acc.OrphanAfter.D())
	if fast {
		o.deleteAt = now
	}
	discBlocked := !fast && !visible && !in.discOK
	pre := leader && !discBlocked && !now.Before(o.deleteAt)
	lv, gen := st.live[name], st.gen
	m.mu.Unlock()
	// The decision to delete is made only on fresh live data: the slot's
	// handshake is read from the agent at the moment of the decision (GET of
	// the slot with awg show) unless it was already read in this
	// reconciliation. Not needed for an instance stopped as planned.
	var liveErr error
	if pre && !fast && lv.gen != gen {
		var got *client.Peer
		liveErr = call(func(ctx context.Context) (e error) { got, e = cl.Get(ctx, p.Slot); return })
		m.op(srv.Upstream, accOpGet, liveErr)
		switch {
		case client.IsCode(liveErr, client.CodeNotFound):
			return true // the slot is already gone
		case liveErr == nil && got.Live != nil:
			lv = liveSeen{hs: got.Live.LatestHandshake, at: now, gen: gen}
		case liveErr == nil:
			lv = liveSeen{at: now, gen: gen} // the agent gave no live data (interface not readable) — as before: no handshake
		}
	}
	m.mu.Lock()
	if !lv.at.IsZero() {
		st.live[name] = lv
	}
	o.blocked, o.hs = i18n.Message{}, nil
	if lv.hs != nil {
		hs := *lv.hs
		o.hs = &hs
		if age := now.Sub(hs); age < acc.ActiveHandshake.D() && !fast {
			o.blocked = i18n.M("accounts.blocked.handshake", "age", i18n.Age(age))
		}
	}
	if o.blocked.IsZero() && discBlocked {
		o.blocked = i18n.M("accounts.blocked.discovery")
	}
	if o.blocked.IsZero() && liveErr != nil {
		o.blocked = i18n.M("accounts.blocked.live_error", "error", stateErr(liveErr))
	}
	due := pre && o.blocked.IsZero()
	m.mu.Unlock()
	if !due {
		return false
	}
	var dr *client.DeleteResponse
	err := call(func(ctx context.Context) (e error) { dr, e = cl.Delete(ctx, p.Slot); return })
	m.op(srv.Upstream, accOpDelete, err)
	if err != nil {
		m.c.log.Warn("surplus slot not deleted", "upstream", srv.Upstream, "slot", p.Slot.String(), "error", err)
		m.mu.Lock()
		o.blocked = i18n.M("accounts.blocked.delete_failed", "error", stateErr(err))
		m.mu.Unlock()
		return false
	}
	if fast {
		m.c.log.Info("slot of an instance stopped as planned released", "upstream", srv.Upstream, "slot", p.Slot.String(), "result", dr.Result)
		m.c.scale.slotsRemoved(name, srv.Upstream)
	} else {
		m.c.log.Info("surplus slot deleted", "upstream", srv.Upstream, "slot", p.Slot.String(), "result", dr.Result,
			"applied", dr.Applied, "reason", reason.String())
	}
	m.mu.Lock()
	delete(st.orphans, name)
	delete(m.slots, srv.Upstream+"/"+name)
	m.mu.Unlock()
	return true
}

// reconcileSlot — the instance's slot is registered with its current key and
// the parameters are delivered to it (the follower only reads the slot from
// the agent). Returns the current slot (after PUT — from the response; false —
// there is no slot).
func (m *accountsManager) reconcileSlot(ctx context.Context, acc *Accounts, srv AgentServer, cl *client.Client,
	call func(func(context.Context) error) error, leader bool, inst accInstance, ms *managed.Status,
	places map[string]client.Peer) (client.Peer, bool) {
	place, have := places[inst.name]
	pub, err := managed.ParsePublicKey(ms.PublicKey)
	if err != nil {
		return place, have
	}
	slot, err := client.MakeSlot(acc.Cluster, inst.name)
	if err != nil {
		m.slotErr(acc, srv.Upstream, inst.name, accOpRegister, "", err)
		return place, have
	}
	now := m.c.now()
	m.mu.Lock()
	ss := m.slot(srv.Upstream, inst.name)
	var info *client.ServerInfo
	if st := m.servers[srv.Upstream]; st != nil {
		info = st.info
	}
	m.mu.Unlock()
	fp := ""
	if info != nil {
		fp = info.Fingerprint
	}
	placeP := func() *client.Peer {
		if !have {
			return nil
		}
		return &place
	}
	active := accountActive(placeP(), ms, fp, info) && ms.Slot == slot.String()
	if !leader {
		// The follower changes nothing, but does not trust a stale list either:
		// if from its point of view the connection is not in order, the slot is
		// re-read from the agent (the leader may have registered it after our
		// list).
		m.mu.Lock()
		ss.seen = observed(ms)
		// Errors of mutating calls are the leader's business; any left over
		// from the time this replica was the leader are stale.
		ss.clearErr()
		m.mu.Unlock()
		if !active {
			place, have = m.readSlot(ctx, srv, cl, call, slot, place, have)
		}
		return place, have
	}
	if active {
		// The connection is in order (including while the backoff was running)
		// — the previous error is stale.
		m.mu.Lock()
		ss.clearErr()
		m.mu.Unlock()
		return place, have
	}
	op := accOpDeliver
	if !have || place.PublicKey != pub {
		op = accOpRegister
	}
	sit := slotSituation(op, slot.String(), pub, inst.addr, inst.version, fp)
	m.mu.Lock()
	wait := now.Before(ss.nextTry)
	if wait && ss.errSit != sit {
		// The backoff was accumulated for another situation (another key or
		// pod of the instance, another version, other server parameters,
		// another operation) — attempt now.
		m.c.log.Info("connection manager: situation changed; retrying now without backoff", "upstream", srv.Upstream,
			"instance", inst.name, "op", op, "previous_op", ss.lastOp)
		ss.backoff, ss.nextTry, wait = 0, time.Time{}, false
	}
	m.mu.Unlock()
	if wait {
		return place, have
	}
	if op == accOpRegister {
		var resp *client.PutResponse
		err := call(func(ctx context.Context) (e error) {
			resp, e = cl.Put(ctx, slot, client.PutRequest{PublicKey: pub, Label: acc.Label})
			return
		})
		m.op(srv.Upstream, accOpRegister, err)
		if err != nil {
			var ce *client.Error
			errors.As(err, &ce)
			if client.IsCode(err, client.CodePublicKeyInUse) {
				err = i18n.Errorf("accounts.key_in_use", "error", stateErr(err))
			}
			m.slotErrAgent(acc, srv.Upstream, inst.name, accOpRegister, sit, err, ce)
			return place, have
		}
		place, have = resp.Peer, true
		srvInfo := resp.Server
		info = &srvInfo
		m.mu.Lock()
		if st := m.servers[srv.Upstream]; st != nil {
			st.info, st.infoAt = info, now
			st.held = true
		}
		ss.registeredAt = now
		if slotRefusalKind(ss.code, ss.limit) != "" {
			ss.refusedAt = now // refused until this registration
		}
		ss.clearErr()
		m.mu.Unlock()
		m.c.log.Info("slot registered", "upstream", srv.Upstream, "slot", slot.String(), "result", resp.Result,
			"public_key", pub, "address", resp.Peer.Address, "applied", resp.Applied, "problem", resp.Problem)
	}
	if info == nil {
		return place, have
	}
	delivered := ms.PublicKey == pub && ms.State == managed.StateReady && ms.Address == place.Address &&
		ms.ServerFingerprint == info.Fingerprint && ms.Slot == slot.String() && serverDNSMatches(ms, info)
	if delivered {
		m.mu.Lock()
		ss.clearErr() // the connection is in order — the previous error is stale
		m.mu.Unlock()
		return place, have
	}
	sit = slotSituation(accOpDeliver, slot.String(), pub, inst.addr, inst.version, info.Fingerprint)
	p := managed.Params{PublicKey: pub, Slot: slot.String(), Address: place.Address, Server: managed.Server{
		Name: info.Name, Endpoint: info.Endpoint, PublicKey: info.PublicKey, ListenPort: info.ListenPort,
		Obfuscation: info.Obfuscation, DNS: info.Client.DNS, AllowedIPs: info.Client.AllowedIPs,
		MTU: info.Client.MTU, PersistentKeepalive: info.Client.PersistentKeepalive, Fingerprint: info.Fingerprint,
	}}
	var res string
	err = call(func(ctx context.Context) (e error) { res, e = m.deliver(ctx, inst.addr, srv.Upstream, p); return })
	m.op(srv.Upstream, accOpDeliver, err)
	var de *deliverError
	switch {
	case errors.As(err, &de) && de.code == managed.CodeKeyMismatch:
		// The instance's key changed after the poll (restart) — the next
		// reconciliation will register the new one.
		m.c.log.Info("parameters not delivered: the instance already has another key", "upstream", srv.Upstream, "instance", inst.name)
	case err != nil:
		m.slotErr(acc, srv.Upstream, inst.name, accOpDeliver, sit, err)
	default:
		m.mu.Lock()
		ss.deliveredAt = now
		ss.clearErr()
		m.mu.Unlock()
		m.c.log.Info("parameters delivered to the instance", "upstream", srv.Upstream, "instance", inst.name, "result", res,
			"address", place.Address, "server_fingerprint", info.Fingerprint)
	}
	return place, have
}

func (m *accountsManager) slotErr(acc *Accounts, upstream, inst, op, sit string, err error) {
	var ce *client.Error
	errors.As(err, &ce)
	m.slotErrAgent(acc, upstream, inst, op, sit, err, ce)
}

// slotErrAgent is slotErr with the agent's answer (nil: the error is not
// one), taken before err was wrapped.
func (m *accountsManager) slotErrAgent(acc *Accounts, upstream, inst, op, sit string, err error, ce *client.Error) {
	now := m.c.now()
	m.mu.Lock()
	ss := m.slot(upstream, inst)
	e := stateErr(err)
	// The same error in the same situation is a repeat: logged at most once
	// per retryLogEvery (a refusal is retried every refusalRetry).
	repeat := ss.errSit == sit && errEN(ss.lastErr) == errEN(e) && now.Sub(ss.logAt) < retryLogEvery
	if ss.errSit != sit {
		ss.backoff = 0 // a new situation — backoff from the start
	}
	ss.lastErr, ss.lastErrAt, ss.lastOp, ss.errSit = e, now, op, sit
	ss.code, ss.limit = "", nil
	kind := ""
	if ce != nil {
		ss.code, ss.limit = ce.Code, ce.Limit
		kind = slotRefusalKind(ce.Code, ce.Limit)
		if kind != "" {
			ss.refusedAt = now
		}
	}
	fast := fixedOnServer(kind)
	if fast != ss.fast {
		ss.backoff = 0
	}
	ss.fast = fast
	if fast {
		ss.backoff = refusalRetryOf(acc)
	} else {
		ss.backoff = nextBackoff(ss.backoff, acc)
	}
	ss.nextTry = now.Add(ss.backoff)
	retry := ss.backoff
	if !repeat {
		ss.logAt = now
	}
	m.mu.Unlock()
	if repeat {
		return
	}
	m.c.log.Warn("connection manager: error", "upstream", upstream, "instance", inst, "op", op,
		"error", oneline.Join(err.Error()), "retry_in", retry)
}

// readSlot — the slot at the agent (GET, read only) for the follower. No slot
// — (_, false); a read error — the previous value (an unreachable agent will
// show up in the next list).
func (m *accountsManager) readSlot(ctx context.Context, srv AgentServer, cl *client.Client,
	call func(func(context.Context) error) error, slot client.Slot, place client.Peer, have bool) (client.Peer, bool) {
	var p *client.Peer
	err := call(func(ctx context.Context) (e error) { p, e = cl.Get(ctx, slot, client.WithoutLive()); return })
	m.op(srv.Upstream, accOpGet, err)
	switch {
	case client.IsCode(err, client.CodeNotFound):
		return client.Peer{}, false
	case err != nil:
		m.c.log.Debug("slot not re-read from the agent", "upstream", srv.Upstream, "slot", slot.String(), "error", err)
		return place, have
	case p.Slot != slot:
		return place, have
	}
	return *p, true
}

// refresh — after a poll cycle of the instances, the follower re-reads from
// the agent the slots of instances whose /status changed (the leader
// registered the slot and delivered parameters) and whose connection is not
// in order from its point of view. This way the state of both controller
// replicas converges within a poll cycle rather than accounts.interval. The
// leader does nothing: it sees its own changes immediately.
func (m *accountsManager) refresh(ctx context.Context) {
	cfg := m.c.cfg.Load()
	acc := cfg.Accounts
	if acc == nil {
		return
	}
	m.mu.Lock()
	follower := !m.leadAt.IsZero() && !m.lead.leader
	m.mu.Unlock()
	if !follower {
		return
	}
	in, ok := m.c.accountsInput(cfg, m.c.now())
	if !ok {
		return
	}
	for _, srv := range acc.Servers {
		m.mu.Lock()
		st := m.servers[srv.Upstream]
		usable := st != nil && st.reachable
		m.mu.Unlock()
		if !usable {
			continue
		}
		var cl *client.Client
		for _, inst := range sortedInsts(in.insts) {
			us := inst.ups[srv.Upstream]
			if us == nil || us.KeySource != config.KeySourceManaged || us.Managed == nil {
				continue
			}
			ms := us.Managed
			slot, err := client.MakeSlot(acc.Cluster, inst.name)
			if err != nil {
				continue
			}
			obs := observed(ms)
			m.mu.Lock()
			ss := m.slot(srv.Upstream, inst.name)
			changed := ss.seen != obs
			ss.seen = obs
			fp, info := st.fingerprint, st.info
			if info != nil {
				fp = info.Fingerprint
			}
			var cur *client.Peer
			if i := slices.IndexFunc(st.places, func(p client.Peer) bool { return p.Slot.Instance == inst.name }); i >= 0 {
				p := st.places[i]
				cur = &p
			}
			m.mu.Unlock()
			if !changed || accountActive(cur, ms, fp, info) {
				continue
			}
			if cl == nil {
				if cl, err = m.client(acc, srv, m.spec(acc, srv)); err != nil {
					break
				}
			}
			call := func(f func(ctx context.Context) error) error {
				cctx, cancel := context.WithTimeout(ctx, acc.RequestTimeout.D())
				defer cancel()
				return f(cctx)
			}
			var place client.Peer
			if cur != nil {
				place = *cur
			}
			p, have := m.readSlot(ctx, srv, cl, call, slot, place, cur != nil)
			m.mu.Lock()
			st.places = slices.DeleteFunc(st.places, func(x client.Peer) bool { return x.Slot.Instance == inst.name })
			if have {
				st.places = append(st.places, p)
				slices.SortFunc(st.places, func(a, b client.Peer) int { return strings.Compare(a.Slot.Instance, b.Slot.Instance) })
			}
			m.mu.Unlock()
		}
	}
}

// deliverError — the instance refused to accept the parameters. The message
// is the instance's own text, kept as received.
type deliverError struct {
	status int
	code   string
	msg    string
}

func (e *deliverError) Error() string { return e.asError().Error() }

// Localize implements i18n.Localizer.
func (e *deliverError) Localize(l i18n.Lang) string { return e.asError().Localize(l) }

// asError — the refusal as a localizable error (for the state and the
// leader's /v1/replica).
func (e *deliverError) asError() *i18n.Error {
	return i18n.Errorf("accounts.deliver_error", "status", e.status, "code", e.code, "message", e.msg)
}

// deliver — PUT /v1/tunnels/<upstream> to the instance's service port (pod address).
func (m *accountsManager) deliver(ctx context.Context, addr, upstream string, p managed.Params) (string, error) {
	body, _ := json.Marshal(p)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+addr+"/v1/tunnels/"+upstream, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "watari-controller/"+m.c.opt.Version)
	if m.identity != "" {
		req.Header.Set("X-Watari-Controller", m.identity)
	}
	resp, err := m.c.opt.Client.Do(req)
	if err != nil {
		return "", shortErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		// The instance returns all validation errors at once (separated by
		// newlines) — the whole text is kept; summaries show the first one
		// and "… and N more" (oneline).
		return "", &deliverError{status: resp.StatusCode, code: e.Error.Code, msg: truncate(e.Error.Message, 4000)}
	}
	var ok struct {
		Result string `json:"result"`
	}
	_ = json.Unmarshal(raw, &ok)
	return ok.Result, nil
}

func sortedInsts(m map[string]accInstance) []accInstance {
	out := make([]accInstance, 0, len(m))
	for _, k := range sortedKeysOf(m) {
		out = append(out, m[k])
	}
	return out
}

func sortedKeysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// accountsView — a snapshot of the manager's state for the report.
type accountsView struct {
	enabled  bool
	lead     leadership
	leadAt   time.Time
	lastSync time.Time
	syncs    uint64
	servers  map[string]serverState
	slots    map[string]slotState
	trust    map[string]agentTrustView
	pinsFile pinsFileState // byUp is not changed in place (a reload replaces the whole map)
	cliCert  clientCertInfo
	// decomSince — since when accounts.decommission has been in effect (zero — not in effect).
	decomSince time.Time
}

func (m *accountsManager) view() accountsView {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := accountsView{enabled: m.enabled, lead: m.lead, leadAt: m.leadAt, lastSync: m.lastSync, syncs: m.syncs,
		servers: make(map[string]serverState, len(m.servers)), slots: make(map[string]slotState, len(m.slots)),
		trust: make(map[string]agentTrustView, len(m.trust)), pinsFile: m.pinsFile, cliCert: m.cliCert,
		decomSince: m.decomSince}
	for k, tr := range m.trust {
		v.trust[k] = tr.view()
	}
	for k, s := range m.servers {
		cp := *s
		cp.places = slices.Clone(s.places)
		cp.live = maps.Clone(s.live)
		cp.leaveUsers = slices.Clone(s.leaveUsers)
		cp.orphans = make(map[string]*orphanState, len(s.orphans))
		for n, o := range s.orphans {
			oc := *o
			cp.orphans[n] = &oc
		}
		if s.info != nil {
			ic := *s.info
			cp.info = &ic
		}
		v.servers[k] = cp
	}
	for k, s := range m.slots {
		v.slots[k] = *s
	}
	return v
}
