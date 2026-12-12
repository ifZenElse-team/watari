package i18n

// Connection statistics per server (internal/controller/connstats.go): the
// note of a server that stands out, the summaries of the text view and of
// the web UI.
func init() {
	register(EN, "connstats", map[string]string{
		"connstats.note.abnormal_others":   "server {upstream} stands out: {share} of its connections over the last hour ended abnormally after being established ({abnormal} of {total}), the median of the other servers is {baseline}",
		"connstats.note.abnormal_previous": "server {upstream} stands out: {share} of its connections over the last hour ended abnormally after being established ({abnormal} of {total}), {baseline} in the hour before",
		"connstats.note.slow_others":       "server {upstream} stands out: 95% of first bytes from destinations over the last hour came within {p95}, the median of the other servers is {baseline}",
		"connstats.note.slow_previous":     "server {upstream} stands out: 95% of first bytes from destinations over the last hour came within {p95}, {baseline} in the hour before",
		"connstats.seconds":                "{n} s",

		"connstats.summary":          "{established} {n:connection|connections}, ended abnormally {abnormal} ({share}){causes}; first byte p95 {first_byte}, later than 8 s {slow}; connect p95 {connect}",
		"connstats.summary.causes":   ": {list}",
		"connstats.summary.http":     "; HTTP response headers p95 {p95}, later than 8 s {slow}",
		"connstats.cause.reset":      "reset {n}",
		"connstats.cause.timeout":    "timeout {n}",
		"connstats.cause.no_data":    "no answer {n}",
		"connstats.cause.idle":       "idle {n}",
		"connstats.text.last_hour":   "connections over the last hour: {summary}",
		"connstats.text.total":       "connections since the instances started: {summary}",
		"connstats.text.no_data":     "no connection statistics from {instances} (older version)",
		"connstats.ui.last_hour":     "Connections, last hour",
		"connstats.ui.last_5m":       "Connections, last 5 min",
		"connstats.ui.total":         "Connections since start",
		"connstats.ui.no_data":       "No connection statistics",
		"connstats.ui.no_data_from":  "not reported by {instances} (older version)",
		"connstats.ui.stands_out":    "stands out",
		"connstats.ui.cell_hint":     "last hour: {established} connections, {abnormal} ended abnormally, {slow} with the first byte later than 8 s",
		"connstats.ui.cell_abnormal": "{n} ended abnormally in the last hour",
		"connstats.ui.cell_slow":     "{n} with the first byte later than 8 s in the last hour",
	})
}
