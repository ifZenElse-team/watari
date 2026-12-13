package controller

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/testwait"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// secretMarker is a string that must not appear in any controller answer:
// the fake instance puts it into fields the controller must not pass on.
const secretMarker = "PrivateKey-SECRET-do-not-leak"

// fakeInstance is a fake egress instance: /status in the real format
// (app.StatusReport), the state is changed by the test.
type fakeInstance struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	rep app.StatusReport
	// fail: answer 500 instead of the state.
	fail bool
	// patch, if set, edits the JSON answer before it is sent (fields the
	// instance type does not have yet, e.g. X_code / X_params).
	patch func(m map[string]any)
	// other, if set, answers the paths other than /status (nil: 404, as
	// an instance without such an endpoint).
	other http.HandlerFunc
	// neverHealthy: an unhealthy upstream reports no successful probe
	// (last_probe_ok_at) — a tunnel that has never been up since the
	// instance started. Otherwise it was up before and is lost (an
	// outage, not the start).
	neverHealthy bool
}

func newFake(t *testing.T, name, version string, ups map[string]bool) *fakeInstance {
	t.Helper()
	f := &fakeInstance{t: t}
	f.rep = app.StatusReport{
		Instance: name, Version: version, Policy: "round_robin",
		StartedAt: time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC),
	}
	f.setUpstreams(ups)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			f.mu.Lock()
			other := f.other
			f.mu.Unlock()
			if other != nil {
				other(w, r)
				return
			}
			http.NotFound(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		// Fields that must not reach the controller's answers: the key path
		// and an unknown field with a "secret".
		raw, _ := json.Marshal(f.rep)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["private_key"] = secretMarker
		if f.patch != nil {
			f.patch(m)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// setUpstreams: name → healthy. A name prefixed with "?" — state unknown.
func (f *fakeInstance) setUpstreams(ups map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rep.Upstreams = nil
	healthy := 0
	for _, n := range slices.Sorted(maps.Keys(ups)) {
		ok := ups[n]
		st := upstream.Status{Name: n, ConfigFile: "/etc/watari/tunnels/" + secretMarker + ".conf", Healthy: ok}
		lat := 40.0 + float64(len(f.rep.Upstreams))*10
		switch {
		case ok:
			st.State = upstream.StateHealthy
			st.ProbeLatencyMs = &lat
			healthy++
		default:
			st.State = upstream.StateUnhealthy
			st.LastError = "dial tcp: i/o timeout"
			at := time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC)
			st.LastErrorAt = &at
			if !f.neverHealthy {
				ok := at.Add(-time.Minute)
				st.LastProbeOKAt = &ok
			}
		}
		f.rep.Upstreams = append(f.rep.Upstreams, st)
	}
	f.rep.HealthyUpstreams = healthy
	f.rep.Ready = healthy > 0 && !f.rep.Stopping
}

func (f *fakeInstance) set(fn func(r *app.StatusReport)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(&f.rep)
}

// setPatch sets the hook that edits the JSON answer (see fakeInstance.patch).
func (f *fakeInstance) setPatch(fn func(m map[string]any)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.patch = fn
}

func (f *fakeInstance) setFail(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = v
}

func (f *fakeInstance) addr() string { return f.srv.Listener.Addr().String() }

// clock is controlled time.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeResolver is a fake DNS.
type fakeResolver struct {
	mu   sync.Mutex
	ips  []string
	err  error
	asks int
}

func (r *fakeResolver) set(ips []string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ips, r.err = ips, err
}

func (r *fakeResolver) LookupHost(_ context.Context, _ string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asks++
	return append([]string(nil), r.ips...), r.err
}

func writeConfig(t *testing.T, path, text string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func staticConfig(expected int, addrs ...string) string {
	return "listen: \"127.0.0.1:0\"\nexpected_instances: " + itoa(expected) + `
upstreams:
  - {name: vpn-1}
  - {name: vpn-2}
discovery:
  static: [` + strings.Join(quote(addrs), ", ") + `]
poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}
check: {max_wait: 5s}
reload: {interval: 1h}
`
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func quote(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = `"` + s + `"`
	}
	return out
}

type testCtl struct {
	*Controller
	clk  *clock
	path string
}

// newCtl creates a controller without the background loop: the test calls
// cycle itself.
func newCtl(t *testing.T, cfgText string, res Resolver) *testCtl {
	t.Helper()
	return newCtlOpts(t, cfgText, Options{Resolver: res})
}

func newCtlOpts(t *testing.T, cfgText string, o Options) *testCtl {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.yaml")
	writeConfig(t, path, cfgText)
	clk := newClock()
	logOut := io.Discard
	if os.Getenv("WATARI_TEST_LOG") != "" {
		logOut = os.Stderr
	}
	if o.LogOutput != nil {
		logOut = o.LogOutput
	}
	o.ConfigPath, o.LogOutput, o.Now, o.Version = path, logOut, clk.Now, "ctl-test"
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	c.started = clk.Now()
	// The fakes answer within milliseconds, but a loaded machine (-race, CI)
	// may take longer than the 500 ms poll.timeout of the test configurations;
	// no test here exercises the timeout itself.
	c.pollTimeoutFloor = testwait.Budget(10 * time.Second)
	t.Cleanup(c.scale.stop)
	return &testCtl{Controller: c, clk: clk, path: path}
}

func (tc *testCtl) cycleNow(t *testing.T) Report {
	t.Helper()
	tc.cycle(t.Context())
	return tc.Report()
}

// serve runs the controller's service port on httptest.
func (tc *testCtl) serve(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(tc.Handler())
	t.Cleanup(s.Close)
	return s
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url) //nolint:gosec,noctx // the test server's address
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// deadAddr is an address nobody listens on.
func deadAddr(t *testing.T) string {
	t.Helper()
	ls, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a := ls.Addr().String()
	_ = ls.Close()
	return a
}

func findInstance(r Report, name string) *InstanceReport {
	for i := range r.Instances {
		if r.Instances[i].Name == name {
			return &r.Instances[i]
		}
	}
	return nil
}

func findUpstream(r Report, name string) *UpstreamReport {
	for i := range r.Upstreams {
		if r.Upstreams[i].Name == name {
			return &r.Upstreams[i]
		}
	}
	return nil
}
