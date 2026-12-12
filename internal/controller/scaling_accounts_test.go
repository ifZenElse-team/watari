package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"

	"github.com/ifZenElse-team/watari/internal/peerstest"
)

// Cleanup of connections when scaling down: real egress instances on fake
// tunnels, a fake bannin agent, a fake Kubernetes API. The slots of an
// instance removed by scaling down are deleted right after its pod is gone
// (without orphan_after), even with a fresh handshake; a new instance after
// scaling up is not taken for an extra one and gets a slot.
func TestScalingAccountsCleanup(t *testing.T) {
	agent := peerstest.New(t)
	agent.SetServer(func(s *client.ServerInfo) { s.Endpoint = "127.0.0.1" })
	probe := probePort(t)
	pin := agent.ServerInfo().PublicKey
	c0 := startCopy(t, "egress-0", probe, copyOpts{pin: pin, stateDir: t.TempDir()})
	c1 := startCopy(t, "egress-1", probe, copyOpts{pin: pin, stateDir: t.TempDir()})

	var clk func() time.Time
	kube := newFakeKube(t, func() time.Time { return clk() })
	cfgText := func(count int, addrs ...string) string {
		return realTimePoll(scaleCtlConfig(kube, fmt.Sprintf("  mode: fixed\n  count: %d\n  manage: true\n", count), addrs...) + fmt.Sprintf(`accounts:
  cluster: cluster-a
  instance_prefix: egress
  tls: {cert_file: %q, key_file: %q, ca_file: %q}
  servers:
    - {upstream: vpn-1, agent: %q}
`, agent.CertFile, agent.KeyFile, agent.CAFile, agent.URL()))
	}
	log := &syncBuf{}
	tc := newCtlOpts(t, cfgText(2, c0.admin(), c1.admin()), Options{LogOutput: log}).realTime()
	clk = tc.clk.Now
	kube.createStatefulSet(2)
	for _, n := range []string{"n1", "n2", "n3"} {
		kube.addNode(n, nil)
	}
	kube.reconcile()
	e := &scaleEnv{kube: kube, tc: tc}
	setConfig := func(text string) {
		t.Helper()
		writeConfig(t, tc.path, text)
		tc.reloadOnce()
		if r := tc.Report(); r.Controller.ConfigError != "" {
			t.Fatal(r.Controller.ConfigError)
		}
	}
	active := func(c *copyApp) {
		t.Helper()
		waitUntil(t, c.name+": tunnel on the managed key", func() bool {
			k := c.tunnelKey()
			return k != "" && k == c.managed().PublicKey("vpn-1")
		})
	}

	tc.round(t)
	active(c0)
	active(c1)
	if len(agent.Places()) != 2 {
		t.Fatalf("slots: %v", agent.Places())
	}

	// Scaling down 2 → 1: the egress-1 pod still exists: the slot is not touched.
	setConfig(cfgText(1, c0.admin(), c1.admin()))
	e.step(t)
	if got := kube.scalePuts(); !slices.Equal(got, []int{1}) {
		t.Fatalf("PUT scale: %v; plan %+v", got, tc.Report().Scaling.Plan)
	}
	tc.round(t)
	if _, ok := agent.Places()["cluster-a/egress-1"]; !ok {
		t.Fatal("slot deleted while the pod is still running")
	}

	// The pod is gone (the StatefulSet deleted it): the instance stopped
	// gracefully: the slot is removed at once, and a fresh handshake does not
	// prevent it (there is certainly no live process with this key: by the
	// API data there is no pod).
	kube.reconcile()
	c1.stop()
	setConfig(cfgText(1, c0.admin()))
	e.step(t) // bookkeeping: the instance stopped gracefully (recent planned changes)
	hs := tc.clk.Now().Add(-30 * time.Second)
	agent.SetHandshake("cluster-a/egress-1", &hs)
	r := tc.round(t)
	if _, ok := agent.Places()["cluster-a/egress-1"]; ok {
		t.Fatalf("the slot of a gracefully stopped instance was not removed at once: %+v", findUpstream(r, "vpn-1").Agent.OrphanSlots)
	}
	if agent.Calls("DELETE") != 1 {
		t.Fatalf("DELETE: %d", agent.Calls("DELETE"))
	}
	// The log line of the removal (accounts.go) carries the slot and the
	// result of the DELETE.
	if !slices.ContainsFunc(strings.Split(log.String(), "\n"), func(l string) bool {
		return strings.Contains(l, "cluster-a/egress-1") && strings.Contains(l, `"result"`)
	}) {
		t.Error("no log record of the slot removal")
	}
	if hasIssue(r, IssueAccountOrphan) != nil || hasIssue(r, IssueInstanceGone) != nil || findInstance(r, "egress-1") != nil {
		t.Fatalf("after a graceful stop: neither \"gone\" nor \"extra slot\": %+v", r.Issues)
	}
	e.step(t)
	r = tc.Report()
	var stopped, removed bool
	for _, ev := range r.Planned.Recent {
		stopped = stopped || ev.Kind == EventInstanceStopped && ev.Instance == "egress-1"
		removed = removed || ev.Kind == EventSlotsRemoved && ev.Instance == "egress-1" && slices.Equal(ev.Upstreams, []string{"vpn-1"})
	}
	if !stopped || !removed {
		t.Fatalf("recent planned changes: %+v", r.Planned.Recent)
	}

	// Scaling up 1 → 2: the new instance gets a slot and is not considered extra.
	setConfig(cfgText(2, c0.admin()))
	tc.clk.Add(2*time.Minute + time.Second)
	e.step(t)
	if got := kube.scalePuts(); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("PUT scale: %v", got)
	}
	kube.reconcile()
	c1b := startCopy(t, "egress-1", probe, copyOpts{pin: pin, stateDir: t.TempDir()})
	setConfig(cfgText(2, c0.admin(), c1b.admin()))
	e.waitSynced(t)
	tc.round(t)
	active(c1b)
	r = tc.round(t)
	if n := len(findUpstream(r, "vpn-1").Agent.OrphanSlots); n != 0 {
		t.Fatalf("extra slots after scaling up: %+v", findUpstream(r, "vpn-1").Agent.OrphanSlots)
	}
	if p := agent.Places()["cluster-a/egress-1"]; p.PublicKey != c1b.tunnelKey() {
		t.Fatalf("egress-1 slot: %+v", p)
	}
	if tc.scale.plannedGone("egress-1") {
		t.Error("the instance is back in the desired set but considered stopped")
	}
}

// A planned stop is decided by the desired set max(spec.replicas, desired),
// not by who scaled down: a manual scale-down below the desired number is not
// planned (the slot is protected), a scale-down to the desired number (manual
// too) is planned.
func TestScalingPlannedGoneByDesiredSet(t *testing.T) {
	e := newScaleEnv(t, 2, "  mode: fixed\n  count: 2\n", []string{"n1", "n2"})
	e.kube.reconcile()
	e.step(t)
	e.kube.updateSTS(func(s *kStatefulSet) { n := int32(1); s.Spec.Replicas = &n })
	e.kube.reconcile()
	e.step(t)
	if e.tc.scale.plannedGone("egress-1") {
		t.Fatal("a manual scale-down below the desired number (count 2) taken for a planned one")
	}
	e.reload(t, "  mode: fixed\n  count: 1\n")
	e.step(t)
	if !e.tc.scale.plannedGone("egress-1") {
		t.Fatal("instance outside the desired set, no pod: must be true")
	}
	if e.tc.scale.plannedGone("egress-0") {
		t.Fatal("egress-0 is within replicas")
	}
}
