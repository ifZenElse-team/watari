package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// introEnv — a working egress: two instances, vpn-1 and vpn-2 healthy on
// both, observed by a controller for a cycle.
func introEnv(t *testing.T) (*testCtl, *fakeInstance, *fakeInstance) {
	t.Helper()
	a := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	b := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true, "vpn-2": true})
	tc := newCtl(t, staticConfig(2, a.addr(), b.addr()), nil)
	if rep := tc.cycleNow(t); rep.Verdict != VerdictOK {
		t.Fatalf("start: %s %v", rep.Verdict, issuesView(rep))
	}
	return tc, a, b
}

// addServer adds vpn-3 to the controller's configuration (the operator
// writes it when spec.servers gains a server).
func addServer(tc *testCtl) {
	cfg := *tc.cfg.Load()
	cfg.Upstreams = append(slices.Clone(cfg.Upstreams), UpstreamRef{Name: "vpn-3"})
	tc.cfg.Store(&cfg)
}

// wantIntroducing: the verdict stays ok, vpn-3's own problems are not
// raised, a planned_change note and a planned change server_added say what
// is going on, the report is changing.
func wantIntroducing(t *testing.T, rep Report, what string) {
	t.Helper()
	for _, k := range introSuppressed {
		if is := hasIssue(rep, k); is != nil {
			t.Fatalf("%s: %s raised: %v", what, k, issuesView(rep))
		}
	}
	note := hasIssue(rep, IssuePlannedChange)
	u := findUpstream(rep, "vpn-3")
	if rep.Verdict != VerdictOK || !rep.Changing || note == nil || !strings.HasPrefix(note.Text, "vpn-3 is being added (") || u == nil || !u.Introducing {
		t.Fatalf("%s: verdict %s, changing %v, issues %v, upstream %+v", what, rep.Verdict, rep.Changing, issuesView(rep), u)
	}
	i := slices.IndexFunc(rep.Planned.Changes, func(c PlannedChange) bool { return c.Kind == PlanKindServerAdded })
	if i < 0 || !slices.Equal(rep.Planned.Changes[i].Upstreams, []string{"vpn-3"}) || rep.Planned.Changes[i].Deadline == nil {
		t.Fatalf("%s: planned changes %+v", what, rep.Planned.Changes)
	}
}

// TestServerAddedIsIntroduced — adding a server to a working egress (#34):
// not configured on the instances yet, then down on all of them, then
// healthy on one: none of it is a problem while the server is being
// introduced; healthy everywhere ends it, and from then on its loss is a
// loss.
func TestServerAddedIsIntroduced(t *testing.T) {
	tc, a, b := introEnv(t)
	addServer(tc)
	wantIntroducing(t, tc.Report(), "before the next cycle") // not configured anywhere yet
	wantIntroducing(t, tc.cycleNow(t), "not configured on the instances")
	ru := tc.ReportIn(i18n.RU)
	if is := hasIssue(ru, IssuePlannedChange); is == nil || is.Text == hasIssue(tc.Report(), IssuePlannedChange).Text {
		t.Fatalf("ru: %v", issuesView(ru))
	}

	a.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	b.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	tc.clk.Add(30 * time.Second)
	wantIntroducing(t, tc.cycleNow(t), "down on all instances")

	a.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": true})
	tc.clk.Add(30 * time.Second)
	wantIntroducing(t, tc.cycleNow(t), "healthy on one instance")

	b.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": true})
	tc.clk.Add(30 * time.Second)
	rep := tc.cycleNow(t)
	if rep.Verdict != VerdictOK || rep.Changing || hasIssue(rep, IssuePlannedChange) != nil || findUpstream(rep, "vpn-3").Introducing {
		t.Fatalf("healthy everywhere: %s changing %v %v", rep.Verdict, rep.Changing, issuesView(rep))
	}

	b.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	tc.clk.Add(30 * time.Second)
	rep = tc.cycleNow(t)
	if is := hasIssue(rep, IssueUpstreamPartial); is == nil || rep.Verdict != VerdictDegraded {
		t.Fatalf("a loss after it was healthy: %s %v", rep.Verdict, issuesView(rep))
	}
}

// TestServerAddedNeverHealthy — a server that does not come up within the
// start grace is a problem as usual.
func TestServerAddedNeverHealthy(t *testing.T) {
	tc, a, b := introEnv(t)
	addServer(tc)
	a.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	b.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	wantIntroducing(t, tc.cycleNow(t), "added")
	tc.clk.Add(defaultIntroGrace - time.Second)
	wantIntroducing(t, tc.cycleNow(t), "within the grace")
	tc.clk.Add(2 * time.Second)
	rep := tc.cycleNow(t)
	if is := hasIssue(rep, IssueUpstreamDown); is == nil || rep.Verdict != VerdictDegraded || findUpstream(rep, "vpn-3").Introducing {
		t.Fatalf("after the grace: %s %v", rep.Verdict, issuesView(rep))
	}
}

// TestUnhealthyAtStartNotIntroduced — a server of a running egress that is
// down when the controller starts is not being introduced (a restart must
// not hide a failure): upstream_down at once.
func TestUnhealthyAtStartNotIntroduced(t *testing.T) {
	a := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true, "vpn-2": false})
	tc := newCtl(t, staticConfig(1, a.addr()), nil)
	tc.cycleNow(t)
	rep := tc.cycleNow(t)
	if is := hasIssue(rep, IssueUpstreamDown); is == nil || findUpstream(rep, "vpn-2").Introducing {
		t.Fatalf("issues %v", issuesView(rep))
	}
}

// TestServerIntroducedThroughAnOutage — the other servers go down while a
// server is being introduced: the introduction goes on (the outage is
// reported, the server's own problems are not), and it ends when the server
// is healthy everywhere, so the operator still writes ServerIntroduced. An
// outage before any introduction starts none.
func TestServerIntroducedThroughAnOutage(t *testing.T) {
	tc, a, b := introEnv(t)
	addServer(tc)
	down := map[string]bool{"vpn-1": false, "vpn-2": false, "vpn-3": false}
	a.setUpstreams(down)
	b.setUpstreams(down)
	tc.clk.Add(30 * time.Second)
	rep := tc.cycleNow(t)
	if u := findUpstream(rep, "vpn-3"); u == nil || u.Introducing || rep.Verdict != VerdictCritical {
		t.Fatalf("an outage before the introduction started: %s %v %+v", rep.Verdict, issuesView(rep), u)
	}

	tc2, a2, b2 := introEnv(t)
	addServer(tc2)
	a2.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	b2.setUpstreams(map[string]bool{"vpn-1": true, "vpn-2": true, "vpn-3": false})
	wantIntroducing(t, tc2.cycleNow(t), "added")
	a2.setUpstreams(down)
	b2.setUpstreams(down)
	tc2.clk.Add(30 * time.Second)
	rep = tc2.cycleNow(t)
	if u := findUpstream(rep, "vpn-3"); u == nil || !u.Introducing || rep.Verdict != VerdictCritical {
		t.Fatalf("the others down while vpn-3 is introduced: %s %v %+v", rep.Verdict, issuesView(rep), u)
	}
	for _, is := range rep.Issues {
		if slices.Contains(introSuppressed, is.Kind) && slices.Contains(is.Upstreams, "vpn-3") {
			t.Fatalf("vpn-3's own problem raised during the outage: %v", issuesView(rep))
		}
	}
	up3 := map[string]bool{"vpn-1": false, "vpn-2": false, "vpn-3": true}
	a2.setUpstreams(up3)
	b2.setUpstreams(up3)
	tc2.clk.Add(30 * time.Second)
	rep = tc2.cycleNow(t)
	if u := findUpstream(rep, "vpn-3"); u == nil || u.Introducing || u.State != UpstreamHealthy {
		t.Fatalf("vpn-3 healthy everywhere: %+v", u)
	}
}
