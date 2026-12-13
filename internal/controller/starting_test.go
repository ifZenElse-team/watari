package controller

import (
	"strings"
	"testing"
	"time"
)

// startEnv — an egress whose only tunnel is managed and has never been up:
// the agent does not let the cluster in yet (awaiting its registration).
// The log is captured.
func startEnv(t *testing.T) (*testCtl, *fakeInstance, *syncBuf, func(bool)) {
	t.Helper()
	logs := &syncBuf{}
	tc, agent, f := newRefusalEnvFake(t, nil, false, false, Options{LogOutput: logs})
	f.mu.Lock()
	f.neverHealthy = true
	f.mu.Unlock()
	f.setUpstreams(map[string]bool{"vpn-1": false})
	agent.RefuseSource(true)
	admit := func(v bool) {
		agent.RefuseSource(!v)
		agent.DropConnections()
	}
	return tc, f, logs, admit
}

func noCritical(t *testing.T, when string, rep Report, logs *syncBuf) {
	t.Helper()
	if rep.Verdict == VerdictCritical {
		t.Fatalf("%s: verdict %s, issues %v", when, rep.Verdict, issuesView(rep))
	}
	if rep.Alert.Active || rep.Alert.CriticalSince != nil {
		t.Fatalf("%s: alert %+v", when, rep.Alert)
	}
	if strings.Contains(logs.String(), "outage") {
		t.Fatalf("%s: outage logged:\n%s", when, logs.String())
	}
}

// TestRegistrationAfterLongWaitNotCritical — round 2 of 1.9.0-rc.3: an
// object waits for its registration at the agent for longer than
// alert.hold; the agent admits the cluster, the slot is issued, the tunnel
// comes up. At no point is the verdict critical, no outage is logged and
// the alert stays quiet: between the admission and the first healthy tunnel
// the egress is starting (tunnels_starting, unknown), and the time spent
// awaiting the registration does not count towards alert.hold.
func TestRegistrationAfterLongWaitNotCritical(t *testing.T) {
	tc, f, logs, admit := startEnv(t)
	rep := tc.round(t)
	if rep.Verdict != VerdictUnknown || hasIssue(rep, IssueAwaitingRegistration) == nil {
		t.Fatalf("waiting: %s %v", rep.Verdict, issuesView(rep))
	}
	for range 10 { // five minutes, much longer than alert.hold (1m)
		tc.clk.Add(30 * time.Second)
		noCritical(t, "waiting", tc.round(t), logs)
	}

	admit(true)
	tc.clk.Add(30 * time.Second)
	rep = tc.round(t)
	noCritical(t, "admitted", rep, logs)
	if hasIssue(rep, IssueNoHealthyTunnels) != nil || !findUpstream(rep, "vpn-1").Agent.Reachable || rep.Verdict != VerdictUnknown {
		t.Fatalf("admitted: %s %v", rep.Verdict, issuesView(rep))
	}
	is := hasIssue(rep, IssueTunnelsStarting)
	if is == nil || is.Severity != SeverityUnknown || rep.Reason != is.Text ||
		!strings.Contains(is.Text, "the tunnels are coming up") || !strings.Contains(is.Text, "within 3m") {
		t.Fatalf("starting: %v", issuesView(rep))
	}
	// The slot is issued, the tunnel is not up yet: still starting, also
	// past alert.hold since the admission.
	for range 3 {
		tc.clk.Add(30 * time.Second)
		rep = tc.round(t)
		noCritical(t, "slots issued", rep, logs)
		if hasIssue(rep, IssueTunnelsStarting) == nil || hasIssue(rep, IssueNoHealthyTunnels) != nil {
			t.Fatalf("slots issued: %v", issuesView(rep))
		}
	}

	f.setUpstreams(map[string]bool{"vpn-1": true})
	tc.clk.Add(5 * time.Second)
	rep = tc.round(t)
	noCritical(t, "tunnel up", rep, logs)
	if rep.Summary.TunnelsHealthy != 1 || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("tunnel up: %s %v", rep.Verdict, issuesView(rep))
	}
}

// TestStartNotCompletedIsCritical — a start that does not complete within
// the window is a failure: critical (as before), and the outage is counted
// from the end of the window, not from the object's creation or the
// admission (no outage at once).
func TestStartNotCompletedIsCritical(t *testing.T) {
	tc, _, logs, admit := startEnv(t)
	tc.round(t)
	tc.clk.Add(10 * time.Minute)
	tc.round(t)
	admit(true)
	tc.clk.Add(30 * time.Second)
	noCritical(t, "admitted", tc.round(t), logs)

	tc.clk.Add(tunnelsStartWindow)
	rep := tc.round(t)
	if rep.Verdict != VerdictCritical || hasIssue(rep, IssueNoHealthyTunnels) == nil || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("after the window: %s %v", rep.Verdict, issuesView(rep))
	}
	if strings.Contains(logs.String(), "outage") || rep.Alert.Active {
		t.Fatalf("outage at once:\n%s", logs.String())
	}
	tc.clk.Add(61 * time.Second)
	if rep = tc.round(t); !rep.Alert.Active || !strings.Contains(logs.String(), "outage: critical verdict has lasted longer than alert.hold") {
		t.Fatalf("no outage after the hold: %+v\n%s", rep.Alert, logs.String())
	}
}

// TestLostTunnelsStayCritical — tunnels that were up and are lost are an
// outage at once, also right after the start: by the instance's own word (a
// successful probe since it started) or because this controller saw a
// healthy tunnel.
func TestLostTunnelsStayCritical(t *testing.T) {
	t.Run("instance probed ok before", func(t *testing.T) {
		fs := three(t, "v1")
		for _, f := range fs {
			f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false}) // last_probe_ok_at is set
		}
		tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
		wantVerdict(t, tc.cycleNow(t), VerdictCritical, "no healthy tunnel on any instance")
	})
	t.Run("controller saw it healthy", func(t *testing.T) {
		fs := three(t, "v1")
		tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
		if r := tc.cycleNow(t); r.Verdict != VerdictOK {
			t.Fatalf("verdict %s", r.Verdict)
		}
		for _, f := range fs {
			f.mu.Lock()
			f.neverHealthy = true
			f.mu.Unlock()
			f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
		}
		tc.clk.Add(10 * time.Second)
		wantVerdict(t, tc.cycleNow(t), VerdictCritical, "no healthy tunnel on any instance")
	})
	t.Run("never healthy is starting", func(t *testing.T) {
		fs := three(t, "v1")
		for _, f := range fs {
			f.mu.Lock()
			f.neverHealthy = true
			f.mu.Unlock()
			f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
		}
		tc := newCtl(t, staticConfig(3, addrs(fs)...), nil)
		if r := tc.cycleNow(t); r.Verdict != VerdictUnknown || hasIssue(r, IssueTunnelsStarting) == nil {
			t.Fatalf("verdict %s %v", r.Verdict, issuesView(r))
		}
		tc.clk.Add(tunnelsStartWindow)
		wantVerdict(t, tc.cycleNow(t), VerdictCritical, "no healthy tunnel on any instance")
	})
}

// TestAlertUnknownRestartsCriticalClock — a critical cycle, then a long
// unknown stretch (a wait), then critical again: the outage is counted
// from the second critical stretch, not from the first.
func TestAlertUnknownRestartsCriticalClock(t *testing.T) {
	logs := &syncBuf{}
	fs := three(t, "v1")
	tc := newCtlOpts(t, staticConfig(3, addrs(fs)...), Options{LogOutput: logs})
	t0 := tc.clk.Now()
	tc.alert.observe(Report{Verdict: VerdictCritical, Reason: "x"}, t0)
	tc.alert.observe(Report{Verdict: VerdictUnknown}, t0.Add(30*time.Second))
	tc.alert.observe(Report{Verdict: VerdictUnknown}, t0.Add(5*time.Minute))
	tc.alert.observe(Report{Verdict: VerdictCritical, Reason: "x"}, t0.Add(5*time.Minute+time.Second))
	if ai, _ := tc.alert.infoIn("en"); ai.Active || ai.CriticalSince == nil || !ai.CriticalSince.Equal(t0.Add(5*time.Minute+time.Second)) {
		t.Fatalf("after the wait: %+v", ai)
	}
	if strings.Contains(logs.String(), "outage") {
		t.Fatalf("outage at once:\n%s", logs.String())
	}
	tc.alert.observe(Report{Verdict: VerdictCritical, Reason: "x"}, t0.Add(6*time.Minute+time.Second))
	if ai, _ := tc.alert.infoIn("en"); !ai.Active {
		t.Fatalf("no outage after the hold: %+v", ai)
	}
}
