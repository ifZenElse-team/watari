package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/ifZenElse-team/watari/internal/metricnames"
)

type metrics struct {
	reg     *prometheus.Registry
	polls   *prometheus.CounterVec
	reloads *prometheus.CounterVec
	waits   *prometheus.CounterVec

	alertAttempts *prometheus.CounterVec
	alertMessages *prometheus.CounterVec
}

func newMetrics(c *Controller) *metrics {
	m := &metrics{
		reg: prometheus.NewRegistry(),
		polls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_controller_polls_total",
			Help: "Polls of instance /status by outcome: ok, error.",
		}, []string{"result"}),
		reloads: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_controller_config_reloads_total",
			Help: "Controller configuration reloads: success, error.",
		}, []string{"result"}),
		waits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_controller_check_waits_total",
			Help: "/check requests with wait by outcome: pass, timeout, cancelled, rejected (over check.max_waiters).",
		}, []string{"result"}),
		alertAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_controller_alert_attempts_total",
			Help: "Attempts to send the alert by path kind (egress_pod, egress_service, direct_dns, fallback, proxy) and outcome (ok, error, rejected — refused by the Bot API).",
		}, []string{"path", "result"}),
		alertMessages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "watari_controller_alert_messages_total",
			Help: "Alert sending rounds by message kind (alarm, repeat, recovery) and outcome (sent, failed).",
		}, []string{"kind", "result"}),
	}
	return m
}

// register registers every metric of the controller with reg: its own,
// the connection manager's (with the agents' metrics) and the scaler's.
func (m *metrics) register(c *Controller, reg prometheus.Registerer) {
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.polls, m.reloads, m.waits, m.alertAttempts, m.alertMessages,
		&snapshotCollector{c: c},
		&connCollector{c: c},
	)
	c.acc.registerMetrics(reg)
	c.scale.registerMetrics(reg)
}

// MetricNames returns the names of the metrics a controller registers (for
// the dashboard and alert tests), from the constructors New uses.
func MetricNames() []string {
	c := &Controller{}
	c.acc = newAccountsManager(c)
	c.scale = newScaler(c)
	defer c.scale.stop()
	var r metricnames.Recorder
	newMetrics(c).register(c, &r)
	return r.Names()
}

func (m *metrics) observeCycle(results []pollResult) {
	for _, r := range results {
		if r.err != nil {
			m.polls.WithLabelValues("error").Inc()
		} else {
			m.polls.WithLabelValues("ok").Inc()
		}
	}
}

func (m *metrics) observeReload(err error) {
	if err != nil {
		m.reloads.WithLabelValues("error").Inc()
		return
	}
	m.reloads.WithLabelValues("success").Inc()
}

// snapshotCollector takes metrics from the same report /status serves: the
// set of series always matches the current set of instances and upstreams.
type snapshotCollector struct{ c *Controller }

var (
	descVerdict = prometheus.NewDesc("watari_controller_verdict",
		"Verdict as a number: 0 — ok, 1 — degraded, 2 — critical, 3 — unknown (no fresh poll cycle). Alarm at >= 2.", nil, nil)
	descIssues = prometheus.NewDesc("watari_controller_issues",
		"issues[] entries by severity: unknown, critical, degraded, warning, note.", []string{"severity"}, nil)
	descInstances = prometheus.NewDesc("watari_controller_instances",
		"Instances: expected, visible (in discovery), reachable (fresh data), ready, missing.", []string{"kind"}, nil)
	descInstExpPending = prometheus.NewDesc("watari_controller_instances_expected_pending",
		"1 while the expected number of instances is not known yet (summary.instances_expected_pending: a new controller has not read its Kubernetes lists); kind=\"expected\" of watari_controller_instances is not reliable then.", nil, nil)
	descRollout = prometheus.NewDesc("watari_controller_rollout_in_progress",
		"1 if instances run different versions (a rolling update is in progress).", nil, nil)
	descPairHealthy = prometheus.NewDesc("watari_controller_upstream_healthy",
		"Health of an instance×upstream pair by fresh data (1/0).", []string{"instance", "upstream", "watari_instance"}, nil)
	descUpHealthyInst = prometheus.NewDesc("watari_controller_upstream_healthy_instances",
		"On how many reachable instances the upstream is healthy.", []string{"upstream"}, nil)
	descUpState = prometheus.NewDesc("watari_controller_upstream_state",
		"Summary state of the upstream (1 for the current one): healthy, partial, down.", []string{"upstream", "state"}, nil)
	descInstUp = prometheus.NewDesc("watari_controller_instance_reachable",
		"Whether the instance has fresh data (1/0).", []string{"instance", "watari_instance"}, nil)
	descInstReady = prometheus.NewDesc("watari_controller_instance_ready",
		"The instance is ready (1/0).", []string{"instance", "watari_instance"}, nil)
	descDataAge = prometheus.NewDesc("watari_controller_instance_data_age_seconds",
		"Age of the instance's last successfully received data.", []string{"instance", "watari_instance"}, nil)
	descPollErr = prometheus.NewDesc("watari_controller_instance_poll_error",
		"The last poll of the instance failed (1/0).", []string{"instance", "watari_instance"}, nil)
	descLastPoll = prometheus.NewDesc("watari_controller_last_poll_timestamp_seconds",
		"End time of the last poll cycle (Unix).", nil, nil)
	descBuild = prometheus.NewDesc("watari_controller_build_info",
		"Controller build version.", []string{"version"}, nil)
	descTunnels = prometheus.NewDesc("watari_controller_tunnels",
		"Tunnels (instance×upstream pairs) of reachable instances by state: healthy, unhealthy, unavailable, unknown, absent.", []string{"state"}, nil)
	descDisc = prometheus.NewDesc("watari_controller_upstream_discrepancy",
		"The upstream has a discrepancy (1/0); it affects the verdict only for kinds in verdict.degrade_on. kind: country_mismatch, exit_ip_changed, exit_ip_split, server_address_split, resolve_error, exit_stale.", []string{"upstream", "kind"}, nil)
	descExitInfo = prometheus.NewDesc("watari_controller_upstream_exit_info",
		"The server's actual exit as reported by instances: address and country in labels (value: on how many instances).", []string{"upstream", "exit_ip", "country"}, nil)
	descAlertActive = prometheus.NewDesc("watari_controller_alert_active",
		"Outage as seen by the alert (1/0).", nil, nil)
	descNode = prometheus.NewDesc("watari_controller_instance_node_info",
		"The instance's cluster node (value is always 1).", []string{"instance", "node", "watari_instance"}, nil)

	descAccLeader = prometheus.NewDesc("watari_controller_accounts_leader",
		"The managed connections manager is on and this controller replica is the leader (makes changes at agents and instances) (1/0).", nil, nil)
	descAccAgentUp = prometheus.NewDesc("watari_controller_accounts_agent_up",
		"The server's bannin agent answered in the last sync (1/0).", []string{"upstream"}, nil)
	descAccSlots = prometheus.NewDesc("watari_controller_accounts_slots",
		"The cluster's slots at the agent: kind=own — all own slots, orphan — unused (to be deleted).", []string{"upstream", "kind"}, nil)
	descAccLease = prometheus.NewDesc("watari_controller_accounts_lease_remaining_seconds",
		"Time left until the nearest lease expiry of a used slot at the agent.", []string{"upstream"}, nil)
	descAccRenew = prometheus.NewDesc("watari_controller_accounts_last_renew_timestamp_seconds",
		"The last successful lease renewal of slots at the agent (Unix).", []string{"upstream"}, nil)
	descAccRefused = prometheus.NewDesc("watari_controller_accounts_agent_refused",
		"The agent answers but does not let this controller in (1 for the current reason, 0 for the other): reason=source (the address the controller connects from is not admitted) or key (its key or identity is not registered).", []string{"upstream", "reason"}, nil)
	descAccSlotRefusals = prometheus.NewDesc("watari_controller_accounts_slot_refusals",
		"Instances whose slots the agent refuses although it knows this controller, by the issue kind of the cause (agent_slot_limit, agent_server_full, agent_cluster_not_allowed, ...).", []string{"upstream", "kind"}, nil)
	descAccAgentSlots = prometheus.NewDesc("watari_controller_accounts_agent_slots",
		"Slots at the agent as it reports them in its list: scope=client — of this controller's clusters, server — of all its clients (agents of 1.8.0 and newer).", []string{"upstream", "scope"}, nil)
	descAccAgentLimit = prometheus.NewDesc("watari_controller_accounts_agent_slots_limit",
		"Slot limit at the agent: scope=client — this controller's (clients[].max_slots), server — peers.max_slots; no series when there is none.", []string{"upstream", "scope"}, nil)
	descAccCert = prometheus.NewDesc("watari_controller_accounts_client_certificate_not_after_timestamp_seconds",
		"Expiry of the controller's client certificate for the agents (Unix).", nil, nil)
	descAccTunnels = prometheus.NewDesc("watari_controller_accounts_tunnels",
		"Tunnels on a managed key of reachable instances by connection state: active, pending_registration, pending_delivery, rejected, unknown.", []string{"state"}, nil)
)

func (s *snapshotCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descVerdict, descIssues, descInstances, descInstExpPending, descRollout, descPairHealthy,
		descUpHealthyInst, descUpState, descInstUp, descInstReady, descDataAge, descPollErr, descLastPoll, descBuild,
		descTunnels, descDisc, descExitInfo, descNode, descAlertActive,
		descAccLeader, descAccAgentUp, descAccSlots, descAccLease, descAccRenew, descAccTunnels, descConnStandsOut,
		descAccRefused, descAccSlotRefusals, descAccAgentSlots, descAccAgentLimit, descAccCert} {
		ch <- d
	}
	for _, d := range scalingDescs {
		ch <- d
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (s *snapshotCollector) Collect(ch chan<- prometheus.Metric) {
	r := s.c.Report()
	g := func(d *prometheus.Desc, v float64, l ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, l...)
	}
	g(descVerdict, map[string]float64{VerdictOK: 0, VerdictDegraded: 1, VerdictCritical: 2, VerdictUnknown: 3}[r.Verdict])
	bySev := map[string]int{}
	for _, is := range r.Issues {
		bySev[is.Severity]++
	}
	for _, sev := range []string{SeverityUnknown, SeverityCritical, SeverityDegraded, SeverityWarning, SeverityNote} {
		g(descIssues, float64(bySev[sev]), sev)
	}
	sm := r.Summary
	g(descInstances, float64(sm.InstancesExpected), "expected")
	g(descInstances, float64(sm.InstancesVisible), "visible")
	g(descInstances, float64(sm.InstancesReachable), "reachable")
	g(descInstances, float64(sm.InstancesReady), "ready")
	g(descInstances, float64(sm.InstancesMissing), "missing")
	g(descInstExpPending, b2f(sm.InstancesExpectedPending))
	g(descRollout, b2f(r.RolloutInProgress))
	g(descAlertActive, b2f(r.Alert.Active))
	g(descBuild, 1, s.c.opt.Version)
	if r.LastPollAt != nil {
		g(descLastPoll, float64(r.LastPollAt.Unix()))
	}
	g(descTunnels, float64(sm.TunnelsHealthy), "healthy")
	g(descTunnels, float64(sm.TunnelsUnhealthy), "unhealthy")
	g(descTunnels, float64(sm.TunnelsUnavailable), "unavailable")
	g(descTunnels, float64(sm.TunnelsUnknown), "unknown")
	g(descTunnels, float64(sm.TunnelsAbsent), "absent")
	for _, u := range r.Upstreams {
		g(descUpHealthyInst, float64(u.HealthyInstances), u.Name)
		for _, st := range []string{UpstreamHealthy, UpstreamPartial, UpstreamDown} {
			g(descUpState, b2f(u.State == st), u.Name, st)
		}
		for _, k := range DiscrepancyKinds {
			has := false
			for _, d := range u.Discrepancies {
				has = has || d.Kind == k
			}
			g(descDisc, b2f(has), u.Name, k)
		}
	}
	if r.Accounts.Enabled {
		g(descAccLeader, b2f(r.Accounts.Leader))
		if t := r.Accounts.ClientCertNotAfter; t != nil {
			g(descAccCert, float64(t.Unix()))
		}
		states := map[string]int{AccountActive: 0, AccountPendingRegistration: 0, AccountPendingDelivery: 0, AccountRejected: 0, AccountUnknown: 0}
		for _, t := range r.Tunnels {
			if t.Account != nil && t.Account.KeySource == "managed" && !t.Stale {
				states[t.Account.State]++
			}
		}
		for st, n := range states {
			g(descAccTunnels, float64(n), st)
		}
		for _, u := range r.Upstreams {
			ag := u.Agent
			if ag == nil {
				continue
			}
			g(descAccAgentUp, b2f(ag.Reachable), u.Name)
			g(descAccRefused, b2f(ag.Refused == refusalSource), u.Name, refusalSource)
			g(descAccRefused, b2f(ag.Refused == refusalKey), u.Name, refusalKey)
			refused := map[string]int{}
			for _, sr := range ag.SlotRefusals {
				refused[sr.Kind] += len(sr.Instances)
			}
			for kind, n := range refused {
				g(descAccSlotRefusals, float64(n), u.Name, kind)
			}
			if lim := ag.Limits; lim != nil {
				g(descAccAgentSlots, float64(lim.Slots), u.Name, "client")
				g(descAccAgentSlots, float64(lim.ServerSlots), u.Name, "server")
				if lim.MaxSlots > 0 {
					g(descAccAgentLimit, float64(lim.MaxSlots), u.Name, "client")
				}
				if lim.ServerMaxSlots > 0 {
					g(descAccAgentLimit, float64(lim.ServerMaxSlots), u.Name, "server")
				}
			}
			g(descAccSlots, float64(ag.Slots), u.Name, "own")
			g(descAccSlots, float64(len(ag.OrphanSlots)), u.Name, "orphan")
			if ag.LeaseExpiresAt != nil {
				g(descAccLease, ag.LeaseExpiresAt.Sub(r.GeneratedAt).Seconds(), u.Name)
			}
			if ag.LastRenewAt != nil {
				g(descAccRenew, float64(ag.LastRenewAt.Unix()), u.Name)
			}
		}
	}
	collectScaling(r, g)
	collectStandsOut(r, g)
	type exitKey struct{ up, ip, country string }
	exits := map[exitKey]int{}
	for _, t := range r.Tunnels {
		if !t.Stale && t.Exit != nil && t.Exit.IP != "" {
			exits[exitKey{t.Upstream, t.Exit.IP, t.Exit.Country}]++
		}
	}
	for k, n := range exits {
		g(descExitInfo, float64(n), k.up, k.ip, k.country)
	}
	for _, in := range r.Instances {
		if in.State == InstanceGone {
			continue
		}
		// watari_instance repeats instance: a scrape gives every target an
		// instance label of its own, which renames this one to
		// exported_instance unless honor_labels is set; watari_instance
		// keeps the name whatever the scrape configuration.
		g(descInstUp, b2f(in.Reachable), in.Name, in.Name)
		if in.Node != "" {
			g(descNode, 1, in.Name, in.Node, in.Name)
		}
		g(descInstReady, b2f(in.Ready), in.Name, in.Name)
		g(descPollErr, b2f(in.PollError != ""), in.Name, in.Name)
		if in.DataAgeSeconds != nil {
			g(descDataAge, *in.DataAgeSeconds, in.Name, in.Name)
		}
		if !in.Reachable {
			continue
		}
		for up, cell := range r.Matrix[in.Name] {
			g(descPairHealthy, b2f(cell.Healthy), in.Name, up, in.Name)
		}
	}
}
