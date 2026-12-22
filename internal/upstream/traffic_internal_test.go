package upstream

import (
	"testing"
	"time"
)

func mark(t0 time.Time, sec int, tx, rx uint64) trafficMark {
	return trafficMark{at: t0.Add(time.Duration(sec) * time.Second), TunnelStats: TunnelStats{TxBytes: tx, RxBytes: rx}}
}

func attrMap(a []any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(a); i += 2 {
		m[a[i].(string)] = a[i+1]
	}
	return m
}

// The windows of the health lines: traffic before the first failed probe is
// apart from the traffic while probes failed, and the probes that prove the
// recovery are not traffic of the outage.
func TestTrafficWindows(t *testing.T) {
	t0 := time.Now()
	tr := traffic{base: trafficMark{at: t0}}
	if a := tr.observe(mark(t0, 0, 0, 0), mark(t0, 1, 100, 100), 1, true); a != nil {
		t.Fatalf("no outage: %v", a)
	}
	// Traffic goes on until the path breaks at 12 s; probes at 15 and 21 s.
	tr.observe(mark(t0, 15, 5100, 9100), mark(t0, 20, 5400, 9100), 0, true)
	m := attrMap(tr.observe(mark(t0, 21, 5400, 9100), mark(t0, 26, 5700, 9100), 0, false))
	for k, want := range map[string]any{"last_healthy_probe_age": "25s", "tx_bytes": uint64(5600), "rx_bytes": uint64(9000),
		"failing_for": "11s", "failing_tx_bytes": uint64(600), "failing_rx_bytes": uint64(0), "handshake_age": "never"} {
		if m[k] != want {
			t.Errorf("unhealthy: %s = %v, want %v", k, m[k], want)
		}
	}
	// One success is not a recovery yet (rise 2), a failure after it goes on
	// with the same outage.
	tr.observe(mark(t0, 36, 6000, 9100), mark(t0, 37, 6400, 9900), 1, false)
	tr.observe(mark(t0, 47, 6500, 9900), mark(t0, 52, 6600, 9900), 0, false)
	tr.observe(mark(t0, 62, 6700, 9950), mark(t0, 63, 7000, 10500), 1, false)
	m = attrMap(tr.observe(mark(t0, 73, 7000, 10500), mark(t0, 74, 7300, 11000), 2, true))
	for k, want := range map[string]any{"last_healthy_probe_age": "1m13s", "tx_bytes": uint64(6600), "rx_bytes": uint64(9850),
		"failing_for": "47s", "failing_tx_bytes": uint64(1600), "failing_rx_bytes": uint64(850)} {
		if m[k] != want {
			t.Errorf("recovery: %s = %v, want %v", k, m[k], want)
		}
	}
	if tr.base.TxBytes != 7300 || !tr.failing.at.IsZero() {
		t.Errorf("after the recovery: %+v", tr)
	}
	if grown(500, 20) != 20 {
		t.Error("a counter that went back started from zero")
	}
}
