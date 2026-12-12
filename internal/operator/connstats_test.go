package operator

import (
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// status.servers[] carries the shares of abnormal and slow connections over
// the last hour in whole percent, only with enough connections; from a
// controller older than 1.9.0 (no conn_stats) nothing is added.
func TestStatusServerConnShares(t *testing.T) {
	report := func(ups ...any) *engineReport {
		return engineFrom(t, map[string]any{"verdict": "ok", "reason": "", "issues": []any{},
			"scaling":   map[string]any{"mode": "fixed", "requested": 2},
			"summary":   map[string]any{"instances_expected": 2, "instances_visible": 2, "instances_ready": 2},
			"upstreams": ups})
	}
	up := func(name string, cs any) map[string]any {
		m := map[string]any{"name": name, "state": "healthy", "healthy_instances": 2, "total_instances": 2}
		if cs != nil {
			m["conn_stats"] = cs
		}
		return m
	}
	hour := func(n int, abnormal, slow any) map[string]any {
		return map[string]any{"last_60m": map[string]any{"established": n, "abnormal_ratio": abnormal, "slow_ratio": slow}}
	}
	rep := report(
		up("busy", hour(1000, 0.0234, 0.004)),
		up("quiet", hour(49, 0.5, 0.5)),
		up("old", nil),
		up("fresh", map[string]any{"last_60m": nil}),
		up("noslow", hour(80, 0.0, nil)),
	)
	st := buildStatus(statusInput{eg: sampleEgress(), rep: rep, ctlReady: 1, applyReason: ReasonReconciled,
		now: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC), lang: i18n.EN})
	want := map[string][2]string{"busy": {"2%", "0%"}, "quiet": {"", ""}, "old": {"", ""}, "fresh": {"", ""}, "noslow": {"0%", ""}}
	if len(st.Servers) != len(want) {
		t.Fatalf("servers: %+v", st.Servers)
	}
	for _, s := range st.Servers {
		if w := want[s.Name]; s.AbnormalRatio != w[0] || s.SlowRatio != w[1] {
			t.Errorf("%s: %q %q, want %q %q", s.Name, s.AbnormalRatio, s.SlowRatio, w[0], w[1])
		}
	}
}
