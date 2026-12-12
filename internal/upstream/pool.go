package upstream

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Pool is the set of upstreams.
type Pool struct {
	backend Backend
	log     *slog.Logger

	applyMu   sync.Mutex // Apply, Retry, Close: one at a time
	rebuildMu sync.Mutex // rebuilds of the healthy list: one at a time, so a stale one is never stored
	mu        sync.RWMutex
	ups       map[string]*Upstream
	order     []*Upstream
	settings  atomic.Pointer[Settings]
	healthy   atomic.Pointer[[]*Upstream] // immutable slice, in configuration order
	rr        atomic.Uint64
	retries   atomic.Uint64
	onChange  func()      // after the healthy set changes (for readiness)
	onEvent   func(Event) // upstream health change (for notifications)
	onInfo    func(Info)  // server or exit address change (informational)
	res       Resolver    // server names; nil: net.DefaultResolver
	families  familyCache
	usable    func(netip.Addr) bool // whether the pod has a route for the address family; nil: check with a socket
	// clock times connections for their statistics (connstats); nil:
	// time.Now. Tests set it before the first connection.
	clock func() time.Time
}

// SetClock sets the clock that times connections for their statistics
// (tests; before the first connection).
func (p *Pool) SetClock(f func() time.Time) { p.clock = f }

func (p *Pool) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

// SetAddrUsable sets the "does the pod have this address family" check (tests).
func (p *Pool) SetAddrUsable(f func(netip.Addr) bool) { p.usable = f }

func (p *Pool) addrUsable(a netip.Addr) bool {
	if p.usable != nil {
		return p.usable(a)
	}
	return p.families.usable(a)
}

// SetResolver sets the resolver for server names (before Apply). nil: the system one.
func (p *Pool) SetResolver(r Resolver) { p.res = r }

func (p *Pool) resolver() Resolver {
	if p.res == nil {
		return net.DefaultResolver
	}
	return p.res
}

// SetOnInfo sets the handler of informational events (server or exit address
// change). It is called from tunnel maintenance goroutines: do not block.
func (p *Pool) SetOnInfo(f func(Info)) { p.onInfo = f }

func (p *Pool) emitInfo(i Info) {
	if p.onInfo != nil {
		p.onInfo(i)
	}
}

// Event is a change of an upstream's health.
type Event struct {
	Upstream string
	Healthy  bool
	Removed  bool // the upstream was removed from the configuration
	At       time.Time
	Error    string // last probe error, in English (for "unhealthy")
	// ErrorMsg is Error as a localizable message (zero when Error is empty):
	// notifications render it in their own language.
	ErrorMsg i18n.Message
}

// SetOnEvent sets the handler of upstream health changes. It is called from
// probe goroutines: the handler must not block.
func (p *Pool) SetOnEvent(f func(Event)) { p.onEvent = f }

func (p *Pool) emit(e Event) {
	if p.onEvent != nil {
		p.onEvent(e)
	}
}

// NewPool returns an empty pool.
func NewPool(b Backend, log *slog.Logger) *Pool {
	p := &Pool{backend: b, log: log, ups: map[string]*Upstream{}}
	empty := []*Upstream{}
	p.healthy.Store(&empty)
	p.settings.Store(&Settings{Policy: config.PolicyRoundRobin})
	return p
}

// Settings returns the current settings.
func (p *Pool) Settings() Settings { return *p.settings.Load() }

// Apply brings the pool to the desired set. Upstreams the change does not
// affect are left alone. It returns the errors of rejected key files.
func (p *Pool) Apply(ctx context.Context, desired []Desired, s Settings) error {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()
	prev := p.settings.Load()
	p.settings.Store(&s)
	// Exit detection was enabled or changed on the fly: the tunnel maintenance
	// goroutine arms its timer only after a detection, so it has to be woken
	// up, otherwise the new rule would take effect only after a tunnel restart.
	defer func() {
		if s.Exit != prev.Exit && s.Exit.Enabled {
			for _, u := range p.list() {
				kickChan(u.kickExit)
			}
		}
	}()

	want := make(map[string]bool, len(desired))
	for _, d := range desired {
		want[d.Name] = true
	}
	p.mu.Lock()
	var removed []*Upstream
	for name, u := range p.ups {
		if !want[name] {
			removed = append(removed, u)
			delete(p.ups, name)
		}
	}
	order := make([]*Upstream, 0, len(desired))
	for _, d := range desired {
		u, ok := p.ups[d.Name]
		if !ok {
			u = newUpstream(p, d.Name)
			p.ups[d.Name] = u
		}
		order = append(order, u)
	}
	p.order = order
	p.mu.Unlock()

	for _, u := range removed {
		u.log.Info("upstream removed from configuration")
		u.stopTunnel(i18n.Message{})
		p.emit(Event{Upstream: u.name, Removed: true, At: time.Now()})
	}
	p.rebuild()

	// Upstreams are independent: starting them (and resolving server names,
	// up to 5 s on a DNS failure) runs in parallel, a slow one does not delay
	// the others. The exception is restarting running tunnels (new key, DNS,
	// MTU): they restart one at a time, see restartInTurn.
	errs := make([]error, len(desired))
	var restarts []int
	var wg sync.WaitGroup
	for i, d := range desired {
		if order[i].needsRestart(d, s) {
			restarts = append(restarts, i)
			continue
		}
		wg.Go(func() { errs[i] = order[i].update(ctx, d, s) })
	}
	wg.Wait()
	p.restartInTurn(ctx, desired, order, restarts, s, errs)
	return errors.Join(errs...)
}

// restartInTurn restarts running tunnels one at a time: unhealthy ones first
// (restarting them takes nothing away), then healthy ones; before stopping the
// next healthy one it waits until the one restarted before it is healthy (at
// most restartWait). This way a DNS/MTU change, or rolling out all keys with a
// single secret update, never leaves the instance without healthy tunnels.
func (p *Pool) restartInTurn(ctx context.Context, desired []Desired, order []*Upstream, idx []int, s Settings, errs []error) {
	if len(idx) == 0 {
		return
	}
	slices.SortStableFunc(idx, func(a, b int) int {
		return cmp.Compare(b2i(order[a].healthy.Load()), b2i(order[b].healthy.Load()))
	})
	if len(idx) > 1 {
		p.log.Info("restarting tunnels one at a time", "tunnels", len(idx))
	}
	var prev *Upstream
	for _, i := range idx {
		u := order[i]
		if prev != nil && u.healthy.Load() && ctx.Err() == nil {
			if !prev.waitHealthy(ctx, restartWait(s)) {
				p.log.Warn("restarted tunnel did not become healthy in time, continuing restarts",
					"upstream", prev.name, "waited", restartWait(s).String(), "next", u.name)
			}
		}
		errs[i] = u.update(ctx, desired[i], s)
		prev = u
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// restartWait is how long to wait for a restarted tunnel to become healthy
// before the next one: start, handshake and rise probes, with a margin; from
// 10 s to a minute.
func restartWait(s Settings) time.Duration {
	d := time.Duration(max(s.Rise, 1))*(s.Interval+s.Timeout) + s.Timeout + 5*time.Second
	return min(max(d, 10*time.Second), time.Minute)
}

// Stop stops probes and maintenance of all tunnels without closing the tunnels
// themselves. For process shutdown: the proxy has already drained the
// connections, and closing devices at the last moment gives clients nothing
// and only adds risk (the process exit closes the tunnels).
func (p *Pool) Stop() {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()
	var wg sync.WaitGroup
	for _, u := range p.list() {
		wg.Go(u.stopProbes)
	}
	wg.Wait()
}

// Retry retries starting the tunnels that failed to start (the retry delay
// grows from 5 s to a minute).
func (p *Pool) Retry(ctx context.Context) {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()
	s := p.Settings()
	var wg sync.WaitGroup
	for _, u := range p.list() {
		wg.Go(func() { _ = u.tryStart(ctx, s) })
	}
	wg.Wait()
}

// Close closes all tunnels.
func (p *Pool) Close() {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()
	var wg sync.WaitGroup
	for _, u := range p.list() {
		wg.Go(func() { u.stopTunnel(i18n.Message{}) })
	}
	wg.Wait()
}

func (p *Pool) list() []*Upstream {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]*Upstream(nil), p.order...)
}

// SetOnChange sets the callback for changes of the healthy set.
func (p *Pool) SetOnChange(f func()) { p.onChange = f }

func (p *Pool) rebuild() {
	p.rebuildMu.Lock()
	defer p.rebuildMu.Unlock()
	p.mu.RLock()
	h := make([]*Upstream, 0, len(p.order))
	for _, u := range p.order {
		if u.healthy.Load() {
			h = append(h, u)
		}
	}
	p.mu.RUnlock()
	p.healthy.Store(&h)
	if p.onChange != nil {
		p.onChange()
	}
}

// HealthyCount is how many upstreams are healthy now.
func (p *Pool) HealthyCount() int { return len(*p.healthy.Load()) }

// pick chooses a healthy upstream by the policy; except is the one already tried.
func (p *Pool) pick(policy string, except *Upstream) *Upstream {
	all := *p.healthy.Load()
	cand := all
	if except != nil {
		cand = make([]*Upstream, 0, len(all))
		for _, u := range all {
			if u != except {
				cand = append(cand, u)
			}
		}
	}
	if len(cand) == 0 {
		return nil
	}
	if policy == config.PolicyLeastLatency {
		best := cand[0]
		bl := best.latencyValue()
		for _, u := range cand[1:] {
			if l := u.latencyValue(); l > 0 && (bl == 0 || l < bl) {
				best, bl = u, l
			}
		}
		return best
	}
	n := p.rr.Add(1)
	return cand[n%uint64(len(cand))]
}

// Dial connects to host:port through one of the healthy tunnels. If the chosen
// one fails, there is one more attempt through another healthy tunnel. The
// returned connection knows its upstream (UpstreamOf).
//
// Errors only go to the log and to classification (errors.Is with the
// sentinels), never to people as such: they are plain English errors.
func (p *Pool) Dial(ctx context.Context, host string, port uint16) (net.Conn, error) {
	s := p.Settings()
	if strings.Contains(host, "%") {
		return nil, fmt.Errorf("%w: %q (IPv6 zone or \"%%\" in the name)", ErrBadDestination, host)
	}
	if a, err := netip.ParseAddr(host); err == nil && !s.Destinations.Allowed(a) {
		return nil, fmt.Errorf("%w: %s", ErrForbidden, a)
	}
	first := p.pick(s.Policy, nil)
	if first == nil {
		return nil, ErrNoUpstream
	}
	c, err := first.dial(ctx, host, port, s)
	if err == nil {
		return c, nil
	}
	// A forbidden destination and a destination failure (the name does not
	// exist, RST) are not the tunnel's fault: another tunnel would answer the
	// same, and a probe does not help here.
	if errors.Is(err, ErrForbidden) || IsDestinationError(err) || ctx.Err() != nil {
		return nil, err
	}
	first.requestProbe()
	second := p.pick(s.Policy, first)
	if second == nil {
		return nil, fmt.Errorf("via %s: %w", first.name, err)
	}
	p.retries.Add(1)
	p.log.Debug("dial failed, retrying through another tunnel",
		"host", host, "port", port, "failed", first.name, "retry", second.name, "error", err)
	c, err2 := second.dial(ctx, host, port, s)
	if err2 != nil {
		second.requestProbe()
		return nil, fmt.Errorf("via %s: %v; via %s: %w", first.name, err, second.name, err2)
	}
	return c, nil
}

// Retries is how many times a connection was retried through another tunnel.
func (p *Pool) Retries() uint64 { return p.retries.Load() }

// StatusIn is the state of all upstreams in configuration order, with
// human-readable texts (problem, last_error, server.resolve_error,
// exit.error) rendered in language l and accompanied by their codes and
// parameters (X_code, X_params) for readers that render them in another
// language.
func (p *Pool) StatusIn(l i18n.Lang) []Status {
	ups := p.list()
	out := make([]Status, 0, len(ups))
	for _, u := range ups {
		out = append(out, u.StatusIn(l))
	}
	return out
}

// Status is StatusIn in English.
func (p *Pool) Status() []Status { return p.StatusIn(i18n.Default) }
