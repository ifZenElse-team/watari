package controller

import (
	"encoding/json"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Handler serves the controller's service port:
//   - GET /            — the text table (the same as /status?format=text);
//   - GET /status      — the summary state as JSON (the contract is in docs/reference.md); ?instance=, ?upstream= — selection;
//   - GET /check       — 200/503 for automation: level, wait, version, converged, settled, rollout, release, instance, upstream;
//   - GET /healthz     — 200 while the poll cycle runs; 503 — it has not completed for longer than poll.unknown_after;
//   - GET /readyz      — 200 after the first completed poll cycle (successful or not);
//   - GET /metrics     — Prometheus.
//
// Human-readable texts (JSON text fields, the text view, plain-text errors)
// are in the request language: ?lang=, then Accept-Language, then the
// controller language (i18n.FromRequest).
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		c.writeStatus(w, r, true)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("format") {
		case "", "json":
			c.writeStatus(w, r, false)
		case "text":
			c.writeStatus(w, r, true)
		default:
			l := c.langOf(w, r)
			http.Error(w, i18n.T(l, "check.http.bad_format"), http.StatusBadRequest)
		}
	})
	mux.HandleFunc("GET /check", c.handleCheck)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		l := c.langOf(w, r)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if uid := c.cfg.Load().ObjectUID; uid != "" {
			// Whose controller this is: a replica of another object (deleted
			// and created again under the same name, still terminating) is
			// not taken for a peer (leader.go).
			w.Header().Set(HeaderObjectUID, uid)
		}
		if d := c.stalledFor(c.now()); d > 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(i18n.T(l, "check.http.healthz_stalled",
				"age", i18n.Age(d), "limit", i18n.Age(c.cfg.Load().Poll.UnknownAfter.D())) + "\n"))
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		l := c.langOf(w, r)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		// Ready after the first completed cycle, even if all instances are
		// down: the controller must answer "critical", not drop out of the
		// Service.
		if cycles, _ := c.cycleState(); cycles == 0 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(i18n.T(l, "check.http.readyz_not_yet") + "\n"))
			return
		}
		_, _ = w.Write([]byte(i18n.T(l, "check.http.readyz_ok") + "\n"))
	})
	// This replica's own state for the other controller replicas
	// (replicas.go): what only the leader does, and the configuration
	// version. No secrets.
	// Texts in the request language (the follower relays them by their
	// codes anyway).
	mux.HandleFunc("GET "+replicaPath, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, c.ownReplicaStateIn(c.langOf(w, r)))
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(c.metrics.reg, promhttp.HandlerOpts{}))
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// langOf picks the response language of a request and marks the response
// with it (Content-Language, Vary: Accept-Language).
func (c *Controller) langOf(w http.ResponseWriter, r *http.Request) i18n.Lang {
	l := i18n.FromRequest(r, c.Lang())
	i18n.SetHeaders(w, l, false)
	return l
}

// writeStatus serves /status (JSON or text) with the selection ?instance=,
// ?upstream=. An unknown instance or upstream is a 404 with the reason.
func (c *Controller) writeStatus(w http.ResponseWriter, r *http.Request, text bool) {
	l := c.langOf(w, r)
	q := r.URL.Query()
	rep, err := c.ReportIn(l).Select(q.Get("instance"), q.Get("upstream"))
	if err != nil {
		if text {
			http.Error(w, i18n.Text(l, err), http.StatusNotFound)
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": i18n.Text(l, err)})
		return
	}
	if text {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(RenderText(rep, l)))
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// CheckResult is the /check answer.
type CheckResult struct {
	Pass    bool   `json:"pass"`
	Verdict string `json:"verdict"` // overall
	Reason  string `json:"reason"`
	Level   string `json:"level"`
	// Selection: with instance= / upstream=, the selection's verdict (level
	// is compared with it); null — the whole egress is checked.
	Selection         *Selection `json:"selection"`
	Unmet             []string   `json:"unmet"`
	RolloutInProgress bool       `json:"rollout_in_progress"`
	Changing          bool       `json:"changing"` // a planned change is in progress (planned)
	RolloutPhase      string     `json:"rollout_phase"`
	WaitedSeconds     float64    `json:"waited_seconds"`
	TimedOut          bool       `json:"timed_out"`
	GeneratedAt       time.Time  `json:"generated_at"`
}

type checkCond struct {
	level     string
	version   string
	converged bool
	settled   bool // planned changes are over (changing: false)
	instance  string
	upstream  string
	rollout   string // canary | done — the rollout stage
	release   string // the rollout's version (image tag, digest): rollout.target
	// egress: the configuration is generated from an Egress object (the
	// operator); the target version is then the object's, not git's.
	egress bool
}

// evaluate reports whether the conditions hold; what does not hold is
// described in words, in the report's language. With instance= /
// upstream=, level is compared with the selection's verdict (canary: one
// updated instance is healthy, without requiring the same from the others),
// version= applies only to the selected instance; converged= is always about
// all instances.
func (k checkCond) evaluate(r Report) (*Selection, []string) {
	l := r.Lang()
	unmet := []string{}
	if r.Verdict == VerdictUnknown {
		// Unknown is not "yes": at any level.
		return nil, append(unmet, i18n.T(l, "check.http.state_unknown", "reason", r.Reason))
	}
	verdict := r.Verdict
	var sel *Selection
	if k.instance != "" || k.upstream != "" {
		sr, err := r.Select(k.instance, k.upstream)
		if err != nil {
			return nil, append(unmet, i18n.Text(l, err))
		}
		sel = sr.Selection
		verdict = sel.Verdict
	}
	switch k.level {
	case VerdictOK:
		if verdict != VerdictOK {
			unmet = append(unmet, i18n.T(l, "check.http.need_ok", "verdict", verdict))
		}
	case VerdictDegraded:
		if verdict != VerdictOK && verdict != VerdictDegraded {
			unmet = append(unmet, i18n.T(l, "check.http.need_degraded", "verdict", verdict))
		}
	}
	if k.version != "" && k.instance != "" {
		for _, in := range r.Instances {
			if in.Name != k.instance {
				continue
			}
			switch {
			case !in.Reachable:
				unmet = append(unmet, i18n.T(l, "check.http.version_unknown", "name", in.Name))
			case in.Version != k.version:
				unmet = append(unmet, i18n.T(l, "check.http.version_mismatch", "name", in.Name, "version", in.Version, "need", k.version))
			}
		}
	}
	if (k.version != "" && k.instance == "") || k.converged {
		if r.Summary.InstancesReachable < r.Summary.InstancesExpected {
			unmet = append(unmet, i18n.T(l, "check.http.reachable", "reachable", r.Summary.InstancesReachable, "expected", r.Summary.InstancesExpected))
		}
	}
	if k.version != "" && k.instance == "" {
		for _, in := range r.Instances {
			if in.Reachable && in.Version != k.version {
				unmet = append(unmet, i18n.T(l, "check.http.version_mismatch", "name", in.Name, "version", in.Version, "need", k.version))
			}
		}
	}
	if k.converged && r.RolloutInProgress {
		unmet = append(unmet, i18n.T(l, "check.http.versions_differ"))
	}
	if k.rollout != "" || k.release != "" {
		unmet = append(unmet, k.rolloutUnmet(l, r.Rollout)...)
	}
	if k.settled && r.Changing {
		var texts []string
		for _, ch := range r.Planned.Changes {
			if !ch.Overdue {
				texts = append(texts, ch.Text)
			}
		}
		unmet = append(unmet, i18n.T(l, "check.http.planned", "changes", strings.Join(texts, "; ")))
	}
	return sel, unmet
}

// rolloutUnmet checks the rollout conditions: rollout=canary — the canary
// on the new version passed its checks (it awaits promotion or the rollout
// goes on); rollout=done — all instances are on the version from git and the
// rollout is finished; release= — this is the rollout of exactly this
// version (tag, digest, image reference).
func (k checkCond) rolloutUnmet(l i18n.Lang, ro RolloutInfo) []string {
	var unmet []string
	if ro.Mode != "controller" {
		return append(unmet, i18n.T(l, "check.http.rollout_not_controller", "mode", cmpOr(ro.ModeText, ro.Mode)))
	}
	if k.release != "" && !promoteMatches(k.release, ro.Target.Image, ro.Target.Hash) {
		if k.egress {
			unmet = append(unmet, i18n.T(l, "check.http.release_mismatch_egress", "version", ro.Target.Version, "need", k.release))
		} else {
			unmet = append(unmet, i18n.T(l, "check.http.release_mismatch", "version", ro.Target.Version, "need", k.release))
		}
	}
	switch k.rollout {
	case "canary":
		switch ro.Phase {
		case RolloutWaiting, RolloutPromoting, RolloutDone:
		case RolloutIdle:
			if ro.Updated < ro.Total || ro.Total == 0 {
				unmet = append(unmet, i18n.T(l, "check.http.rollout_idle"))
			}
		default:
			unmet = append(unmet, i18n.T(l, "check.http.canary_unchecked", "phase", cmpOr(ro.PhaseText, ro.Phase)))
		}
	case "done":
		if (ro.Phase != RolloutDone && ro.Phase != RolloutIdle) || ro.Updated < ro.Total {
			unmet = append(unmet, i18n.T(l, "check.http.rollout_unfinished", "phase", cmpOr(ro.PhaseText, ro.Phase)))
		}
	}
	return unmet
}

// checkParams are the parameters /check takes. Any other one is answered
// with 400 and the list, not ignored: a misspelt condition (or one of
// another version) must not pass silently.
var checkParams = []string{"level", "wait", "instance", "upstream", "version", "converged", "settled", "rollout", "release", i18n.QueryParam}

// handleCheck serves /check?level=ok|degraded&wait=2m&version=abc&converged=1&instance=egress-0&upstream=vpn-1.
func (c *Controller) handleCheck(w http.ResponseWriter, req *http.Request) {
	l := c.langOf(w, req)
	q := req.URL.Query()
	for _, name := range slices.Sorted(maps.Keys(q)) {
		if !slices.Contains(checkParams, name) {
			http.Error(w, i18n.T(l, "check.http.unknown_param", "name", strconv.Quote(name), "known", strings.Join(checkParams, ", ")), http.StatusBadRequest)
			return
		}
	}
	k := checkCond{level: q.Get("level"), version: q.Get("version"), instance: q.Get("instance"), upstream: q.Get("upstream")}
	if k.level == "" {
		k.level = VerdictOK
	}
	if k.level != VerdictOK && k.level != VerdictDegraded {
		http.Error(w, i18n.T(l, "check.http.bad_level"), http.StatusBadRequest)
		return
	}
	switch q.Get("converged") {
	case "", "0", "false":
	case "1", "true":
		k.converged = true
	default:
		http.Error(w, i18n.T(l, "check.http.bad_converged"), http.StatusBadRequest)
		return
	}
	switch k.rollout, k.release = q.Get("rollout"), q.Get("release"); k.rollout {
	case "", "canary", "done":
	default:
		http.Error(w, i18n.T(l, "check.http.bad_rollout"), http.StatusBadRequest)
		return
	}
	switch q.Get("settled") {
	case "", "0", "false":
	case "1", "true":
		k.settled = true
	default:
		http.Error(w, i18n.T(l, "check.http.bad_settled"), http.StatusBadRequest)
		return
	}
	cfg := c.cfg.Load()
	k.egress = cfg.SettingsFromEgress()
	var wait time.Duration
	if s := q.Get("wait"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			http.Error(w, i18n.T(l, "check.http.bad_wait"), http.StatusBadRequest)
			return
		}
		wait = min(d, cfg.Check.MaxWait.D())
	}
	if wait > 0 {
		// Every wait holds a connection and a goroutine up to max_wait: the
		// limit protects the controller from automation stuck in a loop.
		if n := c.waiters.Add(1); n > int64(cfg.Check.MaxWaiters) {
			c.waiters.Add(-1)
			c.metrics.waits.WithLabelValues("rejected").Inc()
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(cfg.Poll.Interval.D().Seconds())))))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error": i18n.T(l, "check.http.too_many_waiters", "max", cfg.Check.MaxWaiters),
			})
			return
		}
		defer c.waiters.Add(-1)
	}

	start := c.now()
	var timer <-chan time.Time
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	timedOut := false
	for {
		rep, changed := c.reportAndWait(l)
		sel, unmet := k.evaluate(rep)
		if len(unmet) == 0 || wait == 0 || timedOut {
			res := CheckResult{
				Pass: len(unmet) == 0, Verdict: rep.Verdict, Reason: rep.Reason, Level: k.level, Selection: sel,
				Unmet: unmet, RolloutInProgress: rep.RolloutInProgress, Changing: rep.Changing, RolloutPhase: rep.Rollout.Phase, TimedOut: timedOut && len(unmet) > 0,
				WaitedSeconds: round1(c.now().Sub(start).Seconds()), GeneratedAt: rep.GeneratedAt,
			}
			if wait > 0 {
				if res.Pass {
					c.metrics.waits.WithLabelValues("pass").Inc()
				} else {
					c.metrics.waits.WithLabelValues("timeout").Inc()
				}
			}
			code := http.StatusOK
			if !res.Pass {
				code = http.StatusServiceUnavailable
			}
			writeJSON(w, code, res)
			return
		}
		select {
		case <-changed:
		case <-timer:
			timedOut = true
		case <-req.Context().Done():
			c.metrics.waits.WithLabelValues("cancelled").Inc()
			return
		}
	}
}
