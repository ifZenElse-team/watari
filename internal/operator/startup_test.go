package operator

import (
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// A controller restart must not flip the Egress: while the controller is
// not reachable or says "unknown, I have just started", the object keeps its
// last known state.

const (
	startOK = `{"verdict":"ok","reason":"3 of 3 instances ready","issues":[],
		"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},"scaling":{"mode":"fixed"}}`
	startNoPoll = `{"verdict":"unknown","reason":"the instance poll has not completed even once yet",
		"issues":[{"severity":"unknown","kind":"no_poll_yet","text":"the instance poll has not completed even once yet"}],
		"summary":{"instances_expected":3,"instances_visible":0,"instances_ready":0},"scaling":{"mode":"fixed"}}`
	startNoAnswer = `{"verdict":"unknown","reason":"the controller has just started: the first poll is in progress",
		"issues":[{"severity":"unknown","kind":"no_answer_yet","text":"the controller has just started: the first poll is in progress"},
			{"severity":"degraded","kind":"instance_never_answered","text":"egress-0 is not answering: connection refused"}],
		"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":0},"scaling":{"mode":"fixed"}}`
	// #68: a controller that reads its lists (1.9.3).
	startLists = `{"verdict":"unknown","reason":"the controller has just started and is reading the Kubernetes lists",
		"issues":[{"severity":"unknown","kind":"lists_pending","text":"the controller has just started and is reading the Kubernetes lists"},
			{"severity":"note","kind":"instance_stopping","text":"egress-2 is shutting down"}],
		"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},"scaling":{"mode":"fixed"}}`
	// #82: a controller whose DNS is not reachable in its first second.
	startDiscovery = `{"verdict":"unknown","reason":"the controller has just started and has not found any instance yet",
		"issues":[{"severity":"unknown","kind":"discovery_pending","text":"the controller has just started and has not found any instance yet"},
			{"severity":"note","kind":"discovery_error","text":"instance discovery: i/o timeout"}],
		"summary":{"instances_expected":3,"instances_visible":0,"instances_ready":0},"scaling":{"mode":"fixed"}}`
	startCritical = `{"verdict":"critical","reason":"no instance is answering",
		"issues":[{"severity":"critical","kind":"no_instances_reachable","text":"no instance is answering"}],
		"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":0},"scaling":{"mode":"fixed"}}`
	startStalled = `{"verdict":"unknown","reason":"the poll cycle has not completed for 1m",
		"issues":[{"severity":"unknown","kind":"poll_stalled","text":"the poll cycle has not completed for 1m"}],
		"summary":{"instances_expected":3,"instances_visible":3,"instances_ready":3},"scaling":{"mode":"fixed"}}`
)

// startEnv is an operator with a clock the test moves.
type startEnv struct {
	t   *testing.T
	api *fakeAPI
	eng *fakeEngine
	op  *Operator
	mu  sync.Mutex
	now time.Time
}

func newStartEnv(t *testing.T) *startEnv {
	t.Helper()
	e := &startEnv{t: t, api: newFakeAPI(t), eng: newFakeEngine(t), now: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	e.op = New(e.api.client(t), Options{OperatorNamespace: "watari-system", Image: "example.com/watari:v1.6.0",
		ControllerRole: "watari-operator-controller", Identity: "op-0",
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		StatusURL: func(string, string) string { return e.eng.srv.URL + "/status" },
		Now: func() time.Time {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.now
		}})
	e.op.synced[""] = true // reconciled by hand: the watch scope counts as listed
	e.api.setEgress(t, sampleEgress())
	return e
}

func (e *startEnv) add(d time.Duration) {
	e.mu.Lock()
	e.now = e.now.Add(d)
	e.mu.Unlock()
}

// step: the controller answers report ("" — it is not reachable), one
// reconciliation, the resulting status.
func (e *startEnv) step(report string) *v1.EgressStatus {
	e.t.Helper()
	e.eng.set(report)
	if _, err := e.op.reconcile(e.t.Context(), "egress", "egress"); err != nil {
		e.t.Fatal(err)
	}
	return e.api.egress(e.t, "egress", "egress").Status
}

// events returns "Type/Reason" of the events about the state written so far
// (the events of the first reconciliation about created objects are not
// about the state).
func (e *startEnv) events() []string {
	e.api.mu.Lock()
	defer e.api.mu.Unlock()
	var out []string
	for _, ev := range e.api.events {
		typ, _ := ev["type"].(string)
		reason, _ := ev["reason"].(string)
		switch reason {
		case ReasonSecretCreated, ReasonClientKeyGenerated, ReasonReconciled:
			continue
		}
		out = append(out, typ+"/"+reason)
	}
	return out
}

func wantCond(t *testing.T, st *v1.EgressStatus, typ, status, reason string) *v1.Condition {
	t.Helper()
	c := condition(st, typ)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Fatalf("%s: %+v, want %s %s", typ, c, status, reason)
	}
	return c
}

func TestStartingIssueKinds(t *testing.T) {
	if issueNoPollYet != controller.IssueNoPollYet || issueNoAnswerYet != controller.IssueNoAnswerYet || issueListsPending != controller.IssueListsPending ||
		issueDiscoveryPending != controller.IssueDiscoveryPending {
		t.Fatalf("issue kinds %q, %q, %q, %q differ from the controller's %q, %q, %q, %q",
			issueNoPollYet, issueNoAnswerYet, issueListsPending, issueDiscoveryPending,
			controller.IssueNoPollYet, controller.IssueNoAnswerYet, controller.IssueListsPending, controller.IssueDiscoveryPending)
	}
}

// The whole restart: unreachable, no poll yet, the first poll failed for
// every instance, ok again. The Egress stays "ok 3/3", Ready does not move,
// no event is written; Progressing tells what is going on.
func TestControllerRestartKeepsState(t *testing.T) {
	e := newStartEnv(t)
	st := e.step(startOK)
	if st.Verdict != "ok" || st.Ready != "3/3" {
		t.Fatalf("status: %+v", st)
	}
	ready := *wantCond(t, st, v1.CondReady, "True", ReasonAllHealthy)
	wantCond(t, st, v1.CondProgressing, "False", ReasonStable)
	before := e.events()

	for _, tt := range []struct {
		name, report, reason, message string
	}{
		{"not reachable", "", ReasonControllerUnreachable, "controller state not received: HTTP 503"},
		{"no poll yet", startNoPoll, ReasonControllerStarting, "the instance poll has not completed even once yet"},
		{"no answer yet", startNoAnswer, ReasonControllerStarting, "the controller has just started: the first poll is in progress"},
		{"lists pending", startLists, ReasonControllerStarting, "the controller has just started and is reading the Kubernetes lists"},
		{"discovery pending", startDiscovery, ReasonControllerStarting, "the controller has just started and has not found any instance yet"},
	} {
		e.add(5 * time.Second)
		st = e.step(tt.report)
		if st.Verdict != "ok" || st.Ready != "3/3" || st.Reason != ReasonAllHealthy || st.Copies.Ready != 3 {
			t.Fatalf("%s: the last known state is not kept: verdict %s, ready %s, reason %s", tt.name, st.Verdict, st.Ready, st.Reason)
		}
		if c := wantCond(t, st, v1.CondReady, "True", ReasonAllHealthy); *c != ready {
			t.Fatalf("%s: Ready changed: %+v, was %+v", tt.name, c, ready)
		}
		wantCond(t, st, v1.CondDegraded, "False", ReasonAllHealthy)
		if c := wantCond(t, st, v1.CondProgressing, "Unknown", tt.reason); c.Message != tt.message {
			t.Errorf("%s: Progressing message %q", tt.name, c.Message)
		}
		if (tt.report == "") != (st.Controller.PollError != "") {
			t.Errorf("%s: controller.pollError %q", tt.name, st.Controller.PollError)
		}
	}
	e.add(5 * time.Second)
	st = e.step(startOK)
	if c := wantCond(t, st, v1.CondReady, "True", ReasonAllHealthy); c.LastTransitionTime != ready.LastTransitionTime {
		t.Errorf("Ready moved: %+v", c)
	}
	wantCond(t, st, v1.CondProgressing, "False", ReasonStable)
	if got := e.events(); len(got) != len(before) {
		t.Errorf("events during a controller restart: %v (before: %v)", got, before)
	}
	for _, ev := range e.events() {
		if strings.HasPrefix(ev, "Warning/") {
			t.Errorf("a Warning event: %v", e.events())
		}
	}
}

// A real outage is not hidden: the controller's critical is shown at once
// (after its own startup window), and a controller that stays silent longer
// than controllerQuietHold is shown as before.
func TestControllerRestartRealOutage(t *testing.T) {
	e := newStartEnv(t)
	e.step(startOK)
	e.add(5 * time.Second)
	st := e.step(startNoAnswer)
	wantCond(t, st, v1.CondReady, "True", ReasonAllHealthy)
	// The controller's startup window is over: critical, with the event.
	e.add(15 * time.Second)
	st = e.step(startCritical)
	if st.Verdict != "critical" || st.Ready != "0/3" || st.Reason != "NoInstancesReachable" {
		t.Fatalf("status: verdict %s, ready %s, reason %s", st.Verdict, st.Ready, st.Reason)
	}
	wantCond(t, st, v1.CondReady, "False", "NoInstancesReachable")
	if got := e.events(); len(got) == 0 || got[len(got)-1] != "Warning/NoInstancesReachable" {
		t.Fatalf("events: %v", got)
	}

	// Silent for longer than the hold: Ready Unknown, as before.
	for name, report := range map[string]string{"unreachable": "", "starting": startNoAnswer} {
		e := newStartEnv(t)
		e.step(startOK)
		e.add(5 * time.Second)
		wantCond(t, e.step(report), v1.CondReady, "True", ReasonAllHealthy)
		e.add(controllerQuietHold)
		wantCond(t, e.step(report), v1.CondReady, "True", ReasonAllHealthy)
		e.add(time.Second)
		st := e.step(report)
		want := map[string]string{"unreachable": ReasonControllerUnreachable, "starting": "NoAnswerYet"}[name]
		wantCond(t, st, v1.CondReady, "Unknown", want)
		if st.Verdict != "unknown" || st.Reason != want {
			t.Errorf("%s: verdict %s, reason %s", name, st.Verdict, st.Reason)
		}
		// Still silent: the unknown state is not "held" as a known one.
		e.add(5 * time.Second)
		wantCond(t, e.step(report), v1.CondReady, "Unknown", want)
		// It answers and goes silent again: a new hold.
		e.add(5 * time.Second)
		wantCond(t, e.step(startOK), v1.CondReady, "True", ReasonAllHealthy)
		e.add(5 * time.Second)
		wantCond(t, e.step(report), v1.CondReady, "True", ReasonAllHealthy)
	}
}

// Nothing to keep on a first installation: unknown with the controller's
// reason, no Warning event. An unknown of another kind (the poll cycle has
// stalled) is not a start and is shown at once.
func TestControllerStartingWithoutKnownState(t *testing.T) {
	e := newStartEnv(t)
	st := e.step("")
	wantCond(t, st, v1.CondReady, "Unknown", ReasonControllerUnreachable)
	st = e.step(startNoAnswer)
	wantCond(t, st, v1.CondReady, "Unknown", "NoAnswerYet")
	if st.Verdict != "unknown" || st.Message != "the controller has just started: the first poll is in progress" {
		t.Errorf("status: verdict %s, message %q", st.Verdict, st.Message)
	}
	st = e.step(startOK)
	wantCond(t, st, v1.CondReady, "True", ReasonAllHealthy)
	for _, ev := range e.events() {
		if strings.HasPrefix(ev, "Warning/") {
			t.Errorf("a Warning event on a first installation: %v", e.events())
		}
	}
	e.add(5 * time.Second)
	st = e.step(startStalled)
	wantCond(t, st, v1.CondReady, "Unknown", "PollStalled")
	if st.Verdict != "unknown" {
		t.Errorf("verdict %s", st.Verdict)
	}
}
