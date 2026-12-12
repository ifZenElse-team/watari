package webui

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// States for the templates and for checking by eye — derived from a real
// example (testdata/status-ok.json, anonymized). Builders write English
// texts, as the controller does in English; the Russian report of a scenario
// is the same report with its texts translated (ruReport, testdata/*.ru.json).

func tp(t time.Time) *time.Time { return &t }
func fp(v float64) *float64     { return &v }

func scenario(t testing.TB, name string) controller.Report {
	rep := loadReport(t, "status-ok.json")
	if name != "empty" {
		withControllerReplicas(&rep)
	}
	switch name {
	case "ok":
		withScaling(&rep)
	case "scaling-dry":
		scalingDry(&rep)
	case "scaling-pernode":
		scalingPerNode(&rep)
	case "scaling-rollout":
		scalingRollout(&rep)
	case "planned-down", "planned-up", "capacity", "maint-fixed", "maint-wait", "config-wait", "planned-pernode":
		plannedScenario(&rep, name)
	case "follower":
		followerView(&rep, true)
	case "follower-unknown":
		followerView(&rep, false)
	case "degraded":
		makeDegraded(&rep)
	case "critical":
		makeCritical(&rep)
	case "unknown":
		rep.Verdict, rep.Reason = controller.VerdictUnknown, "poll cycle has not completed for 47s (threshold poll.unknown_after 15s)"
		rep.Issues = []controller.Issue{{Severity: "unknown", Kind: controller.IssuePollStalled, Instances: []string{}, Upstreams: []string{},
			Text: "poll cycle has not completed for 47s (threshold poll.unknown_after 15s)"}}
	case "empty":
		rep = controller.Report{Verdict: controller.VerdictUnknown, Reason: "no poll cycle has completed yet", SchemaVersion: 3}
	default:
		if f, ok := strings.CutPrefix(name, "fleet-"); ok {
			rep, _ = loadFleet(t, f, i18n.EN)
		}
	}
	return rep
}

// fleetScenarios are reports of the real controller (fake Kubernetes API):
// daemonset mode, mode switch, rollout (testdata/fleet, written by
// TestDumpFleetScenarios in internal/controller).
var fleetScenarios = []string{"switch-to-daemonset", "switch-blocked", "daemonset-maintenance", "per-node-deprecated",
	"rollout-verify", "rollout-waiting", "rollout-promoting", "rollout-stopped"}

// loadFleet is a report from testdata/fleet in language l with its times
// shifted to "now": <name>.<l>.json, else <name>.json (the English dump),
// else <name>.ru.json. native reports whether the file is in language l
// (until the controller dumps English reports, the fixtures are Russian).
func loadFleet(t testing.TB, name string, l i18n.Lang) (controller.Report, bool) {
	t.Helper()
	var raw []byte
	var err error
	native := false
	for _, c := range []struct {
		file string
		lang i18n.Lang
	}{{name + "." + string(l) + ".json", l}, {name + ".json", i18n.EN}, {name + ".ru.json", i18n.RU}} {
		if raw, err = os.ReadFile("testdata/fleet/" + c.file); err == nil {
			native = c.lang == l
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	var probe struct {
		GeneratedAt time.Time `json:"generated_at"`
	}
	_ = json.Unmarshal(raw, &probe)
	delta := time.Since(probe.GeneratedAt)
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		t.Fatal(err)
	}
	tree = shiftTimes(tree, delta)
	raw, _ = json.Marshal(tree)
	var rep controller.Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	return rep, native
}

func shiftTimes(v any, d time.Duration) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = shiftTimes(e, d)
		}
	case []any:
		for i, e := range x {
			x[i] = shiftTimes(e, d)
		}
	case string:
		if len(x) >= 20 && strings.HasPrefix(x, "20") {
			if tm, err := time.Parse(time.RFC3339Nano, x); err == nil {
				return tm.Add(d).UTC().Format(time.RFC3339Nano)
			}
		}
	}
	return v
}

func makeDegraded(rep *controller.Report) {
	rep.Verdict, rep.Reason = controller.VerdictDegraded, "egress-2 not answering for 40s"
	now := rep.GeneratedAt
	for i := range rep.Instances {
		in := &rep.Instances[i]
		if in.Name != "egress-2" {
			continue
		}
		in.State, in.StatusText, in.Reachable, in.Ready = controller.InstanceUnreachable, "not answering for 40s", false, false
		in.PollError, in.PollErrorAt = "no answer within poll.timeout", tp(now.Add(-2*time.Second))
		in.DataAgeSeconds, in.DataAgeText = fp(40), "40s"
	}
	for i := range rep.Tunnels {
		if rep.Tunnels[i].Instance == "egress-2" {
			rep.Tunnels[i].Stale = true
		}
	}
	for _, up := range []string{"vpn-1", "vpn-2", "vpn-3"} {
		c := rep.Matrix["egress-2"][up]
		c.Stale = true
		rep.Matrix["egress-2"][up] = c
	}
	for i := range rep.Upstreams {
		u := &rep.Upstreams[i]
		if u.Name == "vpn-3" {
			u.Exit.Country, u.Exit.Countries = "DE", []string{"DE"}
			u.Discrepancies = []controller.Issue{{Severity: "note", Kind: controller.DiscCountryMismatch, Instances: []string{}, Upstreams: []string{"vpn-3"},
				Text: "vpn-3: actual exit country DE, expected FR"}}
		}
		if u.Name == "vpn-2" && u.Agent != nil {
			u.Agent.OrphanSlots = []controller.AgentSlot{{Slot: "demo/egress-3", Reason: "instance egress-3 is gone", Since: tp(now.Add(-10 * time.Minute)), DeleteAt: tp(now.Add(20 * time.Minute))}}
		}
	}
	rep.Summary.InstancesReachable, rep.Summary.InstancesReady = 2, 2
	rep.Summary.Discrepancies = 1
	rep.Issues = []controller.Issue{
		{Severity: "degraded", Kind: controller.IssueInstanceUnreachable, Instances: []string{"egress-2"}, Upstreams: []string{}, Text: "egress-2 not answering for 40s: no answer within poll.timeout"},
		{Severity: "note", Kind: controller.DiscCountryMismatch, Instances: []string{}, Upstreams: []string{"vpn-3"}, Text: "vpn-3: actual exit country DE, expected FR"},
		{Severity: "note", Kind: controller.IssueAccountOrphan, Instances: []string{}, Upstreams: []string{"vpn-2"}, Text: "vpn-2: slot demo/egress-3 is unused, will be deleted in 20m"},
	}
	rep.Problems = []string{rep.Issues[0].Text}
	rep.Notes = []string{rep.Issues[1].Text, rep.Issues[2].Text}
}

func makeCritical(rep *controller.Report) {
	rep.Verdict, rep.Reason = controller.VerdictCritical, "no healthy tunnel on any instance"
	now := rep.GeneratedAt
	for i := range rep.Tunnels {
		t := &rep.Tunnels[i]
		t.State, t.Healthy, t.StatusText = "unhealthy", false, "unhealthy: probe failed 3 times in a row"
		t.LatencyMs = nil
		t.LastError, t.LastErrorKind, t.LastErrorAt = "probe https://www.google.com/generate_204: dial tcp: i/o timeout", "probe", tp(now.Add(-4*time.Second))
		if t.Account != nil && t.Upstream == "vpn-2" {
			t.Account.State, t.Account.StatusText = controller.AccountRejected, "the instance rejected the parameters: the server key does not match the pinned one"
			t.Account.LastError, t.Account.LastErrorAt = "the server key does not match the pinned one", tp(now.Add(-time.Minute))
		}
	}
	for in, cells := range rep.Matrix {
		for up, c := range cells {
			c.State, c.Healthy, c.LatencyMs = "unhealthy", false, nil
			rep.Matrix[in][up] = c
		}
	}
	for i := range rep.Instances {
		in := &rep.Instances[i]
		in.State, in.Ready, in.StatusText, in.TunnelsHealthy = controller.InstanceNotReady, false, "not ready: no healthy tunnels", 0
	}
	for i := range rep.Upstreams {
		u := &rep.Upstreams[i]
		u.State, u.StatusText, u.HealthyInstances = controller.UpstreamDown, "healthy on no instance (0 of 3)", 0
		u.UnhealthyOn, u.HealthyOn = u.HealthyOn, []string{}
		u.LatencyMinMs, u.LatencyAvgMs, u.LatencyMaxMs = nil, nil, nil
		u.LastError, u.LastErrorInstance, u.LastErrorAt = "probe https://www.google.com/generate_204: dial tcp: i/o timeout", "egress-0", tp(now.Add(-4*time.Second))
		if u.Name == "vpn-3" && u.Agent != nil {
			u.Agent.Reachable, u.Agent.LastError, u.Agent.LastErrorAt = false, "dial tcp 192.0.2.30:7443: connect: connection refused", tp(now.Add(-20*time.Second))
			u.Agent.UnreachableSince, u.Agent.Attempts, u.Agent.NextTryAt = tp(now.Add(-8*time.Minute)), 4, tp(now.Add(3*time.Minute+40*time.Second))
		}
	}
	s := &rep.Summary
	s.InstancesReady, s.TunnelsHealthy, s.TunnelsUnhealthy, s.UpstreamsHealthy, s.UpstreamsDown = 0, 0, 9, 0, 3
	rep.Alert.Active, rep.Alert.ActiveSince, rep.Alert.CriticalSince = true, tp(now.Add(-2*time.Minute)), tp(now.Add(-3*time.Minute))
	rep.Alert.LastSentAt, rep.Alert.LastSentKind = tp(now.Add(-2*time.Minute)), "alarm"
	rep.Alert.LastPath = &controller.AlertPath{Kind: "direct_dns", Address: "149.154.167.220:443"}
	rep.Issues = []controller.Issue{
		{Severity: "critical", Kind: controller.IssueNoHealthyTunnels, Instances: []string{}, Upstreams: []string{}, Text: rep.Reason},
		{Severity: "degraded", Kind: controller.IssueInstanceNotReady, Instances: []string{"egress-0"}, Upstreams: []string{}, Text: "egress-0 not ready: no healthy tunnels"},
		{Severity: "degraded", Kind: controller.IssueUpstreamDown, Instances: []string{}, Upstreams: []string{"vpn-1"}, Text: "vpn-1 unhealthy on all instances"},
		{Severity: "degraded", Kind: controller.IssueAccountRejected, Instances: []string{"egress-1"}, Upstreams: []string{"vpn-2"}, Text: "egress-1/vpn-2: the instance rejected the parameters"},
		{Severity: "note", Kind: controller.IssueAgentUnreachable, Instances: []string{}, Upstreams: []string{"vpn-3"}, Text: "agent vpn-3 not answering"},
	}
}

// TestDevServer is not a test but a stand for checking by eye: the UI over
// an example at the address WATARI_WEBUI_DEV (password testPassword). The
// state is WATARI_WEBUI_SCENARIO (ok, degraded, critical, unknown, empty,
// scaling-dry, scaling-pernode, scaling-rollout, follower, follower-unknown,
// planned-down, planned-up, capacity, maint-fixed, maint-wait, config-wait,
// planned-pernode, fleet-<name> (see fleetScenarios), cycle — round robin
// every 20 s); latencies change every 5 s, as with polling. The report is
// served in the page language: English, or Russian (?lang=ru, the switch in
// the header).
//
//	WATARI_WEBUI_DEV=127.0.0.1:8099 go test -run TestDevServer -timeout 0 ./internal/webui/
func TestDevServer(t *testing.T) {
	addr := os.Getenv("WATARI_WEBUI_DEV")
	if addr == "" {
		t.Skip("stand: set WATARI_WEBUI_DEV=address")
	}
	sc := os.Getenv("WATARI_WEBUI_SCENARIO")
	if sc == "" {
		sc = "ok"
	}
	cfg := testConfig()
	cfg.UI.Listen = addr
	cur := sc
	if sc == "cycle" {
		cur = "ok"
	}
	src := newScenarioSource(t, cur, cfg)
	s := New(src, Options{Hostname: "egress-controller-7d9f-x2k4q"})
	s.Start()
	t.Logf("UI: http://%s/ (password %q), state %s", s.Addr(), testPassword, sc)
	cycle := []string{"ok", "degraded", "critical", "ok", "unknown"}
	n := 0
	for i := 0; ; i++ {
		time.Sleep(5 * time.Second)
		if sc == "cycle" && i%4 == 3 {
			n++
			cur = cycle[n%len(cycle)]
		}
		next := newScenarioSource(t, cur, cfg)
		jitter := func(r *controller.Report) {
			r.GeneratedAt = time.Now().UTC()
			r.LastPollAt = tp(r.GeneratedAt.Add(-time.Second))
			for i := range r.Tunnels {
				if r.Tunnels[i].LatencyMs != nil {
					v := *r.Tunnels[i].LatencyMs + rand.Float64()*30 - 10 //nolint:gosec // stand
					r.Tunnels[i].LatencyMs = &v
					in, up := r.Tunnels[i].Instance, r.Tunnels[i].Upstream
					c := r.Matrix[in][up]
					c.LatencyMs = &v
					r.Matrix[in][up] = c
				}
			}
		}
		src.replace(next, jitter)
	}
}
