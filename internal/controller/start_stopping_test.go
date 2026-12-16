package controller

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// #82, second step: a controller started while a DaemonSet rollout stops
// an instance (its pod terminating, not answering) never had an answer from
// it, so it knew the instance only by its address: the lists give a
// DaemonSet pod its name (the node) only while it is not terminating, the
// problem "<address> is not answering" matched no planned transition, and
// the new controller went degraded on a planned rollout. An established
// controller knows the name from the instance's earlier answers and
// suppresses it.
func TestStartDuringRolloutStoppingInstance(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3", "n4"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3", "n4"}) })
	e.kube.mu.Lock()
	e.kube.graceful = true
	e.kube.mu.Unlock()
	e.setVersion("v2", fixAntiAffinity)
	var pod string
	for i := 0; pod == ""; i++ {
		if i == 100 {
			t.Fatal("no eviction")
		}
		before := len(e.kube.evictLog())
		gapCheck(t, e.step(), "step")
		if ev := e.kube.evictLog(); len(ev) > before {
			pod = ev[len(ev)-1]
		}
		e.tc.clk.Add(10 * time.Second)
	}
	// The fake instances all listen on 127.0.0.1: only the terminating pod
	// has that address, so it is the only one whose name the lists give.
	terminating := false
	e.kube.updatePod(pod, func(p *kPod) {
		p.Status.PodIP, terminating = "127.0.0.1", p.Metadata.DeletionTimestamp != nil
	})
	if !terminating {
		t.Fatalf("%s is not terminating", pod)
	}
	n := e.cloneController()
	n.tc.clk.Add(time.Minute) // the instances have been up for a while
	n.tc.started = n.tc.clk.Now()
	n.syncInstances()
	n.waitAll()
	for i := range 4 {
		n.tc.cycle(t.Context())
		r := n.tc.Report()
		if r.Verdict == VerdictDegraded || r.Verdict == VerdictCritical {
			t.Fatalf("cycle %d before the first evaluation: verdict %s (%s); issues %v", i, r.Verdict, r.Reason, issueList(r))
		}
		n.tc.clk.Add(time.Second)
	}
	for i := range 4 {
		n.tc.scale.step(t.Context())
		n.tc.cycle(t.Context())
		r := n.tc.Report()
		if r.Verdict != VerdictOK || findInstance(r, "n4") == nil && findInstance(r, "n3") == nil {
			t.Fatalf("cycle %d after the evaluation: verdict %s (%s); issues %v", i, r.Verdict, r.Reason, issueList(r))
		}
		n.tc.clk.Add(time.Second)
	}
}

// The same start outside any planned change: an instance whose pod runs and
// that does not answer is degraded, under its name, as before.
func TestStartWithUnansweringInstanceOutsideRollout(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode+"rollout: {promote: auto, soak: 1m, pause: 20s}\n", []string{"n1", "n2", "n3", "n4"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2", "n3", "n4"}) })
	pod := ""
	e.kube.mu.Lock()
	for name, p := range e.kube.pods {
		if podNodeIntent(p) == "n2" {
			pod = name
		}
	}
	e.kube.mu.Unlock()
	e.kube.updatePod(pod, func(p *kPod) { p.Status.PodIP = "127.0.0.1" })
	n := e.cloneController()
	n.down = map[string]bool{"n2": true}
	n.tc.clk.Add(time.Minute) // the instances have been up for a while
	n.tc.started = n.tc.clk.Now()
	n.syncInstances()
	n.waitAll()
	var r Report
	for range 4 {
		n.tc.scale.step(t.Context())
		n.tc.cycle(t.Context())
		r = n.tc.Report()
		n.tc.clk.Add(time.Second)
	}
	if r.Verdict != VerdictDegraded || !strings.Contains(r.Reason, "n2 is not answering") {
		t.Fatalf("verdict %s (%s); issues %v", r.Verdict, r.Reason, issueList(r))
	}
}

// ipNames: a terminating pod keeps its name; a running pod with the same
// address wins.
func TestIPNamesTerminatingPod(t *testing.T) {
	e := newFleetEnv(t, 0, dsMode, []string{"n1", "n2"}, fleetNames)
	e.kube.readyNow = true
	e.run(20, 10*time.Second, nil, func(r Report) bool { return slices.Equal(healthyCopies(r), []string{"n1", "n2"}) })
	now := e.tc.clk.Now()
	byNode := map[string]string{}
	e.kube.mu.Lock()
	for name, p := range e.kube.pods {
		byNode[podNodeIntent(p)] = name
	}
	e.kube.mu.Unlock()
	e.kube.updatePod(byNode["n1"], func(p *kPod) { p.Status.PodIP, p.Metadata.DeletionTimestamp = "192.0.2.1", &now })
	e.kube.updatePod(byNode["n2"], func(p *kPod) { p.Status.PodIP = "192.0.2.2" })
	e.waitAll()
	got := e.tc.scale.ipNames(e.tc.cfg.Load())
	if got["192.0.2.1"] != "n1" || got["192.0.2.2"] != "n2" {
		t.Fatalf("terminating: %v", got)
	}
	// The running pod n2 and the terminating pod n1 with one address (reused).
	e.kube.updatePod(byNode["n1"], func(p *kPod) { p.Status.PodIP = "192.0.2.2" })
	e.waitAll()
	if got := e.tc.scale.ipNames(e.tc.cfg.Load()); got["192.0.2.2"] != "n2" {
		t.Fatalf("a running pod with the same address: %v", got)
	}
}
