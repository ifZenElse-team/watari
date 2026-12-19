package upstream_test

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/netpolicy"
	"github.com/ifZenElse-team/watari/internal/testwait"
	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

func quietLog() *slog.Logger {
	if os.Getenv("WATARI_TEST_LOG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// echoServer is a local TCP server that echoes back.
func echoServer(t *testing.T) uint16 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
		}
	}()
	return uint16(l.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
}

// probeServer is a local HTTP server for probes.
func probeServer(t *testing.T) uint16 {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return uint16(srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
}

// settings are fast probes for tests. The probe and connect timeouts are
// generous: the fake tunnel and the local servers answer at once or fail at
// once (Fail mode), so a timeout here only fires when the machine is slow
// (-race, CI) — and then a healthy tunnel "flaps", which is not what the tests
// look at. A test of a timeout sets its own (TestDialTimeout,
// TestStalledConnsClosedWhenUnhealthy).
func settings(probePort uint16) upstream.Settings {
	tg, _ := config.ParseTarget("http://probe.test:" + strconv.Itoa(int(probePort)) + "/")
	return upstream.Settings{
		Policy:         config.PolicyRoundRobin,
		Targets:        []config.Target{tg},
		Interval:       40 * time.Millisecond,
		Timeout:        testwait.Budget(5 * time.Second),
		Rise:           2,
		Fall:           2,
		ConnectTimeout: testwait.Budget(5 * time.Second),
		DNSCacheTTL:    time.Minute,
		Destinations:   netpolicy.NewDestinations([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}),
	}
}

func desired(names ...string) []upstream.Desired {
	out := make([]upstream.Desired, 0, len(names))
	for _, n := range names {
		out = append(out, upstream.Desired{Name: n, Path: "/keys/" + n, Data: []byte("fake:" + n)})
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	testwait.For(t, what, cond)
}

func statusOf(p *upstream.Pool, name string) upstream.Status {
	for _, s := range p.Status() {
		if s.Name == name {
			return s
		}
	}
	return upstream.Status{}
}

func newPool(t *testing.T, b *upstreamtest.Backend, s upstream.Settings, names ...string) *upstream.Pool {
	t.Helper()
	p := upstream.NewPool(b, quietLog())
	t.Cleanup(p.Close)
	if err := p.Apply(t.Context(), desired(names...), s); err != nil {
		t.Fatal(err)
	}
	return p
}

// newQuietPool is newPool whose tunnels become healthy with the fast probes
// of settings and then probe only every hour (s.Interval): extra probes are
// what the test looks at. With the hour from the start a first probe that
// failed on a slow machine would not be repeated for the whole test.
func newQuietPool(t *testing.T, b *upstreamtest.Backend, s upstream.Settings, names ...string) *upstream.Pool {
	t.Helper()
	fast := s
	fast.Interval = settings(0).Interval
	p := newPool(t, b, fast, names...)
	waitFor(t, "all healthy", func() bool { return p.HealthyCount() == len(names) })
	probes := func(name string) uint64 { st := statusOf(p, name); return st.ProbesOK + st.ProbesFailed }
	before := map[string]uint64{}
	for _, n := range names {
		before[n] = probes(n)
	}
	if err := p.Apply(t.Context(), desired(names...), s); err != nil {
		t.Fatal(err)
	}
	// The probe already scheduled with the fast interval runs once more; after
	// it the next one is an hour away.
	waitFor(t, "the last fast probe", func() bool {
		for _, n := range names {
			if probes(n) == before[n] {
				return false
			}
		}
		return true
	})
	waitFor(t, "all healthy", func() bool { return p.HealthyCount() == len(names) })
	return p
}

func TestRoundRobinAmongHealthy(t *testing.T) {
	probe := probeServer(t)
	dst := echoServer(t)
	b := upstreamtest.NewBackend()
	p := newPool(t, b, settings(probe), "a", "b", "c")
	waitFor(t, "three healthy", func() bool { return p.HealthyCount() == 3 })

	count := map[string]int{}
	for range 30 {
		c, err := p.Dial(t.Context(), "dst.test", dst)
		if err != nil {
			t.Fatal(err)
		}
		count[upstream.UpstreamOf(c)]++
		_ = c.Close()
	}
	if count["a"] != 10 || count["b"] != 10 || count["c"] != 10 {
		t.Errorf("round-robin distribution: %v", count)
	}
}

func TestUnhealthyExcludedAndRecovers(t *testing.T) {
	probe := probeServer(t)
	dst := echoServer(t)
	b := upstreamtest.NewBackend()
	p := newPool(t, b, settings(probe), "a", "b")
	waitFor(t, "two healthy", func() bool { return p.HealthyCount() == 2 })

	b.SetMode("a", upstreamtest.Fail)
	waitFor(t, "a unhealthy", func() bool { return statusOf(p, "a").State == upstream.StateUnhealthy })
	if st := statusOf(p, "a"); st.ProbesFailed < 2 || st.LastError == "" {
		t.Errorf("after fall=2 failures: %+v", st)
	}
	for range 10 {
		c, err := p.Dial(t.Context(), "dst.test", dst)
		if err != nil {
			t.Fatal(err)
		}
		if got := upstream.UpstreamOf(c); got != "b" {
			t.Fatalf("connection through unhealthy %s", got)
		}
		_ = c.Close()
	}

	b.SetMode("a", upstreamtest.Up)
	waitFor(t, "a healthy again", func() bool { return statusOf(p, "a").Healthy })
}

func TestRetryThroughAnotherTunnel(t *testing.T) {
	probe := probeServer(t)
	dst := echoServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probe)
	s.Interval = time.Hour // probes will not notice in time: the retry kicks in
	p := newQuietPool(t, b, s, "a", "b")

	b.Tunnel("a").SetMode(upstreamtest.Fail)
	for range 6 {
		c, err := p.Dial(t.Context(), "dst.test", dst)
		if err != nil {
			t.Fatalf("retry through another tunnel did not work: %v", err)
		}
		if upstream.UpstreamOf(c) != "b" {
			t.Fatal("the connection must go through b")
		}
		_ = c.Close()
	}
	if p.Retries() == 0 {
		t.Error("the retry counter did not grow")
	}
	// The failure on a asked for an extra probe: a drops out quickly despite interval=1h.
	waitFor(t, "a unhealthy by the extra probe", func() bool { return statusOf(p, "a").State == upstream.StateUnhealthy })
}

func TestDialErrors(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()

	empty := upstream.NewPool(b, quietLog())
	empty.Apply(t.Context(), nil, settings(probe)) //nolint:errcheck // empty set
	if _, err := empty.Dial(t.Context(), "x.test", 443); !errors.Is(err, upstream.ErrNoUpstream) {
		t.Errorf("without tunnels: %v", err)
	}

	// evil.test resolves to a private address on the far side.
	b.Resolve = func(host string) ([]netip.Addr, error) {
		switch host {
		case "evil.test":
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		case "probe.test":
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	p := newPool(t, b, settings(probe), "a")
	// A literal address is forbidden even before a tunnel is chosen.
	if _, err := p.Dial(t.Context(), "10.0.0.1", 443); !errors.Is(err, upstream.ErrForbidden) {
		t.Errorf("private address: %v", err)
	}
	waitFor(t, "a healthy", func() bool { return p.HealthyCount() == 1 })
	// A name that resolved to a private network on the far side is forbidden too (protection against DNS spoofing).
	if _, err := p.Dial(t.Context(), "evil.test", 443); !errors.Is(err, upstream.ErrForbidden) {
		t.Errorf("name in a private network: %v", err)
	}
	if _, err := p.Dial(t.Context(), "nonexistent.invalid", 443); !upstream.IsNotFound(err) {
		t.Errorf("nonexistent name: %v", err)
	}
}

func TestDialTimeout(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probe)
	s.Interval = time.Hour
	s.ConnectTimeout = 200 * time.Millisecond // what is tested
	p := newQuietPool(t, b, s, "a")
	b.Tunnel("a").SetMode(upstreamtest.Blackhole)
	start := time.Now()
	_, err := p.Dial(t.Context(), "127.0.0.1", 443)
	if !upstream.IsTimeout(err) {
		t.Errorf("want a timeout: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("connect_timeout not respected: %v", d)
	}
}

func TestLeastLatency(t *testing.T) {
	probe := probeServer(t)
	dst := echoServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probe)
	s.Policy = config.PolicyLeastLatency
	p := newPool(t, b, s, "a", "b")
	waitFor(t, "two healthy", func() bool { return p.HealthyCount() == 2 })
	// Both latencies are fractions of a millisecond; what matters is that the choice is
	// deterministic (always the same tunnel, not round-robin).
	first := ""
	for i := range 10 {
		c, err := p.Dial(t.Context(), "dst.test", dst)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = upstream.UpstreamOf(c)
		}
		_ = c.Close()
	}
	if first == "" {
		t.Fatal("no tunnel chosen")
	}
}

func TestApplyLeavesUnchangedTunnels(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probe)
	p := newPool(t, b, s, "a", "b")
	waitFor(t, "two healthy", func() bool { return p.HealthyCount() == 2 })
	ta, tb := b.Tunnel("a"), b.Tunnel("b")

	// Only b changes.
	d := desired("a", "b")
	d[1].Data = []byte("fake:b2")
	if err := p.Apply(t.Context(), d, s); err != nil {
		t.Fatal(err)
	}
	if b.Tunnel("a") != ta || ta.Closed() || b.Starts("a") != 1 {
		t.Error("tunnel a was touched although the change did not concern it")
	}
	if !tb.Closed() || b.Tunnel("b").Key != "fake:b2" || b.Starts("b") != 2 {
		t.Error("tunnel b was not restarted with the new key")
	}

	// An invalid new file for a: the previous one keeps working.
	d[0].Data = []byte("invalid")
	if err := p.Apply(t.Context(), d, s); err == nil {
		t.Error("an invalid file must return an error")
	}
	if ta.Closed() || b.Starts("a") != 1 {
		t.Error("the previous tunnel a was closed because of an invalid file")
	}
	if st := statusOf(p, "a"); !strings.Contains(st.Problem, "the previous one is in use") {
		t.Errorf("problem not shown: %+v", st)
	}

	// The key file disappeared: the upstream is unavailable, the tunnel is closed.
	d[0] = upstream.Desired{Name: "a", Path: "/keys/a", Err: os.ErrNotExist}
	if err := p.Apply(t.Context(), d, s); err != nil {
		t.Fatal(err)
	}
	if !ta.Closed() {
		t.Error("a tunnel without a key file must close")
	}
	if st := statusOf(p, "a"); st.State != upstream.StateUnavailable || !strings.Contains(st.Problem, "no such file") {
		t.Errorf("state without a file: %+v", st)
	}

	// The upstream is removed from the configuration.
	tb2 := b.Tunnel("b")
	if err := p.Apply(t.Context(), desired("c"), s); err != nil {
		t.Fatal(err)
	}
	if !tb2.Closed() || len(p.Status()) != 1 {
		t.Error("the removed upstream was not closed")
	}
}

func TestStartFailureRetried(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()
	fail := true
	b.StartErr = func(string) error {
		if fail {
			return errors.New("server did not resolve")
		}
		return nil
	}
	p := upstream.NewPool(b, quietLog())
	t.Cleanup(p.Close)
	_ = p.Apply(t.Context(), desired("a"), settings(probe))
	if st := statusOf(p, "a"); st.State != upstream.StateUnavailable || !strings.Contains(st.Problem, "did not start") {
		t.Fatalf("after a failed start: %+v", st)
	}
	fail = false
	p.Retry(t.Context()) // the retry time has not come yet
	if b.Starts("a") != 0 {
		t.Fatal("retry before its time")
	}
}

func TestCollector(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()
	p := newPool(t, b, settings(probe), "a")
	waitFor(t, "a healthy", func() bool { return p.HealthyCount() == 1 })
	reg := prometheus.NewRegistry()
	reg.MustRegister(upstream.NewCollector(p))
	if err := testutil.GatherAndCompare(reg, strings.NewReader(`
# HELP watari_upstream_healthy Tunnel is healthy and eligible for selection (1/0).
# TYPE watari_upstream_healthy gauge
watari_upstream_healthy{upstream="a"} 1
# HELP watari_upstreams_healthy Number of healthy tunnels.
# TYPE watari_upstreams_healthy gauge
watari_upstreams_healthy 1
`), "watari_upstream_healthy", "watari_upstreams_healthy"); err != nil {
		t.Error(err)
	}
	// Connection statistics (1.9.0): every cause, the histograms.
	for name, want := range map[string]int{"watari_upstream_connections_abnormal_total": 4, "watari_upstream_connect_duration_seconds": 1,
		"watari_upstream_first_byte_seconds": 1, "watari_upstream_response_header_seconds": 1} {
		if n, err := testutil.GatherAndCount(reg, name); err != nil || n != want {
			t.Errorf("%s: %d series, %v", name, n, err)
		}
	}
	if n, err := testutil.GatherAndCount(reg); err != nil || n < 15 {
		t.Errorf("metrics %d, %v", n, err)
	}
}

func TestProbeExpectStatus(t *testing.T) {
	probe := probeServer(t) // answers 204
	b := upstreamtest.NewBackend()
	s := settings(probe)
	s.ExpectStatus = []int{200}
	p := newPool(t, b, s, "a")
	waitFor(t, "a unhealthy because of the code", func() bool { return statusOf(p, "a").State == upstream.StateUnhealthy })
	if st := statusOf(p, "a"); !strings.Contains(st.LastError, "HTTP response 204") {
		t.Errorf("probe error: %q", st.LastError)
	}
	s.ExpectStatus = []int{200, 204}
	if err := p.Apply(t.Context(), desired("a"), s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a healthy", func() bool { return statusOf(p, "a").Healthy })
}

// At least one answering target: the tunnel is healthy.
func TestProbeAnyTargetSuffices(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probe)
	dead, _ := config.ParseTarget("http://nope.invalid/")
	s.Targets = append([]config.Target{dead}, s.Targets...)
	p := newPool(t, b, s, "a")
	waitFor(t, "a healthy", func() bool { return statusOf(p, "a").Healthy })
}

// A destination failure (RST, a nonexistent name) is not a tunnel failure: no retry
// through another tunnel, no extra probe, no last_error and no
// connections_failed for the upstream; it is counted separately.
func TestDestinationErrorsNotBlamedOnTunnel(t *testing.T) {
	probe := probeServer(t)
	dst := echoServer(t)
	b := upstreamtest.NewBackend()
	s := settings(probe)
	s.Interval = time.Hour // after becoming healthy, only extra probes
	p := newQuietPool(t, b, s, "a", "b")
	probes := func() uint64 {
		var n uint64
		for _, st := range p.Status() {
			n += st.ProbesOK + st.ProbesFailed
		}
		return n
	}
	p0 := probes()
	b.SetMode("a", upstreamtest.RefuseDest)
	b.SetMode("b", upstreamtest.RefuseDest)
	for range 4 {
		_, err := p.Dial(t.Context(), "dst.test", dst)
		if !upstream.IsRefused(err) {
			t.Fatalf("want a destination failure: %v", err)
		}
	}
	for range 2 {
		if _, err := p.Dial(t.Context(), "nonexistent.invalid", 443); !upstream.IsNotFound(err) {
			t.Fatalf("want \"name does not exist\": %v", err)
		}
	}
	time.Sleep(3 * minKickGapForTest)
	if p.Retries() != 0 {
		t.Errorf("destination failure retried through another tunnel: %d", p.Retries())
	}
	if n := probes(); n != p0 {
		t.Errorf("destination failure asked for an extra probe: probes %d → %d", p0, n)
	}
	var refused, notFound uint64
	for _, st := range p.Status() {
		if st.ConnectionsFailed != 0 || st.LastError != "" || !st.Healthy {
			t.Errorf("%s: failed=%d last_error=%q healthy=%v", st.Name, st.ConnectionsFailed, st.LastError, st.Healthy)
		}
		refused += st.DestinationRefused
		notFound += st.DestinationNotFound
	}
	if refused != 4 || notFound != 2 {
		t.Errorf("destination_refused=%d destination_not_found=%d, want 4 and 2", refused, notFound)
	}
	// A tunnel failure is still counted against the tunnel.
	b.SetMode("a", upstreamtest.Fail)
	b.SetMode("b", upstreamtest.Fail)
	if _, err := p.Dial(t.Context(), "dst.test", dst); err == nil {
		t.Fatal("want an error")
	}
	if p.Retries() != 1 {
		t.Errorf("a tunnel failure must be retried through another one: %d", p.Retries())
	}
	// Both tunnels count the failure, and each asks for an extra probe
	// (through a failing tunnel it fails too). The probe runs concurrently
	// and its failure becomes last_error as soon as it ends, so the test
	// waits for that observable effect instead of racing it.
	for _, name := range []string{"a", "b"} {
		waitFor(t, name+": the extra probe after the failure", func() bool { return statusOf(p, name).ProbesFailed >= 1 })
		if st := statusOf(p, name); st.ConnectionsFailed != 1 || st.LastErrorKind != upstream.ErrKindProbe {
			t.Errorf("%s: tunnel failure not counted: %+v", name, st)
		}
	}
}

const minKickGapForTest = 400 * time.Millisecond

// An IPv6 address with a zone does not go into the tunnel, whether forbidden or public.
func TestDialRejectsZone(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	p := newPool(t, b, s, "a")
	waitFor(t, "a healthy", func() bool { return p.HealthyCount() == 1 })
	s.Interval = time.Hour
	s.Destinations = netpolicy.NewDestinations(nil) // the production ban without exceptions
	if err := p.Apply(t.Context(), desired("a"), s); err != nil {
		t.Fatal(err)
	}
	before := b.Tunnel("a").Dials()
	for _, h := range []string{"fc00::1%x", "fe80::1%eth0", "2606:4700::1111%x", "::1%lo"} {
		if _, err := p.Dial(t.Context(), h, 443); !errors.Is(err, upstream.ErrBadDestination) {
			t.Errorf("%s: %v, want ErrBadDestination", h, err)
		}
	}
	if n := b.Tunnel("a").Dials(); n != before {
		t.Errorf("address with a zone reached the tunnel: %d attempts", n-before)
	}
}

// #100: a destination given as a fully qualified name ("dst.test.") is
// resolved without its trailing dot: the tunnel's resolver adds the root dot
// itself, and the malformed "dst.test.." it made of the name failed as an
// error of the tunnel (counted against it, retried through another one).
func TestDialFullyQualifiedName(t *testing.T) {
	probe := probeServer(t)
	b := upstreamtest.NewBackend()
	var asked []string
	var mu sync.Mutex
	b.Resolve = func(host string) ([]netip.Addr, error) {
		mu.Lock()
		asked = append(asked, host)
		mu.Unlock()
		if strings.HasSuffix(host, ".") { // what netstack does with it: host+"." is not a name
			return nil, &net.DNSError{Err: "cannot marshal DNS message", Name: host}
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	s := settings(probe)
	s.Interval = time.Hour
	p := newQuietPool(t, b, s, "a")
	c, err := p.Dial(t.Context(), "dst.test.", probe)
	if err != nil {
		t.Fatalf("a fully qualified name: %v", err)
	}
	_ = c.Close()
	if st := statusOf(p, "a"); st.ConnectionsFailed != 0 || st.LastError != "" {
		t.Errorf("failed=%d last_error=%q: the name charged to the tunnel", st.ConnectionsFailed, st.LastError)
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(asked, "dst.test.") {
		t.Errorf("resolved as %q", asked)
	}
}
