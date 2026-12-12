package operator

import (
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// engineScaling is the controller report right after spec.copies.count went
// from 1 to 2: the new instance is there but not ready yet.
const engineScaling = `{"verdict":"degraded","reason":"1 of 2 instances ready","changing":true,
 "issues":[{"severity":"degraded","kind":"instance_not_ready","text":"egress-1 is not ready"}],
 "summary":{"instances_expected":2,"instances_visible":2,"instances_ready":1},
 "scaling":{"mode":"fixed","requested":2},"rollout":{"phase":"done"},"versions":[{"version":"v1.6.0"}]}`

// engineScaled is the same controller a moment later: both instances ready.
const engineScaled = `{"verdict":"ok","reason":"2 of 2 instances ready","changing":false,"issues":[],
 "summary":{"instances_expected":2,"instances_visible":2,"instances_ready":2},
 "scaling":{"mode":"fixed","requested":2},"rollout":{"phase":"done"},"versions":[{"version":"v1.6.0"}]}`

// While the egress is not at its target the object is reconciled again
// statusFollow later (the status follows the controller within seconds, not
// at the next resync); once it is there, the regular resync is enough. A
// state that stays away from its target without any change falls back to
// the resync after statusFollowFor, and the next change brings the close
// following back.
func TestStatusFollowsControllerWhileNotAtTarget(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	now := op.now()
	op.now = func() time.Time { return now }
	api.setEgress(t, sampleEgress())
	reconcile := func(want time.Duration, ready string) {
		t.Helper()
		after, err := op.reconcile(t.Context(), "egress", "egress")
		if err != nil {
			t.Fatal(err)
		}
		if after != want {
			t.Fatalf("next reconciliation in %v, want %v", after, want)
		}
		if st := api.egress(t, "egress", "egress").Status; st == nil || st.Ready != ready {
			t.Fatalf("status: %+v, want READY %s", st, ready)
		}
	}

	eng.set(engineScaling)
	reconcile(statusFollow, "1/2")
	// Nothing changed at the controller: still followed closely.
	now = now.Add(statusFollow)
	reconcile(statusFollow, "1/2")
	// The new instance is ready: the status says so at the next follow-up,
	// and the object goes back to the regular resync.
	eng.set(engineScaled)
	now = now.Add(statusFollow)
	reconcile(0, "2/2")
	now = now.Add(statusFollow)
	reconcile(0, "2/2")

	// Away from the target and unchanged for longer than statusFollowFor:
	// the resync takes over.
	eng.set(engineScaling)
	reconcile(statusFollow, "1/2")
	now = now.Add(statusFollowFor)
	reconcile(statusFollow, "1/2")
	now = now.Add(time.Second)
	reconcile(0, "1/2")
	// A change of the state (here the verdict text) follows closely again.
	eng.set(`{"verdict":"critical","reason":"no healthy tunnels","changing":false,
 "issues":[{"severity":"critical","kind":"no_healthy_tunnels","text":"no healthy tunnels"}],
 "summary":{"instances_expected":2,"instances_visible":2,"instances_ready":0},
 "scaling":{"mode":"fixed","requested":2},"rollout":{"phase":"done"}}`)
	reconcile(statusFollow, "0/2")
}

// atTarget: what counts as "the egress is where it should be".
func TestAtTarget(t *testing.T) {
	ok := func() *v1.EgressStatus {
		return &v1.EgressStatus{Verdict: "ok", Copies: v1.CopiesStatus{Desired: 2, Requested: 2, Total: 2, Ready: 2},
			Rollout: v1.RolloutStatus{Phase: "done"}}
	}
	if !atTarget(ok()) {
		t.Fatal("a steady egress is at its target")
	}
	waiting := ok()
	waiting.Rollout.Phase = "waiting_promotion"
	if !atTarget(waiting) {
		t.Fatal("a rollout waiting for a person is at its target (it may wait for hours)")
	}
	for name, mut := range map[string]func(*v1.EgressStatus){
		"verdict":      func(s *v1.EgressStatus) { s.Verdict = "degraded" },
		"not ready":    func(s *v1.EgressStatus) { s.Copies.Ready = 1 },
		"requested":    func(s *v1.EgressStatus) { s.Copies.Requested = 3 },
		"not visible":  func(s *v1.EgressStatus) { s.Copies.Total = 1 },
		"changing":     func(s *v1.EgressStatus) { s.Changing = true },
		"rollout step": func(s *v1.EgressStatus) { s.Rollout.Phase = "canary" },
		"controller restarting": func(s *v1.EgressStatus) {
			s.Conditions = []v1.Condition{{Type: v1.CondProgressing, Status: "Unknown", Reason: ReasonControllerStarting}}
		},
	} {
		st := ok()
		mut(st)
		if atTarget(st) {
			t.Errorf("%s: not at the target", name)
		}
	}
}
