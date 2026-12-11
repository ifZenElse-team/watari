package app

// An integration test with a real AmneziaWG tunnel. It runs only locally,
// when the path to a client config is set:
//
//	EGRESS_IT_CONFIG=/path/to/client.conf EGRESS_IT_EXPECT_IP=<exit address> \
//	  go test -run Integration -v ./internal/app/
//
// One key cannot be used from two places at once: do not run the test in
// parallel with another process on the same config. The test does not copy
// the key file, it links to it with a symlink.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/upstream"
)

// deadConf is a config with made-up keys and an unreachable server (TEST-NET-1).
func deadConf(t *testing.T, path string) {
	t.Helper()
	key := func() string {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		return base64.StdEncoding.EncodeToString(b)
	}
	src := fmt.Sprintf("[Interface]\nAddress = 10.99.0.2/32\nPrivateKey = %s\nJc = 3\nJmin = 10\nJmax = 50\n\n"+
		"[Peer]\nPublicKey = %s\nAllowedIPs = 0.0.0.0/0\nEndpoint = 192.0.2.1:51820\nPersistentKeepalive = 25\n", key(), key())
	writeFile(t, path, src)
}

func TestIntegrationRealTunnel(t *testing.T) {
	real := os.Getenv("EGRESS_IT_CONFIG")
	if real == "" {
		t.Skip("EGRESS_IT_CONFIG is not set, integration test skipped")
	}
	expectIP := os.Getenv("EGRESS_IT_EXPECT_IP") // empty: only checks that the answer is an address
	dir := t.TempDir()
	deadConf(t, filepath.Join(dir, "dead.conf"))
	deadConf(t, filepath.Join(dir, "dead2.conf"))
	// main is a symlink to the real config; swapping the symlink models an
	// upstream failure and recovery (as Kubernetes updates a secret).
	link := filepath.Join(dir, "main.conf")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	writeFile(t, cfgPath, fmt.Sprintf(`
instance: it
listen: {http: "127.0.0.1:0", socks5: "127.0.0.1:0", admin: "127.0.0.1:0"}
upstreams:
  - name: main
    config_file: %s
  - name: dead
    config_file: %s/dead.conf
health:
  interval: 2s
  timeout: 4s
reload: {interval: 200ms}
log_level: debug
`, link, dir))

	logBuf := &syncWriter{}
	logOut := io.Writer(logBuf)
	if os.Getenv("EGRESS_TEST_LOG") != "" {
		logOut = os.Stderr
	}
	a, err := New(Options{ConfigPath: cfgPath, LogOutput: logOut, Registry: prometheus.NewRegistry()})
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a.Shutdown(ctx)
	}()
	ta := &testApp{App: a, dir: dir, cfg: cfgPath}

	waitLong(t, "readiness", 20*time.Second, func() bool { code, _ := ta.get(t, "/readyz"); return code == 200 })
	t.Logf("ready %v after start", time.Since(started).Round(time.Millisecond))

	st := upstreamState(ta.status(t), "main")
	if !st.Healthy || st.LastHandshakeAt == nil || st.HandshakeAgeSeconds == nil || st.ProbeLatencyMs == nil {
		t.Fatalf("main: %+v", st)
	}
	t.Logf("main: probe latency %.0f ms, handshake %.1f s ago", *st.ProbeLatencyMs, *st.HandshakeAgeSeconds)

	httpClient := proxiedClient("http://" + a.Addr("http"))
	socksClient := socksHTTPClient(a.Addr("socks5"))
	for name, cl := range map[string]*http.Client{"HTTP proxy": httpClient, "SOCKS5": socksClient} {
		ip, err := fetch(cl, "https://api.ipify.org")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if net.ParseIP(ip) == nil || (expectIP != "" && ip != expectIP) {
			t.Fatalf("%s: exit address %q, want %q", name, ip, expectIP)
		}
		t.Logf("%s: exit address %s", name, ip)
	}

	// The unreachable server is marked unhealthy, requests go through the working one.
	waitLong(t, "dead unhealthy", 20*time.Second, func() bool {
		return upstreamState(ta.status(t), "dead").State == upstream.StateUnhealthy
	})
	for i := range 10 {
		if _, err := fetch(httpClient, "https://api.telegram.org/"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if st := upstreamState(ta.status(t), "main"); st.ConnectionsTotal < 12 || st.BytesIn == 0 {
		t.Errorf("main counters: %+v", st)
	}
	if st := upstreamState(ta.status(t), "dead"); st.ConnectionsTotal != 0 {
		t.Errorf("connections went through the unhealthy dead: %+v", st)
	}

	// Failure: the main key is swapped for a broken one; the service is not ready, the client gets 503.
	swap(t, link, filepath.Join(dir, "dead2.conf"))
	tFail := time.Now()
	waitLong(t, "not ready after the failure", 20*time.Second, func() bool { code, _ := ta.get(t, "/readyz"); return code == 503 })
	t.Logf("failure detected in %v", time.Since(tFail).Round(time.Millisecond))
	resp, err := httpClient.Get("http://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("without healthy tunnels: code %d, want 503", resp.StatusCode)
	}

	// Recovery: the real key is back.
	swap(t, link, real)
	tRec := time.Now()
	waitLong(t, "ready after recovery", 20*time.Second, func() bool { code, _ := ta.get(t, "/readyz"); return code == 200 })
	t.Logf("recovery in %v", time.Since(tRec).Round(time.Millisecond))
	if ip, err := fetch(httpClient, "https://api.ipify.org"); err != nil || (expectIP != "" && ip != expectIP) {
		t.Fatalf("after recovery: %q %v", ip, err)
	}

	_, metrics := ta.get(t, "/metrics")
	for _, want := range []string{`egress_upstream_healthy{upstream="main"} 1`, `egress_upstream_healthy{upstream="dead"} 0`,
		`egress_proxy_connections_total{proxy="socks5",result="ok"}`, `egress_config_reloads_total{result="success",source="tunnel"}`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %q in /metrics", want)
		}
	}
	// Keys must get into neither the log nor /status.
	keyB64 := privateKeyOf(t, real)
	_, status := ta.get(t, "/status")
	if strings.Contains(logBuf.String(), keyB64) || strings.Contains(status, keyB64) || strings.Contains(metrics, keyB64) {
		t.Error("the private key got into the log, /status or /metrics")
	}
}

func privateKeyOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the path comes from a test variable
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "PrivateKey" {
			return strings.TrimSpace(v)
		}
	}
	t.Fatal("no PrivateKey")
	return ""
}

func swap(t *testing.T, link, target string) {
	t.Helper()
	tmp := link + ".new"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
}

func waitLong(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v: %s", d, what)
}

func fetch(cl *http.Client, u string) (string, error) {
	resp, err := cl.Get(u)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 500 {
		return "", fmt.Errorf("code %d", resp.StatusCode)
	}
	return strings.TrimSpace(string(b)), nil
}

func proxiedClient(proxy string) *http.Client {
	pu, _ := url.Parse(proxy)
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu), DisableKeepAlives: true}}
}

// socksHTTPClient is an HTTP client over SOCKS5 that passes the host name (like curl --socks5-hostname).
func socksHTTPClient(addr string) *http.Client {
	dial := func(ctx context.Context, _, target string) (net.Conn, error) {
		host, portS, err := net.SplitHostPort(target)
		if err != nil {
			return nil, err
		}
		var port uint16
		_, _ = fmt.Sscan(portS, &port)
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		req := []byte{5, 1, 0, 5, 1, 0, 3, byte(len(host))}
		req = append(req, host...)
		req = binary.BigEndian.AppendUint16(req, port)
		if _, err := c.Write(req); err != nil {
			_ = c.Close()
			return nil, err
		}
		var rep [12]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil {
			_ = c.Close()
			return nil, err
		}
		if rep[1] != 0 || rep[3] != 0 {
			_ = c.Close()
			return nil, fmt.Errorf("SOCKS5: method %d, code %d", rep[1], rep[3])
		}
		return c, nil
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
}

type syncWriter struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
