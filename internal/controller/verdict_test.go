package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

var allUp = map[string]bool{"vpn-1": true, "vpn-2": true}

func three(t *testing.T, version string) []*fakeInstance {
	t.Helper()
	return []*fakeInstance{
		newFake(t, "egress-0", version, allUp),
		newFake(t, "egress-1", version, allUp),
		newFake(t, "egress-2", version, allUp),
	}
}

func addrs(fs []*fakeInstance) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.addr()
	}
	return out
}

func wantVerdict(t *testing.T, r Report, verdict, reasonPart string) {
	t.Helper()
	if r.Verdict != verdict {
		t.Fatalf("verdict %s, want %s; reason: %s", r.Verdict, verdict, r.Reason)
	}
	if reasonPart != "" && !strings.Contains(r.Reason, reasonPart) {
		t.Fatalf("reason lacks %q: %s", reasonPart, r.Reason)
	}
}

func TestVerdictOK(t *testing.T) {
	fs := three(t, "v1")
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "3 of 3 instances ready")
	s := r.Summary
	if s.InstancesExpected != 3 || s.InstancesVisible != 3 || s.InstancesReachable != 3 || s.InstancesReady != 3 || s.InstancesMissing != 0 {
		t.Errorf("counters: %+v", s)
	}
	if s.TunnelsHealthy != 6 || s.TunnelsTotal != 6 || s.UpstreamsHealthy != 2 {
		t.Errorf("tunnels/upstreams: %+v", s)
	}
	if r.RolloutInProgress || len(r.Versions) != 1 || r.Versions[0].Version != "v1" {
		t.Errorf("versions: %+v", r.Versions)
	}
	u := findUpstream(r, "vpn-1")
	if u.Title != "vpn-1" || u.Location != "" || u.State != UpstreamHealthy || u.HealthyInstances != 3 || u.TotalInstances != 3 {
		t.Errorf("vpn-1: %+v", u)
	}
	if u.LatencyAvgMs == nil || *u.LatencyAvgMs != 40 || *u.LatencyMaxMs != 40 {
		t.Errorf("latency: %v %v", u.LatencyAvgMs, u.LatencyMaxMs)
	}
	in := findInstance(r, "egress-1")
	if in == nil || !in.Ready || in.State != InstanceReady || in.TunnelsHealthy != 2 || in.Version != "v1" || in.DataAgeSeconds == nil || *in.DataAgeSeconds != 0 {
		t.Errorf("egress-1: %+v", in)
	}
	if c := r.Matrix["egress-2"]["vpn-2"]; c.State != "healthy" || !c.Healthy || c.LatencyMs == nil {
		t.Errorf("matrix: %+v", c)
	}
	if len(r.Problems) != 0 {
		t.Errorf("problems: %v", r.Problems)
	}
}

func TestVerdictMissingInstance(t *testing.T) {
	fs := three(t, "v1")[:2]
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "2 of 3 visible")
	if r.Summary.InstancesMissing != 1 {
		t.Errorf("missing: %+v", r.Summary)
	}
}

func TestVerdictUnreachableInstance(t *testing.T) {
	fs := three(t, "v1")
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")

	// One failed poll with fresh data is not degradation yet, but it shows.
	fs[1].setFail(true)
	tc.clk.Add(5 * time.Second)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	in := findInstance(r, "egress-1")
	if in.PollError != "HTTP 500" || !in.Reachable || *in.DataAgeSeconds != 5 {
		t.Fatalf("egress-1 after one failure: %+v", in)
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "the last poll failed") {
		t.Errorf("notes: %v", r.Notes)
	}

	// Longer than stale_after: unreachable, verdict degraded, the data stays.
	tc.clk.Add(11 * time.Second)
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "egress-1 is unreachable (data from 16s ago): HTTP 500")
	in = findInstance(r, "egress-1")
	if in.State != InstanceUnreachable || in.Reachable || in.Ready || in.Version != "v1" || *in.DataAgeSeconds != 16 {
		t.Fatalf("egress-1: %+v", in)
	}
	if c := r.Matrix["egress-1"]["vpn-1"]; !c.Stale {
		t.Errorf("the unreachable instance's cell must be stale: %+v", c)
	}
	if u := findUpstream(r, "vpn-1"); u.TotalInstances != 2 || u.State != UpstreamHealthy {
		t.Errorf("stale data must not count in upstreams: %+v", u)
	}
	if r.Summary.InstancesVisible != 3 || r.Summary.InstancesReachable != 2 {
		t.Errorf("counters: %+v", r.Summary)
	}

	// Back to life.
	fs[1].setFail(false)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")
}

func TestVerdictNeverAnswered(t *testing.T) {
	fs := three(t, "v1")[:2]
	dead := deadAddr(t)
	tc := newCtl(t, staticConfig(3, append(addrs(fs), dead)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, dead+" is not answering")
	in := findInstance(r, dead)
	if in == nil || in.NameSource != NameFromAddress || in.State != InstanceUnreachable || in.DataAgeSeconds != nil || in.PollError == "" {
		t.Fatalf("nameless: %+v", in)
	}
	if r.Summary.InstancesMissing != 0 || r.Summary.InstancesVisible != 3 {
		t.Errorf("an unreachable address counts as visible: %+v", r.Summary)
	}
}

func TestVerdictOneUpstreamOnOneInstance(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "vpn-2 is unhealthy on egress-1")
	u := findUpstream(r, "vpn-2")
	if u.State != UpstreamPartial || u.HealthyInstances != 2 || u.TotalInstances != 3 ||
		strings.Join(u.UnhealthyOn, ",") != "egress-1" || u.LastError != "dial tcp: i/o timeout" || u.LastErrorInstance != "egress-1" {
		t.Errorf("vpn-2: %+v", u)
	}
	if c := r.Matrix["egress-1"]["vpn-2"]; c.Healthy || c.State != "unhealthy" {
		t.Errorf("cell: %+v", c)
	}
	if in := findInstance(r, "egress-1"); in.TunnelsHealthy != 1 || in.TunnelsTotal != 2 || !in.Ready {
		t.Errorf("egress-1: %+v", in)
	}
}

func TestVerdictUpstreamDownEverywhere(t *testing.T) {
	fs := three(t, "v1")
	for _, f := range fs {
		f.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	}
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "vpn-2 is unhealthy on all instances")
	if u := findUpstream(r, "vpn-2"); u.State != UpstreamDown || u.HealthyInstances != 0 || len(u.UnhealthyOn) != 3 || u.LatencyAvgMs != nil {
		t.Errorf("vpn-2: %+v", u)
	}
	if r.Summary.UpstreamsDown != 1 || r.Summary.UpstreamsHealthy != 1 {
		t.Errorf("summary: %+v", r.Summary)
	}
}

func TestVerdictConfiguredUpstreamAbsent(t *testing.T) {
	// The controller configuration has vpn-1 and vpn-2, the instances know only vpn-1 and vpn-3.
	ups := map[string]bool{"vpn-1": true, "vpn-3": true}
	f := newFake(t, "egress-0", "v1", ups)
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "vpn-2 is not in the configuration of any instance")
	if got := []string{r.Upstreams[0].Name, r.Upstreams[1].Name, r.Upstreams[2].Name}; strings.Join(got, ",") != "vpn-1,vpn-2,vpn-3" {
		t.Errorf("upstream order: %v", got)
	}
	if c := r.Matrix["egress-0"]["vpn-2"]; c.State != CellAbsent {
		t.Errorf("cell of an absent upstream: %+v", c)
	}
}

func TestVerdictRolloutIsNotError(t *testing.T) {
	fs := three(t, "v1")
	fs[0].set(func(r *app.StatusReport) { r.Version = "v2" })
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if !r.RolloutInProgress || len(r.Versions) != 2 || r.Versions[0].Version != "v1" || len(r.Versions[0].Instances) != 2 {
		t.Errorf("versions: %+v", r.Versions)
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "rolling update in progress") {
		t.Errorf("notes: %v", r.Notes)
	}
}

func TestVerdictNotReadyAndStopping(t *testing.T) {
	fs := three(t, "v1")
	fs[0].setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	fs[2].set(func(r *app.StatusReport) { r.Stopping, r.Ready = true, false })
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "egress-0 is not ready")
	if !strings.Contains(strings.Join(r.Problems, "\n"), "egress-2 is shutting down") {
		t.Errorf("problems: %v", r.Problems)
	}
	if findInstance(r, "egress-2").State != InstanceStopping || findInstance(r, "egress-0").State != InstanceNotReady {
		t.Errorf("states: %+v", r.Instances)
	}
	if r.Summary.InstancesReady != 1 {
		t.Errorf("ready: %d", r.Summary.InstancesReady)
	}
}

func TestVerdictNoTunnelsCritical(t *testing.T) {
	fs := three(t, "v1")
	for _, f := range fs {
		f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	}
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no healthy tunnel on any instance")
	if r.Summary.TunnelsHealthy != 0 || r.Summary.UpstreamsDown != 2 {
		t.Errorf("summary: %+v", r.Summary)
	}
}

func TestVerdictAllUnreachableCritical(t *testing.T) {
	tc := newCtl(t, staticConfig(2, deadAddr(t), deadAddr(t)), nil)
	tc.clk.Add(time.Minute) // past the startup window
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance is answering")
	if len(r.Instances) != 2 {
		t.Errorf("unreachable instances must not drop out: %+v", r.Instances)
	}
	if u := findUpstream(r, "vpn-1"); u.State != UpstreamDown || u.TotalInstances != 0 {
		t.Errorf("vpn-1 without data: %+v", u)
	}
}

func TestVerdictStaleAllCritical(t *testing.T) {
	fs := three(t, "v1")
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	tc.cycleNow(t)
	for _, f := range fs {
		f.setFail(true)
	}
	tc.clk.Add(20 * time.Second)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance is answering")
	for _, in := range r.Instances {
		if in.State != InstanceUnreachable || in.Version != "v1" || *in.DataAgeSeconds != 20 {
			t.Errorf("%s: %+v", in.Name, in)
		}
	}
}

func TestReasonTruncated(t *testing.T) {
	p := []string{"a", "b", "c", "d", "e"}
	if got := joinReason(i18n.EN, p); got != "a; b; c (and 2 more)" {
		t.Errorf("%q", got)
	}
	want := i18n.T(i18n.RU, "report.reason.more", "reasons", "a; b; c", "n", 2)
	if got := joinReason(i18n.RU, p); got != want || !strings.HasPrefix(got, "a; b; c (") {
		t.Errorf("ru: %q, want %q", got, want)
	}
}

func TestFmtAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 7 * time.Second: "7s", 185 * time.Second: "3m 5s", 120 * time.Second: "2m",
		2*time.Hour + 10*time.Minute: "2h 10m", -time.Second: "0s",
	} {
		if got := fmtAgeIn(i18n.EN, d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
		if got, want := fmtAgeIn(i18n.RU, d), i18n.FormatDuration(i18n.RU, d, i18n.StyleAge); got != want {
			t.Errorf("ru %v: %q, want %q", d, got, want)
		}
	}
}

// One name from two addresses (a configuration error): one row and a note.
func TestDuplicateName(t *testing.T) {
	a := newFake(t, "egress-0", "v1", allUp)
	b := newFake(t, "egress-0", "v1", allUp)
	tc := newCtl(t, staticConfig(2, a.addr(), b.addr()), nil)
	r := tc.cycleNow(t)
	if len(r.Instances) != 1 {
		t.Fatalf("rows: %+v", r.Instances)
	}
	wantVerdict(t, r, VerdictDegraded, "1 of 2 visible")
	if !strings.Contains(strings.Join(r.Notes, "\n"), "answers from two addresses") {
		t.Errorf("notes: %v", r.Notes)
	}
}

// Instance health for control decisions: the verdict strings are in the
// language of the report the snapshot was taken from; the messages re-render
// in another language (checksIn, copyVerdict.why), including tunnel statuses.
func TestHealthJudgeLanguages(t *testing.T) {
	fs := three(t, "v1")
	fs[1].setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
	tc.cycleNow(t)
	now := tc.clk.Now()
	rep := tc.ReportIn(i18n.EN)
	hs := healthOf(&rep, now)

	v := hs.judge("egress-1", nil, now)
	if v.ok || v.why.In(i18n.EN) != "no pod" || v.why.In(i18n.RU) != i18n.T(i18n.RU, "health.pod.none") {
		t.Fatalf("judge without a pod: %+v", v)
	}
	var tunnels RolloutCheck
	for _, c := range v.checks {
		if c.Name == "tunnels" {
			tunnels = c
		}
	}
	if tunnels.OK || !strings.HasPrefix(tunnels.Text, "tunnels are unhealthy — vpn-2: unhealthy") {
		t.Errorf("tunnels check: %+v", tunnels)
	}
	ru := checksIn(v.checks, i18n.RU)
	if ru[0].Text != i18n.T(i18n.RU, "health.pod.none") || v.checks[0].Text != "no pod" {
		t.Errorf("checksIn must re-render a copy: %+v / %+v", ru[0], v.checks[0])
	}
	for _, c := range ru {
		if c.Name == "tunnels" && !strings.Contains(c.Text, i18n.T(i18n.RU, "report.tunnel.unhealthy")) {
			t.Errorf("Russian tunnels check: %q", c.Text)
		}
	}

	// A snapshot of a Russian report: its strings are Russian.
	rr := tc.ReportIn(i18n.RU)
	if v := healthOf(&rr, now).judge("egress-1", nil, now); v.checks[0].Text != i18n.T(i18n.RU, "health.pod.none") {
		t.Errorf("Russian snapshot: %+v", v.checks[0])
	}
	// A check received from the leader (no message, only its code) is
	// rebuilt in the reader's language.
	wire := v.checks[0]
	wire.msg = i18n.Message{}
	if got := checksIn([]RolloutCheck{wire}, i18n.RU)[0].Text; got != i18n.T(i18n.RU, "health.pod.none") || wire.TextCode != "health.pod.none" {
		t.Errorf("relayed check: %q (%+v)", got, wire)
	}
}

// controllerStarting, by the unknown issues (#84).
func TestControllerStarting(t *testing.T) {
	is := func(sev, kind string) Issue { return Issue{Severity: sev, Kind: kind} }
	for _, tt := range []struct {
		name    string
		verdict string
		issues  []Issue
		want    bool
	}{
		{"lists_pending", VerdictUnknown, []Issue{is(SeverityNote, IssueInstanceStopping), is(SeverityUnknown, IssueListsPending)}, true},
		{"discovery_pending", VerdictUnknown, []Issue{is(SeverityUnknown, IssueDiscoveryPending)}, true},
		{"no_answer_yet", VerdictUnknown, []Issue{is(SeverityUnknown, IssueNoAnswerYet)}, true},
		{"no_poll_yet", VerdictUnknown, []Issue{is(SeverityUnknown, IssueNoPollYet)}, true},
		{"poll stalled", VerdictUnknown, []Issue{is(SeverityUnknown, IssuePollStalled)}, false},
		{"tunnels starting", VerdictUnknown, []Issue{is(SeverityUnknown, IssueTunnelsStarting)}, false},
		{"a start and a stall", VerdictUnknown, []Issue{is(SeverityUnknown, IssueListsPending), is(SeverityUnknown, IssuePollStalled)}, false},
		{"degraded", VerdictDegraded, []Issue{is(SeverityDegraded, IssueInstanceStopping)}, false},
		{"unknown without an issue", VerdictUnknown, nil, false},
	} {
		if got := controllerStarting(&Report{Verdict: tt.verdict, Issues: tt.issues}); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
}
