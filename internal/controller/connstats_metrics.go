package controller

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/connstats"
)

// Connection statistics as controller metrics (connstats.go). The counters
// and histograms are per instance × upstream, summed from the differences
// between polls since the controller first saw the pair: they only grow,
// whatever the instances' restarts (a pair not seen for an hour is
// forgotten and its series disappear). Labels: instance, upstream, cause,
// le, and watari_instance (= instance, which a scrape renames to
// exported_instance); the instance and upstream sets are those of the
// cluster.

var (
	descConnEstablished = prometheus.NewDesc("watari_controller_tunnel_connections_established_total",
		"Connections established through the tunnel (instance×upstream), counted by the controller from the instances' conn_stats since it first saw the pair.", []string{"instance", "upstream", "watari_instance"}, nil)
	descConnAbnormal = prometheus.NewDesc("watari_controller_tunnel_connections_abnormal_total",
		"Established connections that ended abnormally, by cause: reset, timeout, no_data, idle_timeout (instance×upstream).", []string{"instance", "upstream", "cause", "watari_instance"}, nil)
	descConnConnect = prometheus.NewDesc("watari_controller_tunnel_connect_duration_seconds",
		"Time to establish a connection through the tunnel (instance×upstream).", []string{"instance", "upstream", "watari_instance"}, nil)
	descConnFirstByte = prometheus.NewDesc("watari_controller_tunnel_first_byte_seconds",
		"Time to the first byte from the destination (instance×upstream).", []string{"instance", "upstream", "watari_instance"}, nil)
	descConnRespHdr = prometheus.NewDesc("watari_controller_tunnel_response_header_seconds",
		"Plain HTTP requests: time to the first byte of the response (instance×upstream).", []string{"instance", "upstream", "watari_instance"}, nil)
	descConnStandsOut = prometheus.NewDesc("watari_controller_upstream_stands_out",
		"The server stands out over the last hour (1/0; a note, never a verdict change): kind=abnormal (share of abnormal ends), slow (p95 of the time to the first byte).", []string{"upstream", "kind"}, nil)
)

type connCollector struct{ c *Controller }

func (cc *connCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descConnEstablished, descConnAbnormal, descConnConnect, descConnFirstByte, descConnRespHdr} {
		ch <- d
	}
}

func connHist(d *prometheus.Desc, v *connstats.Vec, h int, lv ...string) prometheus.Metric {
	counts, sum := v.Buckets(h)
	b := make(map[float64]uint64, len(connstats.Buckets))
	var cum uint64
	for i, le := range connstats.Buckets {
		cum += counts[i]
		b[le] = cum
	}
	return prometheus.MustNewConstHistogram(d, v.Count(h), sum, b, lv...)
}

func (cc *connCollector) Collect(ch chan<- prometheus.Metric) {
	view := cc.c.conns.view(cc.c.now())
	for k, p := range view.pairs {
		v := p.total
		ch <- prometheus.MustNewConstMetric(descConnEstablished, prometheus.CounterValue, float64(v.Established()), k.instance, k.upstream, k.instance)
		for i, cause := range connstats.Causes {
			ch <- prometheus.MustNewConstMetric(descConnAbnormal, prometheus.CounterValue, float64(v.Abnormal(i)), k.instance, k.upstream, cause, k.instance)
		}
		ch <- connHist(descConnConnect, &v, connstats.HistConnect, k.instance, k.upstream, k.instance)
		ch <- connHist(descConnFirstByte, &v, connstats.HistFirstByte, k.instance, k.upstream, k.instance)
		ch <- connHist(descConnRespHdr, &v, connstats.HistResponseHeader, k.instance, k.upstream, k.instance)
	}
}

// collectStandsOut adds the stands-out gauge of the servers with
// connection statistics (from the report).
func collectStandsOut(r Report, g func(*prometheus.Desc, float64, ...string)) {
	for _, u := range r.Upstreams {
		if u.ConnStats == nil {
			continue
		}
		for _, kind := range []string{ConnOutlierAbnormal, ConnOutlierSlow} {
			has := false
			for _, o := range u.ConnStats.StandsOut {
				has = has || o.Kind == kind
			}
			g(descConnStandsOut, b2f(has), u.Name, kind)
		}
	}
}
