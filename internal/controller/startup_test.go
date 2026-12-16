package controller

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// The startup window: a controller that has just started and has not had a
// single answer from any instance does not call that an outage yet.

// verdictLog returns the "to" values of the "verdict changed" log lines.
func verdictLog(t *testing.T, log *syncBuf) []string {
	t.Helper()
	var out []string
	for _, m := range logLines(t, log, "verdict changed") {
		to, _ := m["to"].(string)
		out = append(out, to)
	}
	return out
}

// The first poll fails for every instance (as when the network has not
// admitted the new controller pod yet), the next one succeeds: unknown with
// the startup reason, then ok — never critical.
func TestStartupFirstPollFailsThenAnswers(t *testing.T) {
	fs := three(t, "v1")
	for _, f := range fs {
		f.setFail(true)
	}
	log := &syncBuf{}
	tc := newCtlOpts(t, staticConfig(3, addrs(fs)...), Options{LogOutput: log})
	srv := tc.serve(t)

	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictUnknown, "the controller has just started")
	if !strings.Contains(r.Reason, "the first poll of the instances is in progress") {
		t.Errorf("reason: %s", r.Reason)
	}
	if is := findIssue(r, IssueNoAnswerYet); is == nil || is.Severity != SeverityUnknown {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
	if findIssue(r, IssueNoInstancesReachable) != nil {
		t.Errorf("a false outage: %v", issueKinds(r.Issues))
	}
	// The details stay honest: the instances are listed with their errors.
	if len(r.Instances) != 3 || r.Summary.InstancesReachable != 0 || r.Instances[0].PollError == "" {
		t.Errorf("instances: %+v", r.Instances)
	}
	if ru := tc.ReportIn(i18n.RU); ru.Verdict != VerdictUnknown || ru.Reason == r.Reason || ru.Reason == "" {
		t.Errorf("the reason in Russian: %q", ru.Reason)
	}
	if !tc.awaitingFirstAnswer() {
		t.Error("the quick re-poll is not wanted")
	}
	// Unknown is not "yes" for /check; the pod is ready all the same.
	if code, _ := get(t, srv.URL+"/check?level=degraded"); code != http.StatusServiceUnavailable {
		t.Errorf("/check: %d", code)
	}
	if code, _ := get(t, srv.URL+"/readyz"); code != http.StatusOK {
		t.Errorf("/readyz: %d", code)
	}

	for _, f := range fs {
		f.setFail(false)
	}
	tc.clk.Add(time.Second)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "3 of 3 instances ready")
	if tc.awaitingFirstAnswer() {
		t.Error("still waiting for the first answer")
	}
	if got := verdictLog(t, log); !slices.Equal(got, []string{VerdictUnknown, VerdictOK}) {
		t.Errorf("verdict changes in the log: %v", got)
	}
}

// Nothing ever answers: unknown within the startup window (poll.stale_after
// from the start), then critical with the usual reason.
func TestStartupNeverAnswersBecomesCritical(t *testing.T) {
	tc := newCtl(t, staticConfig(2, deadAddr(t), deadAddr(t)), nil)
	wantVerdict(t, tc.cycleNow(t), VerdictUnknown, "the controller has just started")
	tc.clk.Add(10 * time.Second)
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictUnknown, "10s ago")
	if !slices.Contains(issueKinds(r.Issues), "degraded:instance_never_answered") {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
	tc.clk.Add(5 * time.Second) // exactly stale_after: still within
	wantVerdict(t, tc.cycleNow(t), VerdictUnknown, "")
	tc.clk.Add(time.Second)
	if tc.awaitingFirstAnswer() {
		t.Error("the startup window is over")
	}
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance is answering")
	if findIssue(r, IssueNoAnswerYet) != nil || findIssue(r, IssueNoInstancesReachable) == nil {
		t.Errorf("issues: %v", issueKinds(r.Issues))
	}
}

// The window is only for a controller that has heard nothing yet: once an
// instance has answered, the usual rules apply at once.
func TestStartupWindowEndsWithFirstAnswer(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	tc := newCtl(t, staticConfig(2, f.addr(), deadAddr(t)), nil)
	// One of two answers: degraded, as before.
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "is not answering")
	// No ready instance at all, still within the window: critical at once.
	f.setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	tc.clk.Add(time.Second)
	wantVerdict(t, tc.cycleNow(t), VerdictCritical, "no healthy tunnel")

	// A controller that had an answer and whose instances are all gone from
	// its sight does not go back to "just started".
	tc2 := newCtl(t, staticConfig(2, deadAddr(t), deadAddr(t)), nil)
	tc2.mu.Lock()
	tc2.answered = true
	tc2.mu.Unlock()
	wantVerdict(t, tc2.cycleNow(t), VerdictCritical, "no instance is answering")

}

// Two controller replicas: each polls the instances itself and computes its
// own verdict (the follower takes from the leader only what the leader
// does), so neither a leader nor a follower that has just started says
// critical, whatever the other replica knows.
func TestStartupTwoReplicas(t *testing.T) {
	fs := three(t, "v1")
	cfg := staticConfig(3, addrs(fs)...) + replicasYAML
	p := newPair(t, cfg, cfg, Options{})
	// Both have just started and cannot reach the instances yet.
	for _, f := range fs {
		f.setFail(true)
	}
	p.a.cycle(t.Context())
	p.b.cycle(t.Context())
	ra, rb := p.sync(t)
	if ra.Controller.Role != RoleLeader || rb.Controller.Role != RoleFollower {
		t.Fatalf("roles: %s / %s", ra.Controller.Role, rb.Controller.Role)
	}
	wantVerdict(t, ra, VerdictUnknown, "the controller has just started")
	wantVerdict(t, rb, VerdictUnknown, "the controller has just started")
	// The leader has its answers; the follower is a new pod whose first poll
	// fails (its pod is not admitted yet): unknown, not critical — and not
	// the leader's ok either, it has not seen the instances itself.
	for _, f := range fs {
		f.setFail(false)
	}
	p.a.cycle(t.Context())
	for _, f := range fs {
		f.setFail(true)
	}
	p.b.cycle(t.Context())
	ra, rb = p.sync(t)
	wantVerdict(t, ra, VerdictOK, "")
	wantVerdict(t, rb, VerdictUnknown, "the controller has just started")
	for _, f := range fs {
		f.setFail(false)
	}
	p.b.cycle(t.Context())
	_, rb = p.sync(t)
	wantVerdict(t, rb, VerdictOK, "")
}

// Scaling does not act in the startup window: its gate treats unknown as
// critical.
func TestStartupWindowBlocksScaling(t *testing.T) {
	e := newScaleEnv(t, 3, "  mode: fixed\n  count: 2\n  manage: true\n", []string{"n1", "n2", "n3"})
	e.kube.reconcile()
	for _, f := range e.inst {
		f.setFail(true)
	}
	r := e.step(t)
	wantVerdict(t, r, VerdictUnknown, "the controller has just started")
	wantPlan(t, r, ScaleDown, 2, BlockVerdict)
	if got := e.kube.scalePuts(); len(got) != 0 {
		t.Fatalf("scaled in the startup window: %v", got)
	}
	for _, f := range e.inst {
		f.setFail(false)
	}
	wantVerdict(t, e.step(t), VerdictOK, "")
	if got := e.kube.scalePuts(); !slices.Equal(got, []int{2}) {
		t.Fatalf("PUT scale: %v", got)
	}
}

// A rollout does not act in the startup window either: a controller that
// restarts in the middle of one (a new version is waiting) and cannot reach
// the instances yet recreates nothing until they answer.
func TestStartupWindowBlocksRollout(t *testing.T) {
	e := newRolloutEnv(t, "rollout: {promote: auto}\n")
	e.setVersion("v2", fixAntiAffinity)
	// The controller process is new: nothing is known, nothing has answered.
	e.tc.mu.Lock()
	e.tc.targets, e.tc.answered, e.tc.verdict = map[string]*target{}, false, ""
	e.tc.mu.Unlock()
	e.tc.started = e.tc.clk.Now()
	for name := range e.inst {
		e.down[name] = true
	}
	for range 3 {
		r := e.step()
		wantVerdict(t, r, VerdictUnknown, "the controller has just started")
		if r.Rollout.BlockedBy != BlockVerdict {
			t.Fatalf("rollout: phase %s, blocked_by %q (%s)", r.Rollout.Phase, r.Rollout.BlockedBy, r.Rollout.PhaseText)
		}
		e.tc.clk.Add(time.Second)
	}
	if got := e.kube.evictLog(); len(got) != 0 {
		t.Fatalf("recreated in the startup window: %v", got)
	}
	// The instances answer: the rollout goes on.
	clear(e.down)
	e.run(60, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutDone })
	if got := e.kube.evictLog(); len(got) != 3 {
		t.Fatalf("the rollout after the window: %v", got)
	}
}

// flakyFront answers 500 to the first fail requests, then passes the
// requests on to the instance behind it.
func flakyFront(t *testing.T, f *fakeInstance, fail int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) <= fail {
			http.Error(w, "not yet", http.StatusServiceUnavailable)
			return
		}
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, f.srv.URL+r.URL.Path, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// slowPoll is a configuration whose poll interval is far longer than the
// test: a second poll can only be the quick startup one.
func slowPoll(cfg string) string {
	const fast = "poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}"
	if !strings.Contains(cfg, fast) {
		panic("staticConfig has changed")
	}
	return strings.Replace(cfg, fast, "poll: {interval: 1m, timeout: 500ms, stale_after: 3m, forget_after: 10m}", 1)
}

func startLoop(t *testing.T, tc *testCtl) {
	t.Helper()
	if err := tc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		tc.Shutdown(ctx)
	})
}

// The background loop: after a first poll in which every instance failed it
// polls again soon instead of waiting for the whole interval, and the
// verdict goes unknown → ok without critical.
func TestStartupQuickRepoll(t *testing.T) {
	var front []string
	var hits []*atomic.Int32
	for _, f := range three(t, "v1") {
		srv, n := flakyFront(t, f, 1)
		front = append(front, srv.Listener.Addr().String())
		hits = append(hits, n)
	}
	log := &syncBuf{}
	tc := newCtlOpts(t, slowPoll(staticConfig(3, front...)), Options{LogOutput: log})
	tc.startupRetries = []time.Duration{30 * time.Millisecond, 60 * time.Millisecond}
	startLoop(t, tc)

	seen := map[string]bool{}
	waitUntil(t, "the verdict after the quick re-poll", func() bool {
		v := tc.Report().Verdict
		seen[v] = true
		return v == VerdictOK
	})
	if seen[VerdictCritical] {
		t.Errorf("verdicts seen: %v", seen)
	}
	if cycles, _ := tc.cycleState(); cycles != 2 {
		t.Errorf("poll cycles: %d, want 2 (the first and one quick re-poll)", cycles)
	}
	// Answered: no more quick polls, the next one is in a poll interval.
	time.Sleep(200 * time.Millisecond)
	for i, n := range hits {
		if n.Load() != 2 {
			t.Errorf("instance %d polled %d times, want 2", i, n.Load())
		}
	}
	out := log.String()
	if got := verdictLog(t, log); !slices.Equal(got, []string{VerdictUnknown, VerdictOK}) {
		t.Errorf("verdict changes in the log: %v", got)
	}
	if !strings.Contains(out, "polling again soon") {
		t.Errorf("the quick re-poll is not in the log:\n%s", out)
	}
}

// The quick re-polls are bounded: when nothing answers there are as many of
// them as startupRetries, then the usual interval.
func TestStartupQuickRepollBounded(t *testing.T) {
	tc := newCtl(t, slowPoll(staticConfig(2, deadAddr(t), deadAddr(t))), nil)
	tc.startupRetries = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
	startLoop(t, tc)
	waitUntil(t, "the first poll and two quick ones", func() bool {
		cycles, _ := tc.cycleState()
		return cycles == 3
	})
	time.Sleep(300 * time.Millisecond)
	if cycles, _ := tc.cycleState(); cycles != 3 {
		t.Errorf("poll cycles: %d, want 3", cycles)
	}
	wantVerdict(t, tc.Report(), VerdictUnknown, "the controller has just started")
}

// When the first poll succeeds there is no quick re-poll at all.
func TestStartupNoRepollWhenAnswered(t *testing.T) {
	fs := three(t, "v1")
	tc := newCtl(t, slowPoll(staticConfig(3, addrs(fs)...)), nil)
	tc.startupRetries = []time.Duration{20 * time.Millisecond, 40 * time.Millisecond}
	startLoop(t, tc)
	waitUntil(t, "the first poll", func() bool { return tc.Report().Verdict == VerdictOK })
	time.Sleep(200 * time.Millisecond)
	if cycles, _ := tc.cycleState(); cycles != 1 {
		t.Errorf("poll cycles: %d, want 1", cycles)
	}
}

// A controller that has just started does not know the rollout phase yet:
// before its first evaluation the phase is "unknown", never "off" (which
// reads as "rollouts are switched off"); the code of its text travels with
// it (a follower rebuilds the text). Once the StatefulSet is read, the real
// phase.
func TestStartupRolloutPhaseUnknown(t *testing.T) {
	e := newScaleEnv(t, 2, "  mode: fixed\n  count: 2\n  manage: true\n", []string{"n1", "n2"})
	e.kube.reconcile()
	r := e.tc.Report()
	if r.Rollout.Phase != RolloutUnknown || r.Rollout.Mode != RolloutUnknown || r.Rollout.ModeText == "" {
		t.Fatalf("before the first evaluation: mode %q, phase %q, mode_text %q", r.Rollout.Mode, r.Rollout.Phase, r.Rollout.ModeText)
	}
	if r.Rollout.ModeTextCode != "rollout.mode.unknown" {
		t.Errorf("mode_text_code %q", r.Rollout.ModeTextCode)
	}
	// The same block goes to a follower (/v1/replica): it shows the leader's.
	if ro := e.tc.ownReplicaState().Scaling.Rollout; ro == nil || ro.Phase != RolloutUnknown || ro.ModeTextCode != "rollout.mode.unknown" {
		t.Fatalf("relayed to a follower: %+v", ro)
	}
	r = e.step(t)
	if r.Rollout.Phase == RolloutUnknown || r.Rollout.Phase == RolloutOff {
		t.Fatalf("after the StatefulSet is read: phase %q", r.Rollout.Phase)
	}
}

// decideRollout: the StatefulSet not read yet (or the API unavailable) is
// "unknown"; read and absent is "off".
func TestRolloutPhaseUnknownUntilRead(t *testing.T) {
	sc := &Scaling{StatefulSet: "egress", Mode: ScaleFixed, Count: 2}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		in   scaleInput
		want string
	}{
		{"not read yet", scaleInput{now: now, sc: sc}, RolloutUnknown},
		{"API unavailable", scaleInput{now: now, sc: sc, kcErr: io.ErrUnexpectedEOF, stsSt: refState{synced: true}}, RolloutUnknown},
		{"read, no StatefulSet", scaleInput{now: now, sc: sc, stsSt: refState{synced: true, lastGood: now}}, RolloutOff},
	} {
		if p := decide(tt.in); p.RO.Phase != tt.want {
			t.Errorf("%s: phase %q, want %q", tt.name, p.RO.Phase, tt.want)
		}
	}
}

// #95: a controller that has just started reads the StatefulSet before the
// pods. With no pod known every instance counted as on the target: "idle",
// updated = all, in the middle of a rollout (two instances still on the
// previous revision), and back to the rollout at the next evaluation. Until the
// pods are read the phase is unknown; then the rollout is where it was.
func TestRolloutPhaseUnknownUntilPodsRead(t *testing.T) {
	sc := &Scaling{StatefulSet: "egress", Mode: ScaleFixed, Count: 3}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	three := int32(3)
	sts := kStatefulSet{}
	sts.Spec.Replicas = &three
	sts.Spec.UpdateStrategy.Type = "OnDelete"
	sts.Status.Replicas, sts.Status.UpdateRevision, sts.Status.CurrentRevision = 3, "new", "old"
	read := refState{synced: true, lastGood: now}
	pod := func(name, rev string) kPod {
		p := kPod{Metadata: kMeta{Name: name, Labels: map[string]string{"controller-revision-hash": rev}}}
		p.Spec.NodeName, p.Status.Phase = "n1", "Running"
		return p
	}
	pods := []kPod{pod("egress-0", "old"), pod("egress-1", "old")} // egress-2, the canary, being recreated
	for _, tt := range []struct {
		name string
		in   scaleInput
		want string
	}{
		{"the pods not read yet", scaleInput{now: now, sc: sc, stsList: []kStatefulSet{sts}, stsSt: read, podsOn: true}, RolloutUnknown},
		{"the pods read", scaleInput{now: now, sc: sc, stsList: []kStatefulSet{sts}, stsSt: read, podsOn: true, pods: pods, podsSt: read}, RolloutVerify},
	} {
		p := decide(tt.in)
		if p.RO.Phase != tt.want {
			t.Errorf("%s: phase %q (updated %d of %d), want %q", tt.name, p.RO.Phase, p.RO.Updated, p.RO.Total, tt.want)
		}
	}
}
