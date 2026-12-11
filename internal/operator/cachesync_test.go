package operator

import (
	"strings"
	"testing"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// An operator start with watch.mode list: the namespace of the object that
// holds a peers cluster is not listed yet when another object asking for the
// same cluster at the same agent is reconciled. Nothing is decided on the
// incomplete cache (the second object's controller would delete the
// holder's slots as orphans); once every scope is listed, the conflict is
// seen.
func TestReconcileWaitsForEveryWatchScope(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	op.opt.WatchNamespaces = []string{"team-a", "team-b"}
	op.synced = map[string]bool{}
	eng.set(engineOK)

	holder := egressIn("team-b", "out", "uid-b", "2026-12-10T10:00:05Z")
	holder.Spec.Peers.Cluster = "shared"
	holder.Status = &v1.EgressStatus{Peers: &v1.PeersStatus{Cluster: "shared"}}
	claimant := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z") // older, but does not hold the cluster
	claimant.Spec.Peers.Cluster = "shared"
	api.setEgress(t, holder)
	api.setEgress(t, claimant)

	// Only team-a is listed so far.
	op.relisted("team-a", []v1.Egress{*api.egress(t, "team-a", "egress")})
	after, err := op.reconcile(t.Context(), "team-a", "egress")
	if err != nil {
		t.Fatal(err)
	}
	if after <= 0 {
		t.Fatalf("no retry asked for while a scope is not listed: %v", after)
	}
	for _, p := range []string{nsPath("team-a", "", "configmaps", "egress-controller-config"), nsPath("team-a", "apps", "deployments", "egress-controller")} {
		if api.get(p) != nil {
			t.Fatalf("applied from an incomplete cache: %s", p)
		}
	}
	if st := api.egress(t, "team-a", "egress").Status; st != nil && st.Peers != nil && st.Peers.Cluster != "" {
		t.Fatalf("cluster claimed from an incomplete cache: %+v", st.Peers)
	}

	op.relisted("team-b", []v1.Egress{*api.egress(t, "team-b", "out")})
	if _, err := op.reconcile(t.Context(), "team-a", "egress"); err != nil {
		t.Fatal(err)
	}
	cond := condition(api.egress(t, "team-a", "egress").Status, v1.CondReconciled)
	if cond == nil || cond.Reason != ReasonPeersClusterConflict || !strings.Contains(cond.Message, "team-b/out") {
		t.Fatalf("after every scope was listed: %+v", cond)
	}
	if api.get(nsPath("team-a", "apps", "deployments", "egress-controller")) != nil {
		t.Fatal("applied despite the conflict")
	}
}

// A new leadership term starts from nothing: the cache, its "listed" marks,
// the queued keys and the clusters claimed in memory belong to the previous
// term (another replica led in between).
func TestLeadershipTermStartsClean(t *testing.T) {
	api, eng := newFakeAPI(t), newFakeEngine(t)
	op := newTestOperator(t, api, eng)
	a := egressIn("team-a", "egress", "uid-a", "2026-12-10T10:00:00Z")
	op.relisted("", []v1.Egress{*a})
	op.st(names{ns: "team-a", egress: "egress"}).claim = "shared"
	op.enqueue("team-a/egress")
	op.enqueue("team-b/out")

	op.resetTerm()

	if op.allSynced() || len(op.cache) != 0 {
		t.Fatalf("cache of the previous term kept: synced %v, %d objects", op.synced, len(op.cache))
	}
	if len(op.queue) != 0 || len(op.pending) != 0 {
		t.Fatalf("queue of the previous term kept: %d queued, %d pending", len(op.queue), len(op.pending))
	}
	if c := op.st(names{ns: "team-a", egress: "egress"}).claim; c != "" {
		t.Fatalf("claim of the previous term kept: %q", c)
	}
	// The queue works again.
	op.enqueue("team-a/egress")
	if len(op.queue) != 1 {
		t.Fatalf("queue after the reset: %d", len(op.queue))
	}
}
