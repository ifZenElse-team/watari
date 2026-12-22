// Package agent is the slot model and every mutating operation of the agent.
//
// There is one rule: the agent state (the state file) is the truth about what
// the agent owns; the server is brought in line with it. Every mutating
// operation:
//  1. under the lock (process mutex + flock of the state file) re-reads the
//     state and the server;
//  2. checks the request against the actual server (foreign key, limits,
//     addresses);
//  3. writes the new state (the intent) atomically;
//  4. converges the server to the state — with the same code as
//     reconciliation.
//
// A failure at step 4 leaves no "half-write": the state already says what
// should be, and the next reconciliation finishes the job.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"github.com/ifZenElse-team/watari/bannin/internal/lograte"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
)

// Agent is the slot agent.
type Agent struct {
	cfg      atomic.Pointer[config.Config] // replaced on config reload (SetConfig)
	resolver host.Resolver
	store    *state.Store
	log      *slog.Logger
	m        *metrics.Metrics
	version  string
	forceRO  bool // bannin serve -read-only: not cleared by a config reload

	// Now is the clock (replaced in tests).
	Now     func() time.Time
	started time.Time
	// graceDone: the startup grace of this service start has been granted
	// and written (Expire; under mu).
	graceDone bool
	// repeats limits the audit records of repeated refusals (lograte).
	repeats *lograte.Limiter

	// mu serializes all mutating operations and reconciliation: a channel
	// holding one token rather than a sync.Mutex, so that waiting for it
	// honours the context of a request (lock).
	mu chan struct{}

	server atomic.Pointer[serverCache]
	drift  atomic.Pointer[map[string][]string]
	// applied: the last convergence of this process brought the server to
	// the state without an error (recordDrift). With drift it is the known
	// state an unchanged registration is answered from (putUnchanged).
	applied       atomic.Bool
	lastReconcile atomic.Pointer[time.Time]
	lastSuccess   atomic.Pointer[time.Time]
	lastError     atomic.Pointer[string]
}

type serverCache struct {
	info     client.ServerInfo // Problems empty: they are rendered per request from problems
	problems []i18n.Message
	at       time.Time
	stale    bool // config reloaded — rebuild on the next request
}

// Options are the agent parameters.
type Options struct {
	Config   *config.Config
	Resolver host.Resolver
	Store    *state.Store
	Log      *slog.Logger
	Metrics  *metrics.Metrics
	Version  string
	ReadOnly bool
	Now      func() time.Time
}

// New creates an agent.
func New(o Options) *Agent {
	a := &Agent{resolver: o.Resolver, store: o.Store, log: o.Log, m: o.Metrics,
		version: o.Version, forceRO: o.ReadOnly, Now: o.Now, mu: make(chan struct{}, 1)}
	a.cfg.Store(o.Config)
	if a.Now == nil {
		a.Now = time.Now
	}
	if a.log == nil {
		a.log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	if a.m == nil {
		a.m = metrics.New()
	}
	a.started = a.Now()
	a.repeats = &lograte.Limiter{Now: func() time.Time { return a.Now() },
		OnFull: func(dropped int) {
			a.log.Warn("log rate limiter full: records of new refusals not logged one by one", "not_logged", dropped)
		}}
	a.m.SetReadOnly(a.ReadOnly())
	a.m.SetVersion(a.version)
	a.m.SetMaxSlots(a.conf().Peers.MaxSlots)
	return a
}

// ReadOnly reports the read-only mode: the server is not changed, leases are not enforced.
func (a *Agent) ReadOnly() bool { return a.forceRO || a.conf().ReadOnly }

// conf returns the current config.
func (a *Agent) conf() *config.Config { return a.cfg.Load() }

// SetConfig applies a new config live (reload on SIGHUP or when the file
// changes). The caller has already taken restart-only fields
// (config.RestartOnly) from the previous config (config.ForReload). Mutating
// operations run under the lock and see either the old or the new config as
// a whole.
func (a *Agent) SetConfig(c *config.Config) {
	a.mu <- struct{}{}
	a.cfg.Store(c)
	<-a.mu
	a.m.SetReadOnly(a.ReadOnly())
	a.m.SetMaxSlots(c.Peers.MaxSlots)
	// Server info for replicas (DNS, MTU, endpoint…) — rebuild on the next request.
	if sc := a.server.Load(); sc != nil {
		a.server.Store(&serverCache{info: sc.info, problems: sc.problems, at: sc.at, stale: true})
	}
}

// Actor is who calls an operation (for the log and the state).
type Actor struct {
	Identity string // name from the certificate or "cli"
	Remote   string // source address
	// Clusters and MaxSlots are the slot limit of the client
	// (clients[].max_slots): at most MaxSlots slots in Clusters. Zero
	// MaxSlots (a client without its own limit, the command line): only
	// peers.max_slots applies.
	Clusters []string
	MaxSlots int
}

// stateLockWait bounds the wait for the state file lock held by another
// bannin process (a command run on the server).
const stateLockWait = 30 * time.Second

type lockWaitKey struct{}

// WithLockWait bounds how long an operation called with the returned
// context waits for the agent's lock (the process lock and the state file
// lock together) before it gives up with a busy error. The API sets it for
// every request (api.LockWait): a client then gets a busy answer it retries
// instead of waiting behind the operations of other clients until its own
// timeout. Without it an operation waits as long as ctx allows (the
// reconciliation and lease check of the service, the commands), for the
// state file lock at most stateLockWait, as before.
func WithLockWait(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, lockWaitKey{}, d)
}

// errLockWait — the lock was not free within the wait of the request.
var errLockWait = errors.New("another operation holds the agent lock")

// lock takes the process lock and the state file lock. It waits as long as
// ctx allows (and WithLockWait, when set): a request whose client has given
// up, or whose wait has passed, gets a busy error and leaves the lock to
// the others.
func (a *Agent) lock(ctx context.Context) (func(), error) {
	if d, ok := ctx.Value(lockWaitKey{}).(time.Duration); ok && d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	select {
	case a.mu <- struct{}{}:
	case <-ctx.Done():
		return nil, &Error{Code: client.CodeBusy, Msg: i18n.M("agent.lock_busy"), Err: errLockWait}
	}
	lctx, cancel := context.WithTimeout(ctx, stateLockWait)
	defer cancel()
	unlock, err := a.store.Lock(lctx)
	if err != nil {
		<-a.mu
		return nil, &Error{Code: client.CodeBusy, Msg: i18n.M("agent.state_locked"), Err: err}
	}
	return func() { unlock(); <-a.mu }, nil
}

func (a *Agent) load() (*state.State, error) {
	st, err := a.store.Load()
	if err != nil {
		return nil, &Error{Code: client.CodeInternal, Msg: i18n.M("agent.state_unreadable"), Err: err}
	}
	return st, nil
}

func (a *Agent) save(st *state.State) error {
	if err := a.store.Save(st); err != nil {
		return &Error{Code: client.CodeInternal, Msg: i18n.M("agent.state_save_failed"), Err: err}
	}
	a.m.SetSlots(len(st.Slots))
	return nil
}

// PutResult is the outcome of a registration.
type PutResult struct {
	Result  string
	Peer    client.Peer
	Applied bool
	Problem i18n.Message // why Applied is false (zero when applied)
	Server  client.ServerInfo
}

// Put registers a slot or replaces its key. Idempotent.
func (a *Agent) Put(ctx context.Context, actor Actor, slot client.Slot, req client.PutRequest) (*PutResult, error) {
	res, err := a.put(ctx, actor, slot, req)
	a.audit("put", actor, slot, res, err)
	return res, err
}

func (a *Agent) put(ctx context.Context, actor Actor, slot client.Slot, req client.PutRequest) (*PutResult, error) {
	if !slot.Valid() {
		return nil, errf(client.CodeInvalidSlot, i18n.M("agent.invalid_slot"))
	}
	pub, err := client.ParseKey(req.PublicKey)
	if err != nil {
		return nil, errf(client.CodeInvalidPublicKey, i18n.M("agent.invalid_public_key"))
	}
	psk := ""
	if req.PresharedKey != "" {
		if psk, err = client.ParseKey(req.PresharedKey); err != nil {
			return nil, errf(client.CodeInvalidPSK, i18n.M("agent.invalid_preshared_key"))
		}
	}
	if err := client.ValidLabel(req.Label); err != nil {
		return nil, errf(client.CodeInvalidLabel, i18n.M("agent.invalid_label", "max", client.MaxLabelRunes))
	}
	if a.ReadOnly() {
		return nil, errf(client.CodeReadOnly, i18n.M("agent.read_only"))
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	if out := a.putUnchanged(ctx, st, slot.String(), pub, psk, req.Label); out != nil {
		return out, nil
	}
	snap, err := a.read(ctx)
	if err != nil {
		return nil, err
	}
	a.setServer(snap)
	name := slot.String()
	if other := st.SlotByKey(pub); other != "" && other != name {
		return nil, errf(client.CodePublicKeyInUse, i18n.M("agent.key_in_use_slot"))
	}
	if r := retiredOf(st, pub); r.PublicKey != "" && r.Slot != name {
		return nil, errf(client.CodePublicKeyInUse, i18n.M("agent.key_in_use_retired"))
	}
	if !st.Owns(pub) && foreignHasKey(snap, pub) {
		return nil, errf(client.CodePublicKeyInUse, i18n.M("agent.key_in_use_foreign"))
	}
	now := a.Now().UTC()
	existing := st.Slots[name]
	result := ""
	switch {
	case existing == nil:
		if n, limit := len(st.Slots), a.conf().Peers.MaxSlots; n >= limit {
			e := errf(client.CodeSlotLimit, i18n.M("agent.slot_limit", "max", limit))
			e.Limit = &client.SlotLimit{Scope: client.LimitScopeServer, Max: limit, Used: n}
			return nil, e
		}
		if n := slotsIn(st, actor.Clusters); actor.MaxSlots > 0 && n >= actor.MaxSlots {
			e := errf(client.CodeSlotLimit, i18n.M("agent.slot_limit_client", "max", actor.MaxSlots))
			e.Limit = &client.SlotLimit{Scope: client.LimitScopeClient, Max: actor.MaxSlots, Used: n}
			return nil, e
		}
		// an own earlier slot with this key (deleted, not yet removed) — take it back
		st.Unretire(pub)
		addr, err := a.allocate(st, snap, name)
		if err != nil {
			return nil, err
		}
		st.Slots[name] = &state.Slot{PublicKey: pub, PresharedKey: psk, Address: addr, Label: req.Label,
			CreatedAt: now, ConfirmedAt: now, UpdatedAt: now, CreatedBy: actor.Identity, UpdatedBy: actor.Identity,
			TableDate: now.Local().Format("Mon Jan 2 15:04:05 2006")}
		result = client.ResultCreated
	case existing.PublicKey == pub:
		result = client.ResultUnchanged
		if existing.PresharedKey != psk || existing.Label != req.Label {
			result = client.ResultUpdated
			existing.PresharedKey, existing.Label = psk, req.Label
			existing.UpdatedAt, existing.UpdatedBy = now, actor.Identity
		}
		existing.Confirm(now)
	default:
		st.Retire(state.Retired{PublicKey: existing.PublicKey, Address: existing.Address, Slot: name, Since: now, Reason: "replaced"})
		st.Unretire(pub)
		existing.PublicKey, existing.PresharedKey, existing.Label = pub, psk, req.Label
		existing.UpdatedAt, existing.UpdatedBy = now, actor.Identity
		existing.Confirm(now)
		result = client.ResultReplaced
	}
	if err := a.save(st); err != nil {
		return nil, err
	}
	var changed []string // the slot this registration changes; none when it only confirms
	if result != client.ResultUnchanged {
		changed = []string{name}
	}
	cres, cerr := a.converge(ctx, st, false)
	a.recordDrift(cres, cerr)
	a.logConverge("put", cres, changed...)
	out := &PutResult{Result: result, Peer: a.peerView(name, st.Slots[name], nil)}
	out.Applied, out.Problem = appliedFor(name, cres, cerr)
	if c := a.server.Load(); c != nil {
		out.Server = a.serverView(ctx, c)
	}
	return out, nil
}

// putUnchanged answers a registration that changes nothing — the slot
// already has this key, PSK and label, and the last convergence left it on
// the server without drift — from the known state, without reading the
// server: only the confirmation is written, as by a renewal. A controller
// repeats its registrations, and each full one runs several `docker exec`
// under the agent lock, which kept the clients of other clusters waiting
// (#98). Nil: not known to be unchanged and applied — the caller does the
// full registration (which also repairs drift at once).
//
// Known means: a convergence of this process succeeded, found no drift on
// the slot and none server-wide that makes a slot not applied, and the
// server info is fresh (no config reload since, younger than
// peers.reconcile_interval — as for GET /v1/server). A change made on the
// server meanwhile is found by the next reconciliation, as for any slot that
// is not registered again.
func (a *Agent) putUnchanged(ctx context.Context, st *state.State, name, pub, psk, label string) *PutResult {
	sl := st.Slots[name]
	if sl == nil || sl.PublicKey != pub || sl.PresharedKey != psk || sl.Label != label || !a.applied.Load() {
		return nil
	}
	if other := st.SlotByKey(pub); other != name {
		return nil
	}
	if r := retiredOf(st, pub); r.PublicKey != "" {
		return nil
	}
	d := a.drift.Load()
	if d == nil || len((*d)[name]) > 0 || slices.Contains((*d)[""], DriftInterfaceDown) {
		return nil
	}
	c := a.server.Load()
	if c == nil || c.stale || a.Now().Sub(c.at) >= a.conf().Peers.ReconcileInterval {
		return nil
	}
	sl.Confirm(a.Now().UTC())
	if err := a.save(st); err != nil {
		return nil // the full registration reports the error
	}
	return &PutResult{Result: client.ResultUnchanged, Peer: a.peerView(name, sl, nil), Applied: true,
		Server: a.serverView(ctx, c)}
}

// slotsIn counts the slots of the given clusters.
func slotsIn(st *state.State, clusters []string) int {
	n := 0
	for name := range st.Slots {
		if c, _, ok := strings.Cut(name, "/"); ok && slices.Contains(clusters, c) {
			n++
		}
	}
	return n
}

// appliedFor reports whether a slot change reached the server, and why not.
func appliedFor(name string, r *convergeResult, err error) (bool, i18n.Message) {
	if err != nil {
		return false, i18n.M("agent.problem.error", "error", MessageOf(err))
	}
	if r == nil {
		return false, i18n.M("agent.problem.not_applied")
	}
	if len(r.remaining[name]) > 0 {
		return false, i18n.M("agent.problem.drift", "drift", strings.Join(r.remaining[name], ", "))
	}
	if slices.Contains(r.remaining[""], DriftInterfaceDown) {
		return false, i18n.M("agent.problem.interface_down")
	}
	return true, i18n.Message{}
}

func foreignHasKey(s *snapshot, pub string) bool {
	for _, i := range s.conf.Peers() {
		if s.conf.Sections[i].PublicKey() == pub {
			return true
		}
	}
	if s.dump != nil && s.dump.Peers[pub] != nil {
		return true
	}
	if s.table != nil && tableHas(s.table, pub) {
		return true
	}
	return false
}

// DeleteResult is the outcome of a deletion.
type DeleteResult struct {
	Result  string
	Applied bool
	Problem i18n.Message
}

// Delete deletes an own slot. Idempotent.
func (a *Agent) Delete(ctx context.Context, actor Actor, slot client.Slot) (*DeleteResult, error) {
	res, err := a.del(ctx, slot, "deleted")
	a.audit("delete", actor, slot, res, err)
	return res, err
}

func (a *Agent) del(ctx context.Context, slot client.Slot, reason string) (*DeleteResult, error) {
	if !slot.Valid() {
		return nil, errf(client.CodeInvalidSlot, i18n.M("agent.invalid_slot"))
	}
	if a.ReadOnly() {
		return nil, errf(client.CodeReadOnly, i18n.M("agent.read_only"))
	}
	unlock, err := a.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	name := slot.String()
	sl := st.Slots[name]
	if sl == nil {
		return &DeleteResult{Result: client.ResultAbsent, Applied: true}, nil
	}
	st.Retire(state.Retired{PublicKey: sl.PublicKey, Address: sl.Address, Slot: name, Since: a.Now().UTC(), Reason: reason})
	delete(st.Slots, name)
	if err := a.save(st); err != nil {
		return nil, err
	}
	cres, cerr := a.converge(ctx, st, false)
	a.recordDrift(cres, cerr)
	a.logConverge("delete", cres, name)
	out := &DeleteResult{Result: client.ResultDeleted}
	out.Applied, out.Problem = appliedFor(name, cres, cerr)
	if out.Applied && retiredOf(st, sl.PublicKey).PublicKey != "" {
		out.Applied, out.Problem = false, i18n.M("agent.problem.not_removed_yet")
	}
	return out, nil
}

// Renew extends the lease of slots. It does not touch the server — only the
// agent state. allowed reports whether the client may use the slot's cluster.
func (a *Agent) Renew(ctx context.Context, actor Actor, slots []client.Slot, allowed func(client.Slot) bool) (*client.RenewResponse, error) {
	unlock, err := a.lock(ctx)
	if err != nil {
		a.m.OpBy(actor.Identity, "renew", client.CodeBusy)
		return nil, err
	}
	defer unlock()
	st, err := a.load()
	if err != nil {
		a.m.OpBy(actor.Identity, "renew", CodeOf(err))
		return nil, err
	}
	now := a.Now().UTC()
	out := &client.RenewResponse{Results: make([]client.RenewItem, 0, len(slots))}
	changed := 0
	for _, s := range slots {
		item := client.RenewItem{Slot: s}
		sl := st.Slots[s.String()]
		switch {
		case !allowed(s):
			item.Result = client.ResultForbidden
		case sl == nil:
			item.Result = client.ResultNotFound
		default:
			sl.Confirm(now)
			exp := a.expiresAt(sl)
			item.Result, item.ExpiresAt = client.ResultRenewed, &exp
			item.PublicKey, item.Address = sl.PublicKey, netip.PrefixFrom(sl.Address, 32).String()
			changed++
		}
		out.Results = append(out.Results, item)
	}
	if changed > 0 {
		if err := a.save(st); err != nil {
			a.m.OpBy(actor.Identity, "renew", CodeOf(err))
			return nil, err
		}
	}
	if c := a.server.Load(); c != nil {
		out.ServerFingerprint = c.info.Fingerprint
	}
	a.m.OpBy(actor.Identity, "renew", "ok")
	a.log.Info("audit", "op", "renew", "actor", actor.Identity, "remote", actor.Remote, "slots", len(slots), "renewed", changed, "result", "ok")
	return out, nil
}

// expiresAt is when the slot expires: its last confirmation + lease_ttl, or
// the end of the startup grace granted to it since then (state.Slot.GraceUntil,
// see grantStartupGrace) if that is later. It depends only on the state file
// and the config, so `bannin list` (a process of its own) shows the time the
// service removes the slot.
func (a *Agent) expiresAt(sl *state.Slot) time.Time {
	return sl.ExpiresAt(a.conf().Peers.LeaseTTL)
}

// grantStartupGrace gives the slots whose lease ends within
// peers.startup_grace of the service start (or has ended: the agent was not
// running, so the controller could not confirm) a grace until start +
// startup_grace, and writes it to the state. A slot keeps a grace granted
// since its last confirmation: a restart does not grant another one, so a
// slot never outlives the later of confirmation + lease_ttl and the first
// start after that confirmation + startup_grace, however often the service
// restarts. Called by the service only (Run, Expire); the commands never
// grant. Before 1.9.0-rc.6 the grace was counted from the start of each
// process and never written, so every restart extended it, and `bannin list`
// counted it from its own start.
func (a *Agent) grantStartupGrace(st *state.State) bool {
	grace := a.conf().Peers.StartupGrace
	if grace <= 0 {
		return false
	}
	until := a.started.Add(grace).UTC()
	lease := a.conf().Peers.LeaseTTL
	changed := false
	for _, name := range st.SortedSlots() {
		sl := st.Slots[name]
		if sl.GraceUntil != nil || !until.After(sl.ConfirmedAt.Add(lease)) {
			continue
		}
		g := until
		sl.GraceUntil = &g
		changed = true
		a.log.Info("startup grace: slot kept past its lease", "slot", name, "confirmed_at", sl.ConfirmedAt,
			"lease_ttl", lease.String(), "until", g)
	}
	return changed
}

// Expire deletes slots not renewed for longer than lease_ttl. In read-only
// mode it only logs what it would delete.
func (a *Agent) Expire(ctx context.Context) error {
	unlock, err := a.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := a.load()
	if err != nil {
		return err
	}
	if !a.graceDone {
		if a.grantStartupGrace(st) {
			if err := a.save(st); err != nil {
				return err
			}
		}
		a.graceDone = true
	}
	now := a.Now().UTC()
	var expired []string
	for _, name := range st.SortedSlots() {
		sl := st.Slots[name]
		if now.After(a.expiresAt(sl)) {
			expired = append(expired, name)
		}
	}
	if len(expired) == 0 {
		return nil
	}
	for _, name := range expired {
		sl := st.Slots[name]
		if a.ReadOnly() {
			a.log.Warn("lease expired: would delete slot (read-only mode)", "slot", name, "confirmed_at", sl.ConfirmedAt)
			continue
		}
		a.log.Warn("lease expired: deleting slot", "slot", name, "key_id", keyID(sl.PublicKey),
			"address", sl.Address.String(), "confirmed_at", sl.ConfirmedAt, "lease_ttl", a.conf().Peers.LeaseTTL.String())
		st.Retire(state.Retired{PublicKey: sl.PublicKey, Address: sl.Address, Slot: name, Since: now, Reason: "expired"})
		delete(st.Slots, name)
		a.m.Expired()
	}
	if a.ReadOnly() {
		return nil
	}
	if err := a.save(st); err != nil {
		return err
	}
	cres, cerr := a.converge(ctx, st, false)
	a.recordDrift(cres, cerr)
	a.logConverge("expire", cres, expired...)
	return cerr
}

// Report is the outcome of a reconciliation.
type Report struct {
	Drift   map[string][]string // drift found: slot → codes ("" — server-wide)
	Remain  map[string][]string // drift left afterwards
	Actions []i18n.Message      // what was (or, in dry-run, would be) done
	Applied bool
	DryRun  bool
}

// Reconcile reconciles the agent state with the server; dry — only report.
func (a *Agent) Reconcile(ctx context.Context, dry bool) (*Report, error) {
	start := a.Now()
	unlock, err := a.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	st, err := a.load()
	if err != nil {
		return nil, err
	}
	a.m.SetSlots(len(st.Slots))
	dry = dry || a.ReadOnly()
	res, err := a.converge(ctx, st, dry)
	now := a.Now()
	a.lastReconcile.Store(&now)
	a.m.Reconciled(err == nil, now.Sub(start))
	if !dry || a.ReadOnly() {
		a.recordDrift(res, err)
	}
	rep := &Report{DryRun: dry}
	if res != nil {
		rep.Drift, rep.Remain, rep.Actions, rep.Applied = res.found, res.remaining, res.actions, res.applied
		for slot, codes := range res.found {
			for _, c := range codes {
				a.m.DriftFound(c)
				if !dry {
					a.log.Warn("drift", "slot", slot, "kind", c)
				}
			}
		}
		for _, act := range res.actions {
			if dry {
				a.log.Info("reconcile (dry run): would do", "action", act.String())
			} else {
				a.log.Info("reconcile: done", "action", act.String())
			}
		}
	}
	if err != nil {
		msg := err.Error()
		a.lastError.Store(&msg)
		a.log.Error("reconcile failed", "error", err.Error())
		return rep, err
	}
	empty := ""
	a.lastError.Store(&empty)
	a.lastSuccess.Store(&now)
	return rep, nil
}

// logConverge logs what a converge outside the periodic reconciliation
// changed on the server, with the records of that reconciliation plus op
// (put, delete, expire): "reconcile: done" per action carried out, "drift"
// per slot found different. The slots op itself has just changed differ from
// the server by design: they are no drift. A converge that changes nothing
// logs nothing.
func (a *Agent) logConverge(op string, r *convergeResult, changed ...string) {
	if r == nil || len(r.done) == 0 {
		return
	}
	for _, slot := range sortedKeys(r.found) {
		if slices.Contains(changed, slot) {
			continue
		}
		for _, c := range r.found[slot] {
			a.log.Warn("drift", "slot", slot, "kind", c, "op", op)
		}
	}
	for _, act := range r.done {
		a.log.Info("reconcile: done", "action", act.String(), "op", op)
	}
}

func (a *Agent) recordDrift(r *convergeResult, err error) {
	if r == nil {
		a.applied.Store(false)
		return
	}
	a.applied.Store(err == nil && r.applied)
	d := r.remaining
	if err != nil && d == nil {
		d = r.found
	}
	if d == nil {
		d = map[string][]string{}
	}
	a.drift.Store(&d)
	a.m.SetDrift(d)
}

// allocate assigns an address to a new slot (or to a slot whose address is taken).
//
// after_last (default) — "highest used + 1", like the Amnezia app ("last in
// the file + 1"), and the section is placed so that the highest address stays
// last in the file (amnezia.InsertPeer): the app will not give a person an
// address already in use. Holes left by deleted clients are not reused while
// there is an address above the highest used one; when there is none, the
// lowest free address is taken (a section with a lower address goes before
// the last [Peer], so the highest address still stays last in the file).
// lowest_free — the lowest free address (holes are reused; safe only if
// people do not create clients with the app on this server).
func (a *Agent) allocate(st *state.State, s *snapshot, forSlot string) (netip.Addr, error) {
	subnet := s.info.Subnet
	used := map[netip.Addr]bool{subnet.Addr(): true, s.info.Address.Addr(): true, broadcast(subnet): true}
	for _, x := range a.conf().ExcludedAddrs() {
		used[x] = true
	}
	var peerAddrs []netip.Addr
	mark := func(p netip.Prefix) {
		if p.Bits() < subnet.Bits() || !subnet.Overlaps(p) {
			return
		}
		for ad := p.Masked().Addr(); p.Contains(ad); ad = ad.Next() {
			used[ad] = true
			peerAddrs = append(peerAddrs, ad)
		}
	}
	for _, i := range s.conf.Peers() {
		pfx, _ := s.conf.Sections[i].AllowedIPs()
		for _, p := range pfx {
			mark(p)
		}
	}
	if s.dump != nil {
		for _, lp := range s.dump.Peers {
			for _, p := range lp.AllowedIPs {
				mark(p)
			}
		}
	}
	for name, sl := range st.Slots {
		if name != forSlot {
			mark(netip.PrefixFrom(sl.Address, 32))
		}
	}
	for _, r := range st.Retired {
		mark(netip.PrefixFrom(r.Address, 32))
	}
	first := subnet.Addr().Next().Next() // like the Amnezia app: the first client gets .2
	start := first
	if a.conf().Peers.Allocation == "after_last" && len(peerAddrs) > 0 {
		sort.Slice(peerAddrs, func(i, j int) bool { return peerAddrs[i].Less(peerAddrs[j]) })
		if m := peerAddrs[len(peerAddrs)-1].Next(); first.Less(m) {
			start = m
		}
	}
	bc := broadcast(subnet)
	for ad := start; subnet.Contains(ad) && ad != bc; ad = ad.Next() {
		if !used[ad] {
			return ad, nil
		}
	}
	// Nothing above the highest used address: wrap around instead of
	// refusing with a pool that still has holes.
	for ad := first; ad.Less(start) && subnet.Contains(ad) && ad != bc; ad = ad.Next() {
		if !used[ad] {
			return ad, nil
		}
	}
	return netip.Addr{}, errf(client.CodeAddressExhausted, i18n.M("agent.address_exhausted", "subnet", subnet, "rule", a.conf().Peers.Allocation))
}

func broadcast(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().As4()
	for i := range b {
		bits := min(max(p.Bits()-8*i, 0), 8)
		b[i] |= ^byte(0) >> bits
	}
	return netip.AddrFrom4(b)
}

// backup saves a copy of a server file before writing it (in the state
// directory, 0600; the last state.backups copies are kept). The interface
// config contains the server private key, hence access for the service user only.
func (a *Agent) backup(kind string, data []byte) {
	if a.conf().State.Backups == 0 {
		return
	}
	dir := filepath.Join(a.store.Dir, "backups")
	name := fmt.Sprintf("%s.%s.bak", kind, a.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := state.WriteFileAtomic(filepath.Join(dir, name), data, 0o600); err != nil {
		a.log.Warn("failed to save a backup of a server file", "kind", kind, "error", err.Error())
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var mine []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), kind+".") && strings.HasSuffix(e.Name(), ".bak") {
			mine = append(mine, e.Name())
		}
	}
	sort.Strings(mine)
	for len(mine) > a.conf().State.Backups {
		_ = os.Remove(filepath.Join(dir, mine[0]))
		mine = mine[1:]
	}
}

func (a *Agent) audit(op string, actor Actor, slot client.Slot, res any, err error) {
	code := "ok"
	if err != nil {
		code = CodeOf(err)
	}
	a.m.OpBy(actor.Identity, op, code)
	attrs := []any{"op", op, "actor", actor.Identity, "remote", actor.Remote, "slot", slot.String()}
	switch r := res.(type) {
	case *PutResult:
		if r != nil {
			attrs = append(attrs, "result", r.Result, "address", r.Peer.Address, "key_id", keyID(r.Peer.PublicKey), "applied", r.Applied)
			if !r.Problem.IsZero() {
				attrs = append(attrs, "problem", r.Problem.String())
			}
		}
	case *DeleteResult:
		if r != nil {
			attrs = append(attrs, "result", r.Result, "applied", r.Applied)
			if !r.Problem.IsZero() {
				attrs = append(attrs, "problem", r.Problem.String())
			}
		}
	}
	if err != nil {
		attrs = append(attrs, "result", "error", "code", code, "error", err.Error())
		if repeatedRefusal(code) {
			// A controller asks again every few seconds while a person fixes
			// it here: once a minute per client, slot and code (lograte).
			ok, skipped := a.repeats.Allow(op + "|" + actor.Identity + "|" + slot.String() + "|" + code)
			if !ok {
				return
			}
			if skipped > 0 {
				attrs = append(attrs, "repeated", skipped)
			}
		}
		a.log.Warn("audit", attrs...)
		return
	}
	a.log.Info("audit", attrs...)
}

// repeatedRefusal reports whether an error code is a refusal a person fixes
// on this server (its audit records are rate-limited).
func repeatedRefusal(code string) bool {
	switch code {
	case client.CodeSlotLimit, client.CodeReadOnly, client.CodeAddressExhausted, client.CodeForbiddenCluster:
		return true
	}
	return false
}
