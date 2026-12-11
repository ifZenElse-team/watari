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
	// per-node works, but with a deprecation warning.
	cfg, err = ParseConfig([]byte(base + "scaling: {mode: per-node}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, warns := ScalingCheckLinesIn(cfg, i18n.EN); len(warns) != 1 || !strings.Contains(warns[0], "per-node") {
		t.Fatalf("per-node warning: %v", warns)
	}
	// The former production configuration (without rollout) is accepted unchanged.
	if _, err := ParseConfig([]byte(base + "scaling: {mode: per-node, manage: true, statefulset: egress, change_interval: 2m, node_grace: 2m}\n")); err != nil {
		t.Fatal(err)
	}
	if DefaultRollout().Promote != PromoteManual {
		t.Fatal("the default must be manual")
	}
}
