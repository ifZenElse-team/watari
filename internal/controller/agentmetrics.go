package controller

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/ifZenElse-team/watari/bannin/client"
)

// The bannin agents' metrics, re-exposed by the controller (docs/operator.md,
// "Metrics"). The agent serves them on its API (GET /v1/metrics, agents of
// 1.10.0 and newer) to the controller that already talks to it there, so
// they leave the VPN server with no listener or firewall rule of their own.
// The leader reads them at most once per agentMetricsEvery per server and
// serves the last answer with the label upstream; a follower serves none
// (one copy of each series per object). Only the names and labels of
// agentMetricDefs pass, at most agentMetricsMaxSeries series per agent: an
// agent cannot add series or labels of its own.
//
// An agent without the endpoint (1.8.0 to 1.9.x) answers 404: it gives no
// agent metrics and is not asked again until its version changes (or after
// agentMetricsRetry), with one debug line and no warnings.

const (
	agentMetricsOp        = "metrics" // the op label of watari_controller_accounts_operations_total
	agentMetricsEvery     = time.Minute
	agentMetricsMaxAge    = 5 * time.Minute
	agentMetricsRetry     = time.Hour
	agentMetricsMaxSeries = 200
	agentMetricsMaxBytes  = 256 << 10
	agentLabelMaxLen      = 128
)

// agentMetricDef is a metric the controller takes from the agents.
type agentMetricDef struct {
	name   string
	typ    prometheus.ValueType
	labels []string // the agent's labels; upstream is added
	help   string
	desc   *prometheus.Desc
}

// agentMetricDefs are the metrics of the agent's GET /v1/metrics
// (bannin/internal/metrics.ClientNames; a bannin test keeps both in step).
var agentMetricDefs = func() []*agentMetricDef {
	ds := []*agentMetricDef{
		{name: "bannin_build_info", typ: prometheus.GaugeValue, labels: []string{"version"}, help: "The agent's version (the value is always 1)."},
		{name: "bannin_read_only", typ: prometheus.GaugeValue, help: "The agent is in read-only mode (1/0)."},
		{name: "bannin_slots", typ: prometheus.GaugeValue, help: "The agent's own slots, of all its clients."},
		{name: "bannin_slots_limit", typ: prometheus.GaugeValue, help: "The agent's limit of own slots (peers.max_slots)."},
		{name: "bannin_reconcile_total", typ: prometheus.CounterValue, labels: []string{"result"}, help: "The agent's reconciliations by result."},
		{name: "bannin_reconcile_last_success_timestamp_seconds", typ: prometheus.GaugeValue, help: "Time of the agent's last successful reconciliation (Unix; 0: none yet)."},
		{name: "bannin_drift", typ: prometheus.GaugeValue, labels: []string{"kind"}, help: "Unfixed drift at the agent by kind."},
		{name: "bannin_tls_certificate_not_after_timestamp_seconds", typ: prometheus.GaugeValue, help: "Expiry of the agent's server certificate (Unix; year 9999 in pinned mode)."},
		{name: "bannin_client_slots", typ: prometheus.GaugeValue, help: "Slots of this controller's clusters at the agent."},
		{name: "bannin_client_slots_limit", typ: prometheus.GaugeValue, help: "This controller's slot limit at the agent (clients[].max_slots; 0: none of its own)."},
		{name: "bannin_client_operations_total", typ: prometheus.CounterValue, labels: []string{"op", "result"}, help: "This controller's API operations at the agent by result (ok or the agent's error code), as the agent counts them since its start."},
		{name: "bannin_client_rejected_total", typ: prometheus.CounterValue, labels: []string{"reason"}, help: "This controller's requests the agent refused once it was identified, by reason (client_source, cluster, rate_limit), since the agent's start."},
	}
	for _, d := range ds {
		d.desc = prometheus.NewDesc(d.name, d.help, append(slices.Clone(d.labels), "upstream"), nil)
	}
	return ds
}()

// AgentMetricNames are the names of the agents' metrics the controller
// re-exposes.
func AgentMetricNames() []string {
	out := make([]string, len(agentMetricDefs))
	for i, d := range agentMetricDefs {
		out[i] = d.name
	}
	return out
}

// agentSample is one series of an agent: its definition, label values
// (without upstream) and value.
type agentSample struct {
	def    *agentMetricDef
	labels []string
	value  float64
}

// agentMetricsState is what is known of one agent's metrics.
type agentMetricsState struct {
	askedAt time.Time // the last attempt
	at      time.Time // the last answer
	samples []agentSample
	// unsupported — the agent's version that answered 404 (no endpoint);
	// "" while it has the endpoint or nothing is known.
	unsupported   string
	unsupportedAt time.Time
}

// agentMetricsStore holds the agents' metrics by upstream.
type agentMetricsStore struct {
	mu sync.Mutex
	by map[string]*agentMetricsState
}

func (s *agentMetricsStore) get(up string) *agentMetricsState {
	if s.by == nil {
		s.by = map[string]*agentMetricsState{}
	}
	st := s.by[up]
	if st == nil {
		st = &agentMetricsState{}
		s.by[up] = st
	}
	return st
}

// fetchAgentMetrics reads the agent's metrics when they are due (the leader,
// after a successful list of the server).
func (m *accountsManager) fetchAgentMetrics(ctx context.Context, upstream string, cl *client.Client, call func(func(context.Context) error) error) {
	now := m.c.now()
	m.mu.Lock()
	version := ""
	if st := m.servers[upstream]; st != nil && st.info != nil {
		version = st.info.AgentVersion
	}
	m.mu.Unlock()
	s := &m.agentMet
	s.mu.Lock()
	st := s.get(upstream)
	due := now.Sub(st.askedAt) >= agentMetricsEvery &&
		(st.unsupported == "" || st.unsupported != version || now.Sub(st.unsupportedAt) >= agentMetricsRetry)
	if due {
		st.askedAt = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	var raw []byte
	err := call(func(ctx context.Context) (e error) { raw, e = cl.Metrics(ctx); return })
	var ce *client.Error
	if errors.As(err, &ce) && ce.Status == http.StatusNotFound {
		s.mu.Lock()
		first := st.unsupported != version
		st.unsupported, st.unsupportedAt, st.samples = version, now, nil
		s.mu.Unlock()
		if first {
			m.c.log.Debug("bannin agent has no metrics endpoint (older than 1.10.0): no agent metrics", "upstream", upstream, "agent_version", version)
		}
		return
	}
	if err == nil {
		var samples []agentSample
		samples, err = parseAgentMetrics(raw)
		if err == nil {
			s.mu.Lock()
			st.at, st.samples, st.unsupported = now, samples, ""
			s.mu.Unlock()
		}
	}
	m.op(upstream, agentMetricsOp, err)
	if err != nil {
		m.c.log.Debug("bannin agent metrics not read", "upstream", upstream, "error", err)
	}
}

// parseAgentMetrics takes the series of agentMetricDefs from the agent's
// answer: other names, other label sets, overlong label values and series
// past agentMetricsMaxSeries are dropped.
func parseAgentMetrics(raw []byte) ([]agentSample, error) {
	if len(raw) > agentMetricsMaxBytes {
		raw = raw[:agentMetricsMaxBytes]
	}
	p := expfmt.NewTextParser(model.LegacyValidation)
	fams, err := p.TextToMetricFamilies(bytes.NewReader(raw))
	if err != nil && len(fams) == 0 {
		return nil, err
	}
	var out []agentSample
	seen := map[string]bool{}
	for _, d := range agentMetricDefs {
		f := fams[d.name]
		if f == nil {
			continue
		}
		for _, mt := range f.GetMetric() {
			if len(out) >= agentMetricsMaxSeries {
				return out, nil
			}
			v, ok := sampleValue(mt)
			if !ok {
				continue
			}
			lv, ok := labelValues(mt.GetLabel(), d.labels)
			if !ok {
				continue
			}
			k := d.name + "\x00" + strings.Join(lv, "\x00")
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, agentSample{def: d, labels: lv, value: v})
		}
	}
	return out, nil
}

func sampleValue(mt *dto.Metric) (float64, bool) {
	switch {
	case mt.Gauge != nil:
		return mt.Gauge.GetValue(), true
	case mt.Counter != nil:
		return mt.Counter.GetValue(), true
	case mt.Untyped != nil:
		return mt.Untyped.GetValue(), true
	}
	return 0, false
}

// labelValues returns the values of exactly the labels want, in that order.
func labelValues(got []*dto.LabelPair, want []string) ([]string, bool) {
	if len(got) != len(want) {
		return nil, false
	}
	out := make([]string, len(want))
	for _, lp := range got {
		i := slices.Index(want, lp.GetName())
		if i < 0 || len(lp.GetValue()) > agentLabelMaxLen {
			return nil, false
		}
		out[i] = lp.GetValue()
	}
	return out, true
}

// agentCollector serves the agents' metrics (the leader's fresh ones).
type agentCollector struct{ m *accountsManager }

func (ac *agentCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range agentMetricDefs {
		ch <- d.desc
	}
}

func (ac *agentCollector) Collect(ch chan<- prometheus.Metric) {
	m := ac.m
	now := m.c.now()
	m.mu.Lock()
	leader := m.enabled && m.lead.leader
	known := make(map[string]bool, len(m.servers))
	for up := range m.servers {
		known[up] = true
	}
	m.mu.Unlock()
	if !leader {
		return
	}
	s := &m.agentMet
	s.mu.Lock()
	defer s.mu.Unlock()
	for up, st := range s.by {
		if !known[up] || st.at.IsZero() || now.Sub(st.at) > agentMetricsMaxAge {
			continue
		}
		for _, sm := range st.samples {
			ch <- prometheus.MustNewConstMetric(sm.def.desc, sm.def.typ, sm.value, append(slices.Clone(sm.labels), up)...)
		}
	}
}
