package controller

import (
	"cmp"
	"fmt"
	"math"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/oneline"
)

// SchemaVersion is the version of the controller's GET /status contract
// (see docs/reference.md, "The GET /status contract").
const SchemaVersion = 3

// Verdicts.
const (
	VerdictOK       = "ok"       // all expected instances are present and ready, every upstream is healthy on all of them
	VerdictDegraded = "degraded" // egress works, but something is wrong
	VerdictCritical = "critical" // no ready instance or no healthy tunnel at all
	VerdictUnknown  = "unknown"  // the controller has no fresh completed poll cycle, or has just started and no instance has answered it yet: the state is unknown
)

// Severity of an issues[] entry: which verdict it causes (note: none).
const (
	SeverityUnknown  = VerdictUnknown
	SeverityCritical = VerdictCritical
	SeverityDegraded = VerdictDegraded
	// SeverityWarning is a warning about the configuration: more visible
	// than a note, but it does not change the verdict (the service is fine,
	// the configuration needs attention).
	SeverityWarning = "warning"
	SeverityNote    = "note"
)

// Kinds of issues[] entries (stable codes; the list is in docs/reference.md,
// "Verdict").
const (
	// unknown
	IssueNoPollYet   = "no_poll_yet"   // no poll cycle has completed yet
	IssuePollStalled = "poll_stalled"  // the poll cycle has not completed for longer than poll.unknown_after
	IssueNoAnswerYet = "no_answer_yet" // the controller has just started and no instance has answered it yet (at most poll.stale_after)
	// IssueTunnelsStarting: no tunnel is healthy, but none has ever been
	// healthy since the start or since the agent admitted the cluster: the
	// slots are being issued and the tunnels are coming up (at most
	// tunnelsStartWindow); not an outage yet.
	IssueTunnelsStarting = "tunnels_starting"
	// IssueListsPending: the controller has just started and has not read
	// its lists from the Kubernetes API yet, and an instance has a problem
	// that the lists may show to be part of a planned change (stopping,
	// not ready, missing…): not known yet (listsStarting, applyListsStarting).
	IssueListsPending = "lists_pending"
	// IssueDiscoveryPending: the controller has just started and its
	// discovery has not found a single instance yet — DNS failed (its
	// network may not be ready in the first seconds of the pod) or returned
	// no address (#82); at most poll.stale_after from the start, then
	// no_instances. A controller that has found instances once reports
	// no_instances at once, as before.
	IssueDiscoveryPending = "discovery_pending"
	// critical
	IssueNoInstances          = "no_instances"           // discovery has no address at all
	IssueNoInstancesReachable = "no_instances_reachable" // no instance has fresh data
	IssueNoHealthyTunnels     = "no_healthy_tunnels"     // no instance is ready or there are 0 healthy tunnels
	// degraded
	IssueInstancesMissing      = "instances_missing"       // fewer than expected_instances are visible
	IssueInstanceUnreachable   = "instance_unreachable"    // the instance's data is older than stale_after
	IssueInstanceNeverAnswered = "instance_never_answered" // the address has never answered
	IssueInstanceStopping      = "instance_stopping"       // the instance is shutting down
	IssueInstanceNotReady      = "instance_not_ready"      // the instance has no healthy tunnels
	IssueUpstreamPartial       = "upstream_partial"        // the upstream is unhealthy on some instances
	IssueUpstreamDown          = "upstream_down"           // the upstream is unhealthy on all of them
	IssueUpstreamNotConfigured = "upstream_not_configured" // an upstream from the controller's list is on no instance
	// note
	IssueRolloutInProgress     = "rollout_in_progress"     // instances run different versions
	IssueInstancesExtra        = "instances_extra"         // more than expected_instances are visible
	IssueInstancePollFailed    = "instance_poll_failed"    // the last poll failed, the data is still fresh
	IssueInstanceGone          = "instance_gone"           // the address dropped out of discovery
	IssueDuplicateName         = "duplicate_instance_name" // one name answers from two addresses
	IssueInstanceNameMismatch  = "instance_name_mismatch"  // the name in DNS and in the instance's answer differ
	IssueDiscoveryError        = "discovery_error"         // DNS error, the address list is the previous one
	IssueDiscoveryNoNames      = "discovery_no_names"      // SRV gave no pod names, discovery by addresses
	IssueControllerConfigError = "controller_config_error" // the new controller configuration is not applied
	IssueControllerConfigSplit = "controller_config_split" // note: controller replicas have different configurations (they arrive at different times)
	IssueConfigUnknownKeys     = "config_unknown_keys"     // note: the controller or instances ignore configuration keys their version does not know
	IssueNotifyRestartNeeded   = "notify_restart_needed"   // note: instances run another notify.queue than configured until restarted
)

// Instance states in the report.
const (
	InstanceReady       = "ready"       // fresh data, ready (has a healthy tunnel)
	InstanceNotReady    = "not_ready"   // fresh data, no healthy tunnel at all
	InstanceStopping    = "stopping"    // shutting down
	InstanceUnreachable = "unreachable" // no fresh data: silent for longer than poll.stale_after or never answered
	InstanceGone        = "gone"        // dropped out of discovery (pod deleted); shown until poll.forget_after
)

// Where an instance's name comes from (instances[].name_source).
const (
	NameFromStatus  = "status"  // from the instance's /status answer
	NameFromDNS     = "dns"     // from the SRV record (the instance has not answered yet)
	NameFromAddress = "address" // no name, name = address
)

// Upstream states in the report (summarized over instances).
const (
	UpstreamHealthy = "healthy" // healthy on all reachable instances
	UpstreamPartial = "partial" // healthy on some
	UpstreamDown    = "down"    // healthy on none (or no data)
)

// CellAbsent: the instance has no such upstream (it is not in its
// configuration). The other cell states are the instance's: healthy,
// unhealthy, unavailable (tunnel not up), unknown (the first probe has not
// completed yet).
const CellAbsent = "absent"

// Discrepancy kinds (upstreams[].discrepancies[].kind and issues[].kind). A
// note by default; verdict.degrade_on turns the chosen kinds into degraded.
const (
	DiscCountryMismatch = "country_mismatch"     // the actual exit country is not the expected one
	DiscExitIPChanged   = "exit_ip_changed"      // the exit address changed (within the last day)
	DiscExitIPSplit     = "exit_ip_split"        // instances exit through one server from different addresses
	DiscServerSplit     = "server_address_split" // instances have different addresses for one server
	DiscResolveError    = "resolve_error"        // the server name does not resolve (the tunnel runs on the last address)
	DiscExitStale       = "exit_stale"           // exit information is stale (detection fails)
)

// DiscrepancyKinds lists all discrepancy kinds (for metrics and config
// validation).
var DiscrepancyKinds = []string{DiscCountryMismatch, DiscExitIPChanged, DiscExitIPSplit,
	DiscServerSplit, DiscResolveError, DiscExitStale}

// exitChangeWindow is how long an exit address change stays among the
// discrepancies.
const exitChangeWindow = 24 * time.Hour

// Report is the controller's GET /status answer (the contract is in
// docs/reference.md, "The GET /status contract"). Its human-readable texts
// are in one language, the one it was built in (ReportIn).
type Report struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	// Issues: all problems and notes, machine-readable; problems and notes
	// are their texts (derived, for people).
	Issues   []Issue  `json:"issues"`
	Problems []string `json:"problems"`
	Notes    []string `json:"notes"`
	// Warnings: texts of issues with severity warning (configuration
	// warnings; they do not change the verdict).
	Warnings []string `json:"warnings"`
	// Changing: a planned change is in progress within its deadline
	// (docs/reference.md, "Planned operations"); the verdict may be ok
	// meanwhile. Details are in planned.
	Changing bool `json:"changing"`
	// Selection: the selection (?instance=, ?upstream=) and its verdict;
	// null without a selection.
	Selection         *Selection       `json:"selection"`
	GeneratedAt       time.Time        `json:"generated_at"`
	LastPollAt        *time.Time       `json:"last_poll_at"`
	SchemaVersion     int              `json:"schema_version"`
	RolloutInProgress bool             `json:"rollout_in_progress"`
	Versions          []VersionGroup   `json:"versions"`
	Summary           Summary          `json:"summary"`
	Upstreams         []UpstreamReport `json:"upstreams"`
	Instances         []InstanceReport `json:"instances"`
	// Tunnels: a flat list of instance×upstream pairs, each self-contained.
	Tunnels    []TunnelReport             `json:"tunnels"`
	Matrix     map[string]map[string]Cell `json:"matrix"`
	Controller ControllerInfo             `json:"controller"`
	// Alert: the controller's alert (docs/reference.md, "Alert").
	Alert AlertInfo `json:"alert"`
	// Accounts: the manager of managed connections (the accounts config block).
	Accounts AccountsInfo `json:"accounts"`
	// Scaling: managing the number of instances (the scaling config block).
	Scaling ScalingInfo `json:"scaling"`
	// Planned: planned changes, current and recent.
	Planned PlannedInfo `json:"planned"`
	// Rollout: rollouts run by the controller (docs/reference.md, "Rollout").
	Rollout RolloutInfo `json:"rollout"`

	// lang is the language of the texts (set by build; "" means English).
	lang i18n.Lang
}

// Lang is the language the report's texts were built in.
func (r *Report) Lang() i18n.Lang {
	if r.lang == "" {
		return i18n.Default
	}
	return r.lang
}

// Issue is a problem (unknown, critical, degraded) or a note.
type Issue struct {
	Severity  string   `json:"severity"`  // unknown | critical | degraded | warning | note
	Kind      string   `json:"kind"`      // stable code (docs/reference.md, "Verdict")
	Instances []string `json:"instances"` // which instances it concerns
	Upstreams []string `json:"upstreams"` // which upstreams
	Text      string   `json:"text"`
}

// Selection is a selection and its verdict (the overall verdict is in verdict).
type Selection struct {
	Instance string   `json:"instance"` // "" — not selected
	Upstream string   `json:"upstream"` // "" — not selected
	Verdict  string   `json:"verdict"`
	Reason   string   `json:"reason"`
	Issues   []Issue  `json:"issues"`
	Problems []string `json:"problems"`
	Notes    []string `json:"notes"`
	// TunnelsHealthy / TunnelsTotal: over the selection's tunnels on
	// reachable instances.
	TunnelsHealthy int `json:"tunnels_healthy"`
	TunnelsTotal   int `json:"tunnels_total"`
}

// Summary holds counters for the UI tiles. Traffic and connection counters
// are sums over reachable instances since their start (an instance restart
// resets them).
type Summary struct {
	InstancesExpected  int `json:"instances_expected"`
	InstancesVisible   int `json:"instances_visible"`
	InstancesReachable int `json:"instances_reachable"`
	InstancesReady     int `json:"instances_ready"`
	InstancesMissing   int `json:"instances_missing"`
	UpstreamsTotal     int `json:"upstreams_total"`
	UpstreamsHealthy   int `json:"upstreams_healthy"`
	UpstreamsPartial   int `json:"upstreams_partial"`
	UpstreamsDown      int `json:"upstreams_down"`
	TunnelsHealthy     int `json:"tunnels_healthy"`
	TunnelsTotal       int `json:"tunnels_total"`

	TunnelsUnhealthy   int    `json:"tunnels_unhealthy"`   // state unhealthy
	TunnelsUnavailable int    `json:"tunnels_unavailable"` // tunnel not up
	TunnelsUnknown     int    `json:"tunnels_unknown"`     // the first probe has not completed
	TunnelsAbsent      int    `json:"tunnels_absent"`      // the upstream is not in the instance's configuration
	ConnectionsActive  int64  `json:"connections_active"`  // client connections open now
	ConnectionsTotal   uint64 `json:"connections_total"`   // established through tunnels
	ConnectionsFailed  uint64 `json:"connections_failed"`  // failed attempts through tunnels
	BytesIn            uint64 `json:"bytes_in"`            // from destinations to clients
	BytesOut           uint64 `json:"bytes_out"`           // from clients to destinations
	TunnelRxBytes      uint64 `json:"tunnel_rx_bytes"`     // received by the AmneziaWG devices
	TunnelTxBytes      uint64 `json:"tunnel_tx_bytes"`     // sent by the AmneziaWG devices
	Discrepancies      int    `json:"discrepancies"`       // discrepancies over all upstreams
	// InstancesChanging: instances in a planned transition (starting,
	// updating, waiting for a node under maintenance): they are in
	// instances[], but not counted in the upstream and tunnel summary while
	// the transition is within its deadline.
	InstancesChanging int `json:"instances_changing"`
	// InstancesExpectedPending: the expected number is not known yet (since
	// 1.10.0): the controller has just started and has not read its lists
	// from the Kubernetes API, or not evaluated them yet (the DaemonSet and
	// the nodes in daemonset mode, the StatefulSet), so instances_expected
	// is a guess (#70). The reason says so; the operator keeps the last
	// known number meanwhile.
	InstancesExpectedPending bool `json:"instances_expected_pending"`
}

// VersionGroup lists the instances of one version.
type VersionGroup struct {
	Version   string   `json:"version"`
	Instances []string `json:"instances"`
}

// UpstreamReport is one upstream (server) over all instances.
type UpstreamReport struct {
	Name            string `json:"name"`
	Title           string `json:"title"`
	Hosting         string `json:"hosting"`
	City            string `json:"city"`
	ExpectedCountry string `json:"expected_country"`
	Location        string `json:"location"` // "hosting / city / country" to show in one line

	State             string     `json:"state"`
	StatusText        string     `json:"status_text"`
	HealthyInstances  int        `json:"healthy_instances"`
	TotalInstances    int        `json:"total_instances"`
	HealthyOn         []string   `json:"healthy_on"`
	UnhealthyOn       []string   `json:"unhealthy_on"`
	LatencyMinMs      *float64   `json:"latency_min_ms"`
	LatencyAvgMs      *float64   `json:"latency_avg_ms"`
	LatencyMaxMs      *float64   `json:"latency_max_ms"`
	LastError         string     `json:"last_error"`
	LastErrorInstance string     `json:"last_error_instance"`
	LastErrorAt       *time.Time `json:"last_error_at"`

	Server            UpstreamServer `json:"server"`
	Exit              UpstreamExit   `json:"exit"`
	ConnectionsActive int64          `json:"connections_active"`
	ConnectionsTotal  uint64         `json:"connections_total"`
	ConnectionsFailed uint64         `json:"connections_failed"`
	BytesIn           uint64         `json:"bytes_in"`
	BytesOut          uint64         `json:"bytes_out"`
	TunnelRxBytes     uint64         `json:"tunnel_rx_bytes"`
	TunnelTxBytes     uint64         `json:"tunnel_tx_bytes"`
	Discrepancies     []Issue        `json:"discrepancies"`
	// Introducing: the server is being added to a working egress (never
	// healthy on all its instances yet, within the start grace or while its
	// agent awaits the registration): its own problems are not raised
	// (introduce.go). Absent otherwise.
	Introducing bool `json:"introducing,omitempty"`
	// Agent is the server's bannin agent (null: it is not in accounts.servers).
	Agent *UpstreamAgent `json:"agent"`
	// ConnStats: connections through the server over its instances
	// (connstats.go); null: no instance reports them.
	ConnStats *ConnStats `json:"conn_stats"`

	// lastErrSummary is LastError for summaries (the first error and "… and
	// N more"); not in JSON, used by the text view.
	lastErrSummary string
}

// UpstreamServer is the tunnel's server as reported by instances.
type UpstreamServer struct {
	Host string `json:"host"` // server name or address ("" — instances do not report it)
	Port *int   `json:"port"` // UDP port (null — unknown)
	// Addresses: addresses (address:port) the instances' tunnels work with,
	// without repeats.
	Addresses []string `json:"addresses"`
	// ResolveErrors: on how many instances the last name resolution failed.
	ResolveErrors int `json:"resolve_errors"`
}

// UpstreamExit is the server's actual exit as reported by instances.
type UpstreamExit struct {
	IP         string     `json:"ip"`      // the most frequent exit address
	IPs        []string   `json:"ips"`     // all exit addresses of the instances
	Country    string     `json:"country"` // the most frequent exit country
	Countries  []string   `json:"countries"`
	Colos      []string   `json:"colos"`
	DetectedAt *time.Time `json:"detected_at"` // the freshest detection
	AgeSeconds *float64   `json:"age_seconds"` // its age
	AgeText    string     `json:"age_text"`
}

// InstanceReport is one proxy instance.
type InstanceReport struct {
	Name           string     `json:"name"`
	NameSource     string     `json:"name_source"` // status | dns | address
	Address        string     `json:"address"`
	PodIP          string     `json:"pod_ip"`
	Node           string     `json:"node"`
	State          string     `json:"state"`
	StatusText     string     `json:"status_text"`
	Ready          bool       `json:"ready"`
	Reachable      bool       `json:"reachable"`
	InDiscovery    bool       `json:"in_discovery"`
	Stopping       bool       `json:"stopping"`
	Version        string     `json:"version"`
	StartedAt      *time.Time `json:"started_at"`
	UptimeSeconds  *float64   `json:"uptime_seconds"`
	UptimeText     string     `json:"uptime_text"`
	Policy         string     `json:"policy"`
	TunnelsHealthy int        `json:"tunnels_healthy"` // healthy tunnels over all upstreams of the report
	TunnelsTotal   int        `json:"tunnels_total"`   // upstreams of the report (including those absent on the instance)

	DataAgeSeconds *float64   `json:"data_age_seconds"`
	DataAgeText    string     `json:"data_age_text"`
	LastSuccessAt  *time.Time `json:"last_success_at"`
	PollError      string     `json:"poll_error"`
	PollErrorAt    *time.Time `json:"poll_error_at"`

	ConnectionsActive int64           `json:"connections_active"`
	ConnectionsTotal  uint64          `json:"connections_total"`
	ConnectionsFailed uint64          `json:"connections_failed"`
	BytesIn           uint64          `json:"bytes_in"`
	BytesOut          uint64          `json:"bytes_out"`
	TunnelRxBytes     uint64          `json:"tunnel_rx_bytes"`
	TunnelTxBytes     uint64          `json:"tunnel_tx_bytes"`
	Reload            *InstanceReload `json:"reload"`
	Notify            *InstanceNotify `json:"notify"`
	// Planned: the instance is in a planned transition: scale_up | rollout |
	// maintenance ("" — none); PlannedText: what is happening and until when.
	Planned     string `json:"planned"`
	PlannedText string `json:"planned_text"`

	dataAge time.Duration // the age behind DataAgeText
}

// InstanceReload is the instance's reload of its configuration and keys.
type InstanceReload struct {
	OK        bool       `json:"ok"`
	LastAt    *time.Time `json:"last_at"`
	LastError string     `json:"last_error"`
	// UnknownConfigKeys: keys of its configuration the instance does not
	// know and ignores.
	UnknownConfigKeys []string `json:"unknown_config_keys,omitempty"`
}

// InstanceNotify describes the instance's notifications.
type InstanceNotify struct {
	Enabled        bool   `json:"enabled"`
	Store          string `json:"store"`        // configured: memory | redis
	ActiveStore    string `json:"active_store"` // in use now
	QueuedInMemory int    `json:"queued_in_memory"`
	// RestartNeeded: notify.queue in the configuration differs from the one
	// in use; it is applied only by a restart of the instance.
	RestartNeeded bool `json:"restart_needed,omitempty"`
}

// Cell is instance × upstream in brief (details are in tunnels[]).
type Cell struct {
	State     string   `json:"state"`
	Healthy   bool     `json:"healthy"`
	LatencyMs *float64 `json:"latency_ms"`
	Stale     bool     `json:"stale"`
	// Conn: connections over the last hour; absent: the instance does not
	// report connection statistics (an older version) or its data is stale.
	Conn *CellConn `json:"conn,omitempty"`
}

// TunnelReport is one tunnel (instance × upstream), self-contained:
// everything needed to show it on its own.
type TunnelReport struct {
	ID              string `json:"id"` // "instance/upstream"
	Instance        string `json:"instance"`
	InstanceAddress string `json:"instance_address"`
	Node            string `json:"node"`
	Upstream        string `json:"upstream"`
	Title           string `json:"title"`
	Hosting         string `json:"hosting"`
	City            string `json:"city"`
	ExpectedCountry string `json:"expected_country"`

	// Server and Exit are null if the instance did not report them (it has
	// no such upstream, an older version, the key file was not accepted).
	Server *TunnelServer `json:"server"`
	Exit   *TunnelExit   `json:"exit"`

	State           string     `json:"state"` // healthy | unhealthy | unavailable | unknown | absent
	Healthy         bool       `json:"healthy"`
	StatusText      string     `json:"status_text"`
	Since           *time.Time `json:"since"`             // when the state began
	StateForSeconds *float64   `json:"state_for_seconds"` // how long it lasts
	StateForText    string     `json:"state_for_text"`

	LatencyMs           *float64   `json:"latency_ms"`      // smoothed probe latency (EWMA)
	LatencyLastMs       *float64   `json:"latency_last_ms"` // of the last successful probe
	LastProbeAt         *time.Time `json:"last_probe_at"`
	LastProbeOKAt       *time.Time `json:"last_probe_ok_at"`
	LastProbeFailAt     *time.Time `json:"last_probe_fail_at"`
	ProbesOK            uint64     `json:"probes_ok"`
	ProbesFailed        uint64     `json:"probes_failed"`
	LastHandshakeAt     *time.Time `json:"last_handshake_at"`
	HandshakeAgeSeconds *float64   `json:"handshake_age_seconds"`

	ConnectionsActive int64  `json:"connections_active"`
	ConnectionsTotal  uint64 `json:"connections_total"`
	ConnectionsFailed uint64 `json:"connections_failed"`
	BytesIn           uint64 `json:"bytes_in"`        // from destinations to clients
	BytesOut          uint64 `json:"bytes_out"`       // from clients to destinations
	TunnelRxBytes     uint64 `json:"tunnel_rx_bytes"` // including the AmneziaWG overhead
	TunnelTxBytes     uint64 `json:"tunnel_tx_bytes"`

	Problem       string     `json:"problem"` // why the tunnel is not up
	LastError     string     `json:"last_error"`
	LastErrorKind string     `json:"last_error_kind"` // probe | connect | resolve | config | start
	LastErrorAt   *time.Time `json:"last_error_at"`

	Stale          bool     `json:"stale"` // the instance's data is stale
	DataAgeSeconds *float64 `json:"data_age_seconds"`
	// Account is the tunnel's connection on the server: key source, slot at
	// the agent, registration and parameter delivery (null: no such upstream
	// or an older instance).
	Account *TunnelAccount `json:"account"`
	// ConnStats: connections through this tunnel (connstats.go); null: the
	// instance does not report them (an older version) or its data is
	// stale.
	ConnStats *ConnStats `json:"conn_stats"`

	// statusMsg is StatusText as a message (for texts rendered later in
	// another language, see healthOf).
	statusMsg i18n.Message
}

// TunnelServer is the tunnel's server as the instance sees it.
type TunnelServer struct {
	Host            string     `json:"host"`
	Port            int        `json:"port"`
	Source          string     `json:"source"` // config | key_file
	IsName          bool       `json:"is_name"`
	Address         string     `json:"address"`   // address:port the tunnel works with ("" — not determined)
	Addresses       []string   `json:"addresses"` // the last successful name resolution
	ResolvedAt      *time.Time `json:"resolved_at"`
	ResolveError    string     `json:"resolve_error"`
	ResolveErrorAt  *time.Time `json:"resolve_error_at"`
	PreviousAddress string     `json:"previous_address"`
	ChangedAt       *time.Time `json:"changed_at"`
	Changes         uint64     `json:"changes"`
}

// TunnelExit is the tunnel's actual exit to the internet.
type TunnelExit struct {
	IP              string     `json:"ip"`
	Country         string     `json:"country"`
	Colo            string     `json:"colo"`
	DetectedAt      *time.Time `json:"detected_at"`
	AgeSeconds      *float64   `json:"age_seconds"`
	AgeText         string     `json:"age_text"`
	Stale           bool       `json:"stale"`
	CountryMismatch bool       `json:"country_mismatch"`
	Error           string     `json:"error"`
	ErrorAt         *time.Time `json:"error_at"`
	PreviousIP      string     `json:"previous_ip"`
	ChangedAt       *time.Time `json:"changed_at"`
}

// ControllerInfo describes the controller itself and discovery.
type ControllerInfo struct {
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
	// ObjectUID: the UID of the Egress object this controller serves (the
	// configuration's object_uid; "" — not configured). Added in 1.9.0-rc.5.
	ObjectUID           string        `json:"object_uid"`
	PollIntervalSeconds float64       `json:"poll_interval_seconds"`
	StaleAfterSeconds   float64       `json:"stale_after_seconds"`
	UnknownAfterSeconds float64       `json:"unknown_after_seconds"`
	LastPollAgeSeconds  *float64      `json:"last_poll_age_seconds"` // age of last_poll_at; null — no cycles yet
	Polls               uint64        `json:"polls"`
	DegradeOn           []string      `json:"degrade_on"` // verdict.degrade_on
	Discovery           DiscoveryInfo `json:"discovery"`
	ConfigError         string        `json:"config_error"`
	// ConfigUnknownKeys: keys of the active configuration this version does
	// not know and ignores (the file was written for a newer version).
	ConfigUnknownKeys []string `json:"config_unknown_keys"`

	// The controller replica that built the answer and its role (one flag
	// for all blocks; chosen in leader.go once per poll cycle).
	Replica    string `json:"replica"`     // pod name
	Role       string `json:"role"`        // single | leader | follower | unknown
	Leader     bool   `json:"leader"`      // makes changes (single or leader)
	LeaderNote string `json:"leader_note"` // why
	// ConfigHash is the version of this replica's active configuration
	// ("sha256:…" of the file), ConfigLoadedAt — when it was applied.
	ConfigHash     string    `json:"config_hash"`
	ConfigLoadedAt time.Time `json:"config_loaded_at"`
	// ConfigConsistent: all controller replicas that answered have the same
	// configuration; ConfigNote: which ones differ.
	ConfigConsistent bool          `json:"config_consistent"`
	ConfigNote       string        `json:"config_note"`
	Replicas         []ReplicaInfo `json:"replicas"`     // controller replicas: this one and those polled
	LeaderState      LeaderState   `json:"leader_state"` // where the leader's information in this answer comes from
}

// DiscoveryInfo tells where instance addresses come from.
type DiscoveryInfo struct {
	Mode      string   `json:"mode"`      // dns | static
	DNS       string   `json:"dns"`       // "" — static
	Port      *int     `json:"port"`      // null — static
	PortName  string   `json:"port_name"` // port name for SRV; "" — no SRV or static
	Addresses []string `json:"addresses"`
	LastError string   `json:"last_error"`
	SRVError  string   `json:"srv_error"` // why SRV gave no names; "" — it did or was not asked
}

// add appends an issues[] entry whose text is already rendered in the
// report's language. The text is one line: whoever adds a multi-line text
// (all errors at once) shortens it (oneline.SummaryIn on insertion); this is
// a safety net.
func (r *Report) add(sev, kind, text string, insts, ups []string) {
	r.Issues = append(r.Issues, Issue{Severity: sev, Kind: kind, Instances: nonNil(insts), Upstreams: nonNil(ups), Text: oneline.SummaryIn(r.Lang(), text)})
}

// addM appends an issues[] entry whose text is message m, rendered in the
// report's language.
func (r *Report) addM(sev, kind string, m i18n.Message, insts, ups []string) {
	r.add(sev, kind, m.In(r.Lang()), insts, ups)
}

// severityRank orders issues: unknown, critical, degraded, warning, note.
func severityRank(s string) int {
	switch s {
	case SeverityUnknown:
		return 0
	case SeverityCritical:
		return 1
	case SeverityDegraded:
		return 2
	case SeverityWarning:
		return 3
	}
	return 4
}

// splitIssues returns problems (everything that affects the verdict) and
// notes: the texts of issues (warnings separately, warningsOf).
func splitIssues(issues []Issue) (problems, notes []string) {
	problems, notes = []string{}, []string{}
	for _, is := range issues {
		switch is.Severity {
		case SeverityNote:
			notes = append(notes, is.Text)
		case SeverityWarning:
		default:
			problems = append(problems, is.Text)
		}
	}
	return problems, notes
}

func warningsOf(issues []Issue) []string {
	out := []string{}
	for _, is := range issues {
		if is.Severity == SeverityWarning {
			out = append(out, is.Text)
		}
	}
	return out
}

// finishIssues orders issues by importance and derives the texts.
func finishIssues(rep *Report) {
	slices.SortStableFunc(rep.Issues, func(a, b Issue) int { return cmp.Compare(severityRank(a.Severity), severityRank(b.Severity)) })
	rep.Problems, rep.Notes = splitIssues(rep.Issues)
	rep.Warnings = warningsOf(rep.Issues)
}

// row is a snapshot of one address for building the report.
type row struct {
	t     target
	fresh bool
}

// Report builds the summary state as of now, in the controller language.
func (c *Controller) Report() Report {
	rep, _ := c.reportAndWait(c.Lang())
	return rep
}

// ReportIn is the report with human-readable texts in language l.
func (c *Controller) ReportIn(l i18n.Lang) Report {
	rep, _ := c.reportAndWait(l)
	return rep
}

// Lang is the controller (server) language: the -lang flag and WATARI_LANG
// (Options.Lang), then "language" in the config, then English.
func (c *Controller) Lang() i18n.Lang {
	return i18n.Resolve(i18n.Sources{Flag: string(c.opt.Lang), Env: os.Getenv(i18n.EnvVar), Config: c.cfg.Load().Language})
}

// reportAndWait returns the report in language l and a channel that is
// closed after the next poll cycle.
func (c *Controller) reportAndWait(l i18n.Lang) (Report, <-chan struct{}) {
	cfg := c.cfg.Load()
	sv := c.scale.view(cfg)
	if cfg.Scaling != nil {
		// The expected number comes from scaling (spec.replicas of the StatefulSet).
		cc := *cfg
		cc.ExpectedInstances = sv.expN
		cfg = &cc
	}
	regSlots := c.registerSlots(cfg, sv.plan)
	now := c.now()
	// Lock order: c.mu and the scaler's lock are never held together (the
	// scaler's evaluation reads the controller under its own lock released).
	ipNames := c.scale.ipNames(cfg)
	c.mu.Lock()
	rows := make([]row, 0, len(c.targets))
	for _, t := range c.targets {
		cp := *t
		if cp.name == "" && cp.dnsName == "" && len(ipNames) > 0 {
			// A DaemonSet pod: in SRV its name is the address with dashes,
			// but the instance name (the node) is known from the pod, so the
			// instance is not a "nameless address" until it answers.
			if h, _, err := net.SplitHostPort(cp.addr); err == nil {
				cp.dnsName = ipNames[h]
			}
		}
		rows = append(rows, row{t: cp})
	}
	disc := c.disc
	disc.addrs = slices.Clone(disc.addrs)
	cycles, lastCycle, ch, answered, healthySeen, okSeen := c.cycles, c.lastCycle, c.changed, c.answered, c.healthySeen, c.okSeen
	c.mu.Unlock()
	c.reloadMu.Lock()
	cfgErr, cfgUnknown := c.reloadErr, c.cfgUnknown
	c.reloadMu.Unlock()

	rv := c.replicas.view()
	li := leaderInputOf(rv, cfg, now)
	rep := build(buildInput{
		cfg: cfg, now: now, rows: rows, disc: disc, cycles: cycles, lastCycle: lastCycle,
		started: c.started, answered: answered, healthySeen: healthySeen, okSeen: okSeen, cfgErr: cfgErr, unknown: cfgUnknown, acc: mergeLeaderAccounts(c.acc.view(), li), scale: sv, lead: li,
		lang: l, regSlots: regSlots, intro: c.intro.view(), conn: c.conns.view(now),
	})
	rep.Controller.Version = c.opt.Version
	rep.Controller.StartedAt = c.started.UTC()
	rep.Controller.ObjectUID = cfg.ObjectUID
	rep.Alert = c.alertInfoIn(li, l)
	c.applyReplicasIn(&rep, rv, li, cfg, now, l)
	return rep, ch
}

type buildInput struct {
	cfg       *Config
	now       time.Time
	rows      []row
	disc      discoveryState
	cycles    uint64
	lastCycle time.Time
	started   time.Time
	answered  bool // some instance has answered since the controller started
	// healthySeen: some instance has reported a healthy tunnel since the
	// controller started (tunnelsStarting).
	healthySeen bool
	// okSeen: the verdict has been ok since the controller started
	// (applyStartPhase).
	okSeen  bool
	cfgErr  error    // why the last configuration reload was not applied (nil — it was)
	unknown []string // keys of the active configuration this version does not know
	acc     accountsView
	scale   scalingView
	lead    leaderInput // the leader's information (on a follower — substituted)
	lang    i18n.Lang   // language of the human-readable texts
	// regSlots — the slot limit this egress suggests at an agent
	// (Controller.registerSlots); 0 — compute it from cfg and the plan.
	regSlots int
	intro    introView // the servers being introduced (introduce.go)
	conn     connView  // connection statistics windows (connstats.go)
}

// registerSlots is the slot limit suggested now: RegisterSlots held by
// StableRegisterSlots against what this controller suggested before.
func (c *Controller) registerSlots(cfg *Config, p scalePlan) int {
	now := RegisterSlots(cfg, p.eligibleN, p.eligibleKnown)
	c.regSlotsMu.Lock()
	defer c.regSlotsMu.Unlock()
	c.regSlots = StableRegisterSlots(c.regSlots, now)
	return c.regSlots
}

// registerSlotsOf is the slot limit of the report: the held one, or
// computed from the input (a report built without a controller).
func (in buildInput) registerSlotsOf() int {
	if in.regSlots > 0 {
		return in.regSlots
	}
	return RegisterSlots(in.cfg, in.scale.plan.eligibleN, in.scale.plan.eligibleKnown)
}

// leadSource is the source of the information only the leader produces
// ("" — our own).
func (in buildInput) leadSource() string {
	if in.lead.source == "" {
		return SourceSelf
	}
	return in.lead.source
}

func ptrTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

func ptrTimeP(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	return ptrTime(*t)
}

func ptrF(v float64) *float64 { return &v }

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// ageSeconds returns the age of t in seconds (nil for no time).
func ageSeconds(now time.Time, t *time.Time) *float64 {
	a, _ := ageOfIn(i18n.Default, now, t)
	return a
}

// ageOfIn returns the age of t in seconds and as a text in language l (nil
// and "" for no time).
func ageOfIn(l i18n.Lang, now time.Time, t *time.Time) (*float64, string) {
	if t == nil || t.IsZero() {
		return nil, ""
	}
	d := max(now.Sub(*t), 0)
	return ptrF(round1(d.Seconds())), fmtAgeIn(l, d)
}

// tunnelData is what is known about an instance's tunnel (for the upstream
// summary).
type tunnelData struct {
	inst   string
	usable bool
	u      *upstreamStatus
}

// label is the upstream's description from the instances' answers.
type label struct {
	title, hosting, city, expectedCountry string
}

func (l label) place() string {
	var parts []string
	for _, x := range []string{l.hosting, l.city, l.expectedCountry} {
		if x != "" {
			parts = append(parts, x)
		}
	}
	return strings.Join(parts, " / ")
}

// relayed renders a text relayed from an instance in language l: with a
// code from our catalog it is re-rendered from the code and parameters, so
// the language of the report never depends on the language of the
// instance; without a code (an instance of an older version) or with a code
// this binary does not know, the text is used as received.
func relayed(code string, params map[string]any, text string, l i18n.Lang) string {
	if code == "" {
		return text
	}
	return i18n.Decode(code, params, text).In(l)
}

// localized returns a copy of the instance's /status whose relayed texts
// (problem, last_error, server.resolve_error, exit.error, reload.last_error)
// are rendered in l. The original is shared between reports and is not
// modified.
func localized(st *instanceStatus, l i18n.Lang) *instanceStatus {
	if st == nil {
		return nil
	}
	cp := *st
	cp.Reload.LastError = relayed(st.Reload.LastErrorCode, st.Reload.LastErrorParams, st.Reload.LastError, l)
	cp.Upstreams = make([]upstreamStatus, len(st.Upstreams))
	for i, u := range st.Upstreams {
		u.Problem = relayed(u.ProblemCode, u.ProblemParams, u.Problem, l)
		u.LastError = relayed(u.LastErrorCode, u.LastErrorParams, u.LastError, l)
		if u.Server != nil {
			sv := *u.Server
			sv.ResolveError = relayed(sv.ResolveErrorCode, sv.ResolveErrorParams, sv.ResolveError, l)
			sv.Addresses = slices.Clone(sv.Addresses)
			u.Server = &sv
		}
		if u.Exit != nil {
			e := *u.Exit
			e.Error = relayed(e.ErrorCode, e.ErrorParams, e.Error, l)
			u.Exit = &e
		}
		cp.Upstreams[i] = u
	}
	return &cp
}

// errText renders an error in l as one line with all errors ("" for nil).
func errText(l i18n.Lang, err error) string {
	if err == nil {
		return ""
	}
	return i18n.Text(l, err)
}

// build is a pure function: from a snapshot of addresses — the report and
// the verdict, with texts in in.lang.
//
// The verdict is unknown if no poll cycle has completed, if the controller
// has just started and no instance has answered it yet (the startup window,
// startupGrace), or if the last cycle completed longer than
// poll.unknown_after ago. In the last case the
// freshness of the instances' data is judged as of the last cycle
// (last_poll_at): the rest of the report is the last known state, not "all
// instances unreachable" (it is polling that is unavailable, not the
// instances).
func build(in buildInput) Report {
	if in.lang == "" {
		in.lang = i18n.Default
	}
	l := in.lang
	cfg := in.cfg
	stale := cfg.Poll.StaleAfter.D()
	// Texts relayed from instances, in the report's language.
	for i := range in.rows {
		in.rows[i].t.status = localized(in.rows[i].t.status, l)
	}
	rep := Report{
		Issues:        []Issue{},
		GeneratedAt:   in.now.UTC(),
		LastPollAt:    ptrTime(in.lastCycle),
		SchemaVersion: SchemaVersion,
		Versions:      []VersionGroup{},
		Upstreams:     []UpstreamReport{},
		Instances:     []InstanceReport{},
		Tunnels:       []TunnelReport{},
		Matrix:        map[string]map[string]Cell{},
		Controller: ControllerInfo{
			PollIntervalSeconds: cfg.Poll.Interval.D().Seconds(),
			StaleAfterSeconds:   stale.Seconds(),
			UnknownAfterSeconds: cfg.Poll.UnknownAfter.D().Seconds(),
			Polls:               in.cycles,
			DegradeOn:           nonNil(slices.Clone(cfg.Verdict.DegradeOn)),
			ConfigError:         oneline.Join(errText(l, in.cfgErr)),
			ConfigUnknownKeys:   nonNil(slices.Clone(in.unknown)),
			Discovery: DiscoveryInfo{
				Mode:      discoveryMode(cfg),
				DNS:       cfg.Discovery.DNS,
				Addresses: nonNil(in.disc.addrs),
				LastError: in.disc.err,
				SRVError:  errText(l, in.disc.srvErr),
			},
		},
		lang: l,
	}
	if cfg.Discovery.DNS != "" {
		port := cfg.Discovery.Port
		rep.Controller.Discovery.Port = &port
		rep.Controller.Discovery.PortName = cfg.Discovery.PortName
	}
	if in.cycles > 0 {
		rep.Controller.LastPollAgeSeconds = ageSeconds(in.now, &in.lastCycle)
	}

	// The state is unknown: no cycles yet or the last one was too long ago.
	evalAt := in.now
	var unknownKind string
	var unknownText i18n.Message
	switch {
	case in.cycles == 0:
		unknownKind = IssueNoPollYet
		unknownText = i18n.M("report.issue.no_poll_yet", "age", i18n.Age(in.now.Sub(in.started)))
	case in.now.Sub(in.lastCycle) > cfg.Poll.UnknownAfter.D():
		unknownKind = IssuePollStalled
		unknownText = i18n.M("report.issue.poll_stalled",
			"age", i18n.Age(in.now.Sub(in.lastCycle)), "limit", i18n.Age(cfg.Poll.UnknownAfter.D()))
		evalAt = in.lastCycle
	}

	// Freshness and de-duplication by name: one name, one row (being in
	// discovery matters more, then the fresher answer).
	for i := range in.rows {
		r := &in.rows[i]
		r.fresh = r.t.status != nil && evalAt.Sub(r.t.lastOK) <= stale
	}
	byName := map[string]int{}
	dupNames := map[string]bool{} // one name, several addresses in discovery (pod recreated)
	var rows []row
	ps := in.scale.planned
	transit := plannedTransit(ps, in.now, in.scale.stsN, in.scale.actions, in.scale.created, in.scale.gaps)
	done := map[string]bool{}
	for _, r := range in.rows {
		name := r.t.displayName()
		if ps.departing(name) || !r.t.inDiscovery && ps.stopped(name) {
			// Stopped on purpose (its number is outside the desired set): not
			// "gone" and not "stopping", removed from the table, counters and
			// tunnels at once.
			continue
		}
		if name == "" {
			rows = append(rows, r)
			continue
		}
		if j, ok := byName[name]; ok {
			o := rows[j]
			if r.t.inDiscovery && o.t.inDiscovery {
				dupNames[name] = true
			}
			if better(r, o) {
				rows[j] = r
			}
			if r.t.inDiscovery && o.t.inDiscovery {
				rep.addM(SeverityNote, IssueDuplicateName, i18n.M("report.issue.duplicate_name", "name", name, "first", o.t.addr, "second", r.t.addr), []string{name}, nil)
			}
			continue
		}
		byName[name] = len(rows)
		rows = append(rows, r)
	}
	slices.SortFunc(rows, func(a, b row) int {
		an, bn := a.t.displayName() == "", b.t.displayName() == ""
		if an != bn {
			if an {
				return 1
			}
			return -1
		}
		return cmp.Or(cmp.Compare(a.t.displayName(), b.t.displayName()), cmp.Compare(a.t.addr, b.t.addr))
	})

	// The upstream list: from the configuration (in order), then those
	// reported by instances.
	var upNames []string
	for _, u := range cfg.Upstreams {
		upNames = append(upNames, u.Name)
	}
	var extra []string
	for _, r := range rows {
		if r.t.status == nil {
			continue
		}
		for _, u := range r.t.status.Upstreams {
			if !slices.Contains(upNames, u.Name) && !slices.Contains(extra, u.Name) {
				extra = append(extra, u.Name)
			}
		}
	}
	slices.Sort(extra)
	upNames = append(upNames, extra...)

	// Each upstream's description comes from the instances' answers (the
	// first non-empty one in name order).
	data := map[string][]tunnelData{}
	for _, r := range rows {
		if r.t.status == nil {
			continue
		}
		usable := r.fresh && r.t.inDiscovery
		for i := range r.t.status.Upstreams {
			u := &r.t.status.Upstreams[i]
			data[u.Name] = append(data[u.Name], tunnelData{inst: r.t.displayName(), usable: usable, u: u})
		}
	}
	labels := map[string]label{}
	for _, n := range upNames {
		labels[n] = labelFrom(data[n])
	}

	// Instances, the matrix and tunnels.
	s := &rep.Summary
	s.InstancesExpected = cfg.ExpectedInstances
	s.InstancesExpectedPending = cfg.Scaling != nil && in.scale.expPending
	versions := map[string][]string{}
	type upAgg struct {
		healthy, unhealthy []string
		present            int // on how many reachable instances the upstream is configured
		lat                []float64
		lastErr, lastInst  string
		lastAt             time.Time
	}
	agg := map[string]*upAgg{}
	for _, n := range upNames {
		agg[n] = &upAgg{}
	}
	reachChanging := 0
	type instIssue struct {
		kind string
		text i18n.Message
		inst string
	}
	var instIssues []instIssue
	for _, r := range rows {
		t := r.t
		pollErr := errText(l, t.pollErr)
		ir := InstanceReport{
			Name:          t.displayName(),
			NameSource:    NameFromStatus,
			Address:       t.addr,
			InDiscovery:   t.inDiscovery,
			PollError:     oneline.Join(pollErr),
			PollErrorAt:   ptrTime(t.pollErrAt),
			LastSuccessAt: ptrTime(t.lastOK),
		}
		switch {
		case t.name == "" && t.dnsName != "":
			ir.NameSource = NameFromDNS
		case t.name == "":
			ir.Name, ir.NameSource = t.addr, NameFromAddress
		}
		if t.name != "" && t.dnsName != "" && t.name != t.dnsName && t.inDiscovery {
			rep.addM(SeverityNote, IssueInstanceNameMismatch,
				i18n.M("report.issue.name_mismatch", "address", t.addr, "name", t.name, "dns", t.dnsName), []string{t.name}, nil)
		}
		if h, _, err := net.SplitHostPort(t.addr); err == nil {
			ir.PodIP = h
		}
		if !t.lastOK.IsZero() {
			ir.DataAgeSeconds = ptrF(round1(in.now.Sub(t.lastOK).Seconds()))
			ir.dataAge = in.now.Sub(t.lastOK)
			ir.DataAgeText = fmtAgeIn(l, ir.dataAge)
		}
		st := t.status
		if st != nil {
			ir.Version = st.Version
			ir.StartedAt = ptrTime(st.StartedAt)
			ir.Node, ir.Stopping, ir.Policy = st.Node, st.Stopping, st.Policy
			ir.ConnectionsActive = st.ActiveConnections
			for _, u := range st.Upstreams {
				ir.ConnectionsTotal += u.ConnectionsTotal
				ir.ConnectionsFailed += u.ConnectionsFailed
				ir.BytesIn += u.BytesIn
				ir.BytesOut += u.BytesOut
				ir.TunnelRxBytes += u.TunnelRxBytes
				ir.TunnelTxBytes += u.TunnelTxBytes
			}
			ir.TunnelsTotal = len(upNames)
			for _, n := range upNames {
				if u := findUp(st, n); u != nil && u.Healthy {
					ir.TunnelsHealthy++
				}
			}
			ir.Reload = &InstanceReload{OK: st.Reload.OK, LastAt: ptrTimeP(st.Reload.LastAt), LastError: oneline.Join(st.Reload.LastError),
				UnknownConfigKeys: slices.Clone(st.Reload.UnknownConfigKeys)}
			ir.Notify = &InstanceNotify{Enabled: st.Notify.Enabled, Store: st.Notify.Store, ActiveStore: st.Notify.ActiveStore, QueuedInMemory: st.Notify.Queued,
				RestartNeeded: st.Notify.RestartNeeded}
		}
		usable := r.fresh && t.inDiscovery
		tr, changing := transit[ir.Name]
		// The pod was recreated, but the name still answers from the row of
		// the previous pod (the new address has not been polled): the
		// transition is not over, otherwise nothing would cover the new,
		// unpolled address in the next report.
		fromNewPod := !dupNames[ir.Name]
		if c, ok := in.scale.created[ir.Name]; ok && st != nil && !st.StartedAt.IsZero() && st.StartedAt.Before(c.Add(-2*time.Second)) && dupNames[ir.Name] {
			fromNewPod = false
		}
		if changing && fromNewPod && tr.podReady && st != nil && usable && st.Ready && ir.TunnelsHealthy == ir.TunnelsTotal {
			// The pod is ready and all tunnels are healthy: the transition is
			// over, no need to wait for the deadline.
			changing = false
			delete(transit, ir.Name)
			done[ir.Name] = true
		}
		if changing {
			ir.Planned = tr.kind
			ir.PlannedText = plannedText(l, tr, in.now)
			s.InstancesChanging++
		}
		counted := usable && !changing
		if usable && !st.StartedAt.IsZero() {
			up := in.now.Sub(st.StartedAt)
			ir.UptimeSeconds, ir.UptimeText = ptrF(round1(up.Seconds())), fmtAgeIn(l, up)
		}
		switch {
		case !t.inDiscovery:
			ir.State = InstanceGone
			age := i18n.Age(in.now.Sub(t.goneSince))
			ir.StatusText = i18n.T(l, "report.instance.gone", "age", age)
			rep.addM(SeverityNote, IssueInstanceGone, i18n.M("report.issue.instance_gone", "name", ir.Name, "age", age), []string{ir.Name}, nil)
		case !r.fresh:
			ir.State = InstanceUnreachable
			why := oneline.SummaryIn(l, pollErr)
			if why == "" {
				why = i18n.T(l, "report.instance.not_polled")
			}
			if t.lastOK.IsZero() {
				ir.StatusText = i18n.T(l, "report.instance.not_answering", "why", why)
				instIssues = append(instIssues, instIssue{IssueInstanceNeverAnswered, i18n.M("report.issue.never_answered", "name", ir.Name, "why", why), ir.Name})
			} else {
				age := i18n.Age(in.now.Sub(t.lastOK))
				ir.StatusText = i18n.T(l, "report.instance.unreachable", "age", age, "why", why)
				instIssues = append(instIssues, instIssue{IssueInstanceUnreachable, i18n.M("report.issue.unreachable", "name", ir.Name, "age", age, "why", why), ir.Name})
			}
		case st.Stopping:
			ir.State = InstanceStopping
			ir.StatusText = i18n.T(l, "report.instance.stopping")
			instIssues = append(instIssues, instIssue{IssueInstanceStopping, i18n.M("report.issue.stopping", "name", ir.Name), ir.Name})
		case !st.Ready:
			ir.State = InstanceNotReady
			ir.StatusText = i18n.T(l, "report.instance.not_ready")
			instIssues = append(instIssues, instIssue{IssueInstanceNotReady, i18n.M("report.issue.not_ready", "name", ir.Name), ir.Name})
		default:
			ir.State = InstanceReady
			ir.Ready = true
			ir.StatusText = i18n.T(l, "report.instance.ready", "healthy", ir.TunnelsHealthy, "total", ir.TunnelsTotal)
		}
		if usable && t.pollErr != nil {
			rep.addM(SeverityNote, IssueInstancePollFailed, i18n.M("report.issue.poll_failed", "name", ir.Name,
				"error", oneline.SummaryIn(l, pollErr), "age", i18n.Age(in.now.Sub(t.lastOK))), []string{ir.Name}, nil)
		}
		if changing && ir.State != InstanceReady {
			ir.StatusText = i18n.T(l, "report.instance.planned_now", "planned", ir.PlannedText, "status", ir.StatusText)
		}
		if t.inDiscovery {
			s.InstancesVisible++
		}
		if usable && changing {
			reachChanging++
		}
		if usable {
			s.InstancesReachable++
			ir.Reachable = true
			versions[st.Version] = append(versions[st.Version], ir.Name)
			s.ConnectionsActive += ir.ConnectionsActive
			s.ConnectionsTotal += ir.ConnectionsTotal
			s.ConnectionsFailed += ir.ConnectionsFailed
			s.BytesIn += ir.BytesIn
			s.BytesOut += ir.BytesOut
			s.TunnelRxBytes += ir.TunnelRxBytes
			s.TunnelTxBytes += ir.TunnelTxBytes
		}
		if ir.Ready {
			s.InstancesReady++
		}
		rep.Instances = append(rep.Instances, ir)

		if st == nil {
			continue
		}
		cells := map[string]Cell{}
		for _, n := range upNames {
			us := findUp(st, n)
			cell := Cell{State: CellAbsent, Stale: !usable}
			if us != nil {
				cell = Cell{State: us.State, Healthy: us.Healthy, Stale: !usable}
				if us.ProbeLatencyMs != nil {
					cell.LatencyMs = ptrF(round1(*us.ProbeLatencyMs))
				}
				if counted {
					a := agg[n]
					a.present++
					et := cmp.Or(us.LastError, us.Problem)
					if us.LastErrorAt != nil && et != "" && us.LastErrorAt.After(a.lastAt) {
						a.lastErr, a.lastInst, a.lastAt = et, ir.Name, *us.LastErrorAt
					} else if a.lastErr == "" && et != "" && !us.Healthy {
						a.lastErr, a.lastInst = et, ir.Name
					}
				}
			}
			if counted {
				a := agg[n]
				s.TunnelsTotal++
				if cell.Healthy {
					s.TunnelsHealthy++
					a.healthy = append(a.healthy, ir.Name)
					if cell.LatencyMs != nil {
						a.lat = append(a.lat, *cell.LatencyMs)
					}
				} else {
					a.unhealthy = append(a.unhealthy, ir.Name)
				}
				switch cell.State {
				case "unhealthy":
					s.TunnelsUnhealthy++
				case "unavailable":
					s.TunnelsUnavailable++
				case "unknown":
					s.TunnelsUnknown++
				case CellAbsent:
					s.TunnelsAbsent++
				}
			}
			cells[n] = cell
			rep.Tunnels = append(rep.Tunnels, tunnelReport(l, in.now, ir, n, labels[n], us, cell, usable))
		}
		rep.Matrix[ir.Name] = cells
	}
	if s.InstancesVisible < s.InstancesExpected {
		s.InstancesMissing = s.InstancesExpected - s.InstancesVisible
	}

	// Upstreams.
	type upIssue struct {
		kind  string
		text  i18n.Message
		up    string
		insts []string
	}
	var upIssues []upIssue
	var discIssues []Issue
	for _, n := range upNames {
		a := agg[n]
		lb := labels[n]
		ur := UpstreamReport{
			Name:              n,
			Title:             cmp.Or(lb.title, n),
			Hosting:           lb.hosting,
			City:              lb.city,
			ExpectedCountry:   lb.expectedCountry,
			Location:          lb.place(),
			HealthyInstances:  len(a.healthy),
			TotalInstances:    s.InstancesReachable - reachChanging,
			HealthyOn:         nonNil(a.healthy),
			UnhealthyOn:       nonNil(a.unhealthy),
			LastError:         oneline.Join(a.lastErr),
			lastErrSummary:    oneline.SummaryIn(l, a.lastErr),
			LastErrorInstance: a.lastInst,
			LastErrorAt:       ptrTime(a.lastAt),
		}
		if len(a.lat) > 0 {
			sum, mx, mn := 0.0, a.lat[0], a.lat[0]
			for _, v := range a.lat {
				sum += v
				mx, mn = max(mx, v), min(mn, v)
			}
			ur.LatencyAvgMs, ur.LatencyMaxMs, ur.LatencyMinMs = ptrF(round1(sum/float64(len(a.lat)))), ptrF(mx), ptrF(mn)
		}
		fillUpstreamFacts(l, &ur, in.now, data[n])
		unhealthyOn := strings.Join(ur.UnhealthyOn, ", ")
		switch {
		case ur.TotalInstances > 0 && ur.HealthyInstances == ur.TotalInstances:
			ur.State, ur.StatusText = UpstreamHealthy, i18n.T(l, "report.upstream.healthy", "healthy", ur.HealthyInstances, "total", ur.TotalInstances)
			s.UpstreamsHealthy++
		case ur.HealthyInstances > 0:
			ur.State, ur.StatusText = UpstreamPartial, i18n.T(l, "report.upstream.partial", "healthy", ur.HealthyInstances, "total", ur.TotalInstances, "names", unhealthyOn)
			s.UpstreamsPartial++
			upIssues = append(upIssues, upIssue{IssueUpstreamPartial, i18n.M("report.issue.upstream_partial", "upstream", n, "names", unhealthyOn), n, ur.UnhealthyOn})
		default:
			ur.State = UpstreamDown
			switch {
			case ur.TotalInstances == 0:
				ur.StatusText = i18n.T(l, "report.upstream.no_data")
			case a.present == 0:
				ur.StatusText = i18n.T(l, "report.upstream.not_configured", "total", ur.TotalInstances)
				upIssues = append(upIssues, upIssue{IssueUpstreamNotConfigured, i18n.M("report.issue.upstream_not_configured", "upstream", n), n, ur.UnhealthyOn})
			default:
				ur.StatusText = i18n.T(l, "report.upstream.down", "total", ur.TotalInstances)
				upIssues = append(upIssues, upIssue{IssueUpstreamDown, i18n.M("report.issue.upstream_down", "upstream", n), n, ur.UnhealthyOn})
			}
			s.UpstreamsDown++
		}
		ur.Discrepancies = discrepancies(l, in.now, cfg, n, ur.ExpectedCountry, data[n])
		discIssues = append(discIssues, ur.Discrepancies...)
		s.Discrepancies += len(ur.Discrepancies)
		rep.Upstreams = append(rep.Upstreams, ur)
	}
	s.UpstreamsTotal = len(upNames)

	// Versions and the rolling update.
	for v, names := range versions {
		rep.Versions = append(rep.Versions, VersionGroup{Version: v, Instances: names})
	}
	slices.SortFunc(rep.Versions, func(a, b VersionGroup) int {
		return cmp.Or(cmp.Compare(len(b.Instances), len(a.Instances)), cmp.Compare(a.Version, b.Version))
	})
	if len(rep.Versions) > 1 {
		rep.RolloutInProgress = true
		parts := make([]string, 0, len(rep.Versions))
		var insts []string
		for _, g := range rep.Versions {
			parts = append(parts, fmt.Sprintf("%s (%s)", g.Version, strings.Join(g.Instances, ", ")))
			insts = append(insts, g.Instances...)
		}
		slices.Sort(insts)
		rep.addM(SeverityNote, IssueRolloutInProgress, i18n.M("report.issue.rolling_update", "versions", strings.Join(parts, "; ")), insts, nil)
	}
	if s.InstancesVisible > s.InstancesExpected && !s.InstancesExpectedPending {
		rep.addM(SeverityNote, IssueInstancesExtra, i18n.M("report.issue.instances_extra", "visible", s.InstancesVisible, "expected", s.InstancesExpected), nil, nil)
	}
	if in.disc.err != "" {
		rep.addM(SeverityNote, IssueDiscoveryError, i18n.M("report.issue.discovery_error", "error", oneline.SummaryIn(l, in.disc.err)), nil, nil)
	}
	if in.disc.srvErr != nil && cfg.Discovery.DNS != "" {
		rep.addM(SeverityNote, IssueDiscoveryNoNames, i18n.M("report.issue.discovery_no_names", "error", oneline.SummaryIn(l, errText(l, in.disc.srvErr))), nil, nil)
	}
	rep.Issues = append(rep.Issues, discIssues...)
	if in.cfgErr != nil {
		rep.addM(SeverityNote, IssueControllerConfigError, i18n.M("report.issue.config_error", "error", oneline.SummaryIn(l, errText(l, in.cfgErr))), nil, nil)
	}
	if len(in.unknown) > 0 {
		rep.addM(SeverityNote, IssueConfigUnknownKeys, i18n.M("report.issue.config_unknown_keys", "keys", strings.Join(in.unknown, ", ")), nil, nil)
	}
	// The same on the instances, one entry per set of keys.
	unknownOn := map[string][]string{}
	for _, ir := range rep.Instances {
		if ir.Reload != nil && len(ir.Reload.UnknownConfigKeys) > 0 {
			k := strings.Join(ir.Reload.UnknownConfigKeys, "\x00")
			unknownOn[k] = append(unknownOn[k], ir.Name)
		}
	}
	sets := make([]string, 0, len(unknownOn))
	for k := range unknownOn {
		sets = append(sets, k)
	}
	slices.Sort(sets)
	for _, k := range sets {
		insts := unknownOn[k]
		slices.Sort(insts)
		rep.addM(SeverityNote, IssueConfigUnknownKeys, i18n.M("report.issue.instance_unknown_keys",
			"instances", strings.Join(insts, ", "), "keys", strings.ReplaceAll(k, "\x00", ", ")), insts, nil)
	}

	var restart []string
	for _, ir := range rep.Instances {
		if ir.Notify != nil && ir.Notify.RestartNeeded {
			restart = append(restart, ir.Name)
		}
	}
	if len(restart) > 0 {
		slices.Sort(restart)
		rep.addM(SeverityNote, IssueNotifyRestartNeeded, i18n.M("report.issue.notify_restart_needed",
			"instances", strings.Join(restart, ", ")), restart, nil)
	}

	applyAccounts(&rep, in, rows)
	applyScaling(&rep, in)
	applyRollout(&rep, in)
	applyConnStats(&rep, in)

	// Problems that determine the verdict.
	if unknownKind != "" {
		rep.addM(SeverityUnknown, unknownKind, unknownText, nil, nil)
	}
	if in.cycles > 0 {
		var critKind string
		var critText i18n.Message
		switch {
		case s.InstancesVisible == 0:
			critKind, critText = IssueNoInstances, i18n.M("report.issue.no_instances")
			if in.disc.err != "" {
				critText = i18n.M("report.issue.no_instances_error", "error", in.disc.err)
			}
		case s.InstancesReachable == 0 && unknownKind == "" && !in.answered && in.now.Sub(in.started) <= startupGrace(cfg):
			// Just started, and the first polls failed for every instance:
			// that is not yet a fact about the instances (the network may
			// not have admitted the new controller pod yet). Unknown until
			// something answers or the startup window is over.
			rep.addM(SeverityUnknown, IssueNoAnswerYet, i18n.M("report.issue.no_answer_yet",
				"age", i18n.Age(in.now.Sub(in.started)), "limit", i18n.Age(startupGrace(cfg))), nil, nil)
		case s.InstancesReachable == 0:
			critKind, critText = IssueNoInstancesReachable, i18n.M("report.issue.no_instances_reachable")
		case s.InstancesReady == 0 || s.TunnelsHealthy == 0:
			if since, ok := tunnelsStarting(in, rep.Issues); ok {
				// The first start (or the registration at an agent just
				// happened): the slots are being issued and the tunnels are
				// coming up. Not an outage until the window is over.
				rep.addM(SeverityUnknown, IssueTunnelsStarting, i18n.M("report.issue.tunnels_starting",
					"age", i18n.Age(in.now.Sub(since)), "limit", i18n.Age(tunnelsStartWindow)), nil, nil)
				break
			}
			critKind, critText = IssueNoHealthyTunnels, i18n.M("report.issue.no_healthy_tunnels")
		}
		if critKind == IssueNoInstances || critKind == IssueNoInstancesReachable {
			if since, ok := instancesStarting(in, rep.Issues); ok {
				// A new object whose instances are not there or do not
				// answer yet (pods being created, a previous object of the
				// same name still terminating): starting, not an outage
				// until the window is over.
				rep.addM(SeverityUnknown, IssueTunnelsStarting, i18n.M("report.issue.instances_starting_none",
					"visible", s.InstancesVisible, "expected", s.InstancesExpected,
					"age", i18n.Age(in.now.Sub(since)), "limit", i18n.Age(tunnelsStartWindow)), nil, nil)
				critKind = ""
			}
		}
		if critKind == IssueNoInstances && discoveryPending(in) {
			// Just started, and discovery has found nothing yet: not a
			// fact about the instances yet (#82). Unknown until it finds
			// one or the startup window is over.
			m := i18n.M("report.issue.discovery_pending",
				"age", i18n.Age(in.now.Sub(in.started)), "limit", i18n.Age(startupGrace(cfg)))
			if in.disc.err != "" {
				m = i18n.M("report.issue.discovery_pending_error", "error", oneline.SummaryIn(l, in.disc.err),
					"age", i18n.Age(in.now.Sub(in.started)), "limit", i18n.Age(startupGrace(cfg)))
			}
			rep.addM(SeverityUnknown, IssueDiscoveryPending, m, nil, nil)
			critKind = ""
		}
		if critKind != "" {
			rep.addM(SeverityCritical, critKind, critText, nil, nil)
		}
		if s.InstancesMissing > 0 {
			rep.addM(SeverityDegraded, IssueInstancesMissing, i18n.M("report.issue.instances_missing", "visible", s.InstancesVisible, "expected", s.InstancesExpected), nil, nil)
		}
		for _, p := range instIssues {
			rep.addM(SeverityDegraded, p.kind, p.text, []string{p.inst}, nil)
		}
		if s.InstancesReachable > 0 {
			for _, p := range upIssues {
				rep.addM(SeverityDegraded, p.kind, p.text, p.insts, []string{p.up})
			}
		}
	} else {
		// Before the first cycle there is no data: keep only unknown and
		// the information about the controller itself.
		rep.Issues = slices.DeleteFunc(rep.Issues, func(is Issue) bool {
			return is.Severity != SeverityUnknown && is.Kind != IssueControllerConfigError && is.Kind != IssueConfigUnknownKeys && is.Kind != IssueDiscoveryError
		})
	}
	visible := map[string]bool{}
	for _, ir := range rep.Instances {
		if ir.InDiscovery {
			visible[ir.Name] = true
		}
	}
	if in.cycles > 0 {
		applyPlanned(&rep, in, visible, transit, done)
	} else {
		applyPlanned(&rep, buildInput{scale: scalingView{planned: plannedSnap{enabled: ps.enabled}}, lang: l}, nil, nil, nil)
	}
	applyIntroduce(&rep, in)
	applyLeaving(&rep, in)
	rep.Changing = rep.Planned.Changing
	if in.cycles > 0 {
		applyListsStarting(&rep, in)
		applyStartPhase(&rep, in)
	}
	finishIssues(&rep)

	rep.Verdict, rep.Reason = verdictOf(l, rep.Issues)
	if rep.Verdict == VerdictOK {
		rep.Reason = i18n.T(l, "report.reason.ok", "ready", s.InstancesReady, "expected", s.InstancesExpected,
			"healthy", s.UpstreamsHealthy, "total", s.UpstreamsTotal)
		if s.InstancesExpectedPending {
			// The ready instances are counted from their answers, the
			// expected number from the lists, which are not read yet: no
			// "3 of 0" (#70).
			rep.Reason = i18n.T(l, "report.reason.ok_expected_pending", "ready", s.InstancesReady,
				"healthy", s.UpstreamsHealthy, "total", s.UpstreamsTotal)
		}
		if rep.Changing {
			rep.Reason = i18n.T(l, "report.reason.changing", "reason", rep.Reason)
		}
	}
	return rep
}

// tunnelsStartWindow is how long an egress whose tunnels have never been
// healthy is "starting" rather than critical: counted from the controller's
// start or from the moment an agent admitted the cluster (whichever is
// later). The slots are issued within seconds of the admission and the
// tunnels are up within a minute or two of the first start (50–100 s were
// measured), so a start that takes longer is a failure.
const tunnelsStartWindow = 3 * time.Minute

// tunnelsStarting reports whether "no healthy tunnel" is the start, not an
// outage, and since when the start window counts: no instance has ever
// reported a healthy tunnel (neither to this controller since it started —
// healthySeen — nor by its own answer: ready, a healthy upstream or a
// successful probe since the instance started), no other critical problem
// is known (issues so far: an agent that refuses or cannot be reached is
// the cause, said as before), and the window has not passed since the
// later of the controller's start and the last admission by an agent.
func tunnelsStarting(in buildInput, issues []Issue) (time.Time, bool) {
	if in.healthySeen || in.started.IsZero() {
		return time.Time{}, false
	}
	for _, is := range issues {
		if is.Severity == SeverityCritical {
			return time.Time{}, false
		}
	}
	for _, r := range in.rows {
		st := r.t.status
		if st == nil {
			continue
		}
		if st.Ready {
			return time.Time{}, false
		}
		for _, u := range st.Upstreams {
			if u.Healthy || u.LastProbeOKAt != nil {
				return time.Time{}, false
			}
		}
	}
	since := startSince(in)
	if in.now.Sub(since) >= tunnelsStartWindow {
		return time.Time{}, false
	}
	return since, true
}

// discoveryPending reports whether "no instance found" is a controller
// that has just started and whose discovery has not found a single address
// yet (#82): discovery by DNS, nothing found since the start, and within
// the startup window (startupGrace). A controller that has found instances
// once is not starting any more: an empty or failing discovery is reported
// as before.
func discoveryPending(in buildInput) bool {
	return in.cfg != nil && in.cfg.Discovery.DNS != "" && !in.disc.found && !in.started.IsZero() &&
		in.now.Sub(in.started) <= startupGrace(in.cfg)
}

// startKinds are the problems of an egress whose first start is not
// complete yet: instances that are not there yet, have not answered yet,
// are not ready yet or wait for their slot, and the tunnels that are
// therefore not healthy on all of them (startPhase).
var startKinds = map[string]bool{
	IssueInstancesMissing: true, IssueInstanceNeverAnswered: true, IssueInstanceNotReady: true,
	IssueUpstreamPartial: true, IssueUpstreamDown: true, IssueAccountPending: true,
}

// startSince is when the start window counts from: the later of the
// controller's start and the last admission by an agent.
func startSince(in buildInput) time.Time {
	since := in.started
	for _, st := range in.acc.servers {
		if st.acceptedSince.After(since) {
			since = st.acceptedSince
		}
	}
	return since
}

// healthyBeforeStart reports whether an instance says it had a healthy
// tunnel before the controller started: the egress was up before, so what
// is missing now is a loss, not a start. A healthy tunnel that does not say
// since when (an instance that does not report it) counts as one.
func healthyBeforeStart(in buildInput) bool {
	for _, r := range in.rows {
		st := r.t.status
		if st == nil {
			continue
		}
		for _, u := range st.Upstreams {
			if u.Healthy && (u.Since.IsZero() || u.Since.Before(in.started)) {
				return true
			}
			if u.LastProbeOKAt != nil && u.LastProbeOKAt.Before(in.started) {
				return true
			}
		}
	}
	return false
}

// instancesStarting reports whether "no instance there" or "none answers"
// is the start of a new object, and since when the window counts: no tunnel
// has ever been healthy (tunnelsStarting's conditions), and this object's
// StatefulSet was created at most tunnelsStartWindow before the controller
// started (a new object, or one created again under the same name; not a
// controller restarted in an egress that has been running). While the
// StatefulSet is not known yet because its list is being taken, within the
// startup window (startupGrace) of a controller that no instance has
// answered yet, it is not known either way, and not a fact yet: starting
// (round 4 of 1.9.0-rc.5: a recreated object whose controller took the
// lists late went critical no_instances). Without the StatefulSet otherwise
// (no scaling block, no API access, an old StatefulSet) it is critical, as
// before.
func instancesStarting(in buildInput, issues []Issue) (time.Time, bool) {
	sts := in.scale.plan.StatefulSet
	if sts == nil && stsPending(in) {
		return tunnelsStarting(in, issues)
	}
	if sts == nil || sts.Metadata.CreationTimestamp == nil || in.started.Sub(*sts.Metadata.CreationTimestamp) > tunnelsStartWindow {
		return time.Time{}, false
	}
	return tunnelsStarting(in, issues)
}

// stsPending reports whether the StatefulSet is not known yet only because
// the controller has just started: a scaling block whose API client works
// and whose StatefulSet list has not failed, no instance answered yet, and
// within the startup window.
func stsPending(in buildInput) bool {
	if in.cfg == nil || in.cfg.Scaling == nil || in.answered || in.started.IsZero() ||
		in.now.Sub(in.started) > startupGrace(in.cfg) {
		return false
	}
	return in.scale.kcErr == nil && in.scale.stsSt.err == nil
}

// listsKinds are the problems of an instance that the controller's lists
// may show to be part of a planned change (an instance stopping or starting
// in a rollout, a scale-down, a mode switch): applyPlanned suppresses them
// within their time limit, which it can only do once it has the lists.
var listsKinds = map[string]bool{IssueInstancesMissing: true}

func init() {
	for _, k := range suppressible {
		listsKinds[k] = true
	}
}

// startingKinds are the unknown kinds of a controller that has just
// started and does not know the state yet; each is bounded by the startup
// window (startupGrace). The operator's engineReport.starting reads the
// same kinds.
var startingKinds = map[string]bool{
	IssueNoPollYet: true, IssueNoAnswerYet: true, IssueListsPending: true, IssueDiscoveryPending: true,
}

// controllerStarting reports whether the verdict is unknown only because
// the controller has just started (every unknown issue is one of
// startingKinds): a change into it is logged at info (#84).
func controllerStarting(rep *Report) bool {
	if rep.Verdict != VerdictUnknown {
		return false
	}
	n := 0
	for _, is := range rep.Issues {
		if is.Severity != SeverityUnknown {
			continue
		}
		if !startingKinds[is.Kind] {
			return false
		}
		n++
	}
	return n > 0
}

// applyListsStarting: a controller that has just started and has not read
// its lists yet (listsStarting) does not know whether a stopping, missing or
// not-ready instance is part of a planned change (#68: every start during a
// rollout logged "degraded: <instance> is shutting down"). Those problems
// are notes then, and the verdict is unknown with the kind lists_pending
// until the lists are read (within the startup window; a list that fails
// or takes longer is reported as before, and so are the problems). Without
// such a problem nothing changes.
func applyListsStarting(rep *Report, in buildInput) {
	age, ok := listsStarting(in)
	if !ok {
		return
	}
	var first string
	for i := range rep.Issues {
		if is := &rep.Issues[i]; is.Severity == SeverityDegraded && listsKinds[is.Kind] {
			if first == "" {
				first = is.Text
			}
			is.Severity = SeverityNote
		}
	}
	if first == "" {
		return
	}
	for _, is := range rep.Issues {
		if is.Severity == SeverityUnknown || is.Severity == SeverityCritical {
			return // the verdict is said by that already
		}
	}
	rep.addM(SeverityUnknown, IssueListsPending, i18n.M("report.issue.lists_pending", "age", i18n.Age(age),
		"limit", i18n.Age(startupGrace(in.cfg)), "problem", first), nil, nil)
}

// applyStartPhase: the first start of the egress is not complete yet — the
// verdict has not been ok since the controller started, no instance says it
// had a healthy tunnel before that, the start window has not passed since
// the later of the controller's start and an agent's admission, nothing is
// critical, and every problem is one of a start (startKinds: an instance
// not there yet, not answering yet, not ready yet, waiting for its slot).
// Then those problems are notes and the verdict is unknown with the kind
// tunnels_starting ("the egress is starting: 1 of 2 instances ready…"): the
// second instance coming up after the first one is the start, not a
// degradation. A problem of any other kind, an egress that was ok once, or
// a start that takes longer than the window is reported as before.
func applyStartPhase(rep *Report, in buildInput) {
	if in.okSeen || in.started.IsZero() || rep.Summary.InstancesReachable == 0 || healthyBeforeStart(in) {
		return // (nothing answers: no_answer_yet, instancesStarting or critical say it)
	}
	since := startSince(in)
	if in.now.Sub(since) >= tunnelsStartWindow {
		return
	}
	degraded, unknown := 0, false
	for _, is := range rep.Issues {
		switch is.Severity {
		case SeverityCritical:
			return
		case SeverityUnknown:
			unknown = true
		case SeverityDegraded:
			if !startKinds[is.Kind] {
				return
			}
			degraded++
		}
	}
	if degraded == 0 {
		return
	}
	for i := range rep.Issues {
		if rep.Issues[i].Severity == SeverityDegraded {
			rep.Issues[i].Severity = SeverityNote
		}
	}
	if !unknown {
		s := rep.Summary
		rep.addM(SeverityUnknown, IssueTunnelsStarting, i18n.M("report.issue.instances_starting",
			"ready", s.InstancesReady, "expected", s.InstancesExpected,
			"age", i18n.Age(in.now.Sub(since)), "limit", i18n.Age(tunnelsStartWindow)), nil, nil)
	}
}

// verdictOf returns the verdict by the most important entry and the reason:
// for unknown and critical, the text of the first such entry; for degraded,
// up to three problems.
func verdictOf(l i18n.Lang, issues []Issue) (string, string) {
	var degraded []string
	for _, is := range issues {
		switch is.Severity {
		case SeverityUnknown, SeverityCritical:
			return is.Severity, is.Text
		case SeverityDegraded:
			degraded = append(degraded, is.Text)
		}
	}
	if len(degraded) > 0 {
		return VerdictDegraded, joinReason(l, degraded)
	}
	return VerdictOK, ""
}

// findUp returns the instance's upstream by name; nil if it is not in the
// instance's configuration.
func findUp(st *instanceStatus, name string) *upstreamStatus {
	for i := range st.Upstreams {
		if st.Upstreams[i].Name == name {
			return &st.Upstreams[i]
		}
	}
	return nil
}

// labelFrom builds the upstream's description from the instances' answers:
// the first non-empty value of each field (instances are listed by name).
func labelFrom(tds []tunnelData) label {
	pick := func(get func(u *upstreamStatus) string) string {
		for _, td := range tds {
			if v := get(td.u); v != "" {
				return v
			}
		}
		return ""
	}
	return label{
		title:           pick(func(u *upstreamStatus) string { return u.Title }),
		hosting:         pick(func(u *upstreamStatus) string { return u.Hosting }),
		city:            pick(func(u *upstreamStatus) string { return u.City }),
		expectedCountry: strings.ToUpper(pick(func(u *upstreamStatus) string { return u.ExpectedCountry })),
	}
}

func mostCommon(m map[string]int) string {
	best, n := "", 0
	for k, v := range m {
		if v > n || v == n && k < best {
			best, n = k, v
		}
	}
	return best
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortAddrs(keys)
	return keys
}

// sortAddrs sorts addresses (address or address:port) in ascending order as
// addresses, not as strings (198.51.100.2 before 198.51.100.200); anything
// else as strings, at the end.
func sortAddrs(ss []string) {
	key := func(s string) (netip.AddrPort, bool) {
		if ap, err := netip.ParseAddrPort(s); err == nil {
			return ap, true
		}
		if a, err := netip.ParseAddr(s); err == nil {
			return netip.AddrPortFrom(a, 0), true
		}
		return netip.AddrPort{}, false
	}
	slices.SortFunc(ss, func(a, b string) int {
		ka, oka := key(a)
		kb, okb := key(b)
		switch {
		case oka && okb:
			return cmp.Or(ka.Compare(kb), cmp.Compare(a, b))
		case oka != okb:
			if oka {
				return -1
			}
			return 1
		}
		return cmp.Compare(a, b)
	})
}

// fillUpstreamFacts fills in the server, the actual exit and the upstream's
// total counters over reachable instances.
func fillUpstreamFacts(l i18n.Lang, ur *UpstreamReport, now time.Time, tds []tunnelData) {
	ur.Server.Addresses = []string{}
	ur.Exit.IPs, ur.Exit.Countries, ur.Exit.Colos = []string{}, []string{}, []string{}
	ips, countries := map[string]int{}, map[string]int{}
	var freshest *time.Time
	for _, td := range tds {
		u := td.u
		if sv := u.Server; sv != nil && ur.Server.Host == "" {
			ur.Server.Host = sv.Host
			if sv.Port != 0 {
				port := sv.Port
				ur.Server.Port = &port
			}
		}
		if !td.usable {
			continue
		}
		ur.ConnectionsActive += u.ConnectionsActive
		ur.ConnectionsTotal += u.ConnectionsTotal
		ur.ConnectionsFailed += u.ConnectionsFailed
		ur.BytesIn += u.BytesIn
		ur.BytesOut += u.BytesOut
		ur.TunnelRxBytes += u.TunnelRxBytes
		ur.TunnelTxBytes += u.TunnelTxBytes
		if sv := u.Server; sv != nil {
			if sv.Address != "" && !slices.Contains(ur.Server.Addresses, sv.Address) {
				ur.Server.Addresses = append(ur.Server.Addresses, sv.Address)
			}
			if sv.ResolveError != "" {
				ur.Server.ResolveErrors++
			}
		}
		if e := u.Exit; e != nil && e.IP != "" {
			ips[e.IP]++
			if !slices.Contains(ur.Exit.IPs, e.IP) {
				ur.Exit.IPs = append(ur.Exit.IPs, e.IP)
			}
			if e.Country != "" {
				countries[e.Country]++
				if !slices.Contains(ur.Exit.Countries, e.Country) {
					ur.Exit.Countries = append(ur.Exit.Countries, e.Country)
				}
			}
			if e.Colo != "" && !slices.Contains(ur.Exit.Colos, e.Colo) {
				ur.Exit.Colos = append(ur.Exit.Colos, e.Colo)
			}
			if e.DetectedAt != nil && (freshest == nil || e.DetectedAt.After(*freshest)) {
				freshest = e.DetectedAt
			}
		}
	}
	sortAddrs(ur.Server.Addresses)
	sortAddrs(ur.Exit.IPs)
	slices.Sort(ur.Exit.Countries)
	slices.Sort(ur.Exit.Colos)
	ur.Exit.IP, ur.Exit.Country = mostCommon(ips), mostCommon(countries)
	ur.Exit.DetectedAt = ptrTimeP(freshest)
	ur.Exit.AgeSeconds, ur.Exit.AgeText = ageOfIn(l, now, freshest)
}

// discrepancies lists the upstream's discrepancies over reachable
// instances. Severity is note, and degraded for the kinds in
// verdict.degrade_on.
func discrepancies(l i18n.Lang, now time.Time, cfg *Config, name, expected string, tds []tunnelData) []Issue {
	out := []Issue{}
	add := func(kind string, insts []string, text string) {
		sev := SeverityNote
		if cfg.degrades(kind) {
			sev = SeverityDegraded
		}
		out = append(out, Issue{Severity: sev, Kind: kind, Instances: nonNil(insts), Upstreams: []string{name}, Text: oneline.SummaryIn(l, text)})
	}
	byIP := map[string][]string{}
	byWrongCountry := map[string][]string{}
	byServer := map[string][]string{}
	type change struct{ from, to string }
	changes := map[change][]string{}
	var changedAt time.Time
	var resolveInsts, staleInsts []string
	var resolveErr, staleErr, host, lastAddr string
	var staleAge time.Duration
	for _, td := range tds {
		if !td.usable {
			continue
		}
		u := td.u
		if e := u.Exit; e != nil {
			if e.IP != "" {
				byIP[e.IP] = append(byIP[e.IP], td.inst)
			}
			if expected != "" && e.Country != "" && e.Country != expected {
				byWrongCountry[e.Country] = append(byWrongCountry[e.Country], td.inst)
			}
			if e.ChangedAt != nil && e.PreviousIP != "" && now.Sub(*e.ChangedAt) <= exitChangeWindow {
				k := change{e.PreviousIP, e.IP}
				changes[k] = append(changes[k], td.inst)
				if e.ChangedAt.After(changedAt) {
					changedAt = *e.ChangedAt
				}
			}
			if e.Stale {
				staleInsts = append(staleInsts, td.inst)
				staleErr = cmp.Or(staleErr, oneline.SummaryIn(l, e.Error))
				if e.DetectedAt != nil {
					staleAge = max(staleAge, now.Sub(*e.DetectedAt))
				}
			}
		}
		if sv := u.Server; sv != nil {
			if sv.Address != "" {
				byServer[sv.Address] = append(byServer[sv.Address], td.inst)
			}
			// The tunnel runs on the last address, but the name does not
			// resolve. If there is no address at all, the tunnel is not up,
			// which shows in its state.
			if sv.ResolveError != "" && sv.Address != "" {
				resolveInsts = append(resolveInsts, td.inst)
				resolveErr, host, lastAddr = cmp.Or(resolveErr, oneline.SummaryIn(l, sv.ResolveError)), sv.Host, cmp.Or(lastAddr, sv.Address)
			}
		}
	}
	for _, c := range sortedKeys(byWrongCountry) {
		insts := byWrongCountry[c]
		add(DiscCountryMismatch, insts, i18n.T(l, "report.disc.country_mismatch", "upstream", name, "country", c, "expected", expected, "names", strings.Join(insts, ", ")))
	}
	if len(byIP) > 1 {
		var parts, insts []string
		for _, ip := range sortedKeys(byIP) {
			parts = append(parts, fmt.Sprintf("%s (%s)", ip, strings.Join(byIP[ip], ", ")))
			insts = append(insts, byIP[ip]...)
		}
		slices.Sort(insts)
		add(DiscExitIPSplit, insts, i18n.T(l, "report.disc.exit_ip_split", "upstream", name, "parts", strings.Join(parts, "; ")))
	}
	if len(changes) > 0 {
		var parts, insts []string
		keys := make([]change, 0, len(changes))
		for k := range changes {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b change) int { return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(a.to, b.to)) })
		for _, k := range keys {
			parts = append(parts, i18n.T(l, "report.disc.exit_ip_change", "from", k.from, "to", k.to, "names", strings.Join(changes[k], ", ")))
			insts = append(insts, changes[k]...)
		}
		slices.Sort(insts)
		add(DiscExitIPChanged, insts, i18n.T(l, "report.disc.exit_ip_changed", "upstream", name, "changes", strings.Join(parts, "; "), "age", i18n.Age(now.Sub(changedAt))))
	}
	if len(byServer) > 1 {
		var parts, insts []string
		for _, a := range sortedKeys(byServer) {
			parts = append(parts, fmt.Sprintf("%s (%s)", a, strings.Join(byServer[a], ", ")))
			insts = append(insts, byServer[a]...)
		}
		slices.Sort(insts)
		add(DiscServerSplit, insts, i18n.T(l, "report.disc.server_split", "upstream", name, "parts", strings.Join(parts, "; ")))
	}
	if len(resolveInsts) > 0 {
		add(DiscResolveError, resolveInsts, i18n.T(l, "report.disc.resolve_error", "upstream", name, "host", host,
			"names", strings.Join(resolveInsts, ", "), "address", lastAddr, "error", resolveErr))
	}
	if len(staleInsts) > 0 {
		text := i18n.T(l, "report.disc.exit_stale", "upstream", name, "names", strings.Join(staleInsts, ", "))
		if staleAge > 0 {
			text = i18n.T(l, "report.disc.exit_stale_age", "text", text, "age", i18n.Age(staleAge))
		}
		if staleErr != "" {
			text += ": " + staleErr
		}
		add(DiscExitStale, staleInsts, text)
	}
	return out
}

// tunnelReport builds the tunnels[] row for an instance×upstream pair.
func tunnelReport(l i18n.Lang, now time.Time, ir InstanceReport, name string, lb label, u *upstreamStatus, cell Cell, usable bool) TunnelReport {
	tr := TunnelReport{
		ID:              ir.Name + "/" + name,
		Instance:        ir.Name,
		InstanceAddress: ir.Address,
		Node:            ir.Node,
		Upstream:        name,
		Title:           cmp.Or(lb.title, name),
		Hosting:         lb.hosting,
		City:            lb.city,
		ExpectedCountry: lb.expectedCountry,
		State:           cell.State,
		Healthy:         cell.Healthy,
		LatencyMs:       cell.LatencyMs,
		Stale:           !usable,
		DataAgeSeconds:  ir.DataAgeSeconds,
	}
	if u == nil {
		tr.statusMsg = i18n.M("report.tunnel.absent")
		if !usable {
			tr.statusMsg = staleSuffix(tr.statusMsg, ir)
		}
		tr.StatusText = tr.statusMsg.In(l)
		return tr
	}
	tr.Problem = oneline.Join(u.Problem)
	if u.ExpectedCountry != "" {
		tr.ExpectedCountry = strings.ToUpper(u.ExpectedCountry) // the instance's own (may differ while the configuration is being edited)
	}
	if !u.Since.IsZero() {
		tr.Since = ptrTime(u.Since)
		tr.StateForSeconds, tr.StateForText = ageOfIn(l, now, &u.Since)
	}
	if u.ProbeLastLatencyMs != nil {
		tr.LatencyLastMs = ptrF(round1(*u.ProbeLastLatencyMs))
	}
	tr.LastProbeAt, tr.LastProbeOKAt, tr.LastProbeFailAt = ptrTimeP(u.LastProbeAt), ptrTimeP(u.LastProbeOKAt), ptrTimeP(u.LastProbeFailAt)
	tr.ProbesOK, tr.ProbesFailed = u.ProbesOK, u.ProbesFailed
	tr.LastHandshakeAt = ptrTimeP(u.LastHandshakeAt)
	if u.LastHandshakeAt != nil {
		tr.HandshakeAgeSeconds = ageSeconds(now, u.LastHandshakeAt)
	} else if u.HandshakeAgeSeconds != nil {
		tr.HandshakeAgeSeconds = ptrF(round1(*u.HandshakeAgeSeconds))
	}
	tr.ConnectionsActive, tr.ConnectionsTotal, tr.ConnectionsFailed = u.ConnectionsActive, u.ConnectionsTotal, u.ConnectionsFailed
	tr.BytesIn, tr.BytesOut, tr.TunnelRxBytes, tr.TunnelTxBytes = u.BytesIn, u.BytesOut, u.TunnelRxBytes, u.TunnelTxBytes
	tr.LastError, tr.LastErrorKind, tr.LastErrorAt = oneline.Join(u.LastError), u.LastErrorKind, ptrTimeP(u.LastErrorAt)
	if sv := u.Server; sv != nil {
		tr.Server = &TunnelServer{
			Host: sv.Host, Port: sv.Port, Source: sv.Source, IsName: sv.IsName, Address: sv.Address,
			Addresses: nonNil(sv.Addresses), ResolvedAt: ptrTimeP(sv.ResolvedAt), ResolveError: sv.ResolveError,
			ResolveErrorAt: ptrTimeP(sv.ResolveErrorAt), PreviousAddress: sv.PreviousAddress,
			ChangedAt: ptrTimeP(sv.ChangedAt), Changes: sv.Changes,
		}
	}
	if e := u.Exit; e != nil {
		tr.Exit = &TunnelExit{
			IP: e.IP, Country: e.Country, Colo: e.Colo, DetectedAt: ptrTimeP(e.DetectedAt), Stale: e.Stale,
			CountryMismatch: e.CountryMismatch, Error: e.Error, ErrorAt: ptrTimeP(e.ErrorAt),
			PreviousIP: e.PreviousIP, ChangedAt: ptrTimeP(e.ChangedAt),
		}
		tr.Exit.AgeSeconds, tr.Exit.AgeText = ageOfIn(l, now, e.DetectedAt)
	}
	tr.statusMsg = tunnelText(now, tr, u)
	if !usable {
		tr.statusMsg = staleSuffix(tr.statusMsg, ir)
	}
	tr.StatusText = tr.statusMsg.In(l)
	return tr
}

// staleSuffix appends "data is stale" to a tunnel's status.
func staleSuffix(m i18n.Message, ir InstanceReport) i18n.Message {
	if ir.DataAgeSeconds != nil {
		return i18n.M("report.tunnel.stale", "status", m, "age", i18n.Age(ir.dataAge))
	}
	return i18n.M("report.tunnel.no_data", "status", m)
}

// tunnelText describes the tunnel's state in words. Texts relayed from the
// instance (u) are already in the report's language (localized).
func tunnelText(now time.Time, tr TunnelReport, u *upstreamStatus) i18n.Message {
	switch tr.State {
	case "healthy":
		if tr.LatencyMs != nil {
			return i18n.M("report.tunnel.healthy_latency", "ms", fmt.Sprintf("%.0f", *tr.LatencyMs))
		}
		return i18n.M("report.tunnel.healthy")
	case "unhealthy":
		m := i18n.M("report.tunnel.unhealthy")
		if !u.Since.IsZero() {
			m = i18n.M("report.tunnel.unhealthy_for", "age", i18n.Age(max(now.Sub(u.Since), 0)))
		}
		if u.LastError != "" {
			m = i18n.M("report.tunnel.with_error", "status", m, "error", shortT(u.LastError))
		}
		return m
	case "unavailable":
		why := i18n.M("report.tunnel.unknown_cause")
		if u.Problem != "" {
			why = oneline.SummaryMsg(u.Problem)
		}
		return i18n.M("report.tunnel.unavailable", "why", why)
	case "unknown":
		return i18n.M("report.tunnel.first_probe")
	}
	return i18n.Plain(tr.State)
}

// shortT is a parameter value rendered with shortText in the reader's
// language.
type shortT string

// Localize implements i18n.Localizer.
func (s shortT) Localize(l i18n.Lang) string { return shortText(l, string(s)) }

// shortText makes one line for a summary: a multi-line text becomes its
// first line and "… and N more", spaces are collapsed, at most 160
// characters.
func shortText(l i18n.Lang, s string) string {
	s = strings.Join(strings.Fields(oneline.SummaryIn(l, s)), " ")
	if r := []rune(s); len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return s
}

// better reports whether row a is preferable to b for one name.
func better(a, b row) bool {
	if a.t.inDiscovery != b.t.inDiscovery {
		return a.t.inDiscovery
	}
	return a.t.lastOK.After(b.t.lastOK)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// renderAll renders messages in l (an empty list, not nil, for none).
func renderAll(l i18n.Lang, ms []i18n.Message) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.In(l))
	}
	return out
}

// joinReason joins the first three problems and says how many more there are.
func joinReason(l i18n.Lang, p []string) string {
	const n = 3
	if len(p) <= n {
		return strings.Join(p, "; ")
	}
	return i18n.T(l, "report.reason.more", "reasons", strings.Join(p[:n], "; "), "n", len(p)-n)
}

// fmtAgeIn renders a duration in language l: "7s", "3m 5s", "2h 10m",
// "3d 4h" in English. Human texts take i18n.Age(d) as a message parameter
// (rendered in the reader's language) or use fmtAgeIn.
func fmtAgeIn(l i18n.Lang, d time.Duration) string {
	return i18n.FormatDuration(l, d, i18n.StyleAge)
}
