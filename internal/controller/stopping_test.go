package controller

import (
	"strings"
	"testing"
	"time"
)

// #72: a failed poll of an instance that is stopping (its pod terminating,
// replaced by a rollout, or gone) is expected: it is logged at info level
// with why. An instance whose pod runs is expected to answer: a warning.
func TestPollFailedOfStoppingInstanceIsInfo(t *testing.T) {
	logs := &syncBuf{}
	e := newScaleEnv(t, 3, listsFixed, []string{"n1", "n2", "n3"}, func(o *Options) { o.LogOutput = logs })
	e.kube.reconcile()
	// The fake instances all listen on 127.0.0.1: only egress-2's pod has
	// that address.
	e.kube.updatePod("egress-2", func(p *kPod) { p.Status.PodIP = "127.0.0.1" })
	e.step(t)
	addr := e.inst[2].addr()

	// Its pod runs: a warning.
	e.inst[2].setFail(true)
	e.step(t)
	lines := pollFailed(t, logs, addr)
	if len(lines) != 1 || lines[0]["level"] != "WARN" || lines[0]["stopping"] != nil || lines[0]["instance"] != "egress-2" {
		t.Fatalf("a running instance that does not answer: %v", lines)
	}

	// It answers again; then its pod is terminating and it stops
	// answering: info, with why.
	e.inst[2].setFail(false)
	e.step(t)
	now := e.tc.clk.Now()
	e.kube.updatePod("egress-2", func(p *kPod) { p.Metadata.DeletionTimestamp = &now })
	e.inst[2].setFail(true)
	e.step(t)
	lines = pollFailed(t, logs, addr)
	if len(lines) != 2 || lines[1]["level"] != "INFO" || lines[1]["stopping"] != "its pod is terminating" {
		t.Fatalf("a terminating instance that does not answer: %v", lines)
	}
}

func pollFailed(t *testing.T, logs *syncBuf, addr string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range logLines(t, logs, "instance poll failed") {
		if l["address"] == addr {
			out = append(out, l)
		}
	}
	return out
}

// stoppingView.why, by its inputs.
func TestStoppingWhy(t *testing.T) {
	v := stoppingView{known: true, ips: map[string]string{"10.0.0.1": "", "10.0.0.2": "its pod is terminating", "fd00::2": "it is being replaced by the rollout of v2"}}
	for addr, want := range map[string]string{
		"10.0.0.1:8080":  "",
		"10.0.0.2:8080":  "its pod is terminating",
		"[fd00::2]:8080": "it is being replaced by the rollout of v2",
		"10.0.0.3:8080":  "no pod has its address any more",
	} {
		if got := v.why(addr); got != want {
			t.Errorf("%s: %q, want %q", addr, got, want)
		}
	}
	if got := (stoppingView{}).why("10.0.0.3:8080"); got != "" {
		t.Errorf("pod list not known: %q", got)
	}
}

// The scaler's view: terminating pods, the pod a rollout evicts now, and
// nothing from a stale pod list.
func TestStoppingFromPods(t *testing.T) {
	e := newScaleEnv(t, 3, listsFixed, []string{"n1", "n2", "n3"})
	e.kube.reconcile()
	now := e.tc.clk.Now()
	e.kube.updatePod("egress-0", func(p *kPod) { p.Status.PodIP = "10.0.0.10" })
	e.kube.updatePod("egress-1", func(p *kPod) {
		p.Status.PodIP, p.Metadata.DeletionTimestamp = "10.0.0.11", &now
	})
	e.step(t)
	s := e.tc.scale
	s.mu.Lock()
	s.plan.RO = rolloutPlan{Mode: "controller", Phase: RolloutPromoting, Version: "v2", Evict: "egress-0"}
	s.mu.Unlock()
	v := s.stopping(e.tc.cfg.Load(), e.tc.clk.Now())
	if got := v.why("10.0.0.10:8080"); got != "it is being replaced by the rollout of v2" {
		t.Errorf("the pod being evicted: %q", got)
	}
	if got := v.why("10.0.0.11:8080"); !strings.HasPrefix(got, "its pod is terminating, replaced by the rollout of v2") {
		t.Errorf("the terminating pod: %q", got)
	}
	e.tc.clk.Add(time.Hour) // the pod list is stale: nothing is known
	if v := s.stopping(e.tc.cfg.Load(), e.tc.clk.Now()); v.known {
		t.Error("a stale pod list")
	}
}
