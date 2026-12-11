package upstream

// The tunnel server address: a name or an address from the key file or from
// upstreams[].endpoint, name resolution with the system resolver (cluster
// DNS, not through the tunnel) and changing the peer address on the fly.
//
// Lifecycle:
//   - when the tunnel starts, the name is resolved; if it does not resolve,
//     the last known address of the same server is used, and if there is
//     none, the tunnel does not start (state unavailable, a clear reason, a
//     retry with a 5 s … 1 min backoff like any failed start);
//   - for a running tunnel the name is re-resolved every
//     tunnels.endpoint_resolve_interval and out of turn when the tunnel
//     becomes unhealthy (every 30 s while it stays unhealthy), and after the
//     address changes in the configuration;
//   - the address changed: the peer address is changed through UAPI
//     (endpoint= for an existing peer) without recreating the tunnel; it goes
//     to the log and, if it is a server address change rather than cycling
//     through addresses, to notifications (ℹ️);
//   - the name temporarily does not resolve: the tunnel keeps working with the
//     last known address, the error is visible in /status
//     (server.resolve_error, last_error_kind resolve) and in a metric; retry
//     every 30 s.
//
// Several addresses for a name: IPv4 first, then IPv6, ascending within a
// family (the resolver's order is not stable). If the current address is in
// the answer, it is kept (no jumps with round-robin DNS); if it disappeared,
// the first one is taken. While the tunnel is unhealthy and the handshake is
// stale (older than handshakeStaleAfter, or there was none), every
// re-resolution takes the next address in turn; a fresh handshake means the
// server answers at the current address and the address is not the problem.
// Addresses of a family the pod does not have (no IPv6 route: do not take
// AAAA) are skipped when choosing, if there are others.

import (
	"cmp"
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Source of the server address.
const (
	EndpointFromConfig = "config"   // upstreams[].endpoint
	EndpointFromKey    = "key_file" // Endpoint in the key file
	// EndpointFromManaged: the address from the agent's parameters (a managed key).
	EndpointFromManaged = "managed"
)

// Reasons for a server address change.
const (
	EndpointChangeDNS      = "dns"      // the name now resolves to another address
	EndpointChangeConfig   = "config"   // the server address changed in the configuration or in the key file
	EndpointChangeFailover = "failover" // the tunnel is unhealthy: the next address of the same name
)

const resolveTimeout = 5 * time.Second

// resolveRetry is the resolution retry after a failure and while the tunnel is
// unhealthy (a variable for tests).
var resolveRetry = 30 * time.Second

// handshakeStaleAfter: a handshake older than this is stale: WireGuard renews
// it at least every 2 min under traffic (REKEY_AFTER_TIME), a session lives up
// to 3 min (REJECT_AFTER_TIME). A variable for tests.
var handshakeStaleAfter = 3 * time.Minute

func handshakeStale(t Tunnel) bool {
	hs := t.Stats().LastHandshake
	return hs.IsZero() || time.Since(hs) > handshakeStaleAfter
}

// usableAddrs returns the addresses of the families the pod has; if there are
// none, all of them (let the start decide).
func (p *Pool) usableAddrs(addrs []netip.Addr) []netip.Addr {
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if p.addrUsable(a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return addrs
	}
	return out
}

// familyCache remembers whether the pod has a route for an address family
// (checked by "connecting" a UDP socket: no packets are sent, the kernel only
// picks a route). A result is kept for a minute.
type familyCache struct {
	mu sync.Mutex
	at [2]time.Time
	ok [2]bool
}

func (f *familyCache) usable(a netip.Addr) bool {
	i := 0
	if a.Is6() {
		i = 1
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if time.Since(f.at[i]) < time.Minute {
		return f.ok[i]
	}
	c, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(a, 9)))
	if err == nil {
		_ = c.Close()
	}
	f.at[i], f.ok[i] = time.Now(), err == nil
	return f.ok[i]
}

// endpointSpec is where the server is: a name or an address, and a port.
type endpointSpec struct {
	host   string
	port   uint16
	source string
}

func (e endpointSpec) valid() bool { return e.host != "" && e.port != 0 }

func (e endpointSpec) isName() bool {
	_, err := netip.ParseAddr(e.host)
	return err != nil
}

func (e endpointSpec) sameServer(o endpointSpec) bool { return e.host == o.host && e.port == o.port }

func (e endpointSpec) String() string {
	return net.JoinHostPort(e.host, strconv.Itoa(int(e.port)))
}

// effectiveEndpoint is the server address: upstreams[].endpoint if set (with
// the port from the key file if it has none), otherwise the Endpoint of the
// key file.
func effectiveEndpoint(override, fromKey string) (endpointSpec, error) {
	var key endpointSpec
	if fromKey != "" {
		h, p, err := config.ParseEndpoint(fromKey)
		if err != nil {
			return endpointSpec{}, i18n.Wrap(err, "upstream.endpoint.key_file")
		}
		key = endpointSpec{host: h, port: p, source: EndpointFromKey}
	}
	if override == "" {
		if !key.valid() {
			return endpointSpec{}, i18n.Errorf("upstream.endpoint.key_no_port")
		}
		return key, nil
	}
	h, p, err := config.ParseEndpoint(override)
	if err != nil {
		return endpointSpec{}, i18n.Wrap(err, "upstream.endpoint.override")
	}
	if p == 0 {
		if key.port == 0 {
			return endpointSpec{}, i18n.Errorf("upstream.endpoint.no_port")
		}
		p = key.port
	}
	return endpointSpec{host: h, port: p, source: EndpointFromConfig}, nil
}

// orderAddrs returns the addresses without duplicates: IPv4 first, then IPv6, ascending.
func orderAddrs(in []netip.Addr) []netip.Addr {
	out := make([]netip.Addr, 0, len(in))
	for _, a := range in {
		a = a.Unmap().WithZone("")
		if !a.IsValid() || a.IsUnspecified() || slices.Contains(out, a) {
			continue
		}
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b netip.Addr) int {
		return cmp.Or(cmp.Compare(a.BitLen(), b.BitLen()), a.Compare(b))
	})
	return out
}

// chooseAddr picks an address from the answer: the current one if it is there
// (with rotate, the one after it in turn), otherwise the first one.
func chooseAddr(addrs []netip.Addr, cur netip.Addr, rotate bool) netip.Addr {
	i := slices.Index(addrs, cur)
	switch {
	case i < 0:
		return addrs[0]
	case rotate:
		return addrs[(i+1)%len(addrs)]
	default:
		return cur
	}
}

// lookupEndpoint resolves the server name with the system resolver. An address
// is returned as is, without asking DNS.
func (u *Upstream) lookupEndpoint(ctx context.Context, spec endpointSpec) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(spec.host); err == nil {
		return []netip.Addr{a.Unmap()}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	ips, err := u.pool.resolver().LookupNetIP(ctx, "ip", strings.TrimSuffix(spec.host, ".")+".")
	if err != nil {
		var de *net.DNSError
		if errors.As(err, &de) {
			switch {
			case de.IsNotFound:
				return nil, i18n.Errorf("upstream.resolve.not_found", "host", spec.host)
			case de.IsTimeout:
				return nil, i18n.Errorf("upstream.resolve.timeout", "host", spec.host)
			}
		}
		if ctx.Err() != nil {
			return nil, i18n.Errorf("upstream.resolve.timeout_after", "host", spec.host, "timeout", i18n.Compact(resolveTimeout))
		}
		return nil, i18n.Wrap(err, "upstream.resolve.failed", "host", spec.host)
	}
	addrs := orderAddrs(ips)
	if len(addrs) == 0 {
		return nil, i18n.Errorf("upstream.resolve.no_addresses", "host", spec.host)
	}
	return addrs, nil
}

// Info is an informational upstream event (for ℹ️ notifications and the log).
type Info struct {
	Kind     string // InfoEndpointChanged or InfoExitChanged
	Upstream string
	Host     string // server name (server address change)
	From, To string // previous and new address
	Reason   string // for a server address change: dns or config
	Country  string // for an exit address change: the country of the new one
	At       time.Time
}

// Kinds of informational events.
const (
	InfoEndpointChanged = "endpoint_changed" // the tunnel server address changed
	InfoExitChanged     = "exit_changed"     // the exit address to the internet changed
)

// noteResolveLocked accounts for a resolution outcome (under u.mu). It returns
// the previous error in English (for the log: "resolves again"; "" if none).
func (u *Upstream) noteResolveLocked(addrs []netip.Addr, err error, now time.Time) (prevErr string) {
	if u.epErr != nil {
		prevErr = u.epErr.Error()
	}
	u.epAttemptAt = now
	if err != nil {
		u.resolvesFail.Add(1)
		u.epErr, u.epErrAt = err, now
		u.setErrLocked(ErrKindResolve, i18n.M("upstream.last_error.resolve", "error", err), now)
		return prevErr
	}
	u.resolvesOK.Add(1)
	u.epAddrs, u.epResolvedAt = addrs, now
	u.epErr = nil
	return prevErr
}

// applyEndpointSpec recomputes the server address from the override and the
// key file. If it changed for a running tunnel, it asks for an extra
// resolution (the tunnel maintenance goroutine changes the peer address).
func (u *Upstream) applyEndpointSpec() {
	u.mu.Lock()
	spec, err := effectiveEndpoint(u.override, u.keyEndpoint)
	if err != nil || spec == u.ep {
		u.mu.Unlock()
		return
	}
	old := u.ep
	u.ep = spec
	if old.host != spec.host {
		// Another server: the previous addresses are not "last known" for it.
		u.epAddrs, u.epErr = nil, nil
	}
	running := u.tunnel != nil
	if !running {
		// The tunnel is not up (for example, the previous name did not
		// resolve): the new address is tried on the next retry, without
		// waiting out the backoff.
		u.nextStart, u.backoff = time.Time{}, 0
	}
	u.mu.Unlock()
	if old.valid() && !old.sameServer(spec) {
		u.log.Info("server address changed in configuration", "from", old.String(), "to", spec.String(), "source", spec.source)
	}
	if running {
		kickChan(u.kickResolve)
	}
}

// startEndpoint is the server address for a tunnel start: the name is
// resolved again; on a DNS failure, the last known address of the same
// server; without one, an error.
func (u *Upstream) startEndpoint(ctx context.Context) (netip.AddrPort, error) {
	u.mu.Lock()
	spec := u.ep
	u.mu.Unlock()
	if !spec.valid() {
		return netip.AddrPort{}, i18n.Errorf("upstream.endpoint.not_set")
	}
	addrs, err := u.lookupEndpoint(ctx, spec)
	now := time.Now()

	u.mu.Lock()
	if u.ep != spec {
		u.mu.Unlock()
		return netip.AddrPort{}, i18n.Errorf("upstream.endpoint.changed_during_resolve")
	}
	prevErr := u.noteResolveLocked(addrs, err, now)
	if err != nil {
		cur := u.epCur
		known := cur.IsValid() && len(u.epAddrs) > 0 && u.epCurSpec.sameServer(spec)
		u.mu.Unlock()
		if known {
			u.log.Warn("server name did not resolve, starting the tunnel with the last known address",
				"server", spec.String(), "address", cur.String(), "error", err)
			return cur, nil
		}
		return netip.AddrPort{}, err
	}
	next := netip.AddrPortFrom(chooseAddr(u.pool.usableAddrs(addrs), u.epCur.Addr(), false), spec.port)
	var ev *Info
	if u.epCur.IsValid() && next != u.epCur {
		ev = u.recordEndpointChangeLocked(spec, next, now, changeReason(u.epCurSpec, spec, false))
	}
	u.epCur, u.epCurSpec = next, spec
	u.mu.Unlock()
	if prevErr != "" {
		u.log.Info("server name resolves again", "server", spec.String(), "address", next.String())
	}
	u.publishEndpointChange(ev)
	return next, nil
}

func changeReason(applied, spec endpointSpec, rotate bool) string {
	switch {
	case applied.valid() && !applied.sameServer(spec):
		return EndpointChangeConfig
	case rotate:
		return EndpointChangeFailover
	default:
		return EndpointChangeDNS
	}
}

// recordEndpointChangeLocked records an address change (under u.mu) and
// prepares the event; publishEndpointChange publishes it without the lock.
func (u *Upstream) recordEndpointChangeLocked(spec endpointSpec, next netip.AddrPort, now time.Time, reason string) *Info {
	ev := &Info{Kind: InfoEndpointChanged, Upstream: u.name, Host: spec.host, From: u.epCur.String(), To: next.String(), Reason: reason, At: now}
	u.epPrev, u.epChangedAt = u.epCur, now
	u.epChanges++
	return ev
}

func (u *Upstream) publishEndpointChange(ev *Info) {
	if ev == nil {
		return
	}
	u.log.Info("server address changed", "server", ev.Host, "from", ev.From, "to", ev.To, "reason", ev.Reason)
	if ev.Reason != EndpointChangeFailover {
		u.pool.emitInfo(*ev)
	}
}

// refreshEndpoint re-resolves the name for a running tunnel (the tunnel
// maintenance goroutine is the only one that changes the peer address). It
// returns false if the name did not resolve (retry sooner than usual).
func (u *Upstream) refreshEndpoint(ctx context.Context, t Tunnel, gen uint64) bool {
	u.mu.Lock()
	spec := u.ep
	rotate := u.health.known && !u.health.healthy
	u.mu.Unlock()
	if !spec.valid() {
		return true
	}
	// Cycling through addresses only makes sense if the server really does not
	// answer at the current address: a fresh handshake means it works.
	rotate = rotate && handshakeStale(t)
	addrs, err := u.lookupEndpoint(ctx, spec)
	if ctx.Err() != nil {
		return true
	}
	now := time.Now()

	u.mu.Lock()
	if gen != u.gen || u.ep != spec {
		u.mu.Unlock()
		return true
	}
	prevErr := u.noteResolveLocked(addrs, err, now)
	if err != nil {
		cur := u.epCur
		u.mu.Unlock()
		if err.Error() != prevErr {
			u.log.Warn("server name did not resolve, the tunnel keeps the last known address",
				"server", spec.String(), "address", cur.String(), "error", err)
		} else {
			u.log.Debug("server name still does not resolve", "server", spec.String(), "error", err)
		}
		return false
	}
	next := netip.AddrPortFrom(chooseAddr(u.pool.usableAddrs(addrs), u.epCur.Addr(), rotate), spec.port)
	if next == u.epCur {
		u.mu.Unlock()
		if prevErr != "" {
			u.log.Info("server name resolves again", "server", spec.String(), "address", next.String())
		}
		return true
	}
	reason := changeReason(u.epCurSpec, spec, rotate && slices.Contains(addrs, u.epCur.Addr()))
	u.mu.Unlock()

	if err := t.SetEndpoint(next); err != nil {
		u.log.Error("server address not applied to the tunnel", "server", spec.String(), "to", next.String(), "error", err)
		u.mu.Lock()
		u.setErrLocked(ErrKindConfig, i18n.M("upstream.last_error.set_endpoint", "error", err), now)
		u.mu.Unlock()
		return true
	}
	u.mu.Lock()
	if gen != u.gen {
		u.mu.Unlock()
		return true
	}
	ev := u.recordEndpointChangeLocked(spec, next, now, reason)
	u.epCur, u.epCurSpec = next, spec
	u.mu.Unlock()
	u.publishEndpointChange(ev)
	// A new address: probe the tunnel and detect the exit again.
	u.requestProbe()
	kickChan(u.kickExit)
	return true
}

// resolveDelay is when to resolve the name next time; 0: not by timer (only on
// request: unhealthiness, configuration change).
func (u *Upstream) resolveDelay(ok bool) time.Duration {
	u.mu.Lock()
	spec, unhealthy := u.ep, u.health.known && !u.health.healthy
	u.mu.Unlock()
	if !spec.isName() {
		return 0 // an address: nothing to resolve
	}
	base := u.pool.Settings().ResolveInterval
	if !ok || unhealthy {
		if base == 0 || base > resolveRetry {
			return resolveRetry
		}
	}
	return base
}

func kickChan(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// ServerStatus is the tunnel server address in /status.
type ServerStatus struct {
	Host   string `json:"host"`    // name or address, as configured
	Port   uint16 `json:"port"`    // server UDP port
	Source string `json:"source"`  // config (upstreams[].endpoint), key_file or managed
	IsName bool   `json:"is_name"` // host is a name (resolved by the service)
	// Address is the address:port the tunnel works with (or will start with).
	Address string `json:"address,omitempty"`
	// Addresses are all addresses from the last successful resolution (in choice order).
	Addresses     []string   `json:"addresses"`
	ResolvedAt    *time.Time `json:"resolved_at,omitempty"`             // last successful resolution
	LastAttemptAt *time.Time `json:"last_resolve_attempt_at,omitempty"` // last attempt
	// ResolveError is the error of the last attempt ("" if it succeeded), in
	// the language asked for; ResolveErrorCode/Params: its code and parameters.
	ResolveError       string         `json:"resolve_error,omitempty"`
	ResolveErrorCode   string         `json:"resolve_error_code,omitempty"`
	ResolveErrorParams map[string]any `json:"resolve_error_params,omitempty"`
	ResolveErrorAt     *time.Time     `json:"resolve_error_at,omitempty"`
	PreviousAddress    string         `json:"previous_address,omitempty"` // address before the last change
	ChangedAt          *time.Time     `json:"changed_at,omitempty"`       // when the address last changed
	Changes            uint64         `json:"changes"`                    // address changes since start
	ResolvesOK         uint64         `json:"resolves_ok"`
	ResolvesFailed     uint64         `json:"resolves_failed"`
}

// serverStatusLocked is a snapshot of the server address (under u.mu) with
// texts in language l; nil: the address is not known yet (no key file
// accepted).
func (u *Upstream) serverStatusLocked(l i18n.Lang) *ServerStatus {
	if !u.ep.valid() {
		return nil
	}
	src := u.ep.source
	if src == EndpointFromKey && u.managed {
		src = EndpointFromManaged
	}
	s := &ServerStatus{
		Host: u.ep.host, Port: u.ep.port, Source: src, IsName: u.ep.isName(),
		Addresses:      make([]string, 0, len(u.epAddrs)),
		ResolvedAt:     ptrTime(u.epResolvedAt),
		LastAttemptAt:  ptrTime(u.epAttemptAt),
		ResolveError:   i18n.Text(l, u.epErr),
		ChangedAt:      ptrTime(u.epChangedAt),
		Changes:        u.epChanges,
		ResolvesOK:     u.resolvesOK.Load(),
		ResolvesFailed: u.resolvesFail.Load(),
	}
	if u.epErr != nil {
		s.ResolveErrorAt = ptrTime(u.epErrAt)
		s.ResolveErrorCode, s.ResolveErrorParams = i18n.EncodeErr(u.epErr)
	}
	if u.epCur.IsValid() {
		s.Address = u.epCur.String()
	}
	if u.epPrev.IsValid() {
		s.PreviousAddress = u.epPrev.String()
	}
	for _, a := range u.epAddrs {
		s.Addresses = append(s.Addresses, a.String())
	}
	return s
}

func ptrTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}
