package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// /status and /readyz pass the request language to the callbacks: ?lang=,
// then Accept-Language, then the server language.
func TestLanguageSelection(t *testing.T) {
	server := i18n.RU
	var gotStatus, gotReady i18n.Lang
	h := New(Endpoints{
		Gatherer: prometheus.NewRegistry(),
		Ready:    func(l i18n.Lang) (bool, string) { gotReady = l; return true, string(l) },
		Status:   func(l i18n.Lang) any { gotStatus = l; return map[string]string{"lang": string(l)} },
		Lang:     func() i18n.Lang { return server },
	})
	for _, c := range []struct {
		name, url, accept string
		want              i18n.Lang
	}{
		{"server language", "/status", "", i18n.RU},
		{"accept-language", "/status", "en-US,en;q=0.9", i18n.EN},
		{"query wins", "/status?lang=ru", "en", i18n.RU},
		{"readyz", "/readyz?lang=en", "", i18n.EN},
	} {
		t.Run(c.name, func(t *testing.T) {
			gotStatus, gotReady = "", ""
			r := httptest.NewRequest(http.MethodGet, c.url, nil)
			if c.accept != "" {
				r.Header.Set("Accept-Language", c.accept)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			got := gotStatus
			if c.url[:7] == "/readyz" {
				got = gotReady
			}
			if got != c.want {
				t.Errorf("language %q, want %q", got, c.want)
			}
			if cl := w.Header().Get("Content-Language"); cl != string(c.want) {
				t.Errorf("Content-Language %q, want %q", cl, c.want)
			}
		})
	}

	// Without a server language: English.
	h = Handler(prometheus.NewRegistry(), func() (bool, string) { return false, "not ready" }, func() any { return nil })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Content-Language") != "en" {
		t.Errorf("readyz: %d %q", w.Code, w.Header().Get("Content-Language"))
	}
}

// #59: a draining pod failed its readiness probe every 5 s, a Warning event
// each. /readyz?stopping=ready answers 200 while the service shuts down
// (the text still says it stops); without the parameter, and for any other
// reason of not being ready, it is 503 as before.
func TestReadyWhileStopping(t *testing.T) {
	ready, stopping := false, false
	h := New(Endpoints{
		Gatherer: prometheus.NewRegistry(),
		Ready:    func(i18n.Lang) (bool, string) { return ready, "why" },
		Stopping: func() bool { return stopping },
		Status:   func(i18n.Lang) any { return nil },
	})
	for _, c := range []struct {
		ready, stopping bool
		url             string
		want            int
	}{
		{true, false, "/readyz?stopping=ready", 200},
		{false, false, "/readyz?stopping=ready", 503}, // no healthy tunnel
		{false, true, "/readyz", 503},
		{false, true, "/readyz?stopping=ready", 200},
	} {
		ready, stopping = c.ready, c.stopping
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.url, nil))
		if rec.Code != c.want {
			t.Errorf("ready %v stopping %v %s: %d, want %d", c.ready, c.stopping, c.url, rec.Code, c.want)
		}
	}
}

// The metrics port handler serves GET /metrics and nothing else.
func TestMetricsOnly(t *testing.T) {
	reg := prometheus.NewRegistry()
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: "test_total", Help: "A test counter."})
	reg.MustRegister(c)
	c.Inc()
	h := Metrics(reg)
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/metrics", 200},
		{http.MethodGet, "/status", 404},
		{http.MethodGet, "/healthz", 404},
		{http.MethodGet, "/readyz", 404},
		{http.MethodGet, "/", 404},
		{http.MethodGet, "/metrics/x", 404},
		{http.MethodPut, "/v1/tunnels/x", 404},
		{http.MethodPut, "/metrics", 405},
		{http.MethodPost, "/metrics", 405},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
		if tc.want == 200 && !strings.Contains(w.Body.String(), "test_total 1") {
			t.Errorf("%s %s: no test_total in the body:\n%s", tc.method, tc.path, w.Body.String())
		}
	}
}
