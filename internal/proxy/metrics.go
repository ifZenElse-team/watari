package proxy

import (
	"context"
	"log/slog"
	"net"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/upstream"
)

type metrics struct {
	conns  *prometheus.CounterVec
	active *prometheus.GaugeVec
	dialT  *prometheus.HistogramVec
	bytes  *prometheus.CounterVec
	accept *prometheus.CounterVec
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		conns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_proxy_connections_total",
			Help: "Client connections (requests) by outcome: ok, forbidden, port_denied, client_denied, limit, client_limit, no_upstream, timeout, upstream_error, bad_request.",
		}, []string{"proxy", "result"}),
		active: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "watari_proxy_active_connections",
			Help: "Client connections open now.",
		}, []string{"proxy"}),
		dialT: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "watari_proxy_connect_duration_seconds",
			Help:    "Time to connect to the destination through a tunnel (including far-side DNS and a possible retry).",
			Buckets: []float64{.025, .05, .1, .2, .4, .8, 1.6, 3.2, 6.4, 12.8},
		}, []string{"proxy"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_proxy_bytes_total",
			Help: "Bytes through the proxy: up from the client, down to the client (when the connection ends).",
		}, []string{"proxy", "direction"}),
		accept: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_proxy_accept_errors_total",
			Help: "Temporary accept errors (EMFILE etc.) after which accepting is retried with a backoff.",
		}, []string{"proxy"}),
	}
	if reg != nil {
		reg.MustRegister(m.conns, m.active, m.dialT, m.bytes, m.accept)
	}
	return m
}

func (m *metrics) acceptErr(kind string) { m.accept.WithLabelValues(kind).Inc() }

func (m *metrics) conn(kind, result string) { m.conns.WithLabelValues(kind, result).Inc() }

func (m *metrics) dial(kind string, d time.Duration) {
	m.dialT.WithLabelValues(kind).Observe(d.Seconds())
}

// finish does the accounting and writes the log line when a connection or a
// request ends.
//
// Each connection is one info line: client, destination (host:port only, no
// path or parameters), upstream, duration, bytes. This is what tinyproxy wrote
// with LogLevel Info; the volume is hundreds of lines a minute, and without
// this line there is no answer to "which upstream did the request go through
// and why did it fail". Refusals and errors are warn. A tunnelled connection
// also has connect_ms, first_byte_ms (when a byte came from the destination)
// and end (when it ended abnormally after being established: reset, timeout,
// no_data, idle_timeout); a plain HTTP request has response_header_ms.
func (s *Server) finish(kind, method, client, dest, up, result string, start time.Time, upB, downB int64, err error) {
	s.finishWith(nil, kind, method, client, dest, up, result, start, upB, downB, err)
}

// connAttrs are the facts of a tunnelled connection (CONNECT, SOCKS5) for its
// log line, after the relay closed it: the time to connect through the
// tunnel, to the first byte from the destination, and an abnormal end (see
// connstats.Causes).
func connAttrs(c net.Conn, connect time.Duration) []slog.Attr {
	f := upstream.FactsOf(c)
	attrs := []slog.Attr{slog.Int64("connect_ms", connect.Milliseconds())}
	if f.HasFirstByte {
		attrs = append(attrs, slog.Int64("first_byte_ms", f.FirstByte.Milliseconds()))
	}
	if f.End != "" {
		attrs = append(attrs, slog.String("end", f.End))
	}
	return attrs
}

// finishWith is finish with extra fields for the log line.
func (s *Server) finishWith(extra []slog.Attr, kind, method, client, dest, up, result string, start time.Time, upB, downB int64, err error) {
	s.metrics.conn(kind, result)
	if upB > 0 {
		s.metrics.bytes.WithLabelValues(kind, "up").Add(float64(upB))
	}
	if downB > 0 {
		s.metrics.bytes.WithLabelValues(kind, "down").Add(float64(downB))
	}
	level := slog.LevelInfo
	msg := "connection"
	if result != resultOK && result != resultBadRequest {
		level = slog.LevelWarn
		msg = "connection refused or failed"
	}
	if !s.log.Enabled(context.Background(), level) {
		return
	}
	attrs := []slog.Attr{
		slog.String("proxy", kind),
		slog.String("method", method),
		slog.String("client", client),
		slog.String("dest", dest),
		slog.String("result", result),
		slog.Int64("duration_ms", time.Since(start).Milliseconds()),
	}
	if up != "" {
		attrs = append(attrs, slog.String("upstream", up))
	}
	if result == resultOK {
		attrs = append(attrs, slog.Int64("bytes_up", upB), slog.Int64("bytes_down", downB))
	}
	attrs = append(attrs, extra...)
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	s.log.LogAttrs(context.Background(), level, msg, attrs...)
}
