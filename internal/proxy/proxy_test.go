package proxy_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/netpolicy"
	"github.com/ifZenElse-team/watari/internal/proxy"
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

type env struct {
	b       *upstreamtest.Backend
	pool    *upstream.Pool
	srv     *proxy.Server
	reg     *prometheus.Registry
	http    string
	socks   string
	echo    uint16
	policy  proxy.Policy
	pSettng upstream.Settings
}

type opts struct {
	upstreams []string
	policy    func(*proxy.Policy)
	settings  func(*upstream.Settings)
}

func setup(t *testing.T, o opts) *env {
	t.Helper()
	e := &env{b: upstreamtest.NewBackend(), reg: prometheus.NewRegistry(), echo: echoServer(t)}
	probeSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(probeSrv.Close)
	tg, _ := config.ParseTarget("http://probe.test:" + strconv.Itoa(probeSrv.Listener.Addr().(*net.TCPAddr).Port) + "/")
	// The probe runs once (interval 1h) and a dial to the local echo server
	// is instant, so the timeouts are generous: a short one turned into a
	// failed first probe on a loaded machine, and with no second probe the
	// tunnel stayed unhealthy for the whole test (503 everywhere). A test
	// about a timeout sets its own short ConnectTimeout.
	e.pSettng = upstream.Settings{
		Policy: config.PolicyRoundRobin, Targets: []config.Target{tg},
		Interval: time.Hour, Timeout: testwait.Budget(10 * time.Second), Rise: 1, Fall: 1,
		ConnectTimeout: testwait.Budget(10 * time.Second), DNSCacheTTL: time.Minute,
		Destinations: netpolicy.NewDestinations([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}),
	}
	if o.settings != nil {
		o.settings(&e.pSettng)
	}
	e.pool = upstream.NewPool(e.b, quietLog())
	t.Cleanup(e.pool.Close)
	var d []upstream.Desired
	for _, n := range o.upstreams {
		d = append(d, upstream.Desired{Name: n, Path: n, Data: []byte("fake:" + n)})
	}
	if err := e.pool.Apply(t.Context(), d, e.pSettng); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "all upstreams healthy", func() bool { return e.pool.HealthyCount() == len(o.upstreams) })
	e.policy = proxy.Policy{
		Clients:        netpolicy.NewClients([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}),
		ConnectPorts:   []uint16{443, e.echo},
		MaxConnections: 100,
		IdleTimeout:    5 * time.Second,
	}
	if o.policy != nil {
		o.policy(&e.policy)
	}
	e.srv = proxy.New(e.pool, e.policy, proxy.Options{ReadHeaderTimeout: time.Second, Registerer: e.reg}, quietLog())
	hl, _ := net.Listen("tcp", "127.0.0.1:0")
	sl, _ := net.Listen("tcp", "127.0.0.1:0")
	e.http, e.socks = hl.Addr().String(), sl.Addr().String()
	go func() { _ = e.srv.ServeHTTP(hl) }()
	go func() { _ = e.srv.ServeSOCKS5(sl) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		e.srv.Shutdown(ctx)
	})
	return e
}

// ioDeadline bounds client I/O that is expected to succeed: it only stops a
// hung test, so it is generous (a loaded machine is slow, not broken).
func ioDeadline() time.Time { return time.Now().Add(testwait.Budget(testwait.Default)) }

// connect sends CONNECT and returns the response code and the connection.
func connect(t *testing.T, proxyAddr, target string) (int, net.Conn) {
	t.Helper()
	c, err := net.Dial("tcp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(ioDeadline())
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("CONNECT response: %v", err)
	}
	_ = c.SetDeadline(time.Time{})
	return resp.StatusCode, c
}

func echoRoundTrip(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetDeadline(ioDeadline())
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("hello"))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("echo: %q %v", buf, err)
	}
}

func TestConnectOK(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	code, c := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != http.StatusOK {
		t.Fatalf("code %d", code)
	}
	echoRoundTrip(t, c)
}

func TestConnectErrors(t *testing.T) {
	echoPort := func(e *env) string { return strconv.Itoa(int(e.echo)) }
	cases := map[string]struct {
		o      opts
		before func(*env)
		target func(*env) string
		want   int
	}{
		"port not allowed": {opts{upstreams: []string{"a"}}, nil, func(*env) string { return "dst.test:22" }, 403},
		"private network":  {opts{upstreams: []string{"a"}}, nil, func(e *env) string { return "10.1.2.3:" + echoPort(e) }, 403},
		"no tunnels":       {opts{}, nil, func(e *env) string { return "dst.test:" + echoPort(e) }, 503},
		"timeout": {opts{upstreams: []string{"a"}, settings: func(s *upstream.Settings) { s.ConnectTimeout = 300 * time.Millisecond }},
			func(e *env) { e.b.Tunnel("a").SetMode(upstreamtest.Blackhole) },
			func(e *env) string { return "127.0.0.1:" + echoPort(e) }, 504},
		"destination refused": {opts{upstreams: []string{"a"}}, func(e *env) { e.b.Tunnel("a").SetMode(upstreamtest.RefuseDest) },
			func(e *env) string { return "dst.test:" + echoPort(e) }, 502},
		"no such name": {opts{upstreams: []string{"a"}}, nil, func(e *env) string { return "nope.invalid:" + echoPort(e) }, 502},
		"no port":      {opts{upstreams: []string{"a"}}, nil, func(*env) string { return "dst.test" }, 400},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := setup(t, tc.o)
			if tc.before != nil {
				tc.before(e)
			}
			if code, _ := connect(t, e.http, tc.target(e)); code != tc.want {
				t.Fatalf("code %d, want %d", code, tc.want)
			}
		})
	}
}

func TestConnectRetriesAnotherTunnel(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a", "b"}})
	e.b.Tunnel("a").SetMode(upstreamtest.Fail)
	for range 4 {
		code, c := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo)))
		if code != http.StatusOK {
			t.Fatalf("code %d: the retry through b did not work", code)
		}
		echoRoundTrip(t, c)
	}
}

func TestClientDenied(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) {
		p.Clients = netpolicy.NewClients([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")})
	}})
	if code, _ := connect(t, e.http, "dst.test:443"); code != http.StatusForbidden {
		t.Fatalf("code %d", code)
	}
	// For a foreign client SOCKS5 simply closes the connection.
	c, err := net.Dial("tcp", e.socks)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write([]byte{5, 1, 0})
	if _, err := c.Read(make([]byte, 2)); err == nil {
		t.Error("expected the connection to be closed")
	}
	if v := testutil.ToFloat64(counter(t, e.reg, "watari_proxy_connections_total", "http", "client_denied")); v != 1 {
		t.Errorf("client_denied metric = %v", v)
	}
}

func TestConnectionLimit(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) { p.MaxConnections = 1 }})
	code, c := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != 200 {
		t.Fatal(code)
	}
	if code2, _ := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo))); code2 != http.StatusServiceUnavailable {
		t.Fatalf("over the limit: code %d", code2)
	}
	_ = c.Close()
	testwait.For(t, "the connection released", func() bool { return e.srv.ActiveConnections() == 0 })
	if code3, _ := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo))); code3 != 200 {
		t.Fatalf("after release: code %d", code3)
	}
}

func TestIdleTimeout(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) { p.IdleTimeout = 200 * time.Millisecond }})
	code, c := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != 200 {
		t.Fatal(code)
	}
	echoRoundTrip(t, c)
	start := time.Now()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected a close on idle")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("closed after %v, but idle is 200ms", d)
	}
}

func TestPlainHTTP(t *testing.T) {
	var gotHeaders http.Header
	var gotHost, gotURI string
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders, gotHost, gotURI = r.Header.Clone(), r.Host, r.RequestURI
		w.Header().Set("X-Test", "1")
		_, _ = io.WriteString(w, "answer")
	}))
	defer web.Close()
	port := web.Listener.Addr().(*net.TCPAddr).Port
	e := setup(t, opts{upstreams: []string{"a"}})

	pu, _ := url.Parse("http://" + e.http)
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://web.test:%d/path?token=secret", port), nil)
	req.Header.Set("Proxy-Authorization", "Basic eDp5")
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "answer" || resp.Header.Get("X-Test") != "1" {
		t.Fatalf("response %d %q", resp.StatusCode, body)
	}
	if gotHost != fmt.Sprintf("web.test:%d", port) || !strings.HasPrefix(gotURI, "/") {
		t.Errorf("Host %q, URI %q", gotHost, gotURI)
	}
	for _, h := range []string{"Proxy-Authorization", "Proxy-Connection", "Via", "X-Forwarded-For"} {
		if gotHeaders.Get(h) != "" {
			t.Errorf("header %s reached the destination", h)
		}
	}

	// A forbidden destination is 403, an unreachable one 502.
	for target, want := range map[string]int{
		"http://10.0.0.1/":                          403,
		"http://nope.invalid/":                      502,
		fmt.Sprintf("http://127.0.0.1:%d/", e.echo): 502, // the echo server does not speak HTTP
	} {
		resp, err := cl.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: code %d, want %d", target, resp.StatusCode, want)
		}
	}

	// A non-proxy request (relative URI) is 400.
	resp, err = http.Get("http://" + e.http + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Errorf("relative URI: %d", resp.StatusCode)
	}
}

// --- SOCKS5 ---

func socksDial(t *testing.T, addr string, methods []byte) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(ioDeadline())
	_, _ = c.Write(append([]byte{5, byte(len(methods))}, methods...))
	return c
}

func socksRequest(t *testing.T, c net.Conn, cmd, atyp byte, addr []byte, port uint16) byte {
	t.Helper()
	var greet [2]byte
	if _, err := io.ReadFull(c, greet[:]); err != nil || greet != [2]byte{5, 0} {
		t.Fatalf("greeting: %v %v", greet, err)
	}
	req := []byte{5, cmd, 0, atyp}
	req = append(req, addr...)
	req = binary.BigEndian.AppendUint16(req, port)
	_, _ = c.Write(req)
	var rep [10]byte
	if _, err := io.ReadFull(c, rep[:]); err != nil {
		t.Fatalf("response: %v", err)
	}
	_ = c.SetDeadline(time.Time{})
	return rep[1]
}

func domain(s string) []byte { return append([]byte{byte(len(s))}, s...) }

func TestSOCKS5(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})

	t.Run("name", func(t *testing.T) {
		c := socksDial(t, e.socks, []byte{0})
		if code := socksRequest(t, c, 1, 3, domain("dst.test"), e.echo); code != 0 {
			t.Fatalf("code %d", code)
		}
		echoRoundTrip(t, c)
	})
	t.Run("IPv4", func(t *testing.T) {
		c := socksDial(t, e.socks, []byte{2, 0})
		if code := socksRequest(t, c, 1, 1, []byte{127, 0, 0, 1}, e.echo); code != 0 {
			t.Fatalf("code %d", code)
		}
		echoRoundTrip(t, c)
	})
	for name, tc := range map[string]struct {
		cmd, atyp byte
		addr      []byte
		port      uint16
		want      byte
	}{
		"port not allowed": {1, 3, domain("dst.test"), 22, 2},
		"private network":  {1, 1, []byte{10, 0, 0, 1}, 443, 2},
		"BIND":             {2, 3, domain("dst.test"), 443, 7},
		"UDP ASSOCIATE":    {3, 1, []byte{127, 0, 0, 1}, 443, 7},
		"no such name":     {1, 3, domain("nope.invalid"), 443, 4},
	} {
		t.Run(name, func(t *testing.T) {
			c := socksDial(t, e.socks, []byte{0})
			if code := socksRequest(t, c, tc.cmd, tc.atyp, tc.addr, tc.port); code != tc.want {
				t.Fatalf("code %d, want %d", code, tc.want)
			}
		})
	}
	t.Run("password only", func(t *testing.T) {
		c := socksDial(t, e.socks, []byte{2})
		var rep [2]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil || rep != [2]byte{5, 0xFF} {
			t.Fatalf("response %v %v", rep, err)
		}
	})
	t.Run("address type", func(t *testing.T) {
		c := socksDial(t, e.socks, []byte{0})
		var greet [2]byte
		_, _ = io.ReadFull(c, greet[:])
		_, _ = c.Write([]byte{5, 1, 0, 9})
		var rep [10]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil || rep[1] != 8 {
			t.Fatalf("response %v %v", rep, err)
		}
	})
}

func TestSOCKS5NoUpstream(t *testing.T) {
	e := setup(t, opts{})
	c := socksDial(t, e.socks, []byte{0})
	if code := socksRequest(t, c, 1, 3, domain("dst.test"), 443); code != 1 {
		t.Fatalf("code %d", code)
	}
}

func TestShutdownWaitsThenForces(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	code, c := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != 200 {
		t.Fatal(code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	e.srv.Shutdown(ctx)
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Errorf("Shutdown took %v, want ~300ms (the deadline)", d)
	}
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Error("the connection must be closed forcibly")
	}
	if _, err := net.DialTimeout("tcp", e.http, 200*time.Millisecond); err == nil {
		t.Error("after Shutdown no new connections are accepted")
	}
}

func TestShutdownGraceful(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	code, c := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo)))
	if code != 200 {
		t.Fatal(code)
	}
	done := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		e.srv.Shutdown(ctx)
		close(done)
	}()
	// Shutdown is under way once the listener is closed (it is closed
	// first); only then is it checked that the open connection still works.
	testwait.For(t, "the listener closed by Shutdown", func() bool {
		nc, err := net.DialTimeout("tcp", e.http, time.Second)
		if err == nil {
			_ = nc.Close()
		}
		return err != nil
	})
	echoRoundTrip(t, c) // the current connection keeps working
	_ = c.Close()
	select {
	case <-done:
	case <-time.After(testwait.Budget(testwait.Default)):
		t.Fatal("Shutdown did not finish after the last connection closed")
	}
}

// #58: a request failed when an instance was replaced — the client kept
// its tunnel (a pooled TLS connection) and the proxy cut it at the shutdown
// deadline, possibly in the middle of a request. A tunnel that has
// delivered a response and is quiet is now closed early in the drain (the
// client opens a new one elsewhere for its next request); one that has
// carried nothing yet is still left until the deadline. The echo answers at
// once, so the relay's two directions race to record their writes (the
// response's write may be recorded before the request's): every tunnel of
// several must be taken for idle. The tunnels' idle timeout is longer than
// the test, so only the drain can close them.
func TestShutdownClosesTunnelsIdleAfterResponse(t *testing.T) {
	deadline := testwait.Budget(time.Minute)
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) { p.IdleTimeout = 10 * deadline }})
	target := "dst.test:" + strconv.Itoa(int(e.echo))
	used := make([]net.Conn, 16)
	for i := range used {
		_, used[i] = connect(t, e.http, target)
		echoRoundTrip(t, used[i])
	}
	_, fresh := connect(t, e.http, target)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	done := make(chan struct{})
	start := time.Now()
	go func() { e.srv.Shutdown(ctx); close(done) }()
	for i, c := range used {
		_ = c.SetReadDeadline(start.Add(deadline))
		if _, err := c.Read(make([]byte, 1)); err == nil {
			t.Fatalf("idle tunnel %d was not closed", i)
		}
		if d := time.Since(start); d >= deadline {
			t.Fatalf("idle tunnel %d was closed only at the deadline (%v)", i, d)
		}
	}
	select {
	case <-done:
		t.Fatal("Shutdown finished while a tunnel that carried nothing was open")
	default:
	}
	echoRoundTrip(t, fresh) // still works
	_ = fresh.Close()
	select {
	case <-done:
	case <-time.After(testwait.Budget(testwait.Default)):
		t.Fatal("Shutdown did not finish after the last connection closed")
	}
}

func TestPolicyChangeOnTheFly(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	if code, _ := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo))); code != 200 {
		t.Fatal(code)
	}
	p := e.policy
	p.ConnectPorts = []uint16{443}
	e.srv.SetPolicy(p)
	if code, _ := connect(t, e.http, "dst.test:"+strconv.Itoa(int(e.echo))); code != 403 {
		t.Fatalf("after the rules changed: %d", code)
	}
}

func counter(t *testing.T, reg *prometheus.Registry, name string, labels ...string) prometheus.Collector {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			match := true
			for i, l := range m.GetLabel() {
				if i < len(labels) && l.GetValue() != labels[i] {
					match = false
				}
			}
			if match {
				g := prometheus.NewGauge(prometheus.GaugeOpts{Name: "x"})
				g.Set(m.GetCounter().GetValue())
				return g
			}
		}
	}
	t.Fatalf("metric %s%v not found", name, labels)
	return nil
}

// An IPv6 address with a zone is rejected as a bad request in CONNECT, in a
// plain request and in SOCKS5 (a name with "%"); it never reaches a tunnel.
func TestZoneRejected(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	before := e.b.Tunnel("a").Dials()
	for _, target := range []string{"[fc00::1%25x]:443", "[2606:4700::1111%25eth0]:443", "[fe80::1%25lo0]:443"} {
		if code, _ := connect(t, e.http, target); code != http.StatusBadRequest {
			t.Errorf("CONNECT %s: code %d, want 400", target, code)
		}
	}
	// A plain request by hand: the net/http client itself strips the zone from the address.
	for _, target := range []string{"http://[2606:4700::1111%25eth0]:443/", "http://[2606:4700::1111%25eth0]/"} {
		pc, err := net.Dial("tcp", e.http)
		if err != nil {
			t.Fatal(err)
		}
		_ = pc.SetDeadline(ioDeadline())
		_, _ = fmt.Fprintf(pc, "GET %s HTTP/1.1\r\nHost: x\r\n\r\n", target)
		resp, err := http.ReadResponse(bufio.NewReader(pc), nil)
		_ = pc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("plain request %s: code %d, want 400", target, resp.StatusCode)
		}
	}
	c := socksDial(t, e.socks, []byte{0})
	if code := socksRequest(t, c, 1, 3, domain("fc00::1%x"), 443); code != 8 {
		t.Errorf("SOCKS5 name with a zone: code %d, want 8", code)
	}
	if n := e.b.Tunnel("a").Dials(); n != before {
		t.Errorf("an address with a zone reached the tunnel: %d attempts", n-before)
	}
}

// The destination answered with RST: SOCKS5 returns "connection refused" (5),
// the tunnel is not retried and is not blamed.
func TestRefusedDestinationNotBlamedOnTunnel(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a", "b"}})
	e.b.Tunnel("a").SetMode(upstreamtest.RefuseDest)
	e.b.Tunnel("b").SetMode(upstreamtest.RefuseDest)
	for range 4 {
		c := socksDial(t, e.socks, []byte{0})
		if code := socksRequest(t, c, 1, 3, domain("dst.test"), e.echo); code != 5 {
			t.Fatalf("code %d, want 5", code)
		}
	}
	if e.pool.Retries() != 0 {
		t.Errorf("a destination refusal was retried through another tunnel %d times", e.pool.Retries())
	}
	for _, st := range e.pool.Status() {
		if st.ConnectionsFailed != 0 || st.LastError != "" || st.DestinationRefused != 2 {
			t.Errorf("%s: failed=%d last_error=%q destination_refused=%d", st.Name, st.ConnectionsFailed, st.LastError, st.DestinationRefused)
		}
	}
}

// flakyListener: Accept first returns temporary errors (as with EMFILE).
type flakyListener struct {
	net.Listener
	fails atomic.Int32
}

func (l *flakyListener) Accept() (net.Conn, error) {
	if l.fails.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}
	return l.Listener.Accept()
}

// A temporary Accept error does not stop SOCKS5 for good: accepting is
// retried, readiness does not suffer.
func TestSOCKS5AcceptTemporaryError(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fl := &flakyListener{Listener: raw}
	fl.fails.Store(5)
	go func() { _ = e.srv.ServeSOCKS5(fl) }()
	c := socksDial(t, raw.Addr().String(), []byte{0})
	if code := socksRequest(t, c, 1, 3, domain("dst.test"), e.echo); code != 0 {
		t.Fatalf("after temporary Accept errors: code %d", code)
	}
	echoRoundTrip(t, c)
	if f := e.srv.Failure(); f != "" {
		t.Errorf("a temporary error was taken for a failure: %s", f)
	}
	if v := testutil.ToFloat64(counter(t, e.reg, "watari_proxy_accept_errors_total", "socks5")); v != 5 {
		t.Errorf("watari_proxy_accept_errors_total = %v, want 5", v)
	}
}

// A listener closed not through Shutdown: the proxy reports the failure (the
// instance becomes "not ready") instead of staying silent.
func TestListenerDeathReported(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}})
	for _, serve := range []func(net.Listener) error{e.srv.ServeSOCKS5, e.srv.ServeHTTP} {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- serve(l) }()
		time.Sleep(20 * time.Millisecond)
		_ = l.Close()
		select {
		case err := <-done:
			if err == nil {
				t.Error("stopping the listener returned no error")
			}
		case <-time.After(testwait.Budget(testwait.Default)):
			t.Fatal("the accept loop did not end after the listener was closed")
		}
	}
	if f := e.srv.Failure(); !strings.Contains(f, "listener stopped") {
		t.Errorf("Failure() = %q", f)
	}
	// The readiness reason follows the reader's language; the error cause
	// (a net error) stays as it is.
	prefix, _, _ := strings.Cut(i18n.T(i18n.RU, "proxy.listener_stopped", "proxy", "http", "error", "\x00"), "\x00")
	if ru := e.srv.FailureIn(i18n.RU); ru == e.srv.Failure() || !strings.HasPrefix(ru, prefix) {
		t.Errorf("FailureIn(ru) = %q, want prefix %q", ru, prefix)
	}
}

// blockingDialer: the connection to the destination "hangs" until released
// (like a slow tunnel); it deliberately ignores the request deadline.
type blockingDialer struct {
	release chan struct{}
	entered chan struct{}
	echo    uint16
}

func (d *blockingDialer) Dial(ctx context.Context, _ string, _ uint16) (net.Conn, error) {
	d.entered <- struct{}{}
	<-d.release
	var nd net.Dialer
	return nd.DialContext(context.Background(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(d.echo))))
}

// Shutdown also waits for handlers still connecting to the destination
// (CONNECT, a plain request, SOCKS5): after Shutdown no handler is running, so
// the tunnels may be touched.
func TestShutdownWaitsForDialingHandlers(t *testing.T) {
	cases := map[string]func(t *testing.T, http, socks string){
		"CONNECT": func(t *testing.T, h, _ string) {
			c, _ := net.Dial("tcp", h)
			t.Cleanup(func() { _ = c.Close() })
			_, _ = fmt.Fprintf(c, "CONNECT dst.test:443 HTTP/1.1\r\nHost: dst.test:443\r\n\r\n")
		},
		"plain request": func(t *testing.T, h, _ string) {
			c, _ := net.Dial("tcp", h)
			t.Cleanup(func() { _ = c.Close() })
			_, _ = fmt.Fprintf(c, "GET http://dst.test/ HTTP/1.1\r\nHost: dst.test\r\n\r\n")
		},
		"SOCKS5": func(t *testing.T, _, so string) {
			c := socksDial(t, so, []byte{0})
			var greet [2]byte
			_, _ = io.ReadFull(c, greet[:])
			_, _ = c.Write(append(append([]byte{5, 1, 0, 3}, domain("dst.test")...), 1, 187))
		},
	}
	for name, start := range cases {
		t.Run(name, func(t *testing.T) {
			d := &blockingDialer{release: make(chan struct{}), entered: make(chan struct{}, 1), echo: echoServer(t)}
			pol := proxy.Policy{
				Clients:        netpolicy.NewClients([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}),
				ConnectPorts:   []uint16{443},
				MaxConnections: 10,
				IdleTimeout:    5 * time.Second,
			}
			srv := proxy.New(d, pol, proxy.Options{ReadHeaderTimeout: time.Second}, quietLog())
			hl, _ := net.Listen("tcp", "127.0.0.1:0")
			sl, _ := net.Listen("tcp", "127.0.0.1:0")
			go func() { _ = srv.ServeHTTP(hl) }()
			go func() { _ = srv.ServeSOCKS5(sl) }()
			start(t, hl.Addr().String(), sl.Addr().String())
			select {
			case <-d.entered:
			case <-time.After(testwait.Budget(testwait.Default)):
				t.Fatal("the handler did not get to connecting to the destination")
			}
			done := make(chan struct{})
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				defer cancel()
				srv.Shutdown(ctx)
				close(done)
			}()
			select {
			case <-done:
				close(d.release)
				t.Fatal("Shutdown returned while a handler was connecting to the destination")
			case <-time.After(300 * time.Millisecond):
			}
			close(d.release)
			select {
			case <-done:
			case <-time.After(testwait.Budget(testwait.Default)):
				t.Fatal("Shutdown did not return after the handler finished")
			}
		})
	}
}

// Error responses to HTTP clients: ?lang= and Accept-Language first, then the
// instance language (Policy.Lang), then English. CONNECT clients rarely send
// Accept-Language, so the instance language matters there.
func TestErrorLanguage(t *testing.T) {
	denied := func(l i18n.Lang) string { return i18n.T(l, "proxy.http.connect_port_denied") + "\n" }
	notProxy := func(l i18n.Lang) string { return i18n.T(l, "proxy.http.not_proxy_request") + "\n" }
	connectBody := func(t *testing.T, proxyAddr, accept string) (string, string) {
		t.Helper()
		c, err := net.Dial("tcp", proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(ioDeadline())
		hdr := ""
		if accept != "" {
			hdr = "Accept-Language: " + accept + "\r\n"
		}
		_, _ = fmt.Fprintf(c, "CONNECT dst.test:22 HTTP/1.1\r\nHost: dst.test:22\r\n%s\r\n", hdr)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("code %d, want 403", resp.StatusCode)
		}
		b, _ := io.ReadAll(resp.Body)
		return string(b), resp.Header.Get("Content-Language")
	}

	en := setup(t, opts{upstreams: []string{"a"}})
	if body, cl := connectBody(t, en.http, ""); body != denied(i18n.EN) || cl != "en" {
		t.Errorf("default: %q (%s), want %q", body, cl, denied(i18n.EN))
	}
	if body, _ := connectBody(t, en.http, "ru-RU,ru;q=0.9"); body != denied(i18n.RU) {
		t.Errorf("Accept-Language ru: %q, want %q", body, denied(i18n.RU))
	}

	ru := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) { p.Lang = i18n.RU }})
	if body, cl := connectBody(t, ru.http, ""); body != denied(i18n.RU) || cl != "ru" {
		t.Errorf("instance language ru: %q (%s), want %q", body, cl, denied(i18n.RU))
	}
	if body, _ := connectBody(t, ru.http, "en"); body != denied(i18n.EN) {
		t.Errorf("Accept-Language en over instance ru: %q", body)
	}
	resp, err := http.Get("http://" + ru.http + "/?lang=en")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || string(b) != notProxy(i18n.EN) {
		t.Errorf("?lang=en: %d %q", resp.StatusCode, b)
	}
}

// PolicyFrom takes the instance language from the config, WATARI_LANG first.
func TestPolicyFromLanguage(t *testing.T) {
	t.Setenv(i18n.EnvVar, "")
	c := &config.Config{Language: "ru"}
	if l := proxy.PolicyFrom(c).Lang; l != i18n.RU {
		t.Errorf("config ru: %q", l)
	}
	t.Setenv(i18n.EnvVar, "en")
	if l := proxy.PolicyFrom(c).Lang; l != i18n.EN {
		t.Errorf("WATARI_LANG=en over config ru: %q", l)
	}
}
