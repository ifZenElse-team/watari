// Package dashboard is the source of the Grafana dashboard of watari: the
// panels and their PromQL are Go values here, and JSON writes the dashboard
// model. The file in the repository (File, shipped by the chart as a
// ConfigMap and imported by hand) is generated from it:
//
//	go generate ./internal/dashboard
//
// A test checks that the file is up to date, that it is a sound dashboard
// model and that every expression names only metrics the components really
// register; the end-to-end run asks a Prometheus every query (Queries).
package dashboard

//go:generate go run ../../hack/dashboard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// File is where the generated dashboard lives, from the repository root.
const File = "charts/watari/dashboards/watari.json"

// UID is the dashboard's uid (stable: links and provisioning use it).
const UID = "watari-egress"

// Expect says whether a query has data in a healthy installation.
type Expect int

const (
	// Data: a healthy installation with traffic returns data (the e2e run
	// asserts it).
	Data Expect = iota
	// OnEvent: data only after an event or in a failure (a refusal, a
	// scaling action, drift); the query must run without error.
	OnEvent
)

// Query is one PromQL target of a panel.
type Query struct {
	Expr   string
	Legend string
	Expect Expect
}

// Panel is a dashboard panel (or a row, Type "row").
type Panel struct {
	Type        string // row, stat, timeseries, table
	Title       string
	Description string
	Unit        string
	W, H        int // width (of 24) and height; a row is full width
	Queries     []Query
	Verdict     bool // value mappings of watari_controller_verdict
	Instant     bool // instant queries (tables)
	Min, Max    *float64
}

// Variable is a templating variable over a label (label_values).
type Variable struct {
	Name, Label, Metric, LabelName string
}

// Selectors used by the queries. The labels namespace and
// app_kubernetes_io_instance (the Egress object) come from the scrape (the
// chart's PodMonitor, the plain Prometheus configuration in
// docs/operator.md, or annotation discovery with labelmap); upstream and
// watari_instance from the controller; pod from the scrape of an instance.
const (
	by     = "namespace, app_kubernetes_io_instance"
	selObj = `namespace=~"$namespace", app_kubernetes_io_instance=~"$egress"`
	srv    = selObj + `, upstream=~"$server"`
	inst   = selObj + `, watari_instance=~"$instance"`
	// instPods are the pods of the instances selected by $instance (the
	// instance names, watari_instance), for the metrics of the instances
	// themselves, which carry the pod label of their scrape. An instance's
	// name is its pod's name in the StatefulSet mode but its node's name in
	// the DaemonSet mode (#101), so the pods are found by the instance's own
	// watari_build_info, whose instance label is the instance name: a scrape
	// renames it to exported_instance (honor_labels: true keeps it as
	// instance; the scrape's own instance, an address, does not match a
	// name). The pod itself matching the name is kept for instances without
	// it.
	instPods = `(max by (namespace, app_kubernetes_io_instance, pod) (watari_build_info{` + selObj + `, exported_instance=~"$instance"}` +
		` or watari_build_info{` + selObj + `, instance=~"$instance"} or watari_build_info{` + selObj + `, pod=~"$instance"}))`
	legObj = "{{namespace}}/{{app_kubernetes_io_instance}}"
	rate   = "[$__rate_interval]"
	// leaderRate is the range of a counter that only the leading
	// controller serves (the agents' bannin_*): the series are merged
	// across the controller pods (max by, without pod) before rate, so a
	// leader change, which moves them to another pod, neither doubles nor
	// halves the rate. A fixed window: the controller reads the agents
	// once a minute, so the counters step once a minute, and a window of
	// $__rate_interval (four scrape intervals) can hold a single step.
	leaderRate = "[5m:30s]"
)

// ofPods limits expr, series of the instances' own metrics (by their pod
// label), to the instances selected by $instance (instPods).
func ofPods(expr string) string {
	return `(` + expr + ` and on (namespace, app_kubernetes_io_instance, pod) ` + instPods + `)`
}

// ctlRate is the per-second rate of a counter that every controller replica
// serves with the same value (watari_controller_tunnel_*: each replica
// counts from the instances' answers): the rate is taken per series and the
// replicas are merged by max (without pod and instance, which name the
// replica) before any sum, so two replicas do not double it (#101). keep
// are the labels to keep besides the object's.
func ctlRate(metric, sel, keep string) string {
	return `max by (` + by + `, ` + keep + `) (rate(` + metric + `{` + sel + `}` + rate + `))`
}

// Variables of the dashboard (besides the data source).
var Variables = []Variable{
	{Name: "namespace", Label: "Namespace", Metric: "watari_controller_verdict", LabelName: "namespace"},
	{Name: "egress", Label: "Egress", Metric: `watari_controller_verdict{namespace=~"$namespace"}`, LabelName: "app_kubernetes_io_instance"},
	{Name: "server", Label: "Server", Metric: `watari_controller_upstream_state{` + selObj + `}`, LabelName: "upstream"},
	{Name: "instance", Label: "Instance", Metric: `watari_controller_instance_ready{` + selObj + `}`, LabelName: "watari_instance"},
}

func row(title string) Panel { return Panel{Type: "row", Title: title} }

func q(expr, legend string) Query { return Query{Expr: expr, Legend: legend} }

func ev(expr, legend string) Query { return Query{Expr: expr, Legend: legend, Expect: OnEvent} }

func f(v float64) *float64 { return &v }

// Panels are the dashboard's panels in order.
func Panels() []Panel {
	return []Panel{
		row("Overview"),
		{Type: "stat", Title: "Verdict", W: 6, H: 5, Verdict: true,
			Description: "The controller's verdict of each Egress object: ok, degraded, critical, unknown (no fresh poll cycle).",
			Queries:     []Query{q(`max by (`+by+`) (watari_controller_verdict{`+selObj+`})`, legObj)}},
		{Type: "stat", Title: "Instances ready / expected", W: 6, H: 5,
			Description: "Ready instances and the expected number; the expected number is left out while a new controller has not read its Kubernetes lists yet (watari_controller_instances_expected_pending).",
			Queries: []Query{
				q(`max by (`+by+`) (watari_controller_instances{`+selObj+`, kind="ready"})`, legObj+" ready"),
				q(`max by (`+by+`) (watari_controller_instances{`+selObj+`, kind="expected"}) unless on (`+by+`) (max by (`+by+`) (watari_controller_instances_expected_pending{`+selObj+`}) == 1)`, legObj+" expected"),
			}},
		{Type: "stat", Title: "Servers by state", W: 6, H: 5,
			Description: "Servers (spec.servers) of the selected objects by their summary state: healthy, partial, down.",
			Queries:     []Query{q(`count by (state) (max by (`+by+`, upstream, state) (watari_controller_upstream_state{`+srv+`}) == 1)`, "{{state}}")}},
		{Type: "stat", Title: "Issues", W: 6, H: 5,
			Description: "Entries of status issues[] by severity (the web UI and /status list them).",
			Queries:     []Query{q(`sum by (severity) (max by (`+by+`, severity) (watari_controller_issues{`+selObj+`}))`, "{{severity}}")}},
		{Type: "timeseries", Title: "Traffic through the proxies", W: 8, H: 8, Unit: "Bps",
			Description: "Bytes through the HTTP and SOCKS5 proxies of the instances: up from the clients, down to them (counted when a connection ends).",
			Queries:     []Query{q(`sum by (`+by+`, direction) (rate(watari_proxy_bytes_total{`+selObj+`}`+rate+`))`, legObj+" {{direction}}")}},
		{Type: "timeseries", Title: "Client requests by result", W: 8, H: 8, Unit: "reqps",
			Queries: []Query{q(`sum by (`+by+`, result) (rate(watari_proxy_connections_total{`+selObj+`}`+rate+`))`, legObj+" {{result}}")}},
		{Type: "timeseries", Title: "Errors", W: 8, H: 8, Unit: "reqps",
			Description: "Refused or failed client requests by result, and connections that failed because of a tunnel (DNS or TCP through it; destination failures excluded).",
			Queries: []Query{
				ev(`sum by (`+by+`, result) (rate(watari_proxy_connections_total{`+selObj+`, result!="ok"}`+rate+`))`, legObj+" {{result}}"),
				q(`sum by (`+by+`, upstream) (rate(watari_upstream_connection_failures_total{`+srv+`}`+rate+`))`, legObj+" tunnel {{upstream}}"),
			}},

		row("Objects"),
		{Type: "timeseries", Title: "Verdict over time", W: 8, H: 7, Verdict: true, Min: f(0), Max: f(3),
			Queries: []Query{q(`max by (`+by+`) (watari_controller_verdict{`+selObj+`})`, legObj)}},
		{Type: "timeseries", Title: "Tunnels by state", W: 8, H: 7,
			Description: "Instance × server pairs of the reachable instances by state.",
			Queries:     []Query{q(`max by (`+by+`, state) (watari_controller_tunnels{`+selObj+`})`, legObj+" {{state}}")}},
		{Type: "timeseries", Title: "Discrepancies", W: 8, H: 7,
			Description: "Servers with a discrepancy (country_mismatch, exit_ip_changed, exit_ip_split, server_address_split, resolve_error, exit_stale); a note unless verdict.degradeOn names the kind.",
			Queries:     []Query{ev(`max by (`+by+`, upstream, kind) (watari_controller_upstream_discrepancy{`+srv+`}) > 0`, legObj+" {{upstream}} {{kind}}")}},
		{Type: "timeseries", Title: "Status polls of the instances", W: 8, H: 7, Unit: "ops",
			Description: "The controller's polls of the instances' /status by result. Brief rises of errors during a rollout are expected: the instances being stopped stop answering (no alert uses this rate).",
			Queries:     []Query{q(`sum by (`+by+`, result) (rate(watari_controller_polls_total{`+selObj+`}`+rate+`))`, legObj+" {{result}}")}},
		{Type: "timeseries", Title: "Configuration reload failing", W: 8, H: 7, Min: f(0), Max: f(1),
			Description: "1: the instance's last reload of its configuration or key files failed (it runs on the previous ones).",
			Queries:     []Query{q(`max by (`+by+`, pod) (1 - watari_config_last_reload_success{`+selObj+`})`, legObj+" {{pod}}")}},
		{Type: "table", Title: "Versions", W: 8, H: 7, Instant: true,
			Queries: []Query{
				q(`max by (`+by+`, version) (watari_controller_build_info{`+selObj+`})`, "controller"),
				q(`count by (`+by+`, version) (watari_build_info{`+selObj+`})`, "instances"),
			}},

		row("Servers"),
		{Type: "timeseries", Title: "Healthy instances per server", W: 8, H: 7,
			Queries: []Query{q(`max by (`+by+`, upstream) (watari_controller_upstream_healthy_instances{`+srv+`})`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Connections established per server", W: 8, H: 7, Unit: "cps",
			Queries: []Query{q(`sum by (`+by+`, upstream) (`+ctlRate("watari_controller_tunnel_connections_established_total", srv, "watari_instance, upstream")+`)`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Abnormal ends, share of established", W: 8, H: 7, Unit: "percentunit",
			Description: "Established connections that ended abnormally (reset, timeout, no_data, idle_timeout) per connection established, by server.",
			Queries: []Query{q(`sum by (`+by+`, upstream) (`+ctlRate("watari_controller_tunnel_connections_abnormal_total", srv, "watari_instance, upstream, cause")+`)`+
				` / sum by (`+by+`, upstream) (`+ctlRate("watari_controller_tunnel_connections_established_total", srv, "watari_instance, upstream")+`)`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Time to the first byte, p95", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`histogram_quantile(0.95, sum by (`+by+`, upstream, le) (`+ctlRate("watari_controller_tunnel_first_byte_seconds_bucket", srv, "watari_instance, upstream, le")+`))`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Connect time through the tunnel, p95", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`histogram_quantile(0.95, sum by (`+by+`, upstream, le) (`+ctlRate("watari_controller_tunnel_connect_duration_seconds_bucket", srv, "watari_instance, upstream, le")+`))`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Servers standing out", W: 8, H: 7, Min: f(0), Max: f(1),
			Description: "1: the server stands out among the object's servers over the last hour (abnormal: share of abnormal ends; slow: p95 of the time to the first byte). A note, never a verdict change.",
			Queries:     []Query{q(`max by (`+by+`, upstream, kind) (watari_controller_upstream_stands_out{`+srv+`})`, legObj+" {{upstream}} {{kind}}")}},
		{Type: "timeseries", Title: "Probe latency", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`max by (`+by+`, upstream) (watari_upstream_probe_latency_seconds{`+srv+`})`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Payload per server", W: 8, H: 7, Unit: "Bps",
			Queries: []Query{q(`sum by (`+by+`, upstream, direction) (rate(watari_upstream_bytes_total{`+srv+`}`+rate+`))`, legObj+" {{upstream}} {{direction}}")}},
		{Type: "timeseries", Title: "Seconds since the last handshake", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`max by (`+by+`, upstream) (watari_upstream_handshake_age_seconds{`+srv+`})`, legObj+" {{upstream}}")}},
		{Type: "table", Title: "Exit addresses", W: 24, H: 6, Instant: true,
			Description: "The servers' actual exits as the instances detect them (value: on how many instances).",
			Queries:     []Query{ev(`max by (`+by+`, upstream, exit_ip, country) (watari_controller_upstream_exit_info{`+srv+`})`, "")}},

		row("Instances"),
		{Type: "timeseries", Title: "Instances ready", W: 8, H: 7, Min: f(0), Max: f(1),
			Queries: []Query{q(`max by (`+by+`, watari_instance) (watari_controller_instance_ready{`+inst+`})`, legObj+" {{watari_instance}}")}},
		{Type: "timeseries", Title: "Age of the instances' data", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`max by (`+by+`, watari_instance) (watari_controller_instance_data_age_seconds{`+inst+`})`, legObj+" {{watari_instance}}")}},
		{Type: "timeseries", Title: "Open client connections", W: 8, H: 7,
			Queries: []Query{q(`sum by (`+by+`, pod) `+ofPods(`watari_proxy_active_connections{`+selObj+`}`), legObj+" {{pod}}")}},
		{Type: "timeseries", Title: "Tunnel health per instance and server", W: 8, H: 7, Min: f(0), Max: f(1),
			Queries: []Query{q(`min by (`+by+`, watari_instance, upstream) (watari_controller_upstream_healthy{`+inst+`, upstream=~"$server"})`, legObj+" {{watari_instance}} {{upstream}}")}},
		{Type: "timeseries", Title: "Abnormal ends per instance", W: 8, H: 7, Unit: "cps",
			Queries: []Query{q(`sum by (`+by+`, watari_instance, cause) (`+ctlRate("watari_controller_tunnel_connections_abnormal_total", inst, "watari_instance, upstream, cause")+`)`, legObj+" {{watari_instance}} {{cause}}")}},
		{Type: "timeseries", Title: "Retries through another tunnel", W: 8, H: 7, Unit: "cps",
			Queries: []Query{q(`sum by (`+by+`, pod) `+ofPods(`rate(watari_dial_retries_total{`+selObj+`}`+rate+`)`), legObj+" {{pod}}")}},
		{Type: "table", Title: "Nodes", W: 24, H: 6, Instant: true,
			Queries: []Query{q(`max by (`+by+`, watari_instance, node) (watari_controller_instance_node_info{`+inst+`})`, "")}},

		row("Rollout and scaling"),
		{Type: "timeseries", Title: "Rollout phase", W: 8, H: 7, Min: f(0), Max: f(1),
			Description: "status.rollout.phase over time (1 while the phase holds): pending is the short convergence at the start of a rollout (not a block), blocked a real block, waiting_promotion a verified canary waiting for promotion.",
			Queries:     []Query{q(`max by (`+by+`, phase) (watari_controller_rollout_phase{`+selObj+`})`, legObj+" {{phase}}")}},
		{Type: "timeseries", Title: "Rollout: instances updated / total", W: 8, H: 7,
			Queries: []Query{q(`max by (`+by+`, kind) (watari_controller_rollout_copies{`+selObj+`})`, legObj+" {{kind}}")}},
		{Type: "timeseries", Title: "Instances: desired and actual", W: 8, H: 7,
			Queries: []Query{
				q(`max by (`+by+`) (watari_controller_scaling_desired{`+selObj+`})`, legObj+" desired"),
				q(`max by (`+by+`, kind) (watari_controller_scaling_replicas{`+selObj+`, kind=~"spec|ready"})`, legObj+" {{kind}}"),
			}},
		{Type: "timeseries", Title: "Scaling actions", W: 8, H: 7,
			Queries: []Query{ev(`sum by (`+by+`, action, result) (increase(watari_controller_scaling_actions_total{`+selObj+`}`+rate+`))`, legObj+" {{action}} {{result}}")}},
		{Type: "timeseries", Title: "Scaling postponed", W: 8, H: 7,
			Description: "A change of the number of instances is needed but postponed, by reason (the blocked_by code).",
			Queries:     []Query{ev(`max by (`+by+`, reason) (watari_controller_scaling_blocked{`+selObj+`})`, legObj+" {{reason}}")}},
		{Type: "timeseries", Title: "Kubernetes API available to the controller", W: 8, H: 7, Min: f(0), Max: f(1),
			Queries: []Query{q(`max by (`+by+`) (watari_controller_scaling_api_up{`+selObj+`})`, legObj)}},

		row("Agents (bannin)"),
		{Type: "timeseries", Title: "Agent answers", W: 8, H: 7, Min: f(0), Max: f(1),
			Queries: []Query{q(`max by (`+by+`, upstream) (watari_controller_accounts_agent_up{`+srv+`})`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Agent refuses the cluster", W: 8, H: 7, Min: f(0), Max: f(1),
			Description: "1: the agent answers but does not let the controller in: reason source (its address is not admitted) or key (it is not registered). The status of the object has the command for the server.",
			Queries:     []Query{q(`max by (`+by+`, upstream, reason) (watari_controller_accounts_agent_refused{`+srv+`})`, legObj+" {{upstream}} {{reason}}")}},
		{Type: "timeseries", Title: "Slots and limits at the agents", W: 8, H: 7,
			Description: "Slots at the agent (scope client: this object's cluster; server: all clients) and the limits (clients[].max_slots, peers.max_slots).",
			Queries: []Query{
				q(`max by (`+by+`, upstream, scope) (watari_controller_accounts_agent_slots{`+srv+`})`, legObj+" {{upstream}} slots {{scope}}"),
				q(`max by (`+by+`, upstream, scope) (watari_controller_accounts_agent_slots_limit{`+srv+`})`, legObj+" {{upstream}} limit {{scope}}"),
			}},
		{Type: "timeseries", Title: "Own and orphan slots", W: 8, H: 7,
			Queries: []Query{q(`max by (`+by+`, upstream, kind) (watari_controller_accounts_slots{`+srv+`})`, legObj+" {{upstream}} {{kind}}")}},
		{Type: "timeseries", Title: "Slots refused", W: 8, H: 7,
			Description: "Instances whose slots the agent refuses although it knows the controller, by cause (agent_slot_limit, agent_server_full, ...).",
			Queries:     []Query{ev(`max by (`+by+`, upstream, kind) (watari_controller_accounts_slot_refusals{`+srv+`})`, legObj+" {{upstream}} {{kind}}")}},
		{Type: "timeseries", Title: "Lease remaining", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`min by (`+by+`, upstream) (watari_controller_accounts_lease_remaining_seconds{`+srv+`})`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Calls to the agents", W: 8, H: 7, Unit: "ops",
			Queries: []Query{q(`sum by (`+by+`, upstream, op, result) (rate(watari_controller_accounts_operations_total{`+srv+`}`+rate+`))`, legObj+" {{upstream}} {{op}} {{result}}")}},
		{Type: "timeseries", Title: "Agent: this cluster's operations", W: 8, H: 7, Unit: "ops",
			Description: "As the agent counts them (agents of 1.10.0 and newer, through the leading controller: the series move to another pod when the leader changes, so they are merged across pods before rate).",
			Queries:     []Query{q(`rate((max by (`+by+`, upstream, op, result) (bannin_client_operations_total{`+srv+`}))`+leaderRate+`)`, legObj+" {{upstream}} {{op}} {{result}}")}},
		{Type: "timeseries", Title: "Agent: this cluster's refused requests", W: 8, H: 7, Unit: "reqps",
			Queries: []Query{ev(`rate((max by (`+by+`, upstream, reason) (bannin_client_rejected_total{`+srv+`}))`+leaderRate+`)`, legObj+" {{upstream}} {{reason}}")}},
		{Type: "timeseries", Title: "Agent: slots of this cluster and its limit", W: 8, H: 7,
			Queries: []Query{
				q(`max by (`+by+`, upstream) (bannin_client_slots{`+srv+`})`, legObj+" {{upstream}} slots"),
				q(`max by (`+by+`, upstream) (bannin_client_slots_limit{`+srv+`})`, legObj+" {{upstream}} limit (0: none)"),
			}},
		{Type: "timeseries", Title: "Agent: since its last successful reconciliation", W: 8, H: 7, Unit: "s",
			Queries: []Query{q(`time() - max by (`+by+`, upstream) (bannin_reconcile_last_success_timestamp_seconds{`+srv+`} > 0)`, legObj+" {{upstream}}")}},
		{Type: "timeseries", Title: "Agent: read-only and drift", W: 8, H: 7,
			Queries: []Query{
				q(`max by (`+by+`, upstream) (bannin_read_only{`+srv+`})`, legObj+" {{upstream}} read-only"),
				ev(`max by (`+by+`, upstream, kind) (bannin_drift{`+srv+`})`, legObj+" {{upstream}} drift {{kind}}"),
			}},
		{Type: "timeseries", Title: "Certificates expire in", W: 12, H: 7, Unit: "s",
			Description: "The controller's client certificate for the agents, and each agent's server certificate (pinned mode: year 9999).",
			Queries: []Query{
				q(`min by (`+by+`) (watari_controller_accounts_client_certificate_not_after_timestamp_seconds{`+selObj+`}) - time()`, legObj+" controller"),
				q(`max by (`+by+`, upstream) (bannin_tls_certificate_not_after_timestamp_seconds{`+srv+`}) - time()`, legObj+" agent {{upstream}}"),
			}},
		{Type: "table", Title: "Agent versions", W: 12, H: 7, Instant: true,
			Queries: []Query{q(`max by (`+by+`, upstream, version) (bannin_build_info{`+srv+`})`, "")}},

		row("Operator"),
		{Type: "stat", Title: "Operator leader", W: 6, H: 5,
			Description: "Operator replicas that are the leader (1 expected): without one the objects are not reconciled, while the proxies keep working.",
			Queries:     []Query{q(`sum by (namespace) (watari_operator_leader)`, "{{namespace}}")}},
		{Type: "stat", Title: "Egress objects", W: 6, H: 5,
			Queries: []Query{q(`max by (namespace) (watari_operator_egresses)`, "{{namespace}}")}},
		{Type: "timeseries", Title: "Reconciliations", W: 6, H: 5, Unit: "ops",
			Queries: []Query{q(`sum by (namespace, result) (rate(watari_operator_reconciles_total`+rate+`))`, "{{namespace}} {{result}}")}},
		{Type: "table", Title: "Operator version", W: 6, H: 5, Instant: true,
			Queries: []Query{q(`max by (namespace, version) (watari_operator_build_info)`, "")}},
	}
}

// Queries returns every query of the dashboard (panels in order) and the
// variables' queries as PromQL (label_values(m, l) as count by (l) (m)).
func Queries() []Query {
	var out []Query
	for _, v := range Variables {
		out = append(out, Query{Expr: fmt.Sprintf("count by (%s) (%s)", v.LabelName, v.Metric), Legend: "variable " + v.Name})
	}
	for _, p := range Panels() {
		out = append(out, p.Queries...)
	}
	return out
}

// JSON returns the dashboard model, indented, with a final newline.
func JSON() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(model()); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

type obj = map[string]any

var ds = obj{"type": "prometheus", "uid": "${datasource}"}

func model() obj {
	var panels []obj
	id, x, y, rowH := 0, 0, 0, 0
	for _, p := range Panels() {
		id++
		if p.Type == "row" {
			if x > 0 {
				y += rowH
			}
			x, rowH = 0, 0
			panels = append(panels, obj{"id": id, "type": "row", "title": p.Title, "collapsed": false,
				"gridPos": obj{"h": 1, "w": 24, "x": 0, "y": y}, "panels": []obj{}})
			y++
			continue
		}
		if x+p.W > 24 {
			x, y, rowH = 0, y+rowH, 0
		}
		panels = append(panels, panel(id, p, x, y))
		x += p.W
		rowH = max(rowH, p.H)
	}
	vars := []obj{{"name": "datasource", "label": "Data source", "type": "datasource", "query": "prometheus",
		"current": obj{}, "hide": 0, "includeAll": false, "multi": false, "options": []obj{}, "refresh": 1, "regex": ""}}
	for _, v := range Variables {
		def := fmt.Sprintf("label_values(%s, %s)", v.Metric, v.LabelName)
		vars = append(vars, obj{"name": v.Name, "label": v.Label, "type": "query", "datasource": ds,
			"definition": def, "query": obj{"query": def, "refId": "PrometheusVariableQueryEditor-VariableQuery"},
			"current": obj{}, "hide": 0, "includeAll": true, "allValue": ".*", "multi": true, "options": []obj{},
			"refresh": 2, "regex": "", "sort": 1})
	}
	return obj{
		"annotations": obj{"list": []obj{{"builtIn": 1, "datasource": obj{"type": "grafana", "uid": "-- Grafana --"},
			"enable": true, "hide": true, "iconColor": "rgba(0, 211, 255, 1)", "name": "Annotations & Alerts", "type": "dashboard"}}},
		"description":   "watari: Egress objects, their servers, instances and bannin agents (generated by internal/dashboard; docs/operator.md, \"Metrics\").",
		"editable":      true,
		"graphTooltip":  1,
		"id":            nil,
		"links":         []obj{},
		"panels":        panels,
		"refresh":       "1m",
		"schemaVersion": 39,
		"tags":          []string{"watari"},
		"templating":    obj{"list": vars},
		"time":          obj{"from": "now-6h", "to": "now"},
		"timepicker":    obj{},
		"timezone":      "",
		"title":         "watari",
		"uid":           UID,
		"version":       1,
	}
}

var verdictMappings = []obj{{"type": "value", "options": obj{
	"0": obj{"text": "ok", "color": "green", "index": 0},
	"1": obj{"text": "degraded", "color": "orange", "index": 1},
	"2": obj{"text": "critical", "color": "red", "index": 2},
	"3": obj{"text": "unknown", "color": "purple", "index": 3},
}}}

func panel(id int, p Panel, x, y int) obj {
	defaults := obj{"mappings": []obj{}, "color": obj{"mode": "palette-classic"},
		"thresholds": obj{"mode": "absolute", "steps": []obj{{"color": "green", "value": nil}}}}
	if p.Unit != "" {
		defaults["unit"] = p.Unit
	}
	if p.Min != nil {
		defaults["min"] = *p.Min
	}
	if p.Max != nil {
		defaults["max"] = *p.Max
	}
	if p.Verdict {
		defaults["mappings"] = verdictMappings
		defaults["color"] = obj{"mode": "thresholds"}
		defaults["thresholds"] = obj{"mode": "absolute", "steps": []obj{
			{"color": "green", "value": nil}, {"color": "orange", "value": 1}, {"color": "red", "value": 2}, {"color": "purple", "value": 3}}}
	}
	var targets []obj
	for i, t := range p.Queries {
		tg := obj{"datasource": ds, "expr": t.Expr, "legendFormat": t.Legend, "refId": string(rune('A' + i))}
		if p.Instant {
			tg["instant"], tg["range"], tg["format"] = true, false, "table"
		} else {
			tg["instant"], tg["range"] = false, true
		}
		targets = append(targets, tg)
	}
	out := obj{"id": id, "type": p.Type, "title": p.Title, "datasource": ds,
		"gridPos":     obj{"h": p.H, "w": p.W, "x": x, "y": y},
		"fieldConfig": obj{"defaults": defaults, "overrides": []obj{}}, "targets": targets}
	if p.Description != "" {
		out["description"] = p.Description
	}
	switch p.Type {
	case "stat":
		out["options"] = obj{"reduceOptions": obj{"calcs": []string{"lastNotNull"}, "fields": "", "values": false},
			"colorMode": "value", "graphMode": "none", "textMode": "value_and_name", "orientation": "auto", "justifyMode": "auto"}
	case "timeseries":
		out["options"] = obj{"legend": obj{"displayMode": "list", "placement": "bottom", "showLegend": true},
			"tooltip": obj{"mode": "multi", "sort": "desc"}}
	case "table":
		out["options"] = obj{"showHeader": true, "cellHeight": "sm"}
		out["transformations"] = []obj{{"id": "merge", "options": obj{}},
			{"id": "organize", "options": obj{"excludeByName": obj{"Time": true}}}}
	}
	return out
}

// Selector renders the dashboard variables for a query outside Grafana:
// every $variable matches anything (the "All" value), $__rate_interval is
// rateInterval.
func Selector(expr, rateInterval string) string {
	expr = strings.ReplaceAll(expr, "$__rate_interval", rateInterval)
	for _, v := range Variables {
		expr = strings.ReplaceAll(expr, "$"+v.Name, ".*")
	}
	return expr
}
