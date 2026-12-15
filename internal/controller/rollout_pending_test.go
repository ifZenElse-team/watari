package controller

import (
	"slices"
	"testing"
	"time"
)

// #71: every rollout of a daemonset object began with the phase "blocked"
// ("the DaemonSet is being updated to the StatefulSet template") until the
// leader had updated the DaemonSet: one evaluation normally, seconds while
// the leader is being replaced (an operator update replaces the
// controllers when it changes the template) or reads its lists. Nothing
// blocks the rollout then: the phase is pending, never blocked.
func TestRolloutStartsPendingNotBlocked(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	e.reload(dsMode)
	e.run(80, 20*time.Second, nil, func(r Report) bool {
		return !r.Scaling.Switch.InProgress && e.kube.replicas() == 0 && slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"})
	})
	e.setVersion("v2", fixAntiAffinity)
	var phases []string
	for range 6 {
		r := e.step()
		if r.Rollout.Phase == RolloutBlocked {
			t.Fatalf("a rollout that nothing blocks: phase blocked (%s, %s)", r.Rollout.BlockedBy, r.Rollout.PhaseText)
		}
		if len(phases) == 0 || phases[len(phases)-1] != r.Rollout.Phase {
			phases = append(phases, r.Rollout.Phase)
		}
		if r.Rollout.Phase == RolloutPending && (r.Rollout.BlockedBy != BlockConverging || r.Rollout.Target.Version != "v2") {
			t.Fatalf("pending: blocked_by %q, target %+v", r.Rollout.BlockedBy, r.Rollout.Target)
		}
		e.tc.clk.Add(5 * time.Second)
	}
	if len(phases) < 2 || phases[0] != RolloutPending || phases[1] != RolloutCanary {
		t.Fatalf("phases %v, want pending, canary, ...", phases)
	}
}
