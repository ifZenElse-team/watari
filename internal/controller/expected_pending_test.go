package controller

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// #70: the first verdict of a controller that has read the StatefulSet
// (spec.replicas 0 in daemonset mode) but has not evaluated the DaemonSet
// yet, while its instances already answer, said "3 of 0 instances ready":
// the ready count came from the instances, the expected one from lists not
// read yet. Now the reason says that the expected number is not known yet,
// and summary.instances_expected_pending tells the operator to keep the
// last known one.
func TestExpectedPendingFirstVerdictDaemonSet(t *testing.T) {
	e := newFleetEnv(t, 3, fixed3, []string{"n1", "n2", "n3"}, fleetNames)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	e.reload(dsMode)
	r := e.run(80, 20*time.Second, nil, func(r Report) bool {
		return !r.Scaling.Switch.InProgress && e.kube.replicas() == 0 && r.Verdict == VerdictOK &&
			slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3"})
	})
	if r.Summary.InstancesExpected != 3 || r.Summary.InstancesExpectedPending {
		t.Fatalf("settled daemonset: %+v", r.Summary)
	}

	// A new controller (an update replaces it): its StatefulSet list is
	// read, nothing is evaluated yet, the instances answer.
	e2 := e.cloneController()
	s := e2.tc.scale
	waitUntil(t, "the StatefulSet list read", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.enabled = true
		s.ensure(e2.tc.cfg.Load().Scaling)
		if s.sts == nil {
			return false
		}
		_, st := s.sts.snapshot()
		return st.synced
	})
	r = e2.tc.cycleNow(t)
	if !r.Summary.InstancesExpectedPending {
		t.Fatalf("first verdict: the expected number is said to be known: %+v", r.Summary)
	}
	if r.Summary.InstancesReady != 3 {
		t.Fatalf("first verdict: %d ready, want 3 (the instances answer)", r.Summary.InstancesReady)
	}
	if strings.Contains(r.Reason, "of 0") || hasIssue(r, IssueInstancesExtra) != nil {
		t.Fatalf("first verdict: %s %q %v", r.Verdict, r.Reason, issuesView(r))
	}
	if r.Verdict == VerdictOK && !strings.Contains(r.Reason, "3 instances ready (how many are expected is not known yet") {
		t.Fatalf("first verdict ok: %q", r.Reason)
	}

	// Lists read and evaluated: both numbers known.
	r = e2.step()
	if r.Verdict != VerdictOK || r.Summary.InstancesExpectedPending || r.Summary.InstancesExpected != 3 ||
		!strings.HasPrefix(r.Reason, "3 of 3 instances ready") {
		t.Fatalf("lists read: %s %q %+v", r.Verdict, r.Reason, r.Summary)
	}
}

// Without a scaling block the expected number is the configuration's and
// is never pending.
func TestExpectedPendingNotWithoutScaling(t *testing.T) {
	if got := (scalingView{}).expPending; got {
		t.Fatal("zero view pending")
	}
	e := newScaleEnv(t, 3, listsFixed, []string{"n1", "n2", "n3"})
	e.kube.reconcile()
	r := e.step(t)
	if r.Summary.InstancesExpectedPending || r.Summary.InstancesExpected != 3 || !strings.HasPrefix(r.Reason, "3 of 3 instances ready") {
		t.Fatalf("fixed, lists read: %q %+v", r.Reason, r.Summary)
	}
}
