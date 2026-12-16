package controller

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// foreignCtl: a controller with DNS discovery over a fake pod network and a
// scaling block on a fake API (manage: false: it only observes).
func foreignCtl(t *testing.T, objectUID string) (*testCtl, *fakeKube, *fakeResolver, *podNet, *syncBuf) {
	t.Helper()
	var clk func() time.Time
	kube := newFakeKube(t, func() time.Time { return clk() })
	res := &fakeResolver{}
	pn := &podNet{m: map[string]string{}}
	logs := &syncBuf{}
	cfg := `listen: "127.0.0.1:0"
upstreams: [{name: vpn-1}]
discovery: {dns: egress-headless.egress.svc.cluster.local, port: 9090}
poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}
check: {max_wait: 5s}
reload: {interval: 1h}
` + kube.scalingYAML("  mode: fixed\n  count: 2\n  manage: false\n")
	if objectUID != "" {
		cfg = "object_uid: " + objectUID + "\n" + cfg
	}
	tc := newCtlOpts(t, cfg, Options{Resolver: res, Client: pn.client(), LogOutput: logs})
	clk = tc.clk.Now
	return tc, kube, res, pn, logs
}

// TestForeignInstancesNotPolled — round 3 of 1.9.0-rc.4: an Egress deleted
// and created again under the same name. The pod egress-1 of the deleted
// object (another StatefulSet UID, terminating) is still in DNS and its
// tunnel is healthy; the new egress-0 is starting. The new controller does
// not poll the old pod: it is not among the instances, its healthy tunnel
// does not count as this object's (the verdict is "starting", not "ok" and
// later not critical), and the address is logged once. Once the old pod is
// gone and the new egress-1 has an address, it is polled.
func TestForeignInstancesNotPolled(t *testing.T) {
	tc, kube, res, pn, logs := foreignCtl(t, "uid-egress")
	yes := true
	kube.createStatefulSet(2)
	kube.updateSTS(func(s *kStatefulSet) {
		created := tc.clk.Now()
		s.Metadata.CreationTimestamp = &created
		s.Metadata.OwnerReferences = []kOwnerRef{{UID: "uid-egress", Kind: "Egress", Name: "egress", Controller: &yes}}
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
	e := &scaleEnv{kube: kube, tc: tc}
	e.waitSynced(t)

	fresh := newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": false})
	fresh.mu.Lock()
	fresh.neverHealthy = true
	fresh.mu.Unlock()
	fresh.setUpstreams(map[string]bool{"vpn-1": false})
	old := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": true})
	pn.set("10.42.0.1:9090", fresh)
	pn.set("10.42.0.2:9090", old)
	res.set([]string{"10.42.0.1", "10.42.0.2"}, nil)

	rep := tc.cycleNow(t)
	for _, ir := range rep.Instances {
		if ir.Name == "egress-1" || strings.HasPrefix(ir.Address, "10.42.0.2") {
			t.Fatalf("the old pod is an instance: %+v", ir)
		}
	}
	if rep.Verdict != VerdictUnknown || hasIssue(rep, IssueTunnelsStarting) == nil {
		t.Fatalf("verdict %s %v", rep.Verdict, issuesView(rep))
	}
	tc.clk.Add(time.Second)
	tc.cycleNow(t)
	if n := strings.Count(logs.String(), "instance address of another object"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, logs.String())
	}

	// The old pod is gone; the new egress-1 has another address.
	kube.mu.Lock()
	kube.deletePodLocked("egress-1")
	kube.mu.Unlock()
	kube.reconcile()
	kube.updatePod("egress-1", func(p *kPod) {
		p.Status.PodIP = "10.42.0.3"
		p.Metadata.OwnerReferences[0].Controller = &yes
	})
	e.waitSynced(t)
	second := newFake(t, "egress-1", "v1", map[string]bool{"vpn-1": false})
	pn.set("10.42.0.3:9090", second)
	res.set([]string{"10.42.0.1", "10.42.0.3"}, nil)
	tc.clk.Add(time.Second)
	rep = tc.cycleNow(t)
	if rep.Summary.InstancesVisible != 2 {
		t.Fatalf("visible %d: %+v", rep.Summary.InstancesVisible, rep.Instances)
	}
}

// TestForeignWithoutObjectUID — without object_uid (a controller set up by
// hand, or configured by an older operator) every instance found is polled,
// as before.
func TestForeignWithoutObjectUID(t *testing.T) {
	tc, kube, res, pn, _ := foreignCtl(t, "")
	yes := true
	kube.createStatefulSet(1)
	kube.addNode("n1", nil)
	kube.reconcile()
	kube.updatePod("egress-0", func(p *kPod) {
		p.Status.PodIP = "10.42.0.2"
		p.Metadata.OwnerReferences = []kOwnerRef{{UID: "uid-old-sts", Kind: "StatefulSet", Name: "egress", Controller: &yes}}
	})
	e := &scaleEnv{kube: kube, tc: tc}
	e.waitSynced(t)
	pn.set("10.42.0.2:9090", newFake(t, "egress-0", "v1", map[string]bool{"vpn-1": true}))
	res.set([]string{"10.42.0.2"}, nil)
	if rep := tc.cycleNow(t); rep.Summary.InstancesVisible != 1 {
		t.Fatalf("visible %d", rep.Summary.InstancesVisible)
	}
}

// TestObjectUIDReported — the controller tells whose it is: in /status
// (controller.object_uid) and on /healthz (a header); a replica of another
// object (the same name, still terminating) is not taken for a peer, one
// that does not tell (older) is, as before.
func TestObjectUIDReported(t *testing.T) {
	cfg := "object_uid: uid-a\n" + staticConfig(1, deadAddr(t))
	a := newCtl(t, cfg, nil)
	if got := a.Report().Controller.ObjectUID; got != "uid-a" {
		t.Fatalf("object_uid %q", got)
	}
	srvA := a.serve(t)
	resp, err := http.Get(srvA.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Get(HeaderObjectUID); got != "uid-a" {
		t.Fatalf("/healthz header %q", got)
	}
	alive := func(c *testCtl, url string) bool {
		t.Helper()
		ap := netip.MustParseAddrPort(strings.TrimPrefix(url, "http://"))
		return c.replicaAlive(t.Context(), ap.Addr(), int(ap.Port()))
	}
	same := newCtl(t, cfg, nil)
	other := newCtl(t, "object_uid: uid-b\n"+staticConfig(1, deadAddr(t)), nil)
	older := newCtl(t, staticConfig(1, deadAddr(t)), nil)
	if !alive(same, srvA.URL) || alive(other, srvA.URL) {
		t.Fatal("a replica of the same object is a peer, one of another is not")
	}
	if !alive(a, older.serve(t).URL) || !alive(older, srvA.URL) {
		t.Fatal("a replica that does not tell its object is a peer, as before")
	}
}

// TestOwnedByOther —the controlling owner decides; a non-controlling owner
// or no UID to compare with is not "another".
func TestOwnedByOther(t *testing.T) {
	yes := true
	m := kMeta{OwnerReferences: []kOwnerRef{{UID: "uid-old", Kind: "Egress", Controller: &yes}}}
	if !ownedByOther(m, "uid-new") || ownedByOther(m, "uid-old") || ownedByOther(m, "") {
		t.Fatal("ownedByOther")
	}
	if ownedByOther(kMeta{OwnerReferences: []kOwnerRef{{UID: "x"}}}, "uid-new") {
		t.Fatal("a non-controlling owner is not the owner")
	}
}

// noInstancesCtl: a controller whose StatefulSet was created at created and
// whose instances are not in DNS.
func noInstancesCtl(t *testing.T, created func(now time.Time) time.Time) (*testCtl, *scaleEnv) {
	t.Helper()
	tc, kube, res, _, _ := foreignCtl(t, "")
	kube.createStatefulSet(2)
	kube.updateSTS(func(s *kStatefulSet) {
		at := created(tc.clk.Now())
		s.Metadata.CreationTimestamp = &at
	})
	e := &scaleEnv{kube: kube, tc: tc}
	e.waitSynced(t)
	tc.scale.step(t.Context())
	res.set(nil, nil)
	return tc, e
}

// TestNewObjectWithoutInstancesStarting — a new object (its StatefulSet
// created when the controller started) whose instance pods are not there
// yet (a previous object of the same name still terminating): starting,
// not critical no_instances, within the window; then critical.
func TestNewObjectWithoutInstancesStarting(t *testing.T) {
	tc, e := noInstancesCtl(t, func(now time.Time) time.Time { return now })
	rep := tc.cycleNow(t)
	if rep.Verdict != VerdictUnknown || hasIssue(rep, IssueTunnelsStarting) == nil || hasIssue(rep, IssueNoInstances) != nil {
		t.Fatalf("new object: %s %v", rep.Verdict, issuesView(rep))
	}
	tc.clk.Add(tunnelsStartWindow)
	e.waitSynced(t)
	tc.scale.step(t.Context())
	rep = tc.cycleNow(t)
	if rep.Verdict != VerdictCritical || hasIssue(rep, IssueNoInstances) == nil {
		t.Fatalf("after the window: %s %v", rep.Verdict, issuesView(rep))
	}
}

// TestOldStatefulSetNoInstancesCritical — a controller restarted in an
// egress whose StatefulSet is old and whose instances are all gone: not
// "starting" (tunnels_starting); unknown discovery_pending while the
// controller has found nothing since its start, within its startup window
// (#82: its DNS may not be ready yet), then critical.
func TestOldStatefulSetNoInstancesCritical(t *testing.T) {
	tc, e := noInstancesCtl(t, func(now time.Time) time.Time { return now.Add(-24 * time.Hour) })
	rep := tc.cycleNow(t)
	if rep.Verdict != VerdictUnknown || hasIssue(rep, IssueDiscoveryPending) == nil || hasIssue(rep, IssueTunnelsStarting) != nil {
		t.Fatalf("%s %v", rep.Verdict, issuesView(rep))
	}
	tc.clk.Add(startupGrace(tc.cfg.Load()) + time.Second)
	e.waitSynced(t)
	tc.scale.step(t.Context())
	if rep := tc.cycleNow(t); rep.Verdict != VerdictCritical || hasIssue(rep, IssueNoInstances) == nil {
		t.Fatalf("%s %v", rep.Verdict, issuesView(rep))
	}
}
