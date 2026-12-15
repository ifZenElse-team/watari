package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

func decodeCheck(t *testing.T, body string) CheckResult {
	t.Helper()
	var r CheckResult
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return r
}

func TestCheckLevels(t *testing.T) {
	fs := three(t, "v1")
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)

	code, body := get(t, srv.URL+"/check")
	if r := decodeCheck(t, body); code != 200 || !r.Pass || r.Verdict != VerdictOK || r.Level != "ok" {
		t.Fatalf("ok: %d %s", code, body)
	}

	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc.cycleNow(t)
	code, body = get(t, srv.URL+"/check")
	r := decodeCheck(t, body)
	if code != 503 || r.Pass || r.Verdict != VerdictDegraded || !strings.Contains(r.Reason, "vpn-2") || len(r.Unmet) != 1 {
		t.Fatalf("degraded, level=ok: %d %s", code, body)
	}
	if code, body = get(t, srv.URL+"/check?level=degraded"); code != 200 || !decodeCheck(t, body).Pass {
		t.Fatalf("degraded, level=degraded: %d %s", code, body)
	}

	for _, f := range fs {
		f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	}
	tc.cycleNow(t)
	if code, body = get(t, srv.URL+"/check?level=degraded"); code != 503 || decodeCheck(t, body).Verdict != VerdictCritical {
		t.Fatalf("critical, level=degraded: %d %s", code, body)
	}
}

func TestCheckBadParams(t *testing.T) {
	tc := newCtl(t, staticConfig(1, deadAddr(t)), nil)
	srv := tc.serve(t)
	for _, q := range []string{"level=perfect", "wait=soon", "wait=-1s", "converged=maybe"} {
		if code, _ := get(t, srv.URL+"/check?"+q); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
	if code, _ := get(t, srv.URL+"/status?format=xml"); code != 400 {
		t.Errorf("format=xml: %d", code)
	}
	// An unknown parameter (a typo, or one of another version) is refused
	// with the list of the known ones, not ignored.
	code, body := get(t, srv.URL+"/check?level=degraded&partition=2")
	if want := `unknown parameter "partition"; /check takes: level, wait, instance, upstream, version, converged, settled, rollout, release, lang`; code != 400 || !strings.Contains(body, want) {
		t.Errorf("unknown parameter: %d %s", code, body)
	}
	if code, body, _, _ := getLang(t, srv.URL+"/check?levle=ok&lang=ru", ""); code != 400 ||
		!strings.Contains(body, i18n.T(i18n.RU, "check.http.unknown_param", "name", `"levle"`, "known", strings.Join(checkParams, ", "))) {
		t.Errorf("unknown parameter, ru: %d %s", code, body)
	}
	// The known ones, lang included, pass the parameter check.
	if code, body := get(t, srv.URL+"/check?level=degraded&wait=0s&instance=&upstream=&version=&converged=0&settled=0&rollout=&release=&lang=en"); code == 400 {
		t.Errorf("known parameters: %d %s", code, body)
	}
}

func TestCheckWaitUntilHealthy(t *testing.T) {
	fs := three(t, "v1")
	fs[2].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)

	go func() {
		time.Sleep(150 * time.Millisecond)
		tc.cycle(context.Background()) // still bad: the waiter must keep waiting
		fs[2].setUpstreams(allUp)
		time.Sleep(100 * time.Millisecond)
		tc.cycle(context.Background())
	}()
	start := time.Now()
	code, body := get(t, srv.URL+"/check?wait=5s")
	r := decodeCheck(t, body)
	if code != 200 || !r.Pass || r.TimedOut {
		t.Fatalf("%d %s", code, body)
	}
	if el := time.Since(start); el < 200*time.Millisecond || el > 4*time.Second {
		t.Errorf("answered after %v", el)
	}
}

func TestCheckWaitTimeoutAndCap(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": false})
	cfg := strings.Replace(staticConfig(1, f.addr()), "max_wait: 5s", "max_wait: 300ms", 1)
	tc := newCtl(t, cfg, nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	start := time.Now()
	code, body := get(t, srv.URL+"/check?wait=1h") // limited by max_wait
	r := decodeCheck(t, body)
	if code != 503 || r.Pass || !r.TimedOut || r.Verdict != VerdictDegraded {
		t.Fatalf("%d %s", code, body)
	}
	if el := time.Since(start); el < 250*time.Millisecond || el > 3*time.Second {
		t.Errorf("deadline: %v", el)
	}
	// Already satisfied: the answer comes at once, without waiting.
	start = time.Now()
	if code, _ := get(t, srv.URL+"/check?level=degraded&wait=1h"); code != 200 || time.Since(start) > time.Second {
		t.Errorf("a satisfied condition with wait: %d in %v", code, time.Since(start))
	}
}

func TestCheckWaitClientCancel(t *testing.T) {
	tc := newCtl(t, staticConfig(1, deadAddr(t)), nil)
	tc.cycleNow(t)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/check?wait=5s", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		tc.Handler().ServeHTTP(rec, req)
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(testwait.Budget(testwait.Default)):
		t.Fatal("the handler did not return after the request was cancelled")
	}
	if rec.Body.Len() != 0 {
		t.Errorf("nothing is written after cancellation: %q", rec.Body.String())
	}
	_, metrics := func() (int, string) {
		s := tc.serve(t)
		return get(t, s.URL+"/metrics")
	}()
	if !strings.Contains(metrics, `watari_controller_check_waits_total{result="cancelled"} 1`) {
		t.Errorf("no cancellation metric")
	}
}

func TestCheckVersionAndConverged(t *testing.T) {
	fs := three(t, "v1")
	fs[0].set(func(r *app.StatusReport) { r.Version = "v2" })
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)

	code, body := get(t, srv.URL+"/check?version=v2")
	r := decodeCheck(t, body)
	if code != 503 || len(r.Unmet) != 2 || !r.RolloutInProgress {
		t.Fatalf("version=v2 during a rolling update: %d %s", code, body)
	}
	if code, body = get(t, srv.URL+"/check?converged=1"); code != 503 {
		t.Fatalf("converged during a rolling update: %d %s", code, body)
	}
	// The rolling update has finished.
	fs[1].set(func(r *app.StatusReport) { r.Version = "v2" })
	fs[2].set(func(r *app.StatusReport) { r.Version = "v2" })
	tc.cycleNow(t)
	for _, q := range []string{"version=v2", "converged=1", "version=v2&converged=true&level=ok"} {
		if code, body := get(t, srv.URL+"/check?"+q); code != 200 {
			t.Errorf("%s: %d %s", q, code, body)
		}
	}
	// One instance is missing: the rolling update has not "converged".
	fs[2].setFail(true)
	tc.clk.Add(time.Minute)
	tc.cycleNow(t)
	if code, _ := get(t, srv.URL+"/check?level=degraded&version=v2"); code != 503 {
		t.Errorf("a missing instance with version: %d", code)
	}
}

func TestHealthReadyMetrics(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	tc := newCtl(t, staticConfig(2, f.addr(), deadAddr(t)), nil)
	srv := tc.serve(t)
	if code, _ := get(t, srv.URL+"/healthz"); code != 200 {
		t.Errorf("healthz: %d", code)
	}
	if code, _ := get(t, srv.URL+"/readyz"); code != 503 {
		t.Errorf("readyz before the first cycle: %d", code)
	}
	tc.cycleNow(t)
	if code, _ := get(t, srv.URL+"/readyz"); code != 200 {
		t.Errorf("readyz after the first cycle: %d", code)
	}
	_, m := get(t, srv.URL+"/metrics")
	for _, want := range []string{
		"watari_controller_verdict 1",
		`watari_controller_instances{kind="expected"} 2`,
		`watari_controller_instances_expected_pending 0`,
		`watari_controller_instances{kind="visible"} 2`,
		`watari_controller_instances{kind="reachable"} 1`,
		`watari_controller_instances{kind="ready"} 1`,
		`watari_controller_upstream_healthy{instance="egress-0",upstream="vpn-1",watari_instance="egress-0"} 1`,
		`watari_controller_upstream_healthy_instances{upstream="vpn-2"} 1`,
		`watari_controller_upstream_state{state="healthy",upstream="vpn-1"} 1`,
		`watari_controller_instance_data_age_seconds{instance="egress-0",watari_instance="egress-0"} 0`,
		`watari_controller_instance_poll_error{instance="egress-0",watari_instance="egress-0"} 0`,
		`watari_controller_polls_total{result="error"} 1`,
		`watari_controller_polls_total{result="ok"} 1`,
		"watari_controller_rollout_in_progress 0",
		`watari_controller_build_info{version="ctl-test"} 1`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("missing in /metrics: %s", want)
		}
	}
}

// The controller's answers do not contain what it must not pass on: key file
// paths and unknown fields of the instance's answer.
func TestNoSecretsInResponses(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	for _, p := range []string{"/", "/status", "/status?format=text", "/check", "/metrics"} {
		_, body := get(t, srv.URL+p)
		if strings.Contains(body, secretMarker) || strings.Contains(body, ".conf") || strings.Contains(body, "private_key") {
			t.Errorf("%s: the answer has extra data", p)
		}
	}
}

func TestStatusJSONShape(t *testing.T) {
	fs := three(t, "v1")
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	_, body := get(t, srv.URL+"/status")
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"verdict", "reason", "issues", "problems", "notes", "selection", "schema_version", "generated_at", "last_poll_at",
		"rollout_in_progress", "versions", "summary", "upstreams", "instances", "matrix", "controller"} {
		if _, ok := m[k]; !ok {
			t.Errorf("no field %s", k)
		}
	}
	// Empty lists are [], not null: the client does not need to check for null.
	if string(mustJSON(t, m["problems"])) != "[]" || string(mustJSON(t, m["notes"])) != "[]" || string(mustJSON(t, m["issues"])) != "[]" {
		t.Errorf("problems/notes: %s %s", mustJSON(t, m["problems"]), mustJSON(t, m["notes"]))
	}
	u := m["upstreams"].([]any)[0].(map[string]any)
	for _, k := range []string{"name", "title", "location", "state", "status_text", "healthy_instances", "total_instances",
		"healthy_on", "unhealthy_on", "latency_avg_ms", "latency_max_ms", "last_error", "last_error_instance", "last_error_at"} {
		if _, ok := u[k]; !ok {
			t.Errorf("upstreams[]: no field %s", k)
		}
	}
	// Removed in v3.
	for _, k := range []string{"country", "exit_ip"} {
		if _, ok := u[k]; ok {
			t.Errorf("upstreams[]: field %s was removed in v3", k)
		}
	}
	in := m["instances"].([]any)[0].(map[string]any)
	for _, k := range []string{"name", "name_source", "address", "state", "status_text", "ready", "reachable", "in_discovery",
		"version", "started_at", "tunnels_healthy", "tunnels_total", "data_age_seconds", "last_success_at", "poll_error", "poll_error_at"} {
		if _, ok := in[k]; !ok {
			t.Errorf("instances[]: no field %s", k)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTextView(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	code, root := get(t, srv.URL+"/")
	_, text := get(t, srv.URL+"/status?format=text")
	if code != 200 || root != text {
		t.Fatalf("/ and /status?format=text must match: %d", code)
	}
	lines := strings.Split(text, "\n")
	if !strings.HasPrefix(lines[0], "⚠️ watari: DEGRADED — vpn-2 is unhealthy on egress-1") {
		t.Errorf("first line: %q", lines[0])
	}
	for _, want := range []string{"instance", "vpn-1", "egress-0", "✅ 40ms", "🔴", "upstreams:", "✅ vpn-1: healthy on all", "problems:"} {
		if !strings.Contains(text, want) {
			t.Errorf("no %q in\n%s", want, text)
		}
	}
	// Columns are aligned: table rows have the same visible width up to the last column.
	var table []string
	for _, l := range lines[3:] {
		if l == "" {
			break
		}
		table = append(table, l)
	}
	if len(table) != 4 {
		t.Fatalf("%d table rows:\n%s", len(table), text)
	}
	col := func(l, sub string) int { return displayWidth(l[:strings.Index(l, sub)]) }
	if col(table[0], "vpn-2") != col(table[2], "🔴") {
		t.Errorf("the vpn-2 column is not aligned:\n%s", strings.Join(table, "\n"))
	}
}

// getLang is get with an Accept-Language header; it also returns the
// Content-Language and Vary headers.
func getLang(t *testing.T, url, accept string) (code int, body, contentLang, vary string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept-Language", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return resp.StatusCode, b.String(), resp.Header.Get("Content-Language"), strings.Join(resp.Header.Values("Vary"), ",")
}

// The language of /status, /check and the text view: ?lang=, then
// Accept-Language, then the controller language (English by default,
// "language" in the config). Machine values do not change with it.
func TestResponseLanguage(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)

	en := "vpn-2 is unhealthy on egress-1"
	ru := i18n.T(i18n.RU, "report.issue.upstream_partial", "upstream", "vpn-2", "names", "egress-1")
	for _, c := range []struct {
		query, accept, lang, reason string
	}{
		{"", "", "en", en},
		{"", "ru-RU,ru;q=0.9,en;q=0.5", "ru", ru},
		{"?lang=en", "ru", "en", en},
		{"?lang=ru", "", "ru", ru},
		{"?lang=xx", "ru", "ru", ru}, // an unsupported ?lang= is ignored
	} {
		code, body, cl, vary := getLang(t, srv.URL+"/status"+c.query, c.accept)
		var r Report
		if err := json.Unmarshal([]byte(body), &r); err != nil || code != 200 {
			t.Fatalf("%s %q: %d %v", c.query, c.accept, code, err)
		}
		if r.Reason != c.reason || r.Verdict != VerdictDegraded || cl != c.lang || !strings.Contains(vary, "Accept-Language") {
			t.Errorf("/status%s (Accept-Language %q): reason %q, verdict %s, Content-Language %q, Vary %q", c.query, c.accept, r.Reason, r.Verdict, cl, vary)
		}
		if is := findIssue(r, IssueUpstreamPartial); is == nil || is.Severity != SeverityDegraded || is.Text != c.reason {
			t.Errorf("/status%s: issue %+v", c.query, is)
		}
		_, body, cl, _ = getLang(t, srv.URL+"/check"+c.query, c.accept)
		if res := decodeCheck(t, body); res.Reason != c.reason || cl != c.lang {
			t.Errorf("/check%s: %s (Content-Language %q)", c.query, body, cl)
		}
	}

	// The text view: the table header and the blocks in the request language.
	_, text, _, _ := getLang(t, srv.URL+"/", "ru")
	for _, want := range []string{i18n.T(i18n.RU, "text.col.instance"), i18n.T(i18n.RU, "text.upstreams"), i18n.T(i18n.RU, "text.problems"), ru, "✅", "🔴"} {
		if !strings.Contains(text, want) {
			t.Errorf("Russian text view lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "problems:") || strings.Contains(text, "upstreams:") {
		t.Errorf("English words in the Russian text view:\n%s", text)
	}

	// Errors of the request itself are in the request language too.
	if code, body, _, _ := getLang(t, srv.URL+"/check?level=bad&lang=ru", ""); code != 400 || !strings.Contains(body, i18n.T(i18n.RU, "check.http.bad_level")) {
		t.Errorf("400 in Russian: %d %s", code, body)
	}

	// The controller language from the config: Russian without a header,
	// English on request.
	writeConfig(t, tc.path, staticConfig(3, addrs(fs)...)+"language: ru\n")
	tc.reloadOnce()
	tc.cycleNow(t)
	if _, body, cl, _ := getLang(t, srv.URL+"/status", ""); cl != "ru" || !strings.Contains(body, ru) {
		t.Errorf("language: ru, no header: Content-Language %q", cl)
	}
	if _, body, cl, _ := getLang(t, srv.URL+"/status", "en"); cl != "en" || !strings.Contains(body, en) {
		t.Errorf("language: ru, Accept-Language en: Content-Language %q", cl)
	}
	if r := tc.Report(); r.Reason != ru {
		t.Errorf("Report() in the controller language: %q", r.Reason)
	}
}

// Texts relayed from instances: an instance that sends X_code / X_params is
// re-rendered in the language of the controller's answer, whatever language
// the instance itself speaks; an instance of an older version (no code)
// keeps its text as received.
func TestRelayedTextsFollowRequestLanguage(t *testing.T) {
	// Any catalog key with parameters works as an instance code here; the
	// instance renders it in Russian (as an instance with "language: ru").
	params := map[string]any{"lang": `"xx"`, "supported": "en, ru"}
	kv := []any{"lang", `"xx"`, "supported", "en, ru"}
	ruText := i18n.T(i18n.RU, "lang.unsupported", kv...)
	enText := i18n.T(i18n.EN, "lang.unsupported", kv...)
	if ruText == enText {
		t.Fatal("the test needs a key with different texts")
	}
	withCause := map[string]any{"lang": `"xx"`, "supported": "en, ru", "_cause": "open /etc/watari/egress.yaml: permission denied"}

	coded := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": false})
	coded.setPatch(func(m map[string]any) {
		ups := m["upstreams"].([]any)
		u := ups[1].(map[string]any) // vpn-2, unhealthy
		u["last_error"], u["last_error_code"], u["last_error_params"] = ruText, "lang.unsupported", params
		u["problem"], u["problem_code"], u["problem_params"] = ruText, "lang.unsupported", params
		u["server"] = map[string]any{"host": "vpn-2.example", "port": 51820, "is_name": true, "address": "198.51.100.2:51820",
			"resolve_error": ruText, "resolve_error_code": "lang.unsupported", "resolve_error_params": params}
		u["exit"] = map[string]any{"ip": "198.51.100.2", "stale": true,
			"error": ruText, "error_code": "lang.unsupported", "error_params": params}
		m["reload"] = map[string]any{"ok": false, "last_error": ruText + ": open /etc/watari/egress.yaml: permission denied",
			"last_error_code": "lang.unsupported", "last_error_params": withCause}
	})
	old := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true, "vpn-2": false})
	old.setPatch(func(m map[string]any) {
		u := m["upstreams"].([]any)[1].(map[string]any)
		u["last_error"] = ruText // an older instance: text only
		m["reload"] = map[string]any{"ok": false, "last_error": ruText}
	})
	tc := newCtl(t, staticConfig(2, coded.addr(), old.addr()), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)

	for _, c := range []struct {
		lang i18n.Lang
		want string
	}{{i18n.EN, enText}, {i18n.RU, ruText}} {
		_, body := get(t, srv.URL+"/status?lang="+string(c.lang))
		var r Report
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		tr := findTunnel(r, "egress-0/vpn-2")
		in := findInstance(r, "egress-0")
		if tr == nil || in == nil || findInstance(r, "egress-1") == nil {
			t.Fatalf("%s: the instances did not answer the poll: %s", c.lang, body)
		}
		if tr.LastError != c.want || tr.Problem != c.want || tr.Server == nil || tr.Server.ResolveError != c.want ||
			tr.Exit == nil || tr.Exit.Error != c.want || !strings.Contains(tr.StatusText, c.want) {
			t.Errorf("%s: tunnel egress-0/vpn-2: %+v server=%+v exit=%+v", c.lang, tr, tr.Server, tr.Exit)
		}
		if want := c.want + ": open /etc/watari/egress.yaml: permission denied"; in.Reload == nil || in.Reload.LastError != want {
			t.Errorf("%s: reload.last_error %+v, want %q", c.lang, in.Reload, want)
		}
		// The older instance: its text as received, in any language.
		if tr := findTunnel(r, "egress-1/vpn-2"); tr == nil || tr.LastError != ruText {
			t.Errorf("%s: an older instance's text must stay as received: %+v", c.lang, tr)
		}
		if in := findInstance(r, "egress-1"); in.Reload == nil || in.Reload.LastError != ruText {
			t.Errorf("%s: older reload.last_error: %+v", c.lang, in.Reload)
		}
		if u := findUpstream(r, "vpn-2"); u.LastError != c.want && u.LastError != ruText {
			t.Errorf("%s: upstreams[].last_error %q", c.lang, u.LastError)
		}
	}
	// The discrepancy built from relayed texts follows the language too.
	r := tc.ReportIn(i18n.EN)
	if is := findIssue(r, DiscResolveError); is == nil || !strings.HasSuffix(is.Text, enText) {
		t.Errorf("resolve_error discrepancy: %+v", is)
	}
}

func TestMetricsListenConfig(t *testing.T) {
	base := staticConfig(1, "127.0.0.1:1")
	c, err := ParseConfig([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.MetricsListen != "" {
		t.Errorf("metrics_listen is on by default: %q", c.MetricsListen)
	}
	fixed := strings.Replace(base, `listen: "127.0.0.1:0"`, `listen: ":9090"`, 1)
	if c, err = ParseConfig([]byte("metrics_listen: \":9091\"\n" + fixed)); err != nil || c.MetricsListen != ":9091" {
		t.Fatalf("metrics_listen: %v %+v", err, c)
	}
	ui := "ui: {enabled: true, listen: \":8080\", password: long-enough-password, session_secret: 0123456789abcdef0123456789abcdef}\n"
	if _, err = ParseConfig([]byte("metrics_listen: \":9091\"\n" + ui + fixed)); err != nil {
		t.Fatalf("metrics_listen with the UI: %v", err)
	}
	for _, tc := range []struct{ name, text, want string }{
		{"service port", "metrics_listen: \"127.0.0.1:9090\"\n" + fixed, "port of listen;"},
		{"UI port", "metrics_listen: \":8080\"\n" + ui + fixed, "port of ui.listen;"},
		{"no port", "metrics_listen: \"9091\"\n" + fixed, "expected an address"},
		{"bad port", "metrics_listen: \":http\"\n" + fixed, "expected an address"},
	} {
		if _, err := ParseConfig([]byte(tc.text)); err == nil || !strings.Contains(err.Error(), "metrics_listen") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// The metrics port serves the controller's /metrics and none of the service
// endpoints.
func TestMetricsPortServesOnlyMetrics(t *testing.T) {
	tc := newCtl(t, "metrics_listen: \"127.0.0.1:0\"\n"+staticConfig(1, deadAddr(t)), nil)
	if err := tc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tc.Shutdown(ctx)
	})
	if tc.MetricsAddr() == "" || tc.MetricsAddr() == tc.Addr() {
		t.Fatalf("metrics address %q, service %q", tc.MetricsAddr(), tc.Addr())
	}
	base := "http://" + tc.MetricsAddr()
	code, body := get(t, base+"/metrics")
	if code != 200 || !strings.Contains(body, "watari_controller_") {
		t.Errorf("GET /metrics on the metrics port: %d\n%s", code, body)
	}
	for _, p := range []string{"/", "/status", "/check", "/healthz", "/readyz", replicaPath} {
		if code, _ := get(t, base+p); code != 404 {
			t.Errorf("GET %s on the metrics port: %d, want 404", p, code)
		}
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, base+"/v1/tunnels/x", strings.NewReader("{}"))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Errorf("PUT /v1/tunnels/x on the metrics port: %d, want 404", resp.StatusCode)
	}
	if code, _ := get(t, "http://"+tc.Addr()+"/metrics"); code != 200 {
		t.Errorf("/metrics on the service port: %d", code)
	}
}

func TestMetricsPortOffByDefault(t *testing.T) {
	tc := newCtl(t, staticConfig(1, deadAddr(t)), nil)
	if err := tc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tc.Shutdown(ctx)
	})
	if tc.MetricsAddr() != "" || tc.metricsSrv != nil {
		t.Errorf("metrics listener without metrics_listen: %q", tc.MetricsAddr())
	}
}
