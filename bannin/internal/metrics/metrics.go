// Package metrics exposes agent metrics in the Prometheus text format (no
// client library: the set is small). Served only on the local port.
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

// Metrics holds the agent counters and gauges.
type Metrics struct {
	mu            sync.Mutex
	version       string
	slots         int
	maxSlots      int
	readOnly      bool
	ops           map[[2]string]uint64
	driftFound    map[string]uint64
	driftCurrent  map[string]uint64
	reconciles    map[string]uint64
	lastReconcile time.Time
	lastSuccess   time.Time
	reconcileSecs float64
	expired       uint64
	rejected      map[string]uint64
	certNotAfter  time.Time
	certReloads   map[string]uint64
	cfgReloads    map[string]uint64
	tlsMode       string
	joins         map[string]uint64
}

// New returns an empty set.
func New() *Metrics {
	return &Metrics{ops: map[[2]string]uint64{}, driftFound: map[string]uint64{}, driftCurrent: map[string]uint64{},
		reconciles: map[string]uint64{}, rejected: map[string]uint64{}, certReloads: map[string]uint64{}, cfgReloads: map[string]uint64{},
		joins: map[string]uint64{}}
}

// SetVersion sets the agent version (bannin_build_info).
func (m *Metrics) SetVersion(v string) { m.mu.Lock(); m.version = v; m.mu.Unlock() }

// SetSlots sets the number of own slots.
func (m *Metrics) SetSlots(n int) { m.mu.Lock(); m.slots = n; m.mu.Unlock() }

// SetMaxSlots sets the slot limit.
func (m *Metrics) SetMaxSlots(n int) { m.mu.Lock(); m.maxSlots = n; m.mu.Unlock() }

// SetReadOnly sets the read-only mode flag.
func (m *Metrics) SetReadOnly(v bool) { m.mu.Lock(); m.readOnly = v; m.mu.Unlock() }

// Op counts an API operation with its result (ok or a machine error code).
func (m *Metrics) Op(op, result string) { m.mu.Lock(); m.ops[[2]string{op, result}]++; m.mu.Unlock() }

// DriftFound counts found drift of the given kind.
func (m *Metrics) DriftFound(kind string) { m.mu.Lock(); m.driftFound[kind]++; m.mu.Unlock() }

// SetDrift sets the current (unfixed) drift.
func (m *Metrics) SetDrift(d map[string][]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.driftCurrent = map[string]uint64{}
	for _, codes := range d {
		for _, c := range codes {
			m.driftCurrent[c]++
		}
	}
}

// Reconciled records a finished reconciliation.
func (m *Metrics) Reconciled(ok bool, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.lastReconcile = now
	m.reconcileSecs = d.Seconds()
	if ok {
		m.lastSuccess = now
		m.reconciles["ok"]++
	} else {
		m.reconciles["error"]++
	}
}

// Expired counts a slot deleted because its lease expired.
func (m *Metrics) Expired() { m.mu.Lock(); m.expired++; m.mu.Unlock() }

// Rejected counts a rejected request (reason: source, tls, identity, rate_limit, …).
func (m *Metrics) Rejected(reason string) { m.mu.Lock(); m.rejected[reason]++; m.mu.Unlock() }

// SetCert records the server certificate expiry and the reload result.
func (m *Metrics) SetCert(notAfter time.Time, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !notAfter.IsZero() {
		m.certNotAfter = notAfter
	}
	if result != "" {
		m.certReloads[result]++
	}
}

// ConfigReloaded counts a config reload (result: ok, error, unchanged).
func (m *Metrics) ConfigReloaded(result string) { m.mu.Lock(); m.cfgReloads[result]++; m.mu.Unlock() }

// Join counts a POST /v1/join attempt (result: ok or a machine error code).
func (m *Metrics) Join(result string) { m.mu.Lock(); m.joins[result]++; m.mu.Unlock() }

// SetTLSMode sets the TLS mode (ca, pinned, mixed).
func (m *Metrics) SetTLSMode(mode string) { m.mu.Lock(); m.tlsMode = mode; m.mu.Unlock() }

func ts(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()) / 1e9
}

func esc(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

// WriteTo writes the metrics in the Prometheus text format.
func (m *Metrics) WriteTo(w io.Writer) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	g := func(name, help, typ string) { fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ) }
	boolf := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	g("bannin_build_info", "Agent version.", "gauge")
	fmt.Fprintf(&b, "bannin_build_info{version=\"%s\"} 1\n", esc(m.version))
	g("bannin_slots", "Number of own slots.", "gauge")
	fmt.Fprintf(&b, "bannin_slots %d\n", m.slots)
	g("bannin_slots_limit", "Limit of own slots (peers.max_slots).", "gauge")
	fmt.Fprintf(&b, "bannin_slots_limit %d\n", m.maxSlots)
	g("bannin_read_only", "1 if in read-only mode.", "gauge")
	fmt.Fprintf(&b, "bannin_read_only %d\n", boolf(m.readOnly))
	g("bannin_operations_total", "API operations by result (ok or error code).", "counter")
	keys := make([][2]string, 0, len(m.ops))
	for k := range m.ops {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i][0]+keys[i][1] < keys[j][0]+keys[j][1] })
	for _, k := range keys {
		fmt.Fprintf(&b, "bannin_operations_total{op=\"%s\",result=\"%s\"} %d\n", esc(k[0]), esc(k[1]), m.ops[k])
	}
	writeMap := func(name, label string, mm map[string]uint64) {
		ks := make([]string, 0, len(mm))
		for k := range mm {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			fmt.Fprintf(&b, "%s{%s=\"%s\"} %d\n", name, label, esc(k), mm[k])
		}
	}
	g("bannin_reconcile_total", "Reconciliations by result.", "counter")
	writeMap("bannin_reconcile_total", "result", m.reconciles)
	g("bannin_reconcile_last_run_timestamp_seconds", "Time of the last reconciliation.", "gauge")
	fmt.Fprintf(&b, "bannin_reconcile_last_run_timestamp_seconds %.3f\n", ts(m.lastReconcile))
	g("bannin_reconcile_last_success_timestamp_seconds", "Time of the last successful reconciliation.", "gauge")
	fmt.Fprintf(&b, "bannin_reconcile_last_success_timestamp_seconds %.3f\n", ts(m.lastSuccess))
	g("bannin_reconcile_duration_seconds", "Duration of the last reconciliation.", "gauge")
	fmt.Fprintf(&b, "bannin_reconcile_duration_seconds %.3f\n", m.reconcileSecs)
	g("bannin_drift_found_total", "Drift found by reconciliation, by kind.", "counter")
	writeMap("bannin_drift_found_total", "kind", m.driftFound)
	g("bannin_drift", "Unfixed drift by kind (after the last reconciliation or operation).", "gauge")
	writeMap("bannin_drift", "kind", m.driftCurrent)
	g("bannin_lease_expired_total", "Slots deleted because their lease expired.", "counter")
	fmt.Fprintf(&b, "bannin_lease_expired_total %d\n", m.expired)
	g("bannin_rejected_total", "Rejected API requests by reason.", "counter")
	writeMap("bannin_rejected_total", "reason", m.rejected)
	g("bannin_tls_certificate_not_after_timestamp_seconds", "Server certificate expiry time.", "gauge")
	fmt.Fprintf(&b, "bannin_tls_certificate_not_after_timestamp_seconds %.0f\n", ts(m.certNotAfter))
	g("bannin_tls_reloads_total", "Certificate reloads by result.", "counter")
	writeMap("bannin_tls_reloads_total", "result", m.certReloads)
	if m.tlsMode != "" {
		g("bannin_tls_mode", "TLS mode (tls.mode): ca, pinned, mixed.", "gauge")
		fmt.Fprintf(&b, "bannin_tls_mode{mode=\"%s\"} 1\n", esc(m.tlsMode))
	}
	g("bannin_config_reloads_total", "Live config reloads by result (ok, unchanged, error).", "counter")
	writeMap("bannin_config_reloads_total", "result", m.cfgReloads)
	g("bannin_join_total", "Join token registrations (POST /v1/join) by result (ok or error code).", "counter")
	writeMap("bannin_join_total", "result", m.joins)
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}
