package operator

import (
	"strings"
	"testing"
	"time"

	v1 "github.com/ifZenElse-team/watari/api/v1alpha1"
)

// TestRecreatedRound4NoCriticalNoWarning — round 4 of 1.9.0-rc.5 as the
// operator sees it: an object deleted and applied again at once. The
// previous object's RoleBinding is still there (its owner: an Egress of
// this name, the old UID) and its controller still answers behind the
// Service; then the new controller answers: no answer from the instances
// yet, the tunnels starting, awaiting the registration, healthy. At no point
// is the object critical or degraded, a Warning event written, or the
// previous object's key or state shown.
func TestRecreatedRound4NoCriticalNoWarning(t *testing.T) {
	e := newStartEnv(t)
	uid := e.api.egress(t, "egress", "egress").Metadata.UID
	rb := path("rbac.authorization.k8s.io", "rolebindings", "egress-controller")
	putOwned(e, rb, "egress-controller", "egress", "uid-old", nil)
	check := func(when string, st *v1.EgressStatus) {
		t.Helper()
		if st.Verdict == "critical" || st.Verdict == "degraded" {
			t.Fatalf("%s: verdict %s (%s)", when, st.Verdict, st.Message)
		}
		if d := condition(st, v1.CondDegraded); d != nil && d.Status == "True" {
			t.Fatalf("%s: Degraded %+v", when, d)
		}
		if st.Peers != nil && (strings.Contains(st.Peers.RegisterCommand, "sha256:old") || st.Peers.ClientKeyFingerprint == "sha256:old") {
			t.Fatalf("%s: the previous object's key: %+v", when, st.Peers)
		}
		if w := e.warnings(); len(w) > 0 {
			t.Fatalf("%s: warnings %v", when, w)
		}
	}
	st := e.step(oldHealthy)
	if c := condition(st, v1.CondReconciled); c == nil || c.Reason != ReasonWaitingForPrevious {
		t.Fatalf("Reconciled %+v", c)
	}
	check("previous RoleBinding, previous controller", st)
	e.add(2 * time.Second)
	check("still", e.step(oldHealthy))

	// Collected; the new controller starts.
	e.api.mu.Lock()
	delete(e.api.objs, rb)
	e.api.mu.Unlock()
	e.add(2 * time.Second)
	check("objects created", e.step(""))
	e.add(3 * time.Second)
	check("no answer yet", e.step(withUID(startNoAnswer, uid)))
	e.add(5 * time.Second)
	check("tunnels starting", e.step(withUID(starting, uid)))
	e.add(5 * time.Second)
	check("awaiting registration", e.step(withUID(awaiting, uid)))
	e.add(30 * time.Second)
	st = e.step(withUID(healthy, uid))
	check("healthy", st)
	if st.Verdict != "ok" || st.FirstReadyTime == "" {
		t.Fatalf("healthy: %s %q", st.Verdict, st.FirstReadyTime)
	}
}
