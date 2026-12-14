// Package admin is the service HTTP port: /healthz, /readyz, /status, /metrics.
package admin

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Endpoints is what the service port serves.
type Endpoints struct {
	// Gatherer feeds /metrics.
	Gatherer prometheus.Gatherer
	// Ready reports readiness ("ready": there is a healthy tunnel) and its
	// reason in language l.
	Ready func(l i18n.Lang) (bool, string)
	// Stopping reports whether the service is shutting down (nil: never).
	// /readyz?stopping=ready answers 200 then (see New).
	Stopping func() bool
	// Status returns the /status document with texts in language l.
	Status func(l i18n.Lang) any
	// Lang returns the server language, the fallback when a request asks for
	// none (nil: English). It is called per request, so a reload that changes
	// the language applies at once.
	Lang func() i18n.Lang
}

// New returns the service port handler:
//   - /healthz: the process is alive (always 200 while it answers);
//   - /readyz: 200 if Ready says "ready" (there is a healthy tunnel);
//     with ?stopping=ready also while the service shuts down (the text
//     still says so). That is for a kubelet readiness probe: a pod being
//     deleted is out of its Services' ready endpoints anyway, and a failed
//     probe of a draining pod would only be a Warning event every period
//     (#59);
//   - /status: JSON from Status;
//   - /metrics: Prometheus from Gatherer.
//
// /readyz and /status answer in the request language: ?lang=, then
// Accept-Language, then the server language (Content-Language and Vary are
// set). Field names and machine values in /status never change with the
// language.
func New(e Endpoints) http.Handler {
	lang := func(r *http.Request) i18n.Lang {
		def := i18n.Default
		if e.Lang != nil {
			if l := e.Lang(); l != "" {
				def = l
			}
		}
		return i18n.FromRequest(r, def)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		l := lang(r)
		ok, why := e.Ready(l)
		if !ok && e.Stopping != nil && r.URL.Query().Get("stopping") == "ready" && e.Stopping() {
			ok = true
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		i18n.SetHeaders(w, l, false)
		if !ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_, _ = w.Write([]byte(why + "\n"))
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		l := lang(r)
		w.Header().Set("Content-Type", "application/json")
		i18n.SetHeaders(w, l, false)
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		_ = enc.Encode(e.Status(l))
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(e.Gatherer, promhttp.HandlerOpts{}))
	return mux
}

// Metrics returns the handler of the metrics port: GET /metrics from g and
// nothing else (any other path or method is 404/405). The port is read-only,
// so it can be opened to a scraper while the service port stays closed.
func Metrics(g prometheus.Gatherer) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(g, promhttp.HandlerOpts{}))
	return mux
}

// MetricsServer is an HTTP server for the metrics port. Scrapes are short,
// so every phase of a request has a timeout.
func MetricsServer(g prometheus.Gatherer) *http.Server {
	return &http.Server{
		Handler:           Metrics(g),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
}

// Handler is New for callers that render texts in a single language:
// ready and status ignore the request language (the response still carries
// Content-Language). Prefer New, which passes the request language to Ready
// and Status.
func Handler(g prometheus.Gatherer, ready func() (bool, string), status func() any) http.Handler {
	return New(Endpoints{
		Gatherer: g,
		Ready:    func(i18n.Lang) (bool, string) { return ready() },
		Status:   func(i18n.Lang) any { return status() },
	})
}
