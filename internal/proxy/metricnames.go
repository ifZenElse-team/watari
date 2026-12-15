package proxy

import "github.com/prometheus/client_golang/prometheus"

// RegisterMetrics registers the proxy's metrics with reg as New does (for
// listing their names: internal/metricnames).
func RegisterMetrics(reg prometheus.Registerer) { newMetrics(reg) }
