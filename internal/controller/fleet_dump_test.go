package controller

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Reports of the real controller (fake Kubernetes API, fake instances) for
// the web UI test bench and screenshots: internal/webui/testdata/fleet/.
// Every scenario is written in both languages at the same moment: English
// to <name>.json, Russian to <name>.ru.json.
//
//	EGRESS_DUMP_FLEET=1 go test -run TestDumpFleetScenarios ./internal/controller/
func TestDumpFleetScenarios(t *testing.T) {
	if os.Getenv("EGRESS_DUMP_FLEET") == "" {
		t.Skip("EGRESS_DUMP_FLEET=1 writes the reports for the web UI test bench")
	}
	dir := "../webui/testdata/fleet"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var e *fleetEnv
	// save writes the current report of e (the Report argument is the one
	// the scenario waited for; both languages are taken right after it).
	save := func(name string, _ Report) {
		t.Helper()
		for _, f := range []struct {
			lang i18n.Lang
			file string
		}{{i18n.EN, name + ".json"}, {i18n.RU, name + ".ru.json"}} {
			r := e.tc.ReportIn(f.lang)
			b, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f.file), b, 0o644); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s: %s · %s · rollout %s", f.file, r.Verdict, r.Reason, r.Rollout.Phase)
		}
	}
	nodes := []string{"node-a", "node-b", "node-c"}
	names := []string{"egress-0", "egress-1", "egress-2", "node-a", "node-b", "node-c"}

	// Switch fixed -> daemonset: the DaemonSet instances come up alongside.
	e = newFleetEnv(t, 3, fixed3, nodes, names)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	e.reload(dsMode)
	e.run(80, 20*time.Second, nil, func(r Report) bool { return r.Scaling.Switch.InProgress && e.kube.replicas() == 2 })
	save("switch-to-daemonset", e.step())

	// daemonset has settled; node-c is under maintenance (cordon): the instance keeps running.
	e.run(80, 20*time.Second, nil, func(r Report) bool {
		return !r.Scaling.Switch.InProgress && e.kube.replicas() == 0 && len(healthyCopies(r)) == 3
	})
	e.tc.clk.Add(16 * time.Minute)
	e.kube.updateNode("node-c", func(n *kNode) { n.Spec.Unschedulable = true })
	save("daemonset-maintenance", e.step())
	e.kube.updateNode("node-c", func(n *kNode) { n.Spec.Unschedulable = false })

	// A rollout in daemonset: the canary is healthy and awaits promotion.
	e.kube.readyNow = true
	e.setVersion("v1.5.0", fixAntiAffinity)
	e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutVerify })
	save("rollout-verify", e.step())
	e.run(40, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutWaiting })
	e.tc.clk.Add(7 * time.Minute)
	save("rollout-waiting", e.step())
	e.reload(dsMode + "rollout: {promote: v1.5.0}\n")
	save("rollout-promoting", e.run(40, 10*time.Second, nil, func(r Report) bool { return r.Rollout.Updated == 2 && r.Rollout.Total == 3 }))
	e.run(60, 20*time.Second, nil, func(r Report) bool { return r.Rollout.Phase == RolloutDone })

	// The next rollout fails on the canary.
	e.breakNext["node-c"] = true
	e.setVersion("v1.5.1", fixAntiAffinity)
	e.run(60, time.Minute, nil, func(r Report) bool { return r.Rollout.Phase == RolloutStopped })
	save("rollout-stopped", e.step())

	// As in production before the transition: per-node, anti-affinity
	// without DoesNotExist: the switch to daemonset does not start.
	e = newFleetEnv(t, 3, "  mode: per-node\n  manage: true\n", nodes, names)
	e.setVersion("v1.4.0", stripAntiAffinityFix)
	e.run(10, 10*time.Second, nil, func(r Report) bool { return len(healthyCopies(r)) == 3 })
	save("per-node-deprecated", e.step())
	e.reload(dsMode)
	save("switch-blocked", e.step())
}
