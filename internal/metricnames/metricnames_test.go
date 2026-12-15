package metricnames_test

import (
	"slices"
	"testing"

	"github.com/ifZenElse-team/watari/internal/app"
	"github.com/ifZenElse-team/watari/internal/controller"
	"github.com/ifZenElse-team/watari/internal/operator"
)

// Each component lists the metrics it registers, among them a known one of
// each kind (a constructor that stopped registering would empty the list).
func TestComponentNames(t *testing.T) {
	for _, c := range []struct {
		name  string
		names []string
		want  []string
	}{
		{"instance", app.MetricNames(), []string{"watari_build_info", "watari_upstream_healthy", "watari_proxy_bytes_total", "watari_notify_queue_length", "watari_managed_waiting", "watari_instance_node_info", "go_goroutines"}},
		{"controller", controller.MetricNames(), []string{"watari_controller_verdict", "watari_controller_tunnel_first_byte_seconds", "watari_controller_scaling_actions_total", "watari_controller_accounts_operations_total", "bannin_client_slots"}},
		{"operator", operator.MetricNames(), []string{"watari_operator_leader", "watari_operator_build_info", "process_cpu_seconds_total"}},
	} {
		for _, w := range c.want {
			if !slices.Contains(c.names, w) {
				t.Errorf("%s: no %s in %v", c.name, w, c.names)
			}
		}
	}
}
