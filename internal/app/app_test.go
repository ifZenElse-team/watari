package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

func probeServer(t *testing.T) int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

type testApp struct {
	*App
	dir string
	b   *upstreamtest.Backend
	cfg string
}

func configText(dir string, probe int, policy string) string {
	return fmt.Sprintf(`
listen: {http: "127.0.0.1:0", socks5: "127.0.0.1:0", admin: "127.0.0.1:0", metrics: "127.0.0.1:0"}
tunnels:
  config_file: %s/{instance}.{upstream}.conf
upstreams:
  - name: a
  - name: b
selection: {policy: %s}
health:
  targets: ["http://probe.test:%d/"]
  interval: 50ms
  timeout: 200ms
proxy:
  allowed_destinations: [127.0.0.0/8]
reload: {interval: 50ms}
log_level: debug
`, dir, policy, probe)
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	// Atomic replacement: first a temporary file, then rename.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func startApp(t *testing.T) *testApp { t.Helper(); return startAppWith(t, "", nil) }

// startAppWith starts an instance whose configuration file ends with extra
// and whose log goes to logTo (nil: discarded).
func startAppWith(t *testing.T, extra string, logTo io.Writer) *testApp {
	t.Helper()
	dir := t.TempDir()
	probe := probeServer(t)
	cfg := filepath.Join(dir, "config.yaml")
	writeFile(t, cfg, configText(dir, probe, "round_robin")+extra)
	writeFile(t, filepath.Join(dir, "egress-0.a.conf"), "fake:a")
	writeFile(t, filepath.Join(dir, "egress-0.b.conf"), "fake:b")
	// The key of another instance must not be used.
	writeFile(t, filepath.Join(dir, "egress-1.a.conf"), "fake:a-of-egress-1")

	b := upstreamtest.NewBackend()
	logOut := io.Discard
	if os.Getenv("WATARI_TEST_LOG") != "" {
		logOut = os.Stderr
	}
	if logTo != nil {
		logOut = logTo
	}
	a, err := New(Options{
		ConfigPath: cfg,
		LogOutput:  logOut,
		Getenv:     func(k string) string { return map[string]string{"WATARI_INSTANCE": "egress-0"}[k] },
		Backend:    b,
		Registry:   prometheus.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		a.Shutdown(ctx)
	})
	return &testApp{App: a, dir: dir, b: b, cfg: cfg}
}

func (ta *testApp) get(t *testing.T, path string) (int, string) {
	t.Helper()
	resp, err := http.Get("http://" + ta.Addr("admin") + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (ta *testApp) status(t *testing.T) StatusReport {
	t.Helper()
	_, body := ta.get(t, "/status")
	var r StatusReport
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("/status: %v\n%s", err, body)
	}
	return r
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func upstreamState(r StatusReport, name string) upstream.Status {
	for _, u := range r.Upstreams {
		if u.Name == name {
			return u
		}
	}
	return upstream.Status{}
}

func TestStartReadyStatusMetrics(t *testing.T) {
	ta := startApp(t)
	if code, _ := ta.get(t, "/healthz"); code != 200 {
		t.Errorf("/healthz %d", code)
	}
	waitFor(t, "readiness", func() bool { code, _ := ta.get(t, "/readyz"); return code == 200 })
	waitFor(t, "both healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	r := ta.status(t)
	if r.Instance != "egress-0" || r.HealthyUpstreams != 2 || !r.Ready || len(r.Upstreams) != 2 {
		t.Errorf("/status: %+v", r)
	}
	if got := ta.b.Tunnel("a").Key; got != "fake:a" {
		t.Errorf("the instance took another instance's key: %q", got)
	}
	if u := upstreamState(r, "a"); !strings.HasSuffix(u.ConfigFile, "egress-0.a.conf") || u.State != upstream.StateHealthy {
		t.Errorf("upstream a: %+v", u)
	}
	_, metrics := ta.get(t, "/metrics")
	for _, want := range []string{
		`watari_upstream_healthy{upstream="a"} 1`,
		`watari_build_info{instance="egress-0"`,
		`watari_config_last_reload_success 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %q in /metrics", want)
		}
	}
}

func TestReloadKeysAndConfig(t *testing.T) {
	ta := startApp(t)
	waitFor(t, "both healthy", func() bool { return ta.pool.HealthyCount() == 2 })
	ta0 := ta.b.Tunnel("a")

	// 1. Key b changed: only b is restarted.
	writeFile(t, filepath.Join(ta.dir, "egress-0.b.conf"), "fake:b2")
	waitFor(t, "b restarted", func() bool { return ta.b.Starts("b") == 2 })
	if ta.b.Starts("a") != 1 || ta0.Closed() {
		t.Error("a was touched when key b changed")
	}

	// 2. A broken configuration is not applied; the error is in the metric and /status.
	writeFile(t, ta.cfg, configText(ta.dir, 1, "bogus_key"))
	waitFor(t, "reload error", func() bool { return !ta.status(t).Reload.OK })
	r := ta.status(t)
	if !strings.Contains(r.Reload.LastError, "bogus_key") {
		t.Errorf("the error is not shown: %+v", r.Reload)
	}
	_, metrics := ta.get(t, "/metrics")
	if !strings.Contains(metrics, `watari_config_reloads_total{result="error",source="config"} 1`) ||
		!strings.Contains(metrics, "watari_config_last_reload_success 0") {
		t.Errorf("reload error metrics:\n%s", grep(metrics, "watari_config"))
	}
	if ta.pool.HealthyCount() != 2 || ta.b.Starts("a") != 1 {
		t.Error("a broken configuration affected the tunnels")
	}

	// 3. A valid configuration with another policy is applied; tunnels are not touched.
	probe := ta.pool.Settings().Targets[0].Port
	writeFile(t, ta.cfg, strings.Replace(configText(ta.dir, 0, "least_latency"), "probe.test:0/", "probe.test:"+probe+"/", 1))
	waitFor(t, "new policy", func() bool { return ta.status(t).Policy == "least_latency" })
	if !ta.status(t).Reload.OK {
		t.Error("reload.ok=false after a valid configuration")
	}
	if ta.b.Starts("a") != 1 || ta.b.Starts("b") != 2 {
		t.Errorf("the policy change restarted tunnels: a=%d b=%d", ta.b.Starts("a"), ta.b.Starts("b"))
	}

	// 4. A broken key a: the previous tunnel keeps working.
	writeFile(t, filepath.Join(ta.dir, "egress-0.a.conf"), "invalid")
	waitFor(t, "key a rejected", func() bool {
		return strings.Contains(upstreamState(ta.status(t), "a").Problem, "the previous one is in use")
	})
	if ta0.Closed() || !upstreamState(ta.status(t), "a").Healthy {
		t.Error("a broken key closed a working tunnel")
	}
	_, metrics = ta.get(t, "/metrics")
	if !strings.Contains(metrics, `watari_config_reloads_total{result="error",source="tunnel"} 1`) {
		t.Errorf("the key error is not in the metric:\n%s", grep(metrics, "watari_config"))
	}

	// 5. Key a removed: the upstream is unavailable, the service is ready thanks to b.
	if err := os.Remove(filepath.Join(ta.dir, "egress-0.a.conf")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a unavailable", func() bool { return upstreamState(ta.status(t), "a").State == upstream.StateUnavailable })
	if code, _ := ta.get(t, "/readyz"); code != 200 {
		t.Error("with one healthy upstream the service must be ready")
	}

	// 6. The key is back: the tunnel is up.
	writeFile(t, filepath.Join(ta.dir, "egress-0.a.conf"), "fake:a")
	waitFor(t, "a healthy again", func() bool { return upstreamState(ta.status(t), "a").Healthy })
}

// Kubernetes updates a mounted secret by swapping the ..data symlink.
func TestReloadSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	probe := probeServer(t)
	for _, v := range []string{"v1", "v2"} {
		if err := os.MkdirAll(filepath.Join(dir, v), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, v, "egress-0.a.conf"), "fake:a-"+v)
		writeFile(t, filepath.Join(dir, v, "egress-0.b.conf"), "fake:b")
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.Symlink("v1", filepath.Join(dir, "..data")))
	keys := filepath.Join(dir, "keys")
	must(os.MkdirAll(keys, 0o700))
	for _, f := range []string{"egress-0.a.conf", "egress-0.b.conf"} {
		must(os.Symlink(filepath.Join("..", "..data", f), filepath.Join(keys, f)))
	}
	cfg := filepath.Join(dir, "config.yaml")
	writeFile(t, cfg, configText(keys, probe, "round_robin"))
	b := upstreamtest.NewBackend()
	a, err := New(Options{ConfigPath: cfg, LogOutput: io.Discard, Backend: b, Registry: prometheus.NewRegistry(),
		Getenv: func(string) string { return "" }, Hostname: func() (string, error) { return "egress-0", nil }})
	must(err)
	must(a.Start(t.Context()))
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		a.Shutdown(ctx)
	}()
	waitFor(t, "a up", func() bool { return b.Tunnel("a") != nil })
	if b.Tunnel("a").Key != "fake:a-v1" {
		t.Fatal(b.Tunnel("a").Key)
	}
	// The swap: a new symlink next to it and rename over it, as kubelet does.
	must(os.Symlink("v2", filepath.Join(dir, "..data_tmp")))
	must(os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")))
	waitFor(t, "a with the new key", func() bool { return b.Tunnel("a").Key == "fake:a-v2" })
	if b.Starts("b") != 1 {
		t.Error("b did not change but was restarted")
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "c.yaml")
	writeFile(t, cfg, "upstreams: []\n")
	if _, err := New(Options{ConfigPath: cfg, LogOutput: io.Discard}); err == nil {
		t.Error("an empty upstream list must fail the start")
	}
	if _, err := New(Options{ConfigPath: filepath.Join(dir, "nope.yaml"), LogOutput: io.Discard}); err == nil {
		t.Error("a missing file must be an error")
	}
}

func TestShutdownNotReady(t *testing.T) {
	ta := startApp(t)
	waitFor(t, "readiness", func() bool { ok, _ := ta.readyState(); return ok })
	ta.stopping.Store(true)
	if ok, why := ta.readyState(); ok || why.Key != "app.ready.stopping" {
		t.Errorf("while shutting down: %v %q", ok, why)
	}
	ta.stopping.Store(false)
}

func grep(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// Redis is only needed for notifications: an unavailable Redis does not affect start and readiness.
func TestRedisDownDoesNotAffectReadiness(t *testing.T) {
	dir := t.TempDir()
	probe := probeServer(t)
	writeFile(t, filepath.Join(dir, "token"), "123:not-real")
	cfg := filepath.Join(dir, "config.yaml")
	writeFile(t, cfg, configText(dir, probe, "round_robin")+fmt.Sprintf(`
notify:
  telegram:
    enabled: true
    token_file: %s/token
    chat_id: "-1"
    api_url: http://127.0.0.1:1
  queue:
    store: redis
    redis: {addr: "127.0.0.1:1", timeout: 100ms}
`, dir))
	writeFile(t, filepath.Join(dir, "egress-0.a.conf"), "fake:a")
	writeFile(t, filepath.Join(dir, "egress-0.b.conf"), "fake:b")
	a, err := New(Options{ConfigPath: cfg, LogOutput: io.Discard, Backend: upstreamtest.NewBackend(), Registry: prometheus.NewRegistry(),
		Getenv: func(string) string { return "egress-0" }})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		a.Shutdown(ctx)
	}()
	ta := &testApp{App: a}
	waitFor(t, "readiness", func() bool { code, _ := ta.get(t, "/readyz"); return code == 200 })
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("readiness after %v: did it wait for Redis?", d)
	}
	r := ta.status(t)
	if !r.Notify.Enabled || r.Notify.Store != "redis" || r.Notify.ActiveStore != "memory" {
		t.Errorf("/status notify: %+v", r.Notify)
	}
}

// The metrics port serves the same /metrics as the service port and nothing
// else: no /status, no probes, no PUT /v1/tunnels/{upstream}.
func TestMetricsPortServesOnlyMetrics(t *testing.T) {
	ta := startApp(t)
	base := "http://" + ta.Addr("metrics")
	if ta.Addr("metrics") == "" || ta.Addr("metrics") == ta.Addr("admin") {
		t.Fatalf("metrics address %q, admin %q", ta.Addr("metrics"), ta.Addr("admin"))
	}
	do := func(method, path string) (int, string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, base+path, strings.NewReader("{}"))
		req.Header.Set(HeaderController, "egress-controller-0")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	code, body := do(http.MethodGet, "/metrics")
	if code != 200 || !strings.Contains(body, `watari_build_info{instance="egress-0"`) {
		t.Errorf("GET /metrics on the metrics port: %d\n%s", code, grep(body, "watari_build_info"))
	}
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/status", 404},
		{http.MethodGet, "/healthz", 404},
		{http.MethodGet, "/readyz", 404},
		{http.MethodGet, "/", 404},
		{http.MethodPut, "/v1/tunnels/a", 404},
		{http.MethodPut, "/metrics", 405},
	} {
		if code, _ := do(c.method, c.path); code != c.want {
			t.Errorf("%s %s on the metrics port: %d, want %d", c.method, c.path, code, c.want)
		}
	}
	// The service port still has /metrics.
	if code, _ := ta.get(t, "/metrics"); code != 200 {
		t.Errorf("/metrics on the service port: %d", code)
	}
}

// Without listen.metrics there is no metrics listener.
func TestMetricsPortOffByDefault(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	text := strings.Replace(configText(dir, probeServer(t), "round_robin"), `, metrics: "127.0.0.1:0"`, "", 1)
	if strings.Contains(text, "metrics:") {
		t.Fatal("the test config still sets listen.metrics")
	}
	writeFile(t, cfg, text)
	writeFile(t, filepath.Join(dir, "egress-0.a.conf"), "fake:a")
	writeFile(t, filepath.Join(dir, "egress-0.b.conf"), "fake:b")
	a, err := New(Options{
		ConfigPath: cfg,
		LogOutput:  io.Discard,
		Getenv:     func(k string) string { return map[string]string{"WATARI_INSTANCE": "egress-0"}[k] },
		Backend:    upstreamtest.NewBackend(),
		Registry:   prometheus.NewRegistry(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		a.Shutdown(ctx)
	}()
	if a.Addr("metrics") != "" || a.metrics != nil {
		t.Errorf("metrics listener without listen.metrics: %q", a.Addr("metrics"))
	}
}
