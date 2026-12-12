package upstream

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/connstats"
)

// Collector exposes upstream metrics, taking the state at scrape time: the set
// of upstreams changes on reload, and a removed upstream disappears from the
// metrics by itself.
type Collector struct{ p *Pool }

// NewCollector returns the metrics collector of the pool.
func NewCollector(p *Pool) *Collector { return &Collector{p: p} }

var (
	labels       = []string{"upstream"}
	descHealthy  = prometheus.NewDesc("watari_upstream_healthy", "Tunnel is healthy and eligible for selection (1/0).", labels, nil)
	descUp       = prometheus.NewDesc("watari_upstream_up", "Tunnel is up (1/0); 0: the key file is missing or invalid, or the start failed.", labels, nil)
	descState    = prometheus.NewDesc("watari_upstream_state", "Upstream state: 1 for the current one (unavailable, unknown, healthy, unhealthy).", []string{"upstream", "state"}, nil)
	descLatency  = prometheus.NewDesc("watari_upstream_probe_latency_seconds", "Smoothed latency of successful probes.", labels, nil)
	descHSAge    = prometheus.NewDesc("watari_upstream_handshake_age_seconds", "Seconds since the last handshake.", labels, nil)
	descTunRx    = prometheus.NewDesc("watari_upstream_tunnel_rx_bytes_total", "Bytes received by the AmneziaWG device (with overhead).", labels, nil)
	descTunTx    = prometheus.NewDesc("watari_upstream_tunnel_tx_bytes_total", "Bytes sent by the AmneziaWG device (with overhead).", labels, nil)
	descBytes    = prometheus.NewDesc("watari_upstream_bytes_total", "Payload bytes of connections: in from the destination, out to the destination.", []string{"upstream", "direction"}, nil)
	descActive   = prometheus.NewDesc("watari_upstream_connections_active", "Connections through the tunnel open now.", labels, nil)
	descConns    = prometheus.NewDesc("watari_upstream_connections_total", "Connections established through the tunnel.", labels, nil)
	descConnFail = prometheus.NewDesc("watari_upstream_connection_failures_total", "Failed connection attempts through the tunnel caused by the tunnel (DNS or TCP; destination failures excluded).", labels, nil)
	descStarts   = prometheus.NewDesc("watari_upstream_tunnel_starts_total", "Tunnel starts by outcome: ok, error; check_error: a new key rejected by the device check without start (the previous tunnel keeps working).", []string{"upstream", "result"}, nil)
	descStalled  = prometheus.NewDesc("watari_upstream_stalled_connections_closed_total", "Connections of an unhealthy tunnel closed after no incoming data for longer than health.timeout (health.close_stalled).", labels, nil)
	descDestFail = prometheus.NewDesc("watari_upstream_destination_failures_total", "Destination failures with a live tunnel: refused, the destination answered with RST; not_found, the name does not exist.", []string{"upstream", "reason"}, nil)
	descProbes   = prometheus.NewDesc("watari_upstream_probes_total", "Tunnel probes by outcome.", []string{"upstream", "result"}, nil)
	descRetries  = prometheus.NewDesc("watari_dial_retries_total", "Connections retried through another tunnel after a failure.", nil, nil)
	descHealthyN = prometheus.NewDesc("watari_upstreams_healthy", "Number of healthy tunnels.", nil, nil)
	allStates    = []string{StateUnavailable, StateUnknown, StateHealthy, StateUnhealthy}

	descResolves   = prometheus.NewDesc("watari_upstream_endpoint_resolves_total", "Server name resolutions with the system resolver by outcome: ok, error.", []string{"upstream", "result"}, nil)
	descResolveErr = prometheus.NewDesc("watari_upstream_endpoint_resolve_error", "The last server name resolution failed (1/0); the tunnel works with the last known address.", labels, nil)
	descEPChanges  = prometheus.NewDesc("watari_upstream_endpoint_changes_total", "Server address changes of the tunnel (without recreating it).", labels, nil)
	descExitDet    = prometheus.NewDesc("watari_upstream_exit_detections_total", "Exit detections by outcome: ok, error.", []string{"upstream", "result"}, nil)
	descExitAge    = prometheus.NewDesc("watari_upstream_exit_age_seconds", "Age of the exit information.", labels, nil)
	descExitInfo   = prometheus.NewDesc("watari_upstream_exit_info", "Actual exit of the tunnel: address and country in labels (the value is always 1).", []string{"upstream", "exit_ip", "country"}, nil)
	descExitMism   = prometheus.NewDesc("watari_upstream_exit_country_mismatch", "Exit country differs from upstreams[].country (1/0).", labels, nil)

	descAbnormal  = prometheus.NewDesc("watari_upstream_connections_abnormal_total", "Established connections that ended abnormally, by cause: reset (by the destination side), timeout (of the TCP stack), no_data (nothing from the destination after the client sent data), idle_timeout (proxy.idle_timeout after data from the destination).", []string{"upstream", "cause"}, nil)
	descConnectH  = prometheus.NewDesc("watari_upstream_connect_duration_seconds", "Time to establish a connection through the tunnel: far-side name resolution and the TCP handshake with the destination (successful connections).", labels, nil)
	descFirstByte = prometheus.NewDesc("watari_upstream_first_byte_seconds", "Time from the client's first bytes (or from the connection, when the destination speaks first) to the first byte from the destination.", labels, nil)
	descRespHdr   = prometheus.NewDesc("watari_upstream_response_header_seconds", "Plain HTTP requests (not CONNECT): time from the request written to the first byte of the response.", labels, nil)
)

// constHist is a connstats histogram as a Prometheus one (cumulative buckets).
func constHist(d *prometheus.Desc, h connstats.Hist, lv ...string) prometheus.Metric {
	b := make(map[float64]uint64, len(h.Buckets))
	var cum uint64
	for i, le := range h.Buckets {
		cum += h.Counts[i]
		b[le] = cum
	}
	return prometheus.MustNewConstHistogram(d, h.Count, h.SumSeconds, b, lv...)
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descHealthy, descUp, descState, descLatency, descHSAge, descTunRx, descTunTx,
		descBytes, descActive, descConns, descConnFail, descProbes, descRetries, descHealthyN,
		descResolves, descResolveErr, descEPChanges, descExitDet, descExitAge, descExitInfo, descExitMism, descDestFail, descStarts, descStalled,
		descAbnormal, descConnectH, descFirstByte, descRespHdr} {
		ch <- d
	}
}

// Collect takes the state of the pool.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	b2f := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	gauge, counter := prometheus.GaugeValue, prometheus.CounterValue
	for _, s := range c.p.Status() {
		n := s.Name
		ch <- prometheus.MustNewConstMetric(descHealthy, gauge, b2f(s.Healthy), n)
		ch <- prometheus.MustNewConstMetric(descUp, gauge, b2f(s.State != StateUnavailable), n)
		for _, st := range allStates {
			ch <- prometheus.MustNewConstMetric(descState, gauge, b2f(s.State == st), n, st)
		}
		if s.ProbeLatencyMs != nil {
			ch <- prometheus.MustNewConstMetric(descLatency, gauge, *s.ProbeLatencyMs/1000, n)
		}
		if s.HandshakeAgeSeconds != nil {
			ch <- prometheus.MustNewConstMetric(descHSAge, gauge, *s.HandshakeAgeSeconds, n)
		}
		ch <- prometheus.MustNewConstMetric(descTunRx, counter, float64(s.TunnelRxBytes), n)
		ch <- prometheus.MustNewConstMetric(descTunTx, counter, float64(s.TunnelTxBytes), n)
		ch <- prometheus.MustNewConstMetric(descBytes, counter, float64(s.BytesIn), n, "in")
		ch <- prometheus.MustNewConstMetric(descBytes, counter, float64(s.BytesOut), n, "out")
		ch <- prometheus.MustNewConstMetric(descActive, gauge, float64(s.ConnectionsActive), n)
		ch <- prometheus.MustNewConstMetric(descConns, counter, float64(s.ConnectionsTotal), n)
		ch <- prometheus.MustNewConstMetric(descConnFail, counter, float64(s.ConnectionsFailed), n)
		ch <- prometheus.MustNewConstMetric(descStarts, counter, float64(s.TunnelStartsOK), n, "ok")
		ch <- prometheus.MustNewConstMetric(descStarts, counter, float64(s.TunnelStartsFailed), n, "error")
		ch <- prometheus.MustNewConstMetric(descStarts, counter, float64(s.KeyChecksFailed), n, "check_error")
		ch <- prometheus.MustNewConstMetric(descStalled, counter, float64(s.StalledClosed), n)
		ch <- prometheus.MustNewConstMetric(descDestFail, counter, float64(s.DestinationRefused), n, "refused")
		ch <- prometheus.MustNewConstMetric(descDestFail, counter, float64(s.DestinationNotFound), n, "not_found")
		ch <- prometheus.MustNewConstMetric(descProbes, counter, float64(s.ProbesOK), n, "ok")
		ch <- prometheus.MustNewConstMetric(descProbes, counter, float64(s.ProbesFailed), n, "fail")
		if sv := s.Server; sv != nil {
			ch <- prometheus.MustNewConstMetric(descResolves, counter, float64(sv.ResolvesOK), n, "ok")
			ch <- prometheus.MustNewConstMetric(descResolves, counter, float64(sv.ResolvesFailed), n, "error")
			ch <- prometheus.MustNewConstMetric(descResolveErr, gauge, b2f(sv.ResolveError != ""), n)
			ch <- prometheus.MustNewConstMetric(descEPChanges, counter, float64(sv.Changes), n)
		}
		if cs := s.ConnStats; cs != nil {
			for _, cause := range connstats.Causes {
				ch <- prometheus.MustNewConstMetric(descAbnormal, counter, float64(cs.Abnormal[cause]), n, cause)
			}
			ch <- constHist(descConnectH, cs.Connect, n)
			ch <- constHist(descFirstByte, cs.FirstByte, n)
			ch <- constHist(descRespHdr, cs.ResponseHeader, n)
		}
		e := s.Exit
		ch <- prometheus.MustNewConstMetric(descExitDet, counter, float64(e.DetectionsOK), n, "ok")
		ch <- prometheus.MustNewConstMetric(descExitDet, counter, float64(e.DetectionsFail), n, "error")
		if e.IP != "" {
			ch <- prometheus.MustNewConstMetric(descExitInfo, gauge, 1, n, e.IP, e.Country)
			ch <- prometheus.MustNewConstMetric(descExitAge, gauge, *e.AgeSeconds, n)
			ch <- prometheus.MustNewConstMetric(descExitMism, gauge, b2f(e.CountryMismatch), n)
		}
	}
	ch <- prometheus.MustNewConstMetric(descRetries, counter, float64(c.p.Retries()))
	ch <- prometheus.MustNewConstMetric(descHealthyN, gauge, float64(c.p.HealthyCount()))
}
