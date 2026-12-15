package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

func issueKinds(issues []Issue) []string {
	out := []string{}
	for _, is := range issues {
		out = append(out, is.Severity+":"+is.Kind)
	}
	return out
}

func findIssue(r Report, kind string) *Issue {
	for i := range r.Issues {
		if r.Issues[i].Kind == kind {
			return &r.Issues[i]
		}
	}
	return nil
}

func metricLine(t *testing.T, url, prefix string) string {
	t.Helper()
	_, m := get(t, url+"/metrics")
	for _, l := range strings.Split(m, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// Before the first completed cycle the state is unknown: not critical, /check
// is a 503 with a clear reason, /readyz 503, /healthz 200 (the cycle is not
// stuck yet).
func TestUnknownBeforeFirstCycle(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	srv := tc.serve(t)

	r := tc.Report()
	wantVerdict(t, r, VerdictUnknown, "the instance poll has not completed even once yet")
	if got := issueKinds(r.Issues); !slices.Equal(got, []string{"unknown:no_poll_yet"}) || r.LastPollAt != nil ||
		r.Controller.LastPollAgeSeconds != nil || len(r.Problems) != 1 {
		t.Errorf("issues before the first cycle: %v, last_poll_at %v", got, r.LastPollAt)
	}
	for _, q := range []string{"", "?level=degraded", "?instance=egress-0"} {
		code, body := get(t, srv.URL+"/check"+q)
		res := decodeCheck(t, body)
		if code != http.StatusServiceUnavailable || res.Pass || res.Verdict != VerdictUnknown ||
			len(res.Unmet) != 1 || !strings.HasPrefix(res.Unmet[0], "the state is unknown: ") {
			t.Errorf("/check%s before the first cycle: %d %s", q, code, body)
		}
	}
	if l := metricLine(t, srv.URL, "watari_controller_verdict "); l != "watari_controller_verdict 3" {
		t.Errorf("verdict metric: %q", l)
	}
	if l := metricLine(t, srv.URL, `watari_controller_issues{severity="unknown"}`); !strings.HasSuffix(l, " 1") {
		t.Errorf("issues metric: %q", l)
	}
	if code, _ := get(t, srv.URL+"/readyz"); code != http.StatusServiceUnavailable {
		t.Errorf("/readyz before the first cycle: %d", code)
	}
	if code, _ := get(t, srv.URL+"/healthz"); code != http.StatusOK {
		t.Errorf("/healthz right after the start: %d", code)
	}
	if text := RenderText(r); !strings.HasPrefix(text, "❓ watari: UNKNOWN — the instance poll") {
		t.Errorf("text:\n%s", text)
	}
	// /check in Russian: the reason and unmet in the Russian catalog.
	_, body := get(t, srv.URL+"/check?lang=ru")
	res := decodeCheck(t, body)
	wantPrefix := i18n.T(i18n.RU, "check.http.state_unknown", "reason", res.Reason)
	if len(res.Unmet) != 1 || res.Unmet[0] != wantPrefix || res.Reason != tc.ReportIn(i18n.RU).Reason {
		t.Errorf("/check?lang=ru: %s", body)
	}
}

// A cycle completed and all instances are down: the controller is ready
// (/readyz 200) and says critical — it must answer exactly then. (The
// controller is past its startup window, see startup_test.go.)
func TestReadyWhenAllInstancesDown(t *testing.T) {
	tc := newCtl(t, staticConfig(2, deadAddr(t), deadAddr(t)), nil)
	srv := tc.serve(t)
	tc.clk.Add(time.Minute)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance is answering")
	if code, _ := get(t, srv.URL+"/readyz"); code != http.StatusOK {
		t.Errorf("/readyz after the first cycle with instances down: %d", code)
	}
	if is := findIssue(r, IssueNoInstancesReachable); is == nil || is.Severity != SeverityCritical {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
	if got := issueKinds(r.Issues); !slices.Contains(got, "degraded:instance_never_answered") {
		t.Errorf("issues: %v", got)
	}
}

// The poll cycle is stuck (the instances are alive): unknown, not "no
// instance is answering"; instances in their last known state; /healthz 503.
func TestUnknownWhenLoopStalled(t *testing.T) {
	f0 := newFake(t, "egress-0", "v1", allUp)
	f1 := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(2, f0.addr(), f1.addr()), nil)
	srv := tc.serve(t)
	wantVerdict(t, tc.cycleNow(t), VerdictDegraded, "vpn-2 is unhealthy on egress-1")

	tc.clk.Add(2 * time.Second) // within unknown_after (3 × 1s)
	wantVerdict(t, tc.Report(), VerdictDegraded, "")
	if code, _ := get(t, srv.URL+"/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz within the threshold: %d", code)
	}

	tc.clk.Add(58 * time.Second)
	r := tc.Report()
	wantVerdict(t, r, VerdictUnknown, "the poll cycle has not completed for 1m")
	if strings.Contains(strings.Join(r.Problems, "\n"), "not answering") {
		t.Errorf("the problems blame the instances: %v", r.Problems)
	}
	if r.Summary.InstancesReachable != 2 || findInstance(r, "egress-0").State != InstanceReady ||
		*findInstance(r, "egress-0").DataAgeSeconds != 60 {
		t.Errorf("the last known state of the instances: %+v", r.Instances)
	}
	// The last known state is in issues too, but unknown decides the verdict.
	if got := issueKinds(r.Issues); got[0] != "unknown:poll_stalled" || !slices.Contains(got, "degraded:upstream_partial") {
		t.Errorf("issues: %v", got)
	}
	if *r.Controller.LastPollAgeSeconds != 60 || r.Controller.UnknownAfterSeconds != 3 {
		t.Errorf("controller: %+v", r.Controller)
	}
	code, body := get(t, srv.URL+"/healthz")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "the poll cycle has not completed for 1m") {
		t.Errorf("/healthz with a stuck cycle: %d %s", code, body)
	}
	code, body = get(t, srv.URL+"/healthz?lang=ru")
	if want := i18n.T(i18n.RU, "check.http.healthz_stalled", "age", i18n.Age(time.Minute), "limit", i18n.Age(3*time.Second)); code != http.StatusServiceUnavailable || !strings.Contains(body, want) {
		t.Errorf("/healthz?lang=ru: %d %s, want %q", code, body, want)
	}
	if code, _ := get(t, srv.URL+"/readyz"); code != http.StatusOK {
		t.Errorf("/readyz stays 200 (liveness decides): %d", code)
	}
	if code, _ := get(t, srv.URL+"/check?level=degraded"); code != http.StatusServiceUnavailable {
		t.Errorf("/check with unknown: %d", code)
	}
	sel, err := r.Select("egress-0", "")
	if err != nil || sel.Selection.Verdict != VerdictUnknown {
		t.Errorf("selection with unknown: %+v %v", sel.Selection, err)
	}

	// The cycle is back.
	wantVerdict(t, tc.cycleNow(t), VerdictDegraded, "vpn-2 is unhealthy on egress-1")
	if code, _ := get(t, srv.URL+"/healthz"); code != http.StatusOK {
		t.Errorf("/healthz after a cycle: %d", code)
	}
}

// The first cycle has not completed within unknown_after since the start:
// /healthz 503.
func TestHealthzFirstCycleNeverCompletes(t *testing.T) {
	tc := newCtl(t, staticConfig(1, deadAddr(t)), nil)
	srv := tc.serve(t)
	tc.clk.Add(10 * time.Second)
	if code, _ := get(t, srv.URL+"/healthz"); code != http.StatusServiceUnavailable {
		t.Errorf("/healthz: %d", code)
	}
}

func TestUnknownAfterConfig(t *testing.T) {
	base := "discovery: {static: [\"127.0.0.1:9090\"]}\n"
	c, err := ParseConfig([]byte(base + "poll: {interval: 2s, timeout: 1s}\n"))
	if err != nil || c.Poll.UnknownAfter.D() != 6*time.Second {
		t.Fatalf("3 × interval by default: %v %v", c.Poll.UnknownAfter.D(), err)
	}
	if _, err := ParseConfig([]byte(base + "poll: {interval: 2s, timeout: 1s, unknown_after: 3s}\n")); err == nil ||
		!strings.Contains(err.Error(), "poll.unknown_after: at least poll.interval + 2 × poll.timeout (4s)") {
		t.Errorf("less than the worst cycle: %v", err)
	}
	if c, err := ParseConfig([]byte(base + "poll: {interval: 2s, timeout: 1s, unknown_after: 1m}\n")); err != nil || c.Poll.UnknownAfter.D() != time.Minute {
		t.Errorf("explicit value: %v", err)
	}
	for name, text := range map[string]string{
		"max_waiters 0":             base + "check: {max_waiters: 0}\n",
		"degrade_on unknown kind":   base + "verdict: {degrade_on: [exit_ip_mismatch]}\n",
		"degrade_on repeated":       base + "verdict: {degrade_on: [exit_stale, exit_stale]}\n",
		"port_name without letters": base + "discovery: {static: [\"127.0.0.1:1\"], port_name: \"123\"}\n",
	} {
		if _, err := ParseConfig([]byte(text)); err == nil {
			t.Errorf("%s: an error was expected", name)
		}
	}
}

// A staged rollout: the canary is updated and healthy, so
// /check?instance=…&version=… passes, although the others run the old version
// and the overall verdict is degraded.
func TestCheckInstanceCanary(t *testing.T) {
	fs := three(t, "v1")
	fs[0].set(func(r *app.StatusReport) { r.Version = "v2" })
	fs[2].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	wantVerdict(t, tc.cycleNow(t), VerdictDegraded, "vpn-2 is unhealthy on egress-2")

	code, body := get(t, srv.URL+"/check?instance=egress-0&version=v2")
	res := decodeCheck(t, body)
	if code != 200 || !res.Pass || res.Selection == nil || res.Selection.Instance != "egress-0" || res.Selection.Verdict != VerdictOK ||
		res.Verdict != VerdictDegraded {
		t.Fatalf("canary: %d %s", code, body)
	}
	for q, want := range map[string]int{
		"version=v2":                               503, // not all of them
		"instance=egress-1&version=v2":             503, // egress-1 is on v1
		"instance=egress-2":                        503, // ready, but vpn-2 is unhealthy — degraded
		"instance=egress-2&level=degraded":         200,
		"instance=egress-0&upstream=vpn-2":         200, // one tunnel
		"instance=egress-2&upstream=vpn-2":         503,
		"upstream=vpn-2&level=degraded":            200, // partial
		"upstream=vpn-2":                           503,
		"instance=egress-0&version=v2&converged=1": 503, // converged is about all of them
	} {
		code, body := get(t, srv.URL+"/check?"+q)
		if code != want {
			t.Errorf("%s: %d, want %d: %s", q, code, want, body)
		}
	}
	_, body = get(t, srv.URL+"/check?instance=egress-1&version=v2")
	if res := decodeCheck(t, body); !slices.Contains(res.Unmet, "egress-1 is on version v1, v2 required") {
		t.Errorf("unmet: %v", res.Unmet)
	}
	_, body = get(t, srv.URL+"/check?instance=egress-1&version=v2&lang=ru")
	if res, want := decodeCheck(t, body), i18n.T(i18n.RU, "check.http.version_mismatch", "name", "egress-1", "version", "v1", "need", "v2"); !slices.Contains(res.Unmet, want) {
		t.Errorf("unmet in Russian: %v, want %q", res.Unmet, want)
	}
	// An unknown instance in /check is not a 404 but an unmet condition (the
	// pod is being recreated: with wait we will wait for it).
	code, body = get(t, srv.URL+"/check?instance=egress-9")
	if res := decodeCheck(t, body); code != 503 || !slices.Contains(res.Unmet, "instance egress-9 not found") {
		t.Errorf("unknown instance: %d %s", code, body)
	}
	// An unreachable canary: the version is unknown.
	fs[0].setFail(true)
	tc.clk.Add(time.Minute)
	tc.cycleNow(t)
	code, body = get(t, srv.URL+"/check?instance=egress-0&version=v2&level=degraded")
	if res := decodeCheck(t, body); code != 503 || !slices.Contains(res.Unmet, "egress-0 is unreachable, its version is unknown") {
		t.Errorf("unreachable canary: %d %s", code, body)
	}
}

// /check?instance=…&wait=… waits until the updated instance answers and becomes healthy.
func TestCheckInstanceWait(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setFail(true)
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	go func() {
		time.Sleep(150 * time.Millisecond)
		fs[1].set(func(r *app.StatusReport) { r.Version = "v2" })
		fs[1].setFail(false)
		tc.cycle(context.Background())
	}()
	code, body := get(t, srv.URL+"/check?instance=egress-1&version=v2&wait=5s")
	if res := decodeCheck(t, body); code != 200 || !res.Pass || res.TimedOut {
		t.Fatalf("%d %s", code, body)
	}
}

// The limit of concurrent waits: beyond it — 429 with Retry-After; requests
// without wait are not limited.
func TestCheckMaxWaiters(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": false})
	cfg := strings.Replace(staticConfig(1, f.addr()), "check: {max_wait: 5s}", "check: {max_wait: 5s, max_waiters: 2}", 1)
	tc := newCtl(t, cfg, nil)
	srv := tc.serve(t)
	tc.cycleNow(t)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/check?wait=5s", nil)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		})
	}
	waitUntil(t, "two waiters", func() bool { return tc.waiters.Load() >= 2 })
	resp, err := http.Get(srv.URL + "/check?wait=5s") //nolint:noctx // the test server
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "1" {
		t.Errorf("the third waiter: %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if code, _ := get(t, srv.URL+"/check"); code != http.StatusServiceUnavailable {
		t.Errorf("without wait the limit does not apply: %d", code)
	}
	cancel()
	wg.Wait()
	if !testwait.Poll(t, testwait.Default, func() bool { return tc.waiters.Load() == 0 }) {
		t.Errorf("waiters counter after cancellation: %d", tc.waiters.Load())
	}
	if l := metricLine(t, srv.URL, `watari_controller_check_waits_total{result="rejected"}`); !strings.HasSuffix(l, " 1") {
		t.Errorf("metric: %q", l)
	}
}

// issues[]: kinds, severity, binding; problems and notes are their texts.
func TestIssuesStructure(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	fs[2].set(func(r *app.StatusReport) { r.Version = "v2" })
	tc := newCtl(t, staticConfig(4, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "instances missing: 3 of 4 visible")
	if got := issueKinds(r.Issues); !slices.Equal(got, []string{"degraded:instances_missing", "degraded:upstream_partial", "note:rollout_in_progress"}) {
		t.Fatalf("issues: %v", got)
	}
	up := findIssue(r, IssueUpstreamPartial)
	if !slices.Equal(up.Instances, []string{"egress-1"}) || !slices.Equal(up.Upstreams, []string{"vpn-2"}) || up.Text != "vpn-2 is unhealthy on egress-1" {
		t.Errorf("upstream_partial: %+v", up)
	}
	if ro := findIssue(r, IssueRolloutInProgress); !slices.Equal(ro.Instances, []string{"egress-0", "egress-1", "egress-2"}) || ro.Upstreams == nil {
		t.Errorf("rollout: %+v", ro)
	}
	if !slices.Equal(r.Problems, []string{"instances missing: 3 of 4 visible", "vpn-2 is unhealthy on egress-1"}) || len(r.Notes) != 1 {
		t.Errorf("problems/notes: %v / %v", r.Problems, r.Notes)
	}
	sel, _ := r.Select("egress-1", "")
	if got := issueKinds(sel.Selection.Issues); !slices.Equal(got, []string{"degraded:upstream_partial", "note:rollout_in_progress"}) {
		t.Errorf("selection issues: %v", got)
	}

	for _, f := range fs {
		f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	}
	r = tc.cycleNow(t)
	if is := r.Issues[0]; is.Severity != SeverityCritical || is.Kind != IssueNoHealthyTunnels {
		t.Errorf("the first entry when critical: %+v", is)
	}
	if got := issueKinds(r.Issues); !slices.Contains(got, "degraded:instance_not_ready") || !slices.Contains(got, "degraded:upstream_down") {
		t.Errorf("issues: %v", got)
	}
}

// A selection by instance counts upstreams from the controller's list that
// the instance lacks: the overall verdict is degraded, and the selection is
// not ok.
func TestSelectionInstanceAbsentUpstream(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true})
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "vpn-2 is not in the configuration of any instance")
	if is := findIssue(r, IssueUpstreamNotConfigured); is == nil || !slices.Equal(is.Upstreams, []string{"vpn-2"}) {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
	sel, err := r.Select("egress-0", "")
	if err != nil {
		t.Fatal(err)
	}
	in := sel.Instances[0]
	if sel.Selection.Verdict != VerdictDegraded || in.TunnelsHealthy != 1 || in.TunnelsTotal != 2 ||
		!strings.Contains(sel.Selection.Reason, "vpn-2 — the instance has no such upstream") {
		t.Errorf("selection: %+v; instance %+v", sel.Selection, in)
	}
}

// verdict.degrade_on: the chosen discrepancy kinds make the verdict degraded;
// by default they are only notes.
func TestDegradeOnDiscrepancies(t *testing.T) {
	fs := richThree(t)
	fs[0].set(func(r *app.StatusReport) { r.Upstreams[2].Exit.Country = "DE" })
	tc := newCtl(t, bareConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if is := findIssue(r, DiscCountryMismatch); is == nil || is.Severity != SeverityNote {
		t.Fatalf("a note by default: %v", issueKinds(r.Issues))
	}

	writeConfig(t, tc.path, bareConfig(3, addrs(fs)...)+"verdict: {degrade_on: [country_mismatch]}\n")
	tc.reloadOnce()
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "vpn-3: exit country DE, expected FR (on egress-0)")
	is := findIssue(r, DiscCountryMismatch)
	if is.Severity != SeverityDegraded || !slices.Equal(is.Upstreams, []string{"vpn-3"}) || !slices.Equal(is.Instances, []string{"egress-0"}) {
		t.Errorf("issue: %+v", is)
	}
	if d := findUpstream(r, "vpn-3").Discrepancies; len(d) != 1 || d[0].Severity != SeverityDegraded {
		t.Errorf("discrepancies: %+v", d)
	}
	if !slices.Equal(r.Controller.DegradeOn, []string{"country_mismatch"}) {
		t.Errorf("controller.degrade_on: %v", r.Controller.DegradeOn)
	}
	sel, _ := r.Select("", "vpn-3")
	if !slices.Contains(sel.Selection.Problems, is.Text) {
		t.Errorf("selection by upstream: %+v", sel.Selection)
	}
}

// srvResolver is a fake DNS with SRV records of the headless Service.
type srvResolver struct {
	mu     sync.Mutex
	srv    []*net.SRV
	srvErr error
	hosts  map[string][]string // SRV target or Service name → addresses
	asked  []string
}

func (r *srvResolver) set(srv []*net.SRV, srvErr error, hosts map[string][]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.srv, r.srvErr, r.hosts = srv, srvErr, hosts
}

func (r *srvResolver) LookupSRV(_ context.Context, service, proto, name string) (string, []*net.SRV, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, fmt.Sprintf("_%s._%s.%s", service, proto, name))
	return "", slices.Clone(r.srv), r.srvErr
}

func (r *srvResolver) LookupHost(_ context.Context, host string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ips, ok := r.hosts[host]; ok {
		return slices.Clone(ips), nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

const svc = "egress-headless.egress.svc.cluster.local"

func pod(name string) *net.SRV {
	return &net.SRV{Target: name + "." + svc + ".", Port: 9090, Priority: 0, Weight: 33}
}

// The instance name from SRV is known from the first cycle, before its
// /status answers: the row, the matrix key and the metric labels do not
// change when it answers.
func TestDiscoverySRVNames(t *testing.T) {
	res := &srvResolver{}
	pn := &podNet{m: map[string]string{}}
	tc := newCtlOpts(t, dnsConfig(2), Options{Resolver: res, Client: pn.client()})
	srv := tc.serve(t)
	pn.set("10.42.0.1:9090", newFake(t, "egress-0", "v1", allUp))
	res.set([]*net.SRV{pod("egress-0"), pod("egress-1")}, nil, map[string][]string{
		"egress-0." + svc + ".": {"10.42.0.1"}, "egress-1." + svc + ".": {"10.42.0.2"},
	})

	r := tc.cycleNow(t)
	if res.asked[0] != "_admin._tcp."+svc {
		t.Errorf("SRV query: %v", res.asked)
	}
	in := findInstance(r, "egress-1")
	if in == nil || in.NameSource != NameFromDNS || in.Address != "10.42.0.2:9090" || in.State != InstanceUnreachable {
		t.Fatalf("egress-1 before its answer: %+v", r.Instances)
	}
	wantVerdict(t, r, VerdictDegraded, "egress-1 is not answering")
	if is := findIssue(r, IssueInstanceNeverAnswered); is == nil || !slices.Equal(is.Instances, []string{"egress-1"}) {
		t.Errorf("issue: %+v", is)
	}
	if l := metricLine(t, srv.URL, `watari_controller_instance_reachable{instance="egress-1",watari_instance="egress-1"}`); l == "" {
		t.Errorf("no metric with the name from DNS")
	}

	pn.set("10.42.0.2:9090", newFake(t, "egress-1", "v1", allUp))
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if in := findInstance(r, "egress-1"); in.NameSource != NameFromStatus || len(r.Instances) != 2 {
		t.Errorf("after the answer: %+v", r.Instances)
	}
	if _, ok := r.Matrix["egress-1"]; !ok {
		t.Errorf("matrix: %v", r.Matrix)
	}

	// The pod was recreated with a new address: one egress-1 row with the new address at once.
	pn.set("10.42.0.2:9090", nil)
	res.set([]*net.SRV{pod("egress-0"), pod("egress-1")}, nil, map[string][]string{
		"egress-0." + svc + ".": {"10.42.0.1"}, "egress-1." + svc + ".": {"10.42.0.7"},
	})
	r = tc.cycleNow(t)
	if len(r.Instances) != 2 || findInstance(r, "egress-1").Address != "10.42.0.7:9090" || findInstance(r, "egress-1").NameSource != NameFromDNS {
		t.Errorf("recreated: %+v", r.Instances)
	}

	// The instance calls itself differently than DNS does: a note; the name comes from the answer.
	pn.set("10.42.0.7:9090", newFake(t, "egress-9", "v1", allUp))
	r = tc.cycleNow(t)
	if is := findIssue(r, IssueInstanceNameMismatch); is == nil || !strings.Contains(is.Text, "calls itself egress-9, but in DNS it is egress-1") {
		t.Errorf("name mismatch: %v", issueKinds(r.Issues))
	}
}

// SRV did not answer: discovery by A/AAAA, without names, with a note; a pod
// without a hostname (the target is the address with dashes) has no name
// either.
func TestDiscoverySRVFallback(t *testing.T) {
	res := &srvResolver{}
	pn := &podNet{m: map[string]string{}}
	tc := newCtlOpts(t, dnsConfig(1), Options{Resolver: res, Client: pn.client()})
	res.set(nil, &net.DNSError{Err: "no such host", IsNotFound: true}, map[string][]string{svc: {"10.42.0.1"}})
	r := tc.cycleNow(t)
	if in := findInstance(r, "10.42.0.1:9090"); in == nil || in.NameSource != NameFromAddress {
		t.Fatalf("without SRV: %+v", r.Instances)
	}
	if is := findIssue(r, IssueDiscoveryNoNames); is == nil || is.Severity != SeverityNote || r.Controller.Discovery.SRVError == "" {
		t.Errorf("note: %v / %+v", issueKinds(r.Issues), r.Controller.Discovery)
	}

	res.set([]*net.SRV{{Target: "10-42-0-1." + svc + ".", Port: 9090}}, nil, map[string][]string{"10-42-0-1." + svc + ".": {"10.42.0.1"}})
	r = tc.cycleNow(t)
	if in := findInstance(r, "10.42.0.1:9090"); in == nil || in.NameSource != NameFromAddress || findIssue(r, IssueDiscoveryNoNames) != nil {
		t.Errorf("an address target is not a name: %+v", r.Instances)
	}
	if podName("egress-0."+svc+".", "10.42.0.1") != "egress-0" || podName("10-42-0-1.x.", "10.42.0.1") != "" ||
		podName("fd00--1.x.", "fd00::1") != "" {
		t.Error("podName")
	}
	// port_name: "" — SRV is not queried.
	res2 := &srvResolver{}
	res2.set(nil, nil, map[string][]string{svc: {"10.42.0.1"}})
	tc2 := newCtlOpts(t, strings.Replace(dnsConfig(1), "port: 9090}", "port: 9090, port_name: \"\"}", 1), Options{Resolver: res2, Client: pn.client()})
	tc2.cycleNow(t)
	if len(res2.asked) != 0 {
		t.Errorf("SRV with port_name \"\": %v", res2.asked)
	}
}

// The v3 contract as a consumer sees it: lists are [], numbers and times
// without a value are null, a matrix cell has four fields, removed fields are
// absent.
func TestContractV3Shape(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true})
	tc := newCtl(t, staticConfig(2, f.addr(), deadAddr(t)), nil)
	srv := tc.serve(t)
	tc.cycleNow(t)
	_, body := get(t, srv.URL+"/status")
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m["schema_version"].(float64) != 3 || m["selection"] != nil {
		t.Errorf("schema_version/selection: %v %v", m["schema_version"], m["selection"])
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, vv := range x {
				walk(path+"."+k, vv)
			}
		case []any:
			for i, vv := range x {
				walk(fmt.Sprintf("%s[%d]", path, i), vv)
			}
		case nil:
			// null is allowed only for objects, numbers and times (not for lists and strings);
			// conn_stats is an object.
			for _, suf := range []string{"s", "_on", "addresses", "instances", "upstreams", "ips", "countries", "colos", "problems", "notes"} {
				if strings.HasSuffix(path, suf) && !strings.HasSuffix(path, "_seconds") && !strings.HasSuffix(path, "_ms") &&
					!strings.HasSuffix(path, "_bytes") && !strings.HasSuffix(path, "selection") && !strings.HasSuffix(path, "conn_stats") {
					t.Errorf("%s: null instead of []", path)
				}
			}
		}
	}
	walk("", m)
	cell := m["matrix"].(map[string]any)["egress-0"].(map[string]any)["vpn-2"].(map[string]any)
	if len(cell) != 4 || cell["state"] != CellAbsent {
		t.Errorf("cell: %v", cell)
	}
	var absent map[string]any
	for _, tr := range m["tunnels"].([]any) {
		if tr.(map[string]any)["id"] == "egress-0/vpn-2" {
			absent = tr.(map[string]any)
		}
	}
	if absent["server"] != nil || absent["exit"] != nil || absent["state"] != CellAbsent {
		t.Errorf("absent tunnel: server=%v exit=%v", absent["server"], absent["exit"])
	}
	disc := m["controller"].(map[string]any)["discovery"].(map[string]any)
	if disc["port"] != nil || disc["dns"] != "" || disc["mode"] != "static" {
		t.Errorf("discovery static: %v", disc)
	}
	u := m["upstreams"].([]any)[0].(map[string]any)
	if u["server"].(map[string]any)["port"] != nil {
		t.Errorf("an unknown server port is null: %v", u["server"])
	}
	_, body = get(t, srv.URL+"/status?instance=egress-0")
	var sm map[string]any
	_ = json.Unmarshal([]byte(body), &sm)
	sel := sm["selection"].(map[string]any)
	for _, k := range []string{"instance", "upstream", "verdict", "reason", "issues", "problems", "notes", "tunnels_healthy", "tunnels_total"} {
		if _, ok := sel[k]; !ok {
			t.Errorf("selection: no %s", k)
		}
	}
	if sel["upstream"] != "" {
		t.Errorf("selection.upstream without a selection is \"\": %v", sel["upstream"])
	}
}

// The deploy/k8s example: the controller's readiness probe is /readyz, liveness /healthz.
func TestDeployControllerProbes(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/k8s/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Readiness struct {
								HTTPGet struct{ Path string } `yaml:"httpGet"`
							} `yaml:"readinessProbe"`
							Liveness struct {
								HTTPGet struct{ Path string } `yaml:"httpGet"`
							} `yaml:"livenessProbe"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); err != nil {
			t.Fatal("deploy/k8s/controller.yaml has no Deployment")
		}
		if doc.Kind != "Deployment" {
			continue
		}
		c := doc.Spec.Template.Spec.Containers[0]
		if c.Readiness.HTTPGet.Path != "/readyz" || c.Liveness.HTTPGet.Path != "/healthz" {
			t.Errorf("probes: readiness %q, liveness %q", c.Readiness.HTTPGet.Path, c.Liveness.HTTPGet.Path)
		}
		return
	}
}
