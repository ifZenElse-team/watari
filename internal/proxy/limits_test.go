package proxy_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/proxy"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

func waitIdle(t *testing.T, e *env, want int64) {
	t.Helper()
	testwait.Poll(t, testwait.Default, func() bool { return e.srv.ActiveConnections() == want })
	if got := e.srv.ActiveConnections(); got != want {
		t.Fatalf("active connections: %d, want %d", got, want)
	}
}

// One client address cannot hold more than proxy.max_connections_per_client
// connections, whatever the protocol: the next one is refused with 503 and a
// text that says why (HTTP) or a SOCKS5 failure reply, and is counted as
// client_limit. A released connection frees the place.
func TestPerClientLimit(t *testing.T) {
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) {
		p.MaxPerClient, p.Lang = 2, i18n.EN
	}})
	target := "dst.test:" + strconv.Itoa(int(e.echo))
	code, c1 := connect(t, e.http, target)
	if code != 200 {
		t.Fatal(code)
	}
	s1 := socksDial(t, e.socks, []byte{0})
	if code := socksRequest(t, s1, 1, 3, domain("dst.test"), e.echo); code != 0 {
		t.Fatalf("SOCKS5 within the limit: code %d", code)
	}

	// HTTP over the limit: 503 with the reason.
	c, err := net.Dial("tcp", e.http)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(ioDeadline())
	_, _ = fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "max_connections_per_client") {
		t.Fatalf("HTTP over the per-client limit: %d %q", resp.StatusCode, body)
	}
	// SOCKS5 over the limit: a "general failure" reply, not a reset.
	s2 := socksDial(t, e.socks, []byte{0})
	if code := socksRequest(t, s2, 1, 3, domain("dst.test"), e.echo); code != 1 {
		t.Fatalf("SOCKS5 over the per-client limit: code %d, want 1", code)
	}
	for _, kind := range []string{"http", "socks5"} {
		if v := testutil.ToFloat64(counter(t, e.reg, "egress_proxy_connections_total", kind, "client_limit")); v != 1 {
			t.Errorf("client_limit metric of %s = %v", kind, v)
		}
	}
	// The connections within the limit are not affected.
	echoRoundTrip(t, c1)
	echoRoundTrip(t, s1)

	_ = c1.Close()
	waitIdle(t, e, 1)
	if code, _ := connect(t, e.http, target); code != 200 {
		t.Fatalf("after a release: %d", code)
	}

	// The limit follows a reload; 0 turns it off.
	p := e.policy
	p.MaxPerClient = 0
	e.srv.SetPolicy(p)
	for range 3 {
		if code, _ := connect(t, e.http, target); code != 200 {
			t.Fatalf("without the limit: %d", code)
		}
	}
}

// syncWriter collects log output from several goroutines.
type syncWriter struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// A client hammering at its limit does not flood the log: one line per
// interval, with the number of refusals.
func TestPerClientLimitLogRateLimited(t *testing.T) {
	var logs syncWriter
	e := setup(t, opts{upstreams: []string{"a"}})
	p := e.policy
	p.MaxPerClient = 1
	srv := proxy.New(e.pool, p, proxy.Options{ReadHeaderTimeout: time.Second}, slog.New(slog.NewTextHandler(&logs, nil)))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeHTTP(l) }()
	defer srv.Shutdown(t.Context())
	target := "dst.test:" + strconv.Itoa(int(e.echo))
	if code, _ := connect(t, l.Addr().String(), target); code != 200 {
		t.Fatal(code)
	}
	for range 20 {
		if code, _ := connect(t, l.Addr().String(), target); code != http.StatusServiceUnavailable {
			t.Fatalf("over the limit: %d", code)
		}
	}
	if n := strings.Count(logs.String(), "connection limit of one client address exceeded"); n != 1 {
		t.Fatalf("%d log lines for 20 refusals, want 1:\n%s", n, logs.String())
	}
}

// Both limits are opt-in: by default there is no per-client limit and no
// response header timeout; an explicit value wins (0: no limit); a negative
// one is a configuration error.
func TestPerClientLimitFromConfig(t *testing.T) {
	cfg := config.Default()
	if got := proxy.PolicyFrom(&cfg).MaxPerClient; got != 0 {
		t.Errorf("default: %d, want 0 (no limit)", got)
	}
	if got := proxy.PolicyFrom(&cfg).ResponseHeaderTimeout; got != 0 {
		t.Errorf("default response_header_timeout: %v, want 0 (no limit)", got)
	}
	for _, v := range []int{0, 7} {
		cfg.Proxy.MaxConnectionsPerClient = &v
		if got := proxy.PolicyFrom(&cfg).MaxPerClient; got != v {
			t.Errorf("explicit %d: %d", v, got)
		}
	}
	base := "upstreams: [{name: a}]\n"
	if _, err := config.Parse([]byte(base + "proxy: {max_connections_per_client: -1}\n")); err == nil || !strings.Contains(err.Error(), "proxy.max_connections_per_client") {
		t.Errorf("negative limit: %v", err)
	}
	if _, err := config.Parse([]byte(base + "proxy: {response_header_timeout: -1s}\n")); err == nil || !strings.Contains(err.Error(), "proxy.response_header_timeout") {
		t.Errorf("negative response_header_timeout: %v", err)
	}
	c, err := config.Parse([]byte(base + "proxy: {response_header_timeout: 0s}\n"))
	if err != nil {
		t.Fatalf("zero response_header_timeout (no limit): %v", err)
	}
	if c.Proxy.PerClientLimit() != 0 || c.Proxy.ResponseHeaderTimeout.D() != 0 {
		t.Errorf("parsed: %d %v", c.Proxy.PerClientLimit(), c.Proxy.ResponseHeaderTimeout)
	}
	c, err = config.Parse([]byte(base + "proxy: {max_connections_per_client: 300, response_header_timeout: 5s}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Proxy.PerClientLimit() != 300 || c.Proxy.ResponseHeaderTimeout.D() != 5*time.Second {
		t.Errorf("parsed: %d %v", c.Proxy.PerClientLimit(), c.Proxy.ResponseHeaderTimeout)
	}
}

// A destination that accepts a plain HTTP request and never answers does not
// hold the client forever: 504 after proxy.response_header_timeout. The
// value follows a reload.
func TestResponseHeaderTimeout(t *testing.T) {
	release := make(chan struct{})
	delay := make(chan time.Duration, 1)
	arrived := make(chan time.Time, 2) // when the request reached the destination
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- time.Now()
		select {
		case d := <-delay:
			time.Sleep(d)
			_, _ = io.WriteString(w, "late answer")
		default:
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	defer web.Close()
	defer close(release)
	port := web.Listener.Addr().(*net.TCPAddr).Port
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) { p.ResponseHeaderTimeout = 150 * time.Millisecond }})
	pu, _ := url.Parse("http://" + e.http)
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: testwait.Budget(testwait.Default)}

	resp, err := cl.Get(fmt.Sprintf("http://web.test:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("silent destination: %d, want 504", resp.StatusCode)
	}
	// The 504 is the response header timeout, not a connect timeout: the
	// request reached the destination, and the answer came soon after (the
	// time to connect, which a loaded machine stretches, is not counted;
	// the handler of the destination may itself start a little late).
	answered := time.Now()
	select {
	case at := <-arrived:
		if d := answered.Sub(at); d > 5*time.Second {
			t.Fatalf("answered %v after the request reached the destination, with a 150ms timeout", d)
		}
	case <-time.After(testwait.Budget(testwait.Default)):
		t.Fatal("504 without the request reaching the destination")
	}
	if v := testutil.ToFloat64(counter(t, e.reg, "egress_proxy_connections_total", "http", "timeout")); v != 1 {
		t.Errorf("timeout metric = %v", v)
	}

	// After a reload with a longer timeout a slow answer gets through.
	p := e.policy
	p.ResponseHeaderTimeout = 10 * time.Second
	e.srv.SetPolicy(p)
	delay <- 400 * time.Millisecond
	resp, err = cl.Get(fmt.Sprintf("http://web.test:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "late answer" {
		t.Fatalf("after the reload: %d %q", resp.StatusCode, body)
	}
}

// proxyGet sends one keep-alive request over an open proxy connection.
func proxyGet(t *testing.T, c net.Conn, br *bufio.Reader, u string) {
	t.Helper()
	_ = c.SetDeadline(ioDeadline())
	_, _ = fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: web.test\r\n\r\n", u)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	_ = c.SetDeadline(time.Time{})
}

// closedWithin reports whether the server closes the connection within d.
func closedWithin(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := c.Read(make([]byte, 1))
	var ne net.Error
	return err != nil && (!errors.As(err, &ne) || !ne.Timeout())
}

// proxy.idle_timeout also closes a keep-alive connection of the HTTP proxy
// that sits between requests, and a changed value applies after a reload
// (the server used to keep the value it started with).
func TestKeepAliveIdleTimeoutFollowsReload(t *testing.T) {
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer web.Close()
	u := fmt.Sprintf("http://web.test:%d/", web.Listener.Addr().(*net.TCPAddr).Port)
	e := setup(t, opts{upstreams: []string{"a"}, policy: func(p *proxy.Policy) { p.IdleTimeout = time.Minute }})

	c, err := net.Dial("tcp", e.http)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	proxyGet(t, c, br, u)
	if closedWithin(c, 300*time.Millisecond) {
		t.Fatal("closed after 300ms with idle_timeout 1m")
	}

	p := e.policy
	p.IdleTimeout = 100 * time.Millisecond
	e.srv.SetPolicy(p)
	// The next request is served, and the idle period after it uses the new value.
	proxyGet(t, c, br, u)
	if !closedWithin(c, testwait.Budget(testwait.Default)) {
		t.Fatal("an idle keep-alive connection stayed open after idle_timeout was lowered to 100ms")
	}
	waitIdle(t, e, 0)

	// A connection that is busy is not touched by the idle timer: a request
	// that arrives right at the edge of the timeout stops the timer, and its
	// expiry after that does not close the connection. The timers are the
	// test's own here (in real time "right at the edge" is a race with the
	// scheduler): the test decides when a timer expires.
	timers := &fakeTimers{}
	srv := proxy.New(e.pool, p, proxy.Options{ReadHeaderTimeout: time.Second}, quietLog())
	proxy.SetIdleTimers(srv, timers.after)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.ServeHTTP(l) }()
	defer srv.Shutdown(t.Context())
	c2, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	br2 := bufio.NewReader(c2)
	proxyGet(t, c2, br2, u)
	for range 4 {
		// The connection went idle after the response: a timer of the
		// current idle_timeout runs.
		testwait.For(t, "the idle timer started", func() bool { return timers.armed() == 1 })
		before := timers.list()
		if d := before[len(before)-1].d; d != 100*time.Millisecond {
			t.Fatalf("idle timer of %v, want the reloaded 100ms", d)
		}
		proxyGet(t, c2, br2, u) // the next request arrives before the timer expires...
		timers.fire(before)     // ...and the timer expires right after it
		if closedWithin(c2, 50*time.Millisecond) {
			t.Fatal("a connection that received a request was closed by the idle timer started before it")
		}
	}
	// Without a request the timer does close the connection.
	testwait.For(t, "the idle timer started", func() bool { return timers.armed() == 1 })
	timers.fire(timers.list())
	if !closedWithin(c2, testwait.Budget(testwait.Default)) {
		t.Fatal("the expired idle timer did not close the connection")
	}
}

// fakeTimers are idle timers that expire when the test says so.
type fakeTimers struct {
	mu sync.Mutex
	ts []*fakeTimer
}

type fakeTimer struct {
	owner *fakeTimers
	d     time.Duration
	f     func()
	done  bool // stopped or fired
}

func (ft *fakeTimers) after(d time.Duration, f func()) interface{ Stop() bool } {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	t := &fakeTimer{owner: ft, d: d, f: f}
	ft.ts = append(ft.ts, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.owner.mu.Lock()
	defer t.owner.mu.Unlock()
	was := !t.done
	t.done = true
	return was
}

// list is every timer started so far.
func (ft *fakeTimers) list() []*fakeTimer {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return append([]*fakeTimer(nil), ft.ts...)
}

// armed is the number of timers neither stopped nor fired.
func (ft *fakeTimers) armed() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	n := 0
	for _, t := range ft.ts {
		if !t.done {
			n++
		}
	}
	return n
}

// fire expires the timers of ts that are still armed.
func (ft *fakeTimers) fire(ts []*fakeTimer) {
	for _, t := range ts {
		ft.mu.Lock()
		run := !t.done
		t.done = true
		ft.mu.Unlock()
		if run {
			t.f()
		}
	}
}
