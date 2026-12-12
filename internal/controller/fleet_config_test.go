package controller

import (
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

func TestFleetConfigValidation(t *testing.T) {
	base := "listen: \":9090\"\nupstreams: [{name: vpn-1}]\ndiscovery: {static: [\"127.0.0.1:1\"]}\n"
	cases := []struct {
		text, want string
	}{
		{"scaling: {mode: daemonset, count: 3}\n", "count: only for fixed mode"},
		{"scaling: {mode: daemonset, max: 4}\n", "max: not set in daemonset mode"},
		{"scaling: {mode: daemonset, daemonset: watari}\n", "daemonset: \"watari\""},
		{"scaling: {mode: daemonset, switch_grace: 10s}\n", "switch_grace"},
		{"scaling: {mode: banana}\n", "allowed are fixed and daemonset"},
		{"rollout: {promote: auto}\n", "rollout:"}, // rollout_config.go: a scaling block is required
		{"scaling: {mode: fixed, count: 3}\nrollout: {promote: \"v1 v2\"}\n", "rollout.promote"},
		{"scaling: {mode: fixed, count: 3}\nrollout: {soak: 1s}\n", "rollout.soak"},
		{"scaling: {mode: fixed, count: 3}\nrollout: {min_available: -1}\n", "rollout.min_available"},
		{"scaling: {mode: fixed, count: 3}\nrollout: {canary: Egress_2}\n", "rollout.canary"},
	}
	for _, c := range cases {
		_, err := ParseConfig([]byte(base + c.text))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: error %v, want %q", c.text, err, c.want)
		}
	}
	cfg, err := ParseConfig([]byte(base + "scaling: {mode: daemonset, manage: true, node_selector: {node-role: edge}}\nrollout: {promote: v1.5.0}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Scaling.DaemonSet != "watari-node" || cfg.Scaling.SwitchGrace.D().Minutes() != 20 || cfg.rollout().Soak.D().Minutes() != 2 {
		t.Fatalf("defaults: %+v %+v", cfg.Scaling, cfg.rollout())
	}
	lines, warns := ScalingCheckLinesIn(cfg, i18n.EN)
	if len(lines) != 2 || !strings.Contains(lines[0], "DaemonSet watari-node") || !strings.Contains(lines[1], "v1.5.0") || len(warns) != 0 {
		t.Fatalf("-check: %v %v", lines, warns)
	}
	// per-node was removed in 1.9.0: the configuration (also the former
	// production one) is refused with a message naming daemonset and the
	// changelog, in both languages, by the strict and the tolerant parser.
	for _, text := range []string{"scaling: {mode: per-node}\n",
		"scaling: {mode: per-node, manage: true, statefulset: egress, change_interval: 2m, node_grace: 2m}\n"} {
		_, err := ParseConfig([]byte(base + text))
		want := "scaling.mode: per-node was removed in 1.9.0: set scaling.mode: daemonset (one instance on every eligible node, " +
			"a real DaemonSet run by the controller); how to move: CHANGELOG.md, 1.9.0, \"Removed\""
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%q: %v", text, err)
		}
		if ru := i18n.Text(i18n.RU, err); !strings.Contains(ru, i18n.T(i18n.RU, "scaling.config.per_node_removed")) {
			t.Fatalf("ru: %s", ru)
		}
		if _, _, err := ParseConfigTolerant([]byte(base + text)); err == nil || !strings.Contains(err.Error(), "per-node was removed") {
			t.Fatalf("tolerant %q: %v", text, err)
		}
	}
	if DefaultRollout().Promote != PromoteManual {
		t.Fatal("the default must be manual")
	}
}

// A running controller that meets the removed mode per-node on reload keeps
// its previous configuration and says why (controller.config_error and the
// issue controller_config_error), as with any refused reload.
func TestReloadRefusesPerNode(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	tc := newCtlOpts(t, staticConfig(1, f.addr()), Options{})
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")
	writeConfig(t, tc.path, staticConfig(2, f.addr())+"scaling: {mode: per-node, manage: true}\n")
	tc.reloadOnce()
	r := tc.cycleNow(t)
	// expected_instances: 1 of the previous configuration is still in force.
	wantVerdict(t, r, VerdictOK, "")
	if !strings.Contains(r.Controller.ConfigError, "per-node was removed in 1.9.0: set scaling.mode: daemonset") ||
		len(issuesOf(r, IssueControllerConfigError)) != 1 || r.Scaling.Enabled {
		t.Fatalf("controller: %+v\nissues: %+v", r.Controller, r.Issues)
	}
}
