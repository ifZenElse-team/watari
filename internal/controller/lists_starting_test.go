package controller

import (
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
)

// #68: a controller that has just started and has not read its lists from
// the Kubernetes API yet does not know the state: it has not lost the API.
// It logged `verdict changed from "" to degraded` with "scaling: Kubernetes
// API unavailable" and "<instance> is shutting down" on every start, while
// the API answered.

const listsFixed = "  mode: fixed\n  count: 3\n  manage: true\n"

// listsHeldEnv: three healthy instances, the API requests held (the lists
// are started and wait) until release. logs: the controller's log.
func listsHeldEnv(t *testing.T) (e *scaleEnv, logs *syncBuf, release func()) {
	t.Helper()
	logs = &syncBuf{}
	e = newScaleEnv(t, 3, listsFixed, []string{"n1", "n2", "n3"}, func(o *Options) { o.LogOutput = logs })
	e.kube.reconcile()
	rel := e.kube.holdRequests()
	var once sync.Once
	release = func() { once.Do(rel) }
	t.Cleanup(release)
	e.tc.scale.step(t.Context()) // the lists start, and wait
	return e, logs, release
}

// noAPIUnavailable fails on an "API unavailable" in the report or the log.
func noAPIUnavailable(t *testing.T, when string, r Report, logs *syncBuf) {
	t.Helper()
	if is := hasIssue(r, IssueScalingAPIError); is != nil {
		t.Fatalf("%s: %v", when, issuesView(r))
	}
	if s := logs.String(); strings.Contains(s, "Kubernetes API unavailable") {
		t.Fatalf("%s: the log says the API is unavailable:\n%s", when, s)
	}
}

// The lists are being read, every instance is healthy: no degraded verdict,
// no "API unavailable", a note that the lists are being read and
// scaling.api.pending; then the lists arrive and nothing of it is left.
func TestListsStartingNotDegraded(t *testing.T) {
	e, logs, release := listsHeldEnv(t)
	r := e.tc.cycleNow(t)
	noAPIUnavailable(t, "lists held", r, logs)
	if r.Verdict != VerdictOK {
		t.Fatalf("lists held: %s %v", r.Verdict, issuesView(r))
	}
	if is := hasIssue(r, IssueScalingListsPending); is == nil || is.Severity != SeverityNote {
		t.Fatalf("lists held: no note that the lists are being read: %v", issuesView(r))
	}
	if !r.Scaling.API.Pending || r.Scaling.API.OK {
		t.Fatalf("lists held: scaling.api %+v", r.Scaling.API)
	}
	if got := verdictLog(t, logs); len(got) != 1 || got[0] != VerdictOK {
		t.Fatalf("verdicts logged: %v", got)
	}

	release()
	r = e.step(t)
	if r.Verdict != VerdictOK || hasIssue(r, IssueScalingListsPending) != nil || r.Scaling.API.Pending || !r.Scaling.API.OK {
		t.Fatalf("lists read: %s %v %+v", r.Verdict, issuesView(r), r.Scaling.API)
	}
	noAPIUnavailable(t, "lists read", r, logs)
}

// An instance that is stopping while the lists are being read may be one of
// a planned change the lists will show: unknown (lists_pending, logged at
// info as the first verdict), the stopping instance a note. The unknown
// says what it waits for.
func TestListsStartingStoppingInstanceUnknown(t *testing.T) {
	e, logs, _ := listsHeldEnv(t)
	e.inst[2].set(func(r *app.StatusReport) { r.Stopping, r.Ready = true, false })
	r := e.tc.cycleNow(t)
	noAPIUnavailable(t, "lists held", r, logs)
	is := hasIssue(r, IssueListsPending)
	if r.Verdict != VerdictUnknown || is == nil || r.Reason != is.Text || !strings.Contains(is.Text, "egress-2 is shutting down") {
		t.Fatalf("lists held, an instance stopping: %s %q %v", r.Verdict, r.Reason, issuesView(r))
	}
	if st := hasIssue(r, IssueInstanceStopping); st == nil || st.Severity != SeverityNote {
		t.Fatalf("the stopping instance: %v", issuesView(r))
	}
	lines := logLines(t, logs, "verdict changed")
	if len(lines) != 1 || lines[0]["to"] != VerdictUnknown || lines[0]["level"] != "INFO" {
		t.Fatalf("verdicts logged: %v", lines)
	}
}

// Lists that are not read within the startup window are reported as
// before: the API is unavailable, and an instance's problem is one again.
func TestListsNotReadWithinWindowReported(t *testing.T) {
	e, _, _ := listsHeldEnv(t)
	e.inst[2].set(func(r *app.StatusReport) { r.Stopping, r.Ready = true, false })
	e.tc.cycleNow(t)
	e.tc.clk.Add(startupGrace(e.tc.cfg.Load()) + time.Second)
	e.tc.scale.step(t.Context())
	r := e.tc.cycleNow(t)
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueScalingAPIError) == nil || hasIssue(r, IssueListsPending) != nil {
		t.Fatalf("after the window: %s %v", r.Verdict, issuesView(r))
	}
	if st := hasIssue(r, IssueInstanceStopping); st == nil || st.Severity != SeverityDegraded {
		t.Fatalf("after the window, the stopping instance: %v", issuesView(r))
	}
	if r.Scaling.API.Pending {
		t.Fatalf("after the window: scaling.api %+v", r.Scaling.API)
	}
}

// A list that fails is an error at once, not a start.
func TestListsFailedReportedAtOnce(t *testing.T) {
	e := newScaleEnv(t, 3, listsFixed, []string{"n1", "n2", "n3"})
	e.kube.reconcile()
	e.kube.setDown(true)
	e.tc.scale.step(t.Context())
	waitUntil(t, "the StatefulSet list failed", func() bool {
		s := e.tc.scale
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.sts == nil {
			return false
		}
		_, st := s.sts.snapshot()
		return st.err != nil
	})
	e.tc.scale.step(t.Context())
	r := e.tc.cycleNow(t)
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueScalingAPIError) == nil || hasIssue(r, IssueScalingListsPending) != nil || r.Scaling.API.Pending {
		t.Fatalf("a failed list: %s %v %+v", r.Verdict, issuesView(r), r.Scaling.API)
	}
}

// listsStarting, by its inputs.
func TestListsStartingWindow(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cfg := &Config{Scaling: &Scaling{}}
	cfg.Poll.StaleAfter = Duration(15 * time.Second)
	for _, tt := range []struct {
		name string
		v    scalingView
		want bool
	}{
		{"pending, just started", scalingView{listsPending: true, listsSince: now.Add(-2 * time.Second)}, true},
		{"pending, at the end of the window", scalingView{listsPending: true, listsSince: now.Add(-15 * time.Second)}, true},
		{"pending, past the window", scalingView{listsPending: true, listsSince: now.Add(-16 * time.Second)}, false},
		{"read", scalingView{listsSince: now.Add(-2 * time.Second)}, false},
		{"no API client", scalingView{listsPending: true, listsSince: now.Add(-2 * time.Second), kcErr: io.ErrUnexpectedEOF}, false},
		{"not started", scalingView{listsPending: true}, false},
	} {
		if _, got := listsStarting(buildInput{cfg: cfg, now: now, scale: tt.v}); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
	if _, got := listsStarting(buildInput{cfg: &Config{}, now: now, scale: scalingView{listsPending: true, listsSince: now}}); got {
		t.Error("without a scaling block")
	}
}

// #84: a controller that has started during a rollout says ok (three
// instances ready) before its lists are read; then an instance of the
// rollout begins to stop. ok → unknown (lists_pending) is the start, not a
// problem: logged at info. Once the lists are read, a stopping instance that
// is no part of a planned change is a problem, logged at warn as before.
func TestListsStartingOkThenStoppingLoggedAtInfo(t *testing.T) {
	e, logs, release := listsHeldEnv(t)
	if r := e.tc.cycleNow(t); r.Verdict != VerdictOK {
		t.Fatalf("lists held, all ready: %s %v", r.Verdict, issuesView(r))
	}
	e.inst[2].set(func(r *app.StatusReport) { r.Stopping, r.Ready = true, false })
	e.tc.clk.Add(time.Second)
	if r := e.tc.cycleNow(t); r.Verdict != VerdictUnknown || hasIssue(r, IssueListsPending) == nil {
		t.Fatalf("lists held, an instance stopping: %s %v", r.Verdict, issuesView(r))
	}
	lines := logLines(t, logs, "verdict changed")
	if len(lines) != 2 || lines[1]["from"] != VerdictOK || lines[1]["to"] != VerdictUnknown || lines[1]["level"] != "INFO" {
		t.Fatalf("verdicts logged: %v", lines)
	}

	release()
	e.step(t)
	r := e.tc.cycleNow(t)
	if r.Verdict != VerdictDegraded || hasIssue(r, IssueListsPending) != nil {
		t.Fatalf("lists read, the stopping instance is no planned change: %s %v", r.Verdict, issuesView(r))
	}
	lines = logLines(t, logs, "verdict changed")
	if last := lines[len(lines)-1]; last["to"] != VerdictDegraded || last["level"] != "WARN" {
		t.Fatalf("verdicts logged: %v", lines)
	}
}
