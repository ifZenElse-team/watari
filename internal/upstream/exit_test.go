package upstream_test

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/testwait"
	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

func TestParseExit(t *testing.T) {
	trace := "fl=123f\nh=www.cloudflare.com\nip=203.0.113.56\nts=1765286400.1\nvisit_scheme=https\nuag=watari-probe/1\ncolo=ARN\nsliver=none\nhttp=http/1.1\nloc=SE\ntls=TLSv1.3\nsni=plaintext\nwarp=off\ngateway=off\nrbi=off\nkex=X25519\n"
	jf := config.ExitJSONFields{IP: "ip", Country: "country_iso", Colo: "pop"}
	cases := []struct {
		name, format, body string
		fields             config.ExitJSONFields
		want               upstream.ExitInfo
		bad                bool
	}{
		{"cloudflare", config.ExitFormatCloudflareTrace, trace, config.ExitJSONFields{}, upstream.ExitInfo{IP: "203.0.113.56", Country: "SE", Colo: "ARN"}, false},
		{"cloudflare v6", config.ExitFormatCloudflareTrace, "ip=2001:db8::5\nloc=nl\n", config.ExitJSONFields{}, upstream.ExitInfo{IP: "2001:db8::5", Country: "NL"}, false},
		{"cloudflare without ip", config.ExitFormatCloudflareTrace, "loc=SE\ncolo=ARN\n", config.ExitJSONFields{}, upstream.ExitInfo{}, true},
		{"cloudflare garbage country", config.ExitFormatCloudflareTrace, "ip=192.0.2.1\nloc=Sweden\ncolo=<script>\n", config.ExitJSONFields{}, upstream.ExitInfo{IP: "192.0.2.1"}, false},
		{"plain", config.ExitFormatPlainIP, " 192.0.2.7\n", config.ExitJSONFields{}, upstream.ExitInfo{IP: "192.0.2.7"}, false},
		{"plain html", config.ExitFormatPlainIP, "<html>", config.ExitJSONFields{}, upstream.ExitInfo{}, true},
		{"json", config.ExitFormatJSON, `{"ip":"192.0.2.8","country_iso":"fr","pop":"CDG","asn":1}`, jf, upstream.ExitInfo{IP: "192.0.2.8", Country: "FR", Colo: "CDG"}, false},
		{"json not an object", config.ExitFormatJSON, `[1]`, jf, upstream.ExitInfo{}, true},
		{"json without ip", config.ExitFormatJSON, `{"country_iso":"FR"}`, jf, upstream.ExitInfo{}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := upstream.ParseExit(c.format, c.fields, []byte(c.body))
			if (err != nil) != c.bad || got != c.want {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}

// exitServer is an exit detection service: it answers with the given body or 500.
type exitServer struct {
	mu    sync.Mutex
	body  string
	fail  bool
	calls int
	port  int
}

func newExitServer(t *testing.T, body string) *exitServer {
	t.Helper()
	e := &exitServer{body: body}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.calls++
		if e.fail {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(e.body))
	}))
	t.Cleanup(srv.Close)
	e.port = srv.Listener.Addr().(*net.TCPAddr).Port
	return e
}

func (e *exitServer) set(body string, fail bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.body, e.fail = body, fail
}

func (e *exitServer) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls
}

// exitSettings turn exit detection on. The detection timeout is generous:
// with a long interval a detection that timed out on a slow machine is not
// repeated for the whole test (TestExitDetectionAfterRecovery); a test that
// needs it short sets its own.
func exitSettings(s upstream.Settings, port int, interval time.Duration) upstream.Settings {
	tg, _ := config.ParseTarget("http://exit.test:" + strconv.Itoa(port) + "/cdn-cgi/trace?token=SECRET-TOKEN")
	s.Exit = upstream.ExitSettings{Enabled: true, Target: tg, Format: config.ExitFormatCloudflareTrace, Interval: interval, Timeout: testwait.Budget(5 * time.Second)}
	return s
}

// The exit is detected after the first successful probe; an exit address change is
// visible (from what, to what, when) and produces an event; an unavailable service
// keeps the previous information and does not affect health; staleness.
func TestExitDetectionLifecycle(t *testing.T) {
	ex := newExitServer(t, "ip=198.51.100.50\nloc=SE\ncolo=ARN\n")
	s := exitSettings(settings(probeServer(t)), ex.port, 150*time.Millisecond)
	// "stale" comes 2×interval + timeout after the last success; a detection
	// that timed out is repeated after the interval, so a short timeout only
	// costs a retry on a slow machine.
	s.Exit.Timeout = 500 * time.Millisecond
	dp := newDNSPool(t, s)
	d := key("a", "")
	d.Meta = upstream.Meta{Title: "VPN-02", Hosting: "HostCo", City: "Stockholm", Country: "SE"}
	if err := dp.p.Apply(t.Context(), []upstream.Desired{d}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exit detected", func() bool { return statusOf(dp.p, "a").Exit.IP != "" })
	st := statusOf(dp.p, "a")
	if st.Exit.IP != "198.51.100.50" || st.Exit.Country != "SE" || st.Exit.Colo != "ARN" || st.Exit.DetectedAt == nil ||
		st.Exit.AgeSeconds == nil || st.Exit.CountryMismatch || st.Exit.Stale {
		t.Fatalf("exit: %+v", st.Exit)
	}
	if st.Title != "VPN-02" || st.Hosting != "HostCo" || st.City != "Stockholm" || st.ExpectedCountry != "SE" {
		t.Errorf("description: %+v", st)
	}

	ex.set("ip=198.51.100.51\nloc=DE\ncolo=FRA\n", false)
	waitFor(t, "exit change", func() bool { return statusOf(dp.p, "a").Exit.IP == "198.51.100.51" })
	st = statusOf(dp.p, "a")
	if st.Exit.PreviousIP != "198.51.100.50" || st.Exit.ChangedAt == nil || !st.Exit.CountryMismatch {
		t.Fatalf("exit after the change: %+v", st.Exit)
	}
	var got []upstream.Info
	for _, e := range dp.info.list() {
		if e.Kind == upstream.InfoExitChanged {
			got = append(got, e)
		}
	}
	if len(got) != 1 || got[0].From != "198.51.100.50" || got[0].To != "198.51.100.51" || got[0].Country != "DE" {
		t.Fatalf("events: %+v", got)
	}

	ex.set("", true)
	waitFor(t, "error visible", func() bool { return statusOf(dp.p, "a").Exit.Error != "" })
	st = statusOf(dp.p, "a")
	if st.Exit.IP != "198.51.100.51" || !st.Healthy || st.Exit.DetectionsFail == 0 {
		t.Fatalf("after the service failure: %+v, healthy=%v", st.Exit, st.Healthy)
	}
	if want := "SECRET-TOKEN"; strings.Contains(st.Exit.Error, want) {
		t.Errorf("service address parameters leaked into the error: %q", st.Exit.Error)
	}
	// The error carries its code for readers in another language.
	if st.Exit.ErrorCode != "upstream.exit.service" || st.Exit.ErrorParams["service"] == nil {
		t.Errorf("exit.error_code/params: %q %v", st.Exit.ErrorCode, st.Exit.ErrorParams)
	}
	waitFor(t, "stale", func() bool { return statusOf(dp.p, "a").Exit.Stale })
	if !statusOf(dp.p, "a").Healthy {
		t.Error("an unavailable detection service must not affect health")
	}
}

// An unhealthy tunnel does not detect the exit; after recovery it does at once,
// without waiting for the interval.
func TestExitDetectionAfterRecovery(t *testing.T) {
	// The first detection and the recovery come within exitKickGap (5 s) of
	// each other here: the extra detection would wait for the gap, and the
	// wait for it used to race the 5 s of the test helper.
	t.Cleanup(upstream.SetExitKickGap(100 * time.Millisecond))
	ex := newExitServer(t, "ip=198.51.100.60\nloc=FR\n")
	s := exitSettings(settings(probeServer(t)), ex.port, time.Hour)
	dp := newDNSPool(t, s)
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exit detected", func() bool { return statusOf(dp.p, "a").Exit.IP != "" })
	n := ex.count()
	dp.b.SetMode("a", upstreamtest.Fail)
	waitFor(t, "unhealthy", func() bool { return statusOf(dp.p, "a").State == upstream.StateUnhealthy })
	time.Sleep(100 * time.Millisecond)
	if ex.count() != n {
		t.Error("an unhealthy tunnel must not detect the exit")
	}
	dp.b.SetMode("a", upstreamtest.Up)
	waitFor(t, "detection after recovery", func() bool { return ex.count() > n })
}

// Disabled detection does not call the service.
func TestExitDetectionDisabled(t *testing.T) {
	ex := newExitServer(t, "ip=198.51.100.60\n")
	s := settings(probeServer(t))
	dp := newDNSPool(t, s)
	if err := dp.p.Apply(t.Context(), []upstream.Desired{key("a", "")}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "healthy", func() bool { return statusOf(dp.p, "a").Healthy })
	time.Sleep(100 * time.Millisecond)
	if ex.count() != 0 || statusOf(dp.p, "a").Exit.IP != "" {
		t.Error("detection is disabled")
	}
}

// exit_detection enabled by a reload on a running tunnel: detection starts
// at once, without restarting the tunnel.
func TestExitDetectionEnabledOnTheFly(t *testing.T) {
	ex := newExitServer(t, "ip=198.51.100.50\nloc=SE\ncolo=ARN\n")
	s := settings(probeServer(t)) // detection disabled
	dp := newDNSPool(t, s)
	d := key("a", "")
	if err := dp.p.Apply(t.Context(), []upstream.Desired{d}, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a healthy", func() bool { return dp.p.HealthyCount() == 1 })
	time.Sleep(100 * time.Millisecond)
	if ex.count() != 0 {
		t.Fatal("disabled detection called the service")
	}
	if err := dp.p.Apply(t.Context(), []upstream.Desired{d}, exitSettings(s, ex.port, 100*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exit detected after enabling on the fly", func() bool { return statusOf(dp.p, "a").Exit.IP == "198.51.100.50" })
	waitFor(t, "repeated detections by interval", func() bool { return ex.count() >= 3 })
	if dp.b.Starts("a") != 1 {
		t.Error("enabling detection must not restart the tunnel")
	}
}

// A probe URL with query parameters (they may carry tokens) is shown in
// errors and state without them.
func TestProbeErrorHidesQuery(t *testing.T) {
	s := settings(probeServer(t))
	tg, _ := config.ParseTarget("http://nope.invalid/check?token=SECRET-123")
	s.Targets = []config.Target{tg}
	b := upstreamtest.NewBackend()
	p := newPool(t, b, s, "a")
	waitFor(t, "probe failed", func() bool { return statusOf(p, "a").LastError != "" })
	st := statusOf(p, "a")
	if strings.Contains(st.LastError, "SECRET") || strings.Contains(st.LastError, "token=") {
		t.Fatalf("query parameters in last_error: %s", st.LastError)
	}
	if !strings.Contains(st.LastError, "http://nope.invalid/check") {
		t.Errorf("the probe URL must stay visible: %s", st.LastError)
	}
}
