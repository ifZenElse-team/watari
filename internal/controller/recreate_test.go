package controller

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/app"
)

// recreateCtl: a recreated object (uid-new) whose StatefulSet is new, with
// the new egress-0 starting (never healthy) at 10.42.0.1 and the previous
// object's egress-1 (another StatefulSet UID, terminating, its tunnel
// healthy) at 10.42.0.2, both in DNS; the API requests are held (the new
// controller pod's network is not admitted yet) until release.
func recreateCtl(t *testing.T) (*testCtl, *scaleEnv, *fakeResolver, func()) {
	t.Helper()
	tc, kube, res, pn, _ := foreignCtl(t, "uid-new")
	tc.foreignWait = 10 * time.Millisecond
	yes := true
	kube.createStatefulSet(2)
	kube.updateSTS(func(s *kStatefulSet) {
		created := tc.clk.Now()
		s.Metadata.CreationTimestamp = &created
		s.Metadata.OwnerReferences = []kOwnerRef{{UID: "uid-new", Kind: "Egress", Name: "egress", Controller: &yes}}
	})
	for _, n := range []string{"n1", "n2", "n3"} {
		kube.addNode(n, nil)
	}
	kube.reconcile()
	kube.updatePod("egress-0", func(p *kPod) {
		p.Status.PodIP = "10.42.0.1"
		p.Metadata.OwnerReferences[0].Controller = &yes
	})
	kube.updatePod("egress-1", func(p *kPod) {
		at := tc.clk.Now()
		p.Status.PodIP = "10.42.0.2"
		p.Metadata.DeletionTimestamp = &at
		p.Metadata.OwnerReferences = []kOwnerRef{{UID: "uid-old-sts", Kind: "StatefulSet", Name: "egress", Controller: &yes}}
	})
	fresh := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": false})
	fresh.mu.Lock()
	fresh.neverHealthy = true
	fresh.mu.Unlock()
	fresh.setUpstreams(map[string]bool{"vpn-1": false})
	fresh.set(func(r *app.StatusReport) { r.StartedAt = tc.clk.Now() }) // the previous object's pod started earlier (newFake)
	pn.set("10.42.0.1:9090", fresh)
	pn.set("10.42.0.2:9090", newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true}))
	res.set([]string{"10.42.0.1", "10.42.0.2"}, nil)

	release := kube.holdRequests()
	var once sync.Once
	rel := func() { once.Do(release) }
	t.Cleanup(rel)
	tc.scale.step(t.Context()) // the lists start, and wait
	return tc, &scaleEnv{kube: kube, tc: tc}, res, rel
}

// recreateNotCritical fails if the report is critical (or ok: nothing of this
// object is healthy).
func recreateNotCritical(t *testing.T, when string, rep Report) {
	t.Helper()
	if rep.Verdict == VerdictCritical || rep.Verdict == VerdictOK {
		t.Fatalf("%s: verdict %s %v", when, rep.Verdict, issuesView(rep))
	}
	for _, is := range rep.Issues {
		if is.Severity == SeverityCritical {
			t.Fatalf("%s: %v", when, issuesView(rep))
		}
	}
}

// TestRecreatedListsLateNotCritical — round 4 of 1.9.0-rc.5: an object
// deleted and applied again at once went critical NoHealthyTunnels →
// NoInstances → NoInstancesReachable for ~14 s before AwaitingRegistration.
// The new controller could not take the pod lists in its first seconds, so
// after the 3 s wait of the first cycle it polled every pod in DNS,
// including the previous object's (terminating, its tunnel had been
// healthy): that tunnel counted as this object's, so "starting" no longer
// applied. Now, while the lists are not known, nothing is polled, and an
// empty DNS answer is starting too, not critical; once the lists are taken
// the previous object's pod is left out and the new object is starting.
func TestRecreatedListsLateNotCritical(t *testing.T) {
	tc, e, res, release := recreateCtl(t)
	rep := tc.cycleNow(t)
	recreateNotCritical(t, "lists held", rep)
	if rep.Summary.InstancesReachable != 0 {
		t.Fatalf("polled before the lists are known: %+v", rep.Instances)
	}
	// The previous object's pod leaves DNS, the new ones are not there yet.
	res.set(nil, nil)
	tc.clk.Add(5 * time.Second)
	rep = tc.cycleNow(t)
	recreateNotCritical(t, "no instance in DNS, lists held", rep)
	if hasIssue(rep, IssueTunnelsStarting) == nil {
		t.Fatalf("no instance in DNS: %v", issuesView(rep))
	}

	release()
	e.waitSynced(t)
	tc.scale.step(t.Context())
	res.set([]string{"10.42.0.1", "10.42.0.2"}, nil)
	tc.clk.Add(5 * time.Second)
	rep = tc.cycleNow(t)
	recreateNotCritical(t, "lists taken", rep)
	if rep.Summary.InstancesReachable != 1 || hasIssue(rep, IssueTunnelsStarting) == nil {
		t.Fatalf("lists taken: reachable %d %v", rep.Summary.InstancesReachable, issuesView(rep))
	}
	for _, ir := range rep.Instances {
		if strings.HasPrefix(ir.Address, "10.42.0.2") {
			t.Fatalf("the previous object's pod is an instance: %+v", ir)
		}
	}
}

// TestListsNeverTakenPollAfterStartup — lists that are not taken within the
// startup window do not keep the controller blind: after it, every
// instance found is polled, as without the lists.
func TestListsNeverTakenPollAfterStartup(t *testing.T) {
	tc, _, _, _ := recreateCtl(t)
	tc.cycleNow(t)
	tc.clk.Add(startupGrace(tc.cfg.Load()) + time.Second)
	if rep := tc.cycleNow(t); rep.Summary.InstancesReachable != 2 {
		t.Fatalf("after the startup window: reachable %d", rep.Summary.InstancesReachable)
	}
}
