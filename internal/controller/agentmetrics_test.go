package controller

import (
	"strings"
	"testing"
	"time"
)

const agentMetricsText = `# HELP bannin_build_info Agent version.
# TYPE bannin_build_info gauge
bannin_build_info{version="1.10.0"} 1
# TYPE bannin_client_slots gauge
bannin_client_slots 1
# TYPE bannin_client_operations_total counter
bannin_client_operations_total{op="put",result="ok"} 3
bannin_client_operations_total{op="put",result="slot_limit"} 2
# TYPE bannin_client_rejected_total counter
bannin_client_rejected_total{reason="cluster"} 1
# TYPE bannin_drift gauge
bannin_drift{kind="missing",extra="x"} 1
# TYPE bannin_operations_total counter
bannin_operations_total{op="put",result="ok"} 9
# TYPE something_else gauge
something_else 1
`

// The leader reads the agent's metrics once a minute and serves the known
// series with the upstream label; unknown names and label sets are dropped.
func TestAgentMetricsReexposed(t *testing.T) {
	e := newEnv(t, 1)
	e.agent.SetMetrics(agentMetricsText)
	e.tc.round(t)
	m := metricsText(t, e.tc.metrics.reg)
	for _, want := range []string{
		`bannin_build_info{upstream="vpn-1",version="1.10.0"} 1`,
		`bannin_client_slots{upstream="vpn-1"} 1`,
		`bannin_client_operations_total{op="put",result="slot_limit",upstream="vpn-1"} 2`,
		`bannin_client_rejected_total{reason="cluster",upstream="vpn-1"} 1`,
		`watari_controller_accounts_operations_total{op="metrics",result="ok",upstream="vpn-1"} 1`,
		`watari_controller_accounts_agent_refused{reason="key",upstream="vpn-1"} 0`,
		`watari_controller_accounts_agent_slots{scope="client",upstream="vpn-1"} `,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("no %s", want)
		}
	}
	for _, bad := range []string{"bannin_drift", "bannin_operations_total", "something_else"} {
		if strings.Contains(m, bad) {
			t.Errorf("%s re-exposed", bad)
		}
	}
	e.tc.round(t)
	if n := e.agent.Calls("GET /v1/metrics"); n != 1 {
		t.Errorf("%d reads within a minute, want 1", n)
	}
	e.tc.clk.Add(agentMetricsEvery)
	e.tc.round(t)
	if n := e.agent.Calls("GET /v1/metrics"); n != 2 {
		t.Errorf("%d reads after a minute, want 2", n)
	}
	// Stale data (no answer for agentMetricsMaxAge) is no longer served.
	e.agent.SetMetrics("")
	e.tc.clk.Add(agentMetricsMaxAge + time.Second)
	e.tc.round(t)
	if m := metricsText(t, e.tc.metrics.reg); strings.Contains(m, "bannin_") {
		t.Error("agent metrics served after the agent stopped giving them")
	}
}

// An agent older than 1.10.0 (no endpoint, 404): no agent metrics, no error
// counted, no warning, and it is not asked again until its version changes.
func TestAgentMetricsOldAgent(t *testing.T) {
	e := newEnv(t, 1)
	e.tc.round(t)
	for range 3 {
		e.tc.clk.Add(agentMetricsEvery)
		e.tc.round(t)
	}
	if n := e.agent.Calls("GET /v1/metrics"); n != 1 {
		t.Errorf("%d reads of an agent without the endpoint, want 1", n)
	}
	m := metricsText(t, e.tc.metrics.reg)
	if strings.Contains(m, "bannin_") || strings.Contains(m, `op="metrics"`) {
		t.Errorf("metrics of an agent without the endpoint:\n%s", m)
	}
	if strings.Contains(e.ctlLog.String(), `"level":"WARN","msg":"bannin agent metrics`) {
		t.Error("a warning about the missing endpoint")
	}
	// Updated to a version with the endpoint: read at its next turn.
	e.agent.SetVersion("1.10.0")
	e.agent.SetMetrics(agentMetricsText)
	e.tc.clk.Add(infoRefresh)
	e.tc.round(t)
	if n := e.agent.Calls("GET /v1/metrics"); n != 2 {
		t.Errorf("%d reads after the agent update, want 2", n)
	}
	if !strings.Contains(metricsText(t, e.tc.metrics.reg), `bannin_client_slots{upstream="vpn-1"} 1`) {
		t.Error("no agent metrics after the agent update")
	}
}
