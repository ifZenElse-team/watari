package controller

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/testwait"
)

// rolloutInputAfter sets version tag on the instances' template and returns
// the controller's input for the next evaluation once it has read the new
// revision (nothing is evicted yet).
func rolloutInputAfter(t *testing.T, e *fleetEnv, tag string, ds bool, ready func(in scaleInput) bool) scaleInput {
	t.Helper()
	e.setVersion(tag, fixAntiAffinity)
	if ds {
		e.step() // the DaemonSet is updated from the new template (nothing is evicted in that evaluation)
	}
	e.kube.reconcile()
	e.kube.dsReconcile()
	var in scaleInput
	testwait.For(t, "the new revision read", func() bool {
		s := e.tc.scale
		s.mu.Lock()
		in = s.inputLocked(e.tc.cfg.Load())
		s.mu.Unlock()
		in.verdict = VerdictOK
		return ready(in)
	})
	return in
}

// #102: the rollout's target is the StatefulSet's updateRevision (and, in
// the DaemonSet mode, the template made from it and the DaemonSet). A stale
// list of either may hold an old one: nothing is evicted then (blocked by
// api), as with a stale pod list. The eviction carries the pod's UID.
func TestRolloutBlockedByStaleSetList(t *testing.T) {
	t.Run("statefulset", func(t *testing.T) {
		e := newRolloutEnv(t, "")
		rev := ""
		in := rolloutInputAfter(t, e, "v2", false, func(in scaleInput) bool {
			e.kube.mu.Lock()
			rev = e.kube.sts.Status.UpdateRevision
			e.kube.mu.Unlock()
			return len(in.stsList) == 1 && in.stsList[0].Status.UpdateRevision == rev
		})
		p := decide(in)
		if p.RO.Evict != "egress-2" || p.RO.Blocked != "" || p.RO.EvictUID == "" {
			t.Fatalf("fresh lists: evict %q (uid %q), blocked %q %s", p.RO.Evict, p.RO.EvictUID, p.RO.Blocked, p.RO.BlockedText)
		}
		for i := range in.pods {
			if in.pods[i].Metadata.Name == "egress-2" && in.pods[i].Metadata.UID != p.RO.EvictUID {
				t.Fatalf("evict uid %q, pod uid %q", p.RO.EvictUID, in.pods[i].Metadata.UID)
			}
		}
		stale := in
		stale.stsSt.lastGood = in.now.Add(-10 * time.Minute)
		p = decide(stale)
		if p.RO.Evict != "" || p.RO.Blocked != BlockAPI || !strings.Contains(p.RO.BlockedText.String(), "StatefulSet") {
			t.Fatalf("stale StatefulSet: evict %q, blocked %q %s", p.RO.Evict, p.RO.Blocked, p.RO.BlockedText)
		}
	})
	t.Run("daemonset", func(t *testing.T) {
		e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3"}, fleetNames)
		e.kube.readyNow = true
		e.run(20, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
		in := rolloutInputAfter(t, e, "v2", true, func(in scaleInput) bool { return decide(in).RO.Evict != "" })
		if got := e.kube.evictLog(); len(got) != 0 {
			t.Fatalf("evicted while the DaemonSet was updated: %v", got)
		}
		if p := decide(in); p.RO.Evict != "egress-node-n3" {
			t.Fatalf("fresh lists: evict %q, blocked %q", p.RO.Evict, p.RO.Blocked)
		}
		stale := in
		stale.dsSt.lastGood = in.now.Add(-10 * time.Minute)
		p := decide(stale)
		if p.RO.Evict != "" || p.RO.Blocked != BlockAPI || !strings.Contains(p.RO.BlockedText.String(), "DaemonSet") {
			t.Fatalf("stale DaemonSet: evict %q, blocked %q %s", p.RO.Evict, p.RO.Blocked, p.RO.BlockedText)
		}
		stale = in
		stale.stsSt.lastGood = in.now.Add(-10 * time.Minute)
		if p := decide(stale); p.RO.Evict != "" || p.RO.Blocked != BlockAPI {
			t.Fatalf("stale StatefulSet in the DaemonSet mode: evict %q, blocked %q", p.RO.Evict, p.RO.Blocked)
		}
	})
}

// #102: an eviction names the pod's UID as its precondition: the successor
// of the same name is not evicted (409, re-evaluated).
func TestEvictPodUIDPrecondition(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.kube.mu.Lock()
	uid := e.kube.pods["egress-1"].Metadata.UID
	e.kube.mu.Unlock()
	e.tc.scale.mu.Lock()
	kc := e.tc.scale.kc
	e.tc.scale.mu.Unlock()
	err := kc.evictPod(t.Context(), "egress", "egress-1", "uid-of-the-previous-pod")
	if !isConflict(err) || len(e.kube.evictLog()) != 0 {
		t.Fatalf("another UID: %v, evicted %v", err, e.kube.evictLog())
	}
	if err := kc.evictPod(t.Context(), "egress", "egress-1", uid); err != nil || len(e.kube.evictLog()) != 1 {
		t.Fatalf("its UID: %v, evicted %v", err, e.kube.evictLog())
	}
}

// #102: the canary is evicted and its pod is never created (admission or a
// quota rejects it). The rollout stops at the verification deadline and
// stays stopped: the deadline does not move after an hour (the eviction
// time was forgotten) nor for a process that sees the instance without a
// pod only now.
func TestRolloutCanaryWithoutPodStaysStopped(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.kube.mu.Lock()
	e.kube.noCreate = map[string]bool{"egress-2": true}
	e.kube.mu.Unlock()
	e.setVersion("v2", fixAntiAffinity)
	r := e.run(40, time.Minute, nil, func(r Report) bool { return r.Rollout.Phase == RolloutStopped })
	if got := e.kube.evictLog(); len(got) != 1 || got[0] != "egress-2" {
		t.Fatalf("evicted %v", got)
	}
	deadline := r.Rollout.Deadline
	for i := range 15 {
		e.tc.clk.Add(10 * time.Minute)
		if r = e.step(); r.Rollout.Phase != RolloutStopped {
			t.Fatalf("after %d min: phase %s (%s)", (i+1)*10, r.Rollout.Phase, r.Rollout.PhaseText)
		}
	}
	if deadline == nil || r.Rollout.Deadline == nil || !r.Rollout.Deadline.Equal(*deadline) {
		t.Fatalf("the deadline moved: %v -> %v", deadline, r.Rollout.Deadline)
	}
	if len(e.kube.evictLog()) != 1 {
		t.Fatalf("evicted %v", e.kube.evictLog())
	}
}

// #102: a verified canary that turns unhealthy while the rollout waits for
// promotion: the phase stays waiting_promotion, and its text says what it
// waits for besides (it showed "promoting").
func TestRolloutWaitingCanaryUnhealthy(t *testing.T) {
	e := newRolloutEnv(t, "")
	e.setVersion("v2", fixAntiAffinity)
	e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	e.inst["egress-2"].setUpstreams(map[string]bool{"vpn-1": false, "vpn-2": false})
	var r Report
	for range 3 {
		e.tc.clk.Add(10 * time.Second)
		r = e.step()
	}
	if r.Rollout.Phase != RolloutWaiting || r.Rollout.BlockedBy != BlockNotReady || !r.Rollout.GateNeeded ||
		!strings.Contains(r.Rollout.PhaseText, "egress-2") || !strings.Contains(r.Rollout.PhaseText, r.Rollout.BlockedText) {
		t.Fatalf("phase %s blocked %q: %q", r.Rollout.Phase, r.Rollout.BlockedBy, r.Rollout.PhaseText)
	}
	if len(e.kube.evictLog()) != 1 {
		t.Fatalf("evicted %v", e.kube.evictLog())
	}
}

// #102: rolloutMemory.proven forgets the pods that are gone, like seen.
func TestRolloutMemoryProvenPruned(t *testing.T) {
	m := newRolloutMemory()
	now := time.Now()
	m.proven["uid-old|egress-0"] = true
	pod := &kPod{Metadata: kMeta{Name: "egress-0", UID: "uid-new"}}
	r := rolloutPlan{Copies: []rolloutCopy{{Name: "egress-0", Pod: pod}}, proven: []string{"uid-new|egress-0"}}
	m.update(&r, "", now)
	if m.proven["uid-old|egress-0"] || !m.proven["uid-new|egress-0"] || len(m.proven) != 1 {
		t.Fatalf("proven %v", m.proven)
	}
	// An instance without a pod: since when it is missing is remembered,
	// the eviction is not forgotten after an hour while it has no pod.
	m.evicted["egress-1"] = now
	r = rolloutPlan{Copies: []rolloutCopy{{Name: "egress-0", Pod: pod}, {Name: "egress-1"}}}
	m.update(&r, "", now)
	m.update(&r, "", now.Add(2*time.Hour))
	if !m.missing["egress-1"].Equal(now) || !m.evicted["egress-1"].Equal(now) {
		t.Fatalf("missing %v, evicted %v", m.missing, m.evicted)
	}
}

// #102: a DNS timeout carries the local port of the query, a new one in
// every lookup: after the warning, the same failure with another port is
// not a new error (it warned every cycle).
func TestFailStreakIgnoresEphemeralPort(t *testing.T) {
	var s failStreak
	now := time.Now()
	dnsErr := func(port int) error {
		return fmt.Errorf("lookup egress.svc on 10.43.0.10:53: read udp 10.42.0.7:%d->10.43.0.10:53: i/o timeout", port)
	}
	if st, _ := s.step(dnsErr(40001), now, time.Minute); st != streakFirst {
		t.Fatalf("first: %v", st)
	}
	if st, _ := s.step(dnsErr(40002), now.Add(10*time.Second), time.Minute); st != streakQuiet {
		t.Fatalf("before the warning: %v", st)
	}
	if st, _ := s.step(dnsErr(40003), now.Add(time.Minute), time.Minute); st != streakWarn {
		t.Fatalf("the warning: %v", st)
	}
	for i := range 5 {
		if st, _ := s.step(dnsErr(40004+i), now.Add(time.Minute+time.Duration(i)*time.Second), time.Minute); st != streakQuiet {
			t.Fatalf("the same failure, another port: %v", st)
		}
	}
	if st, _ := s.step(errors.New("lookup egress.svc on 10.43.0.10:53: no such host"), now.Add(2*time.Minute), time.Minute); st != streakWarn {
		t.Fatalf("another error after the warning: %v", st)
	}
}
