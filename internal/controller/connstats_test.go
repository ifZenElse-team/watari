package controller

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/connstats"
)

// connCounts is what a fake instance reports for one upstream.
type connCounts struct {
	established, noData, reset, slow int
}

func (c connCounts) stats() *connstats.Stats {
	var r connstats.Recorder
	for range c.established {
		r.Established(200 * time.Millisecond)
	}
	for i := range c.established {
		if i < c.slow {
			r.FirstByte(10 * time.Second)
		} else {
			r.FirstByte(300 * time.Millisecond)
		}
	}
	for range c.noData {
		r.Ended(connstats.CauseNoData)
	}
	for range c.reset {
		r.Ended(connstats.CauseReset)
	}
	s := r.Stats()
	return &s
}

// setConn sets the counters a fake instance reports per upstream (nil: the
// upstream has no conn_stats, as from 1.8.0).
func setConn(f *fakeInstance, by map[string]*connCounts) {
	f.set(func(r *app.StatusReport) {
		for i := range r.Upstreams {
			if c := by[r.Upstreams[i].Name]; c != nil {
				r.Upstreams[i].ConnStats = c.stats()
			} else {
				r.Upstreams[i].ConnStats = nil
			}
		}
	})
}

func tunnelOf(r Report, id string) *TunnelReport {
	for i := range r.Tunnels {
		if r.Tunnels[i].ID == id {
			return &r.Tunnels[i]
		}
	}
	return nil
}

// The windows come from the differences between polls; an instance restart
// counts from zero; an instance seen for the first time that started before
// the controller is a baseline, not a burst.
func TestConnStatsWindows(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true})
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	setConn(f, map[string]*connCounts{"vpn-1": {established: 1000, noData: 10}})
	r := tc.cycleNow(t)
	tr := tunnelOf(r, "egress-0/vpn-1")
	if tr == nil || tr.ConnStats == nil || tr.ConnStats.Total.Established != 1000 || tr.ConnStats.Total.Abnormal != 10 {
		t.Fatalf("total: %+v", tr)
	}
	if w := tr.ConnStats.Last60m; w == nil || w.Established != 0 || w.Since == nil {
		t.Fatalf("first answer is a baseline: %+v", w)
	}

	tc.clk.Add(time.Minute)
	setConn(f, map[string]*connCounts{"vpn-1": {established: 1100, noData: 12, reset: 1}})
	tc.cycleNow(t)
	tc.clk.Add(10 * time.Minute)
	setConn(f, map[string]*connCounts{"vpn-1": {established: 1150, noData: 12, reset: 1}})
	r = tc.cycleNow(t)
	tr = tunnelOf(r, "egress-0/vpn-1")
	if w := tr.ConnStats.Last60m; w.Established != 150 || w.Abnormal != 3 || w.AbnormalByCause[connstats.CauseReset] != 1 {
		t.Errorf("last hour: %+v", w)
	}
	if w := tr.ConnStats.Last5m; w == nil || w.Established != 50 || w.Abnormal != 0 {
		t.Errorf("last 5 minutes: %+v", w)
	}
	u := findUpstream(r, "vpn-1")
	if u.ConnStats == nil || u.ConnStats.Last60m.Established != 150 || len(u.ConnStats.Instances) != 1 {
		t.Errorf("server: %+v", u.ConnStats)
	}
	if c := r.Matrix["egress-0"]["vpn-1"].Conn; c == nil || c.Established != 150 || c.Abnormal != 3 {
		t.Errorf("cell: %+v", c)
	}

	// A restart: the counters begin again; what was counted since is added.
	f.set(func(r *app.StatusReport) { r.StartedAt = tc.clk.Now().Add(-30 * time.Second) })
	setConn(f, map[string]*connCounts{"vpn-1": {established: 20, reset: 2}})
	f.set(func(r *app.StatusReport) { r.StartedAt = tc.clk.Now().Add(-30 * time.Second) })
	tc.clk.Add(time.Minute)
	r = tc.cycleNow(t)
	tr = tunnelOf(r, "egress-0/vpn-1")
	if w := tr.ConnStats.Last60m; w.Established != 170 || w.AbnormalByCause[connstats.CauseReset] != 3 {
		t.Errorf("after a restart: %+v", w)
	}
	if tr.ConnStats.Total.Established != 20 {
		t.Errorf("total after a restart is the instance's own: %+v", tr.ConnStats.Total)
	}

	// An hour later the old minutes are gone.
	tc.clk.Add(2 * time.Hour)
	r = tc.cycleNow(t)
	if w := tunnelOf(r, "egress-0/vpn-1").ConnStats.Last60m; w == nil || w.Established != 0 {
		t.Errorf("an hour later: %+v", w)
	}

	// The controller's metrics: monotonic sums since it first saw the pair.
	m := metricsText(t, tc.metrics.reg)
	for _, want := range []string{
		`watari_controller_tunnel_connections_established_total{instance="egress-0",upstream="vpn-1",watari_instance="egress-0"} 170`,
		`watari_controller_tunnel_connections_abnormal_total{cause="reset",instance="egress-0",upstream="vpn-1",watari_instance="egress-0"} 3`,
		`watari_controller_tunnel_first_byte_seconds_bucket{instance="egress-0",upstream="vpn-1",watari_instance="egress-0",le="0.5"}`,
		`watari_controller_upstream_stands_out{kind="abnormal",upstream="vpn-1"} 0`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics: no %s\n%.1500s", want, m)
		}
	}
}

// An instance that answers like 1.8.0 (no conn_stats) is "no data": its
// tunnels have conn_stats null and it is named in the server's
// instances_without_data, never counted as zeros that would look healthy.
func TestConnStatsOlderInstanceIsNoData(t *testing.T) {
	old := newFake(t, "egress-0", "1.8.0", map[string]bool{"vpn-1": true})
	cur := newFake(t, "egress-1", "1.9.0", map[string]bool{"vpn-1": true})
	tc := newCtl(t, staticConfig(2, old.addr(), cur.addr()), nil)
	setConn(cur, map[string]*connCounts{"vpn-1": {established: 100, noData: 40}})
	r := tc.cycleNow(t)

	if tr := tunnelOf(r, "egress-0/vpn-1"); tr == nil || tr.ConnStats != nil {
		t.Fatalf("1.8.0 tunnel: %+v", tr)
	}
	if c := r.Matrix["egress-0"]["vpn-1"]; c.Conn != nil {
		t.Errorf("1.8.0 cell: %+v", c.Conn)
	}
	u := findUpstream(r, "vpn-1")
	if u.ConnStats == nil || u.ConnStats.Total.Established != 100 || u.ConnStats.Total.Abnormal != 40 ||
		strings.Join(u.ConnStats.Instances, ",") != "egress-1" || strings.Join(u.ConnStats.InstancesWithoutData, ",") != "egress-0" {
		t.Errorf("server: %+v", u.ConnStats)
	}
	if !strings.Contains(RenderText(r), "egress-0") || !strings.Contains(RenderText(r), "older version") {
		t.Errorf("text view does not name the instance without data:\n%s", RenderText(r))
	}

	// All instances older: the server has no statistics at all (null).
	setConn(cur, nil)
	r = tc.cycleNow(t)
	if u := findUpstream(r, "vpn-1"); u.ConnStats != nil {
		t.Errorf("no instance reports: %+v", u.ConnStats)
	}
	b, _ := json.Marshal(r)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	for _, up := range m["upstreams"].([]any) {
		if v, ok := up.(map[string]any)["conn_stats"]; !ok || v != nil {
			t.Errorf("upstreams[].conn_stats must be null: %v", v)
		}
	}
	if is := issuesOf(r, IssueConnStandsOut); len(is) != 0 {
		t.Errorf("a note without data: %+v", is)
	}
}

// One server stands out from the others: a note, never a verdict change.
func TestConnStatsStandsOutNote(t *testing.T) {
	f := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": true})
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	setConn(f, map[string]*connCounts{"vpn-1": {}, "vpn-2": {}, "vpn-3": {}})
	tc.cycleNow(t)
	tc.clk.Add(time.Minute)
	setConn(f, map[string]*connCounts{
		"vpn-1": {established: 400, noData: 2},
		"vpn-2": {established: 300, noData: 1},
		"vpn-3": {established: 300, noData: 30, slow: 100},
	})
	r := tc.cycleNow(t)
	if r.Verdict != VerdictOK {
		t.Fatalf("verdict %s: %v", r.Verdict, issueKinds(r.Issues))
	}
	is := issuesOf(r, IssueConnStandsOut)
	if len(is) != 2 || is[0].Severity != SeverityNote || strings.Join(is[0].Upstreams, ",") != "vpn-3" {
		t.Fatalf("notes: %+v", is)
	}
	u := findUpstream(r, "vpn-3")
	if len(u.ConnStats.StandsOut) != 2 || u.ConnStats.StandsOut[0].Kind != ConnOutlierAbnormal ||
		u.ConnStats.StandsOut[0].Basis != ConnBasisOthers || u.ConnStats.StandsOut[1].Kind != ConnOutlierSlow {
		t.Errorf("stands_out: %+v", u.ConnStats.StandsOut)
	}
	if !strings.Contains(is[0].Text, "vpn-3") || !strings.Contains(is[0].Text, "10.0%") {
		t.Errorf("text: %s", is[0].Text)
	}
	if !strings.Contains(metricsText(t, tc.metrics.reg), `watari_controller_upstream_stands_out{kind="slow",upstream="vpn-3"} 1`) {
		t.Error("metric")
	}
	for _, other := range []string{"vpn-1", "vpn-2"} {
		if len(findUpstream(r, other).ConnStats.StandsOut) != 0 {
			t.Errorf("%s stands out too", other)
		}
	}
	if ru := tc.ReportIn("ru"); !strings.Contains(issuesOf(ru, IssueConnStandsOut)[0].Text, "10,0%") {
		t.Errorf("ru: %s", issuesOf(ru, IssueConnStandsOut)[0].Text)
	}
}

func win(established, abnormal, slow uint64) *connWin {
	var r connstats.Recorder
	for i := range established {
		r.Established(0)
		if i < slow {
			r.FirstByte(10 * time.Second)
		} else {
			r.FirstByte(300 * time.Millisecond)
		}
	}
	for range abnormal {
		r.Ended(connstats.CauseReset)
	}
	s := r.Stats()
	v, _ := s.Vec()
	return &connWin{v: v}
}

// The note rule, case by case.
func TestStandsOutRule(t *testing.T) {
	kinds := func(os []outlier) string {
		var out []string
		for _, o := range os {
			out = append(out, o.server+":"+o.kind+":"+o.basis)
		}
		return strings.Join(out, " ")
	}
	cases := []struct {
		name    string
		servers map[string]connServerView
		want    string
	}{
		{"all alike", map[string]connServerView{"a": {long: win(100, 1, 0)}, "b": {long: win(100, 1, 0)}}, ""},
		{"3x the others and above the floor", map[string]connServerView{"a": {long: win(100, 1, 0)}, "b": {long: win(100, 1, 0)}, "c": {long: win(100, 6, 0)}},
			"c:abnormal:others"},
		{"too few connections", map[string]connServerView{"a": {long: win(100, 0, 0)}, "c": {long: win(49, 20, 0)}}, ""},
		{"too few abnormal ends", map[string]connServerView{"a": {long: win(100, 0, 0)}, "c": {long: win(100, 4, 0)}}, ""},
		{"below the floor", map[string]connServerView{"a": {long: win(1000, 0, 0)}, "c": {long: win(1000, 15, 0)}}, ""},
		{"not 3x", map[string]connServerView{"a": {long: win(100, 4, 0)}, "c": {long: win(100, 10, 0)}}, ""},
		{"slow", map[string]connServerView{"a": {long: win(100, 0, 0)}, "c": {long: win(100, 0, 10)}}, "c:slow:others"},
		{"single server, its previous hour", map[string]connServerView{"a": {long: win(100, 10, 0), prev: win(100, 1, 0)}}, "a:abnormal:previous_hour"},
		{"single server, as before", map[string]connServerView{"a": {long: win(100, 10, 0), prev: win(100, 9, 0)}}, ""},
		{"single server, no previous hour", map[string]connServerView{"a": {long: win(100, 10, 0)}}, ""},
		{"no data", map[string]connServerView{"a": {}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := kinds(standsOut(tc.servers)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
