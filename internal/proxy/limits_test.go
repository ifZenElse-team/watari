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
)

func waitIdle(t *testing.T, e *env, want int64) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for e.srv.ActiveConnections() != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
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
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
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
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	cl := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}, Timeout: 10 * time.Second}

	start := time.Now()
	resp, err := cl.Get(fmt.Sprintf("http://web.test:%d/", port))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("silent destination: %d, want 504", resp.StatusCode)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("answered after %v with a 150ms timeout", d)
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
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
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
	if !closedWithin(c, 3*time.Second) {
		t.Fatal("an idle keep-alive connection stayed open after idle_timeout was lowered to 100ms")
	}
	waitIdle(t, e, 0)

	// A connection that is busy is not touched by the idle timer: a request
	// right at the edge of the timeout is still answered.
	c2, err := net.Dial("tcp", e.http)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	br2 := bufio.NewReader(c2)
	for range 5 {
		proxyGet(t, c2, br2, u)
		time.Sleep(30 * time.Millisecond)
	}
}
