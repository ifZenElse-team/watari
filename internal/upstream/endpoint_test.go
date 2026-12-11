package upstream_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

// fakeDNS is a fake system resolver: answers by name, a count of lookups.
type fakeDNS struct {
	mu    sync.Mutex
	ans   map[string][]netip.Addr
	err   map[string]error
	calls map[string]int
}

func newDNS() *fakeDNS {
	return &fakeDNS{ans: map[string][]netip.Addr{}, err: map[string]error{}, calls: map[string]int{}}
}

func (d *fakeDNS) set(host string, addrs ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []netip.Addr
	for _, a := range addrs {
		out = append(out, netip.MustParseAddr(a))
	}
	d.ans[host], d.err[host] = out, nil
}

func (d *fakeDNS) fail(host string, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.err[host] = err
}

func (d *fakeDNS) count(host string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls[host]
}

func (d *fakeDNS) LookupNetIP(_ context.Context, network, host string) ([]netip.Addr, error) {
	if network != "ip" {
		return nil, errors.New("network=ip expected")
	}
	if !strings.HasSuffix(host, ".") {
		return nil, errors.New("the name must be absolute (with a dot) so that search domains are not tried")
	}
	host = strings.TrimSuffix(host, ".")
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls[host]++
	if err := d.err[host]; err != nil {
		return nil, err
	}
	a, ok := d.ans[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return a, nil
}

// infoLog collects the informational events of the pool.
type infoLog struct {
	mu sync.Mutex
	ev []upstream.Info
}

func (l *infoLog) add(i upstream.Info) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, i)
}

func (l *infoLog) list() []upstream.Info {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.ev)
}

type dnsPool struct {
	p    *upstream.Pool
	b    *upstreamtest.Backend
	dns  *fakeDNS
	info *infoLog
}

// newDNSPool is a pool with a fake resolver. It speeds up retries (restored in Cleanup
// before the pool is closed: Cleanup functions run in reverse order).
func newDNSPool(t *testing.T, s upstream.Settings, d ...upstream.Desired) *dnsPool {
	t.Helper()
	t.Cleanup(upstream.SetStartBackoff(20*time.Millisecond, 50*time.Millisecond))
	t.Cleanup(upstream.SetResolveRetry(60 * time.Millisecond))
	t.Cleanup(upstream.SetHandshakeStale(50 * time.Millisecond))
	dp := &dnsPool{b: upstreamtest.NewBackend(), dns: newDNS(), info: &infoLog{}}
	dp.p = upstream.NewPool(dp.b, quietLog())
	dp.p.SetAddrUsable(func(netip.Addr) bool { return true }) // tests have both families
	dp.p.SetResolver(dp.dns)
	dp.p.SetOnInfo(dp.info.add)
	t.Cleanup(dp.p.Close)
	return dp
}

func key(name, endpoint string) upstream.Desired {
	data := "fake:" + name
	if endpoint != "" {
		data += "@" + endpoint
	}
	return upstream.Desired{Name: name, Path: "/keys/" + name, Data: []byte(data)}
}

func ap(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

// A name in the Endpoint of the key file is resolved by the system resolver; the tunnel
// starts with the address; the state shows the name, port, address, time.
func TestEndpointNameFromKeyFile(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	dp.dns.set("amnezia-02.example", "198.51.100.7")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "amnezia-02.example:33355")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	if got := dp.b.Tunnel("a").StartEndpoint; got != ap("198.51.100.7:33355") {
		t.Fatalf("tunnel started with address %v", got)
	}
	st := statusOf(dp.p, "a").Server
	if st == nil || st.Host != "amnezia-02.example" || st.Port != 33355 || st.Source != upstream.EndpointFromKey ||
		!st.IsName || st.Address != "198.51.100.7:33355" || st.ResolvedAt == nil || st.ResolveError != "" ||
		!slices.Equal(st.Addresses, []string{"198.51.100.7"}) || st.Changes != 0 {
		t.Fatalf("server: %+v", st)
	}
	if st.ResolvedAt.Location() != time.UTC {
		t.Error("time is not UTC")
	}
}

// upstreams[].endpoint overrides the Endpoint of the key file; without a port, the port comes from the file.
func TestEndpointOverride(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	dp.dns.set("srv.example", "203.0.113.9")
	a := key("a", "192.0.2.1:51820")
	a.Endpoint = "srv.example:7000"
	b := key("b", "192.0.2.2:51821")
	b.Endpoint = "srv.example" // port from the file
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a, b}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "started", func() bool { return dp.b.Tunnel("a") != nil && dp.b.Tunnel("b") != nil })
	if got := dp.b.Tunnel("a").StartEndpoint; got != ap("203.0.113.9:7000") {
		t.Errorf("a: %v", got)
	}
	if got := dp.b.Tunnel("b").StartEndpoint; got != ap("203.0.113.9:51821") {
		t.Errorf("b: %v", got)
	}
	if st := statusOf(dp.p, "a").Server; st.Source != upstream.EndpointFromConfig || st.Host != "srv.example" || st.Port != 7000 {
		t.Errorf("a server: %+v", st)
	}
	// An address in the file's Endpoint (the old way): no DNS lookup.
	c := key("c", "192.0.2.3:51822")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a, b, c}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "c started", func() bool { return dp.b.Tunnel("c") != nil })
	if got := dp.b.Tunnel("c").StartEndpoint; got != ap("192.0.2.3:51822") {
		t.Errorf("c: %v", got)
	}
	if st := statusOf(dp.p, "c").Server; st.IsName || st.Address != "192.0.2.3:51822" || st.Source != upstream.EndpointFromKey {
		t.Errorf("c server: %+v", st)
	}
}

// The first resolution failed and there is no known address: the upstream is unavailable
// with a clear reason, retried with a backoff; once the name appears, the tunnel starts.
func TestEndpointInitialResolveFailure(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	dp.dns.fail("late.example", &net.DNSError{Err: "server misbehaving", Name: "late.example", IsTemporary: true})
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "late.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	st := statusOf(dp.p, "a")
	if st.State != upstream.StateUnavailable || !strings.Contains(st.Problem, "server address unknown") ||
		!strings.Contains(st.Problem, "late.example") || dp.b.Starts("a") != 0 {
		t.Fatalf("state: %s, problem %q, starts %d", st.State, st.Problem, dp.b.Starts("a"))
	}
	if st.LastErrorKind != upstream.ErrKindResolve || st.Server == nil || st.Server.ResolveError == "" || st.Server.Address != "" {
		t.Fatalf("resolution error not visible: kind=%q server=%+v", st.LastErrorKind, st.Server)
	}
	// Codes for readers in another language.
	if st.ProblemCode != "upstream.problem.no_server_address" || st.LastErrorCode != "upstream.last_error.resolve" ||
		st.Server.ResolveErrorCode != "upstream.resolve.failed" || st.Server.ResolveErrorParams["host"] != "late.example" {
		t.Errorf("codes: problem %q last_error %q resolve_error %q %v", st.ProblemCode, st.LastErrorCode, st.Server.ResolveErrorCode, st.Server.ResolveErrorParams)
	}
	// A retry before the backoff expires does nothing; after it, the name is resolved again.
	n := dp.dns.count("late.example")
	dp.p.Retry(t.Context())
	if dp.dns.count("late.example") != n {
		t.Error("retry before the backoff")
	}
	dp.dns.set("late.example", "198.51.100.20")
	waitFor(t, "started after the name appeared", func() bool {
		dp.p.Retry(t.Context())
		return statusOf(dp.p, "a").Healthy
	})
	if got := dp.b.Tunnel("a").StartEndpoint; got != ap("198.51.100.20:51820") {
		t.Errorf("address: %v", got)
	}
	if st := statusOf(dp.p, "a"); st.Problem != "" || st.Server.ResolveError != "" {
		t.Errorf("after success: problem %q, resolve_error %q", st.Problem, st.Server.ResolveError)
	}
}

// Periodic resolution: the name now points to another address; the peer address
// changes without recreating the tunnel, a dns event, the previous address in the state.
func TestEndpointPeriodicChangeWithoutRestart(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 50 * time.Millisecond
	dp := newDNSPool(t, s)
	dp.dns.set("vpn.example", "198.51.100.1")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "vpn.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	tun := dp.b.Tunnel("a")
	waitFor(t, "repeated resolutions", func() bool { return dp.dns.count("vpn.example") >= 3 })
	if len(tun.SetEndpoints()) != 0 {
		t.Fatalf("the address did not change, yet SetEndpoint was called: %v", tun.SetEndpoints())
	}
	dp.dns.set("vpn.example", "198.51.100.2")
	waitFor(t, "new address applied", func() bool { return tun.Endpoint() == ap("198.51.100.2:51820") })
	// The peer address changes before the state and the event are recorded: wait for the event.
	waitFor(t, "address change event", func() bool { return len(dp.info.list()) > 0 })
	if dp.b.Starts("a") != 1 || dp.b.Tunnel("a") != tun || tun.Closed() {
		t.Fatalf("tunnel recreated: starts %d", dp.b.Starts("a"))
	}
	st := statusOf(dp.p, "a")
	if st.Server.Address != "198.51.100.2:51820" || st.Server.PreviousAddress != "198.51.100.1:51820" ||
		st.Server.Changes != 1 || st.Server.ChangedAt == nil {
		t.Fatalf("server: %+v", st.Server)
	}
	if !st.Healthy {
		t.Error("an address change must not make the tunnel unhealthy")
	}
	ev := dp.info.list()
	if len(ev) != 1 || ev[0].Kind != upstream.InfoEndpointChanged || ev[0].Reason != upstream.EndpointChangeDNS ||
		ev[0].From != "198.51.100.1:51820" || ev[0].To != "198.51.100.2:51820" || ev[0].Host != "vpn.example" {
		t.Fatalf("events: %+v", ev)
	}
}

// A DNS failure for a running tunnel: the tunnel is not touched and works with the last
// address; the error is visible; DNS is back: the error is cleared.
func TestEndpointDNSFailureKeepsTunnel(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 40 * time.Millisecond
	dp := newDNSPool(t, s)
	dp.dns.set("vpn.example", "198.51.100.1")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "vpn.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	dp.dns.fail("vpn.example", &net.DNSError{Err: "i/o timeout", Name: "vpn.example", IsTimeout: true})
	waitFor(t, "error visible", func() bool {
		st := statusOf(dp.p, "a")
		return st.Server.ResolveError != "" && st.Server.ResolvesFailed > 0
	})
	st := statusOf(dp.p, "a")
	if !st.Healthy || st.Server.Address != "198.51.100.1:51820" || dp.b.Starts("a") != 1 || st.LastErrorKind != upstream.ErrKindResolve {
		t.Fatalf("tunnel affected by the DNS failure: %+v / kind %s / starts %d", st.Server, st.LastErrorKind, dp.b.Starts("a"))
	}
	if !strings.Contains(st.Server.ResolveError, "vpn.example") || st.Server.ResolveErrorAt == nil {
		t.Errorf("error: %q", st.Server.ResolveError)
	}
	dp.dns.set("vpn.example", "198.51.100.1")
	waitFor(t, "error cleared", func() bool { return statusOf(dp.p, "a").Server.ResolveError == "" })
	if st := statusOf(dp.p, "a"); st.Server.ResolveErrorCode != "" || st.Server.ResolveErrorParams != nil {
		t.Errorf("resolve_error_code after recovery: %q %v", st.Server.ResolveErrorCode, st.Server.ResolveErrorParams)
	}
	if len(dp.b.Tunnel("a").SetEndpoints()) != 0 {
		t.Error("the same address: nothing to change")
	}
}

// The tunnel became unhealthy: an extra resolution (periodic is off);
// the name has several addresses: they are cycled without notification events.
func TestEndpointUnhealthyResolveAndRotate(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 0 // only when unhealthy
	dp := newDNSPool(t, s)
	// IPv6 and two IPv4 in a "random" order: the lower IPv4 is chosen.
	dp.dns.set("multi.example", "2001:db8::1", "198.51.100.12", "198.51.100.11")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "multi.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	tun := dp.b.Tunnel("a")
	if tun.StartEndpoint != ap("198.51.100.11:51820") {
		t.Fatalf("first address: %v", tun.StartEndpoint)
	}
	if got := statusOf(dp.p, "a").Server.Addresses; !slices.Equal(got, []string{"198.51.100.11", "198.51.100.12", "2001:db8::1"}) {
		t.Errorf("address order: %v", got)
	}
	time.Sleep(150 * time.Millisecond)
	if n := dp.dns.count("multi.example"); n != 1 {
		t.Fatalf("with periodic resolution off, %d resolutions, want 1", n)
	}
	dp.b.SetMode("a", upstreamtest.Fail)
	waitFor(t, "unhealthy", func() bool { return statusOf(dp.p, "a").State == upstream.StateUnhealthy })
	waitFor(t, "addresses cycled", func() bool {
		eps := tun.SetEndpoints()
		return len(eps) >= 3
	})
	eps := tun.SetEndpoints()
	want := []netip.AddrPort{ap("198.51.100.12:51820"), ap("[2001:db8::1]:51820"), ap("198.51.100.11:51820")}
	if !slices.Equal(eps[:3], want) {
		t.Fatalf("cycling: %v, want %v", eps[:3], want)
	}
	if dp.b.Starts("a") != 1 {
		t.Error("cycling must not recreate the tunnel")
	}
	if ev := dp.info.list(); len(ev) != 0 {
		t.Errorf("cycling addresses while unhealthy is not a server address change, there must be no events: %+v", ev)
	}
	// Recovered: cycling stops, the address stays.
	dp.b.SetMode("a", upstreamtest.Up)
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	n := len(tun.SetEndpoints())
	time.Sleep(200 * time.Millisecond)
	if len(tun.SetEndpoints()) != n {
		t.Error("a healthy tunnel must not cycle addresses")
	}
}

// The current address stays while it is in the DNS answer (round-robin answers
// cause no jumps); once it disappears, the first one is taken.
func TestEndpointStickyAmongMany(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 30 * time.Millisecond
	dp := newDNSPool(t, s)
	dp.dns.set("rr.example", "198.51.100.2", "198.51.100.1")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "rr.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	tun := dp.b.Tunnel("a")
	dp.dns.set("rr.example", "198.51.100.3", "198.51.100.1")
	n := dp.dns.count("rr.example")
	waitFor(t, "several resolutions", func() bool { return dp.dns.count("rr.example") >= n+3 })
	if len(tun.SetEndpoints()) != 0 {
		t.Fatalf("the current address is in the answer, no change needed: %v", tun.SetEndpoints())
	}
	dp.dns.set("rr.example", "198.51.100.5", "198.51.100.4")
	waitFor(t, "address gone: the first one", func() bool { return tun.Endpoint() == ap("198.51.100.4:51820") })
}

// The address override in the configuration changed on the fly: the peer address changes
// without a restart, a config event.
func TestEndpointOverrideChangedOnTheFly(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	dp.dns.set("old.example", "198.51.100.1")
	dp.dns.set("new.example", "198.51.100.9")
	a := key("a", "192.0.2.1:51820")
	a.Endpoint = "old.example"
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	tun := dp.b.Tunnel("a")
	a.Endpoint = "new.example:6000"
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "new address", func() bool { return tun.Endpoint() == ap("198.51.100.9:6000") })
	// The peer address changes before the state and the event are recorded: wait for the event.
	waitFor(t, "address change event", func() bool { return len(dp.info.list()) > 0 })
	if dp.b.Starts("a") != 1 {
		t.Error("tunnel recreated")
	}
	st := statusOf(dp.p, "a").Server
	if st.Host != "new.example" || st.Port != 6000 || st.PreviousAddress != "198.51.100.1:51820" {
		t.Errorf("server: %+v", st)
	}
	ev := dp.info.list()
	if len(ev) != 1 || ev[0].Reason != upstream.EndpointChangeConfig {
		t.Errorf("events: %+v", ev)
	}
	// The override removed: the address from the key file.
	a.Endpoint = ""
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "address from the file", func() bool { return tun.Endpoint() == ap("192.0.2.1:51820") })
	if st := statusOf(dp.p, "a").Server; st.Source != upstream.EndpointFromKey {
		t.Errorf("source: %s", st.Source)
	}
}

// A new override does not resolve: the tunnel keeps working with the previous address.
func TestEndpointNewOverrideUnresolvableKeepsOld(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	a := key("a", "192.0.2.1:51820")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	a.Endpoint = "typo.example:51820"
	if err := dp.p.Apply(t.Context(), []upstream.Desired{a}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "error visible", func() bool { return statusOf(dp.p, "a").Server.ResolveError != "" })
	st := statusOf(dp.p, "a")
	if !st.Healthy || st.Server.Address != "192.0.2.1:51820" || st.Server.Host != "typo.example" || dp.b.Starts("a") != 1 {
		t.Fatalf("server %+v, starts %d", st.Server, dp.b.Starts("a"))
	}
	if !strings.Contains(st.Server.ResolveError, "does not exist") || st.Server.ResolveErrorCode != "upstream.resolve.not_found" {
		t.Errorf("error: %q (%s)", st.Server.ResolveError, st.Server.ResolveErrorCode)
	}
}

// The key file changed (the tunnel restarts) while DNS is down: start with the
// last known address of the same server.
func TestEndpointRestartUsesLastKnown(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	dp.dns.set("vpn.example", "198.51.100.1")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "vpn.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	dp.dns.fail("vpn.example", errors.New("dns down"))
	d := key("a", "vpn.example:51820")
	d.Data = []byte("fake:a-rotated@vpn.example:51820")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{d}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "restarted", func() bool { return dp.b.Starts("a") == 2 })
	if got := dp.b.Tunnel("a").StartEndpoint; got != ap("198.51.100.1:51820") {
		t.Fatalf("address at start without DNS: %v", got)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	if st := statusOf(dp.p, "a").Server; st.ResolveError == "" {
		t.Error("the DNS error must be visible")
	}
}

// The device rejected the address change: the state keeps the previous address, the error is visible.
func TestEndpointSetEndpointError(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 30 * time.Millisecond
	dp := newDNSPool(t, s)
	dp.b.SetEndpointErr = func(netip.AddrPort) error { return errors.New("uapi: refused") }
	dp.dns.set("vpn.example", "198.51.100.1")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "vpn.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	dp.dns.set("vpn.example", "198.51.100.2")
	waitFor(t, "error visible", func() bool { return statusOf(dp.p, "a").LastErrorKind == upstream.ErrKindConfig })
	if st := statusOf(dp.p, "a").Server; st.Address != "198.51.100.1:51820" || st.Changes != 0 {
		t.Errorf("server: %+v", st)
	}
	if len(dp.info.list()) != 0 {
		t.Error("an unapplied change is not an event")
	}
}

// An address override with several [Peer] in the file is ambiguous: the file is rejected.
func TestEndpointOverrideMultiPeerRejected(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	mp := &multiPeer{dp.b}
	p := upstream.NewPool(mp, quietLog())
	t.Cleanup(p.Close)
	d := key("a", "192.0.2.1:51820")
	d.Endpoint = "srv.example:1"
	if err := p.Apply(t.Context(), []upstream.Desired{d}, s); err == nil {
		t.Fatal("an error is required")
	}
	if st := statusOf(p, "a"); st.State != upstream.StateUnavailable || !strings.Contains(st.Problem, "[Peer]") {
		t.Errorf("state %s, %q", st.State, st.Problem)
	}
}

type multiPeer struct{ *upstreamtest.Backend }

func (m *multiPeer) Inspect(data []byte) (upstream.KeyInfo, error) {
	ki, err := m.Backend.Inspect(data)
	ki.Peers = 2
	return ki, err
}

// The name did not resolve (the tunnel is down, the backoff grows); the configuration sets
// another address: it starts on the next retry, without waiting for the backoff.
func TestEndpointOverrideFixesUnavailable(t *testing.T) {
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	t.Cleanup(upstream.SetStartBackoff(time.Hour, time.Hour))
	d := key("a", "typo.example:51820")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{d}, s); err != nil {
		t.Fatal(err)
	}
	if st := statusOf(dp.p, "a"); st.State != upstream.StateUnavailable {
		t.Fatalf("state %s", st.State)
	}
	d.Endpoint = "192.0.2.50"
	if err := dp.p.Apply(t.Context(), []upstream.Desired{d}, s); err != nil {
		t.Fatal(err)
	}
	dp.p.Retry(t.Context())
	waitFor(t, "started with the new address", func() bool { return dp.b.Tunnel("a") != nil })
	if got := dp.b.Tunnel("a").StartEndpoint; got != ap("192.0.2.50:51820") {
		t.Errorf("address: %v", got)
	}
}

// An unhealthy tunnel with a fresh handshake: the server answers at the current
// address, so addresses are not cycled.
func TestEndpointNoRotateWithFreshHandshake(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 0
	dp := newDNSPool(t, s)
	t.Cleanup(upstream.SetHandshakeStale(time.Hour)) // a frozen handshake is still "fresh"
	dp.dns.set("multi.example", "198.51.100.12", "198.51.100.11")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "multi.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	tun := dp.b.Tunnel("a")
	dp.b.SetMode("a", upstreamtest.Fail)
	waitFor(t, "unhealthy", func() bool { return statusOf(dp.p, "a").State == upstream.StateUnhealthy })
	waitFor(t, "repeated resolutions", func() bool { return dp.dns.count("multi.example") >= 4 })
	if eps := tun.SetEndpoints(); len(eps) != 0 {
		t.Fatalf("address changed despite a fresh handshake: %v", eps)
	}
}

// The pod has no IPv6: AAAA addresses are skipped when cycling.
func TestEndpointRotateSkipsMissingFamily(t *testing.T) {
	s := settings(probeServer(t))
	s.ResolveInterval = 0
	dp := newDNSPool(t, s)
	dp.p.SetAddrUsable(func(a netip.Addr) bool { return a.Is4() })
	dp.dns.set("multi.example", "2001:db8::1", "198.51.100.12", "198.51.100.11")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "multi.example:51820")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	tun := dp.b.Tunnel("a")
	dp.b.SetMode("a", upstreamtest.Fail)
	waitFor(t, "cycling", func() bool { return len(tun.SetEndpoints()) >= 4 })
	for _, ep := range tun.SetEndpoints() {
		if ep.Addr().Is6() {
			t.Fatalf("an IPv6 address chosen without IPv6 on the pod: %v", tun.SetEndpoints())
		}
	}
	// The state shows all resolved addresses, AAAA included.
	if got := statusOf(dp.p, "a").Server.Addresses; len(got) != 3 {
		t.Errorf("addresses: %v", got)
	}
}
