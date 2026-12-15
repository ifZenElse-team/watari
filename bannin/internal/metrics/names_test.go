package metrics_test

import (
	"slices"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
	"github.com/ifZenElse-team/watari/internal/controller"
)

// The watari controller re-exposes exactly the metrics the agent writes for
// a client (GET /v1/metrics): a name added on one side only is caught here.
func TestClientNamesMatchController(t *testing.T) {
	got := controller.AgentMetricNames()
	want := slices.Clone(metrics.ClientNames)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("controller %v, agent %v", got, want)
	}
}
