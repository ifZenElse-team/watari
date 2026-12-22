package upstream_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

// logLines collects a JSON log.
type logLines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// find returns the records whose msg starts with prefix.
func (l *logLines) find(t *testing.T, prefix string) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for line := range strings.Lines(l.b.String()) {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if s, _ := m["msg"].(string); strings.HasPrefix(s, prefix) {
			out = append(out, m)
		}
	}
	return out
}

func logPool(t *testing.T, b *upstreamtest.Backend, s upstream.Settings, names ...string) (*upstream.Pool, *logLines) {
	t.Helper()
	l := &logLines{}
	p := upstream.NewPool(b, slog.New(slog.NewJSONHandler(l, nil)))
	t.Cleanup(p.Close)
	if err := p.Apply(t.Context(), desired(names...), s); err != nil {
		t.Fatal(err)
	}
	return p, l
}

func num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("no number %q in %v", key, m)
	}
	return v
}

func age(t *testing.T, m map[string]any, key string) time.Duration {
	t.Helper()
	s, _ := m[key].(string)
	d, err := time.ParseDuration(s)
	if err != nil {
		t.Fatalf("%s: %v in %v", key, err, m)
	}
	return d
}

// "tunnel unhealthy" and "tunnel healthy" on recovery carry the traffic since
// the last healthy probe, the traffic while probes failed and the age of the
// last handshake.
func TestHealthLogCarriesTraffic(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	s.Fall = 50 // time to add traffic between the first failed probe and "unhealthy"
	p, l := logPool(t, b, s, "a")
	waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
	if r := l.find(t, "tunnel healthy"); len(r) != 1 || r[0]["tx_bytes"] != nil {
		t.Fatalf("the first healthy probe is not a recovery: %v", r)
	}

	tun := b.Tunnel("a")
	b.SetMode("a", upstreamtest.Fail)
	tun.SetHandshake(time.Now().Add(-95 * time.Second))
	waitFor(t, "a failed probe", func() bool { return statusOf(p, "a").ProbesFailed > 0 })
	tun.AddTraffic(1000, 0, 0)
	waitFor(t, "the record", func() bool { return len(l.find(t, "tunnel unhealthy, removed")) == 1 })
	r := l.find(t, "tunnel unhealthy, removed")[0]
	for k, want := range map[string]float64{"tx_bytes": 1000, "rx_bytes": 0, "failing_tx_bytes": 1000, "failing_rx_bytes": 0, "send_errors": 0} {
		if got := num(t, r, k); got != want {
			t.Errorf("unhealthy: %s = %v, want %v", k, got, want)
		}
	}
	if a := age(t, r, "handshake_age"); a < 95*time.Second || a > 5*time.Minute {
		t.Errorf("handshake_age %v", a)
	}
	if age(t, r, "last_healthy_probe_age") < age(t, r, "failing_for") {
		t.Errorf("the failed probes began before the last healthy one ended: %v", r)
	}
	if r["error"] == nil || r["upstream"] != "a" || r["level"] != "WARN" {
		t.Errorf("the previous attributes: %v", r)
	}

	// The outage goes on: its traffic is in the recovery line, failed sends too.
	tun.AddTraffic(500, 40, 3)
	failed := statusOf(p, "a").ProbesFailed
	waitFor(t, "another failed probe", func() bool { return statusOf(p, "a").ProbesFailed > failed+1 })
	b.SetMode("a", upstreamtest.Up)
	waitFor(t, "the recovery record", func() bool { return len(l.find(t, "tunnel healthy")) == 2 })
	h := l.find(t, "tunnel healthy")[1]
	for k, want := range map[string]float64{"tx_bytes": 1500, "rx_bytes": 40, "failing_tx_bytes": 1500, "failing_rx_bytes": 40, "send_errors": 3} {
		if got := num(t, h, k); got != want {
			t.Errorf("recovery: %s = %v, want %v", k, got, want)
		}
	}
	if h["probe_latency_ms"] == nil || age(t, h, "last_healthy_probe_age") < age(t, r, "last_healthy_probe_age") {
		t.Errorf("recovery: %v", h)
	}
}

// A tunnel recreated during an outage that never gets a handshake: the
// counting starts anew with the device, the handshake age says never.
func TestHealthLogNeverHandshakeAndRecreated(t *testing.T) {
	b := upstreamtest.NewBackend()
	s := settings(probeServer(t))
	p, l := logPool(t, b, s, "a")
	waitFor(t, "healthy", func() bool { return p.HealthyCount() == 1 })
	b.Tunnel("a").AddTraffic(1<<40, 1<<40, 7)

	b.SetMode("a", upstreamtest.Fail)
	b.NoHandshake.Store(true)
	s.Timeout = 200 * time.Millisecond // the wait for the first handshake
	d := desired("a")
	d[0].Data = []byte("fake:a-v2")
	if err := p.Apply(t.Context(), d, s); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the record", func() bool { return len(l.find(t, "tunnel failed its first probe")) == 1 })
	r := l.find(t, "tunnel failed its first probe")[0]
	if r["handshake_age"] != "never" || r["last_healthy_probe_age"] != "never" {
		t.Errorf("ages: %v", r)
	}
	if num(t, r, "tx_bytes") > 1<<20 || num(t, r, "rx_bytes") > 1<<20 || num(t, r, "send_errors") != 0 {
		t.Errorf("the counters of the previous device are in the record: %v", r)
	}
}
