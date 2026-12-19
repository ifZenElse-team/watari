// Package controller is the egress state controller: it finds all proxy
// instances, polls their /status and serves the combined state of the whole
// egress in one request (/status, /check, the text table, metrics).
//
// The controller observes: it holds no tunnels, carries no traffic, does not
// manage instances and does not talk to the Kubernetes API; it only sends an
// alert when egress is unavailable as a whole (alert.go). Optional blocks
// extend this: accounts (managed connections at bannin agents), scaling and
// rollout (the Kubernetes API).
package controller

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/webui/uiconfig"
)

// Duration — a duration as a Go string ("5s"), as in the proxy configuration.
type Duration = config.Duration

// Config — the controller configuration (a separate YAML file).
type Config struct {
	// Language — language of human-readable texts: /status, /check and the
	// web UI when the request does not ask for one, the alert, command
	// output. en | ru; "" — en. Overridden by the -lang flag and WATARI_LANG.
	Language string `yaml:"language"`
	LogLevel string `yaml:"log_level"`
	// Listen — the address of the controller's service port.
	Listen string `yaml:"listen"`
	// MetricsListen — the address of a separate read-only port that serves
	// only GET /metrics (the same metrics as on the service port): it can be
	// opened to a scraper without opening /status, /check and the replica
	// endpoints. "" — off.
	MetricsListen string `yaml:"metrics_listen"`
	// ObjectUID — the UID of the Egress object this controller serves (the
	// operator writes it; "" — not known, a controller set up by hand). It
	// is reported in /status (controller.object_uid) and on /healthz, so
	// that the controller of an object deleted and created again under the
	// same name, still terminating behind the same Service, is not taken
	// for this one's: neither by the operator (the object's status) nor by
	// the replicas (the leader election).
	ObjectUID string `yaml:"object_uid"`
	// ObjectCreated — when the Egress object was created (its
	// creationTimestamp; the operator writes it since 1.9.1; zero — not
	// known). An instance that answers with a start time (started_at) at or
	// after it is this object's: no pod of a previous object of the same
	// name starts after that object is gone (foreign.go). With it a
	// controller does not need the pod lists to poll its instances.
	ObjectCreated time.Time `yaml:"object_created"`
	// ExpectedInstances — how many proxy instances there should be (replicas
	// of the StatefulSet). Fewer — verdict degraded, none — critical. Not set
	// together with a scaling block: the expected number is derived from it
	// (Controller.expected).
	ExpectedInstances int `yaml:"expected_instances"`
	// Upstreams — the expected upstreams and their order in responses. The
	// controller takes the server description (title, hosting, city, country)
	// from the instances' responses (it is set once — in the egress
	// configuration), and the exit address and country from exit detection.
	// An upstream in the list that no instance has is "unhealthy everywhere".
	Upstreams []UpstreamRef `yaml:"upstreams"`
	Discovery Discovery     `yaml:"discovery"`
	Poll      Poll          `yaml:"poll"`
	Check     Check         `yaml:"check"`
	Verdict   VerdictRules  `yaml:"verdict"`
	Alert     Alert         `yaml:"alert"`
	Reload    Reload        `yaml:"reload"`
	// Replicas — replicas of the controller itself (leader election: one of
	// them sends the alert and makes changes at bannin agents). Empty dns —
	// alert.peers is used (the former place of this setting).
	Replicas Replicas `yaml:"replicas"`
	// Accounts — management of the instances' connections on VPN servers
	// through bannin agents (see docs/reference.md, "Managed connections"). No
	// block — the controller only observes, as before.
	Accounts *Accounts `yaml:"accounts"`
	// UI — the read-only web interface (internal/webui, docs/reference.md,
	// "Web UI"). No block or enabled: false — disabled.
	UI *uiconfig.Config `yaml:"ui"`

	// Scaling — the desired number of egress instances and its management
	// through the Kubernetes API (docs/reference.md, "Scaling"). No block —
	// the controller does not deal with the number of instances and does not
	// call the Kubernetes API.
	Scaling *Scaling `yaml:"scaling"`

	// Rollout — rollout driven by the controller (docs/reference.md,
	// "Rollout"): the gate after the canary and the verification periods. No
	// block — defaults (promote: manual). Requires a scaling block.
	Rollout *Rollout `yaml:"rollout"`

	// expectedSet — expected_instances is set in the file (not a default).
	expectedSet bool
}

// rollout — the effective rollout settings (no block — defaults).
func (c *Config) rollout() Rollout {
	if c.Rollout != nil {
		return *c.Rollout
	}
	return DefaultRollout()
}

// expectedUnset — the value of ExpectedInstances before parsing: tells "not
// set" from an explicit (including an invalid) value.
const expectedUnset = -1 << 30

// Replicas — the other controller replicas: the leader is the one with the
// lowest address among those answering /healthz.
type Replicas struct {
	DNS  string `yaml:"dns"`  // name of the headless Service of the controller replicas; "" — alert.peers.dns
	Port int    `yaml:"port"` // the replicas' service port
}

// replicas — the effective replica settings: replicas, otherwise alert.peers.
func (c *Config) replicas() Replicas {
	if c.Replicas.DNS != "" {
		return c.Replicas
	}
	return Replicas{DNS: c.Alert.Peers.DNS, Port: c.Alert.Peers.Port}
}

// Accounts — the connection manager: for every instance and each of its
// managed upstreams (key_source: managed) the slot "<cluster>/<instance>" at
// the server's bannin agent is registered with the instance's current public
// key, and the server parameters are delivered to the instance; slots are
// renewed; surplus ones are removed.
type Accounts struct {
	// Cluster — the cluster in the slot name (cluster-a); must be allowed for
	// the controller's certificate in the agent's config (clients[].clusters).
	Cluster string `yaml:"cluster"`
	// InstancePrefix — the name of the instances' StatefulSet: the expected
	// set of slots is <prefix>-0 … <prefix>-(expected_instances-1).
	InstancePrefix string        `yaml:"instance_prefix"`
	TLS            AccountsTLS   `yaml:"tls"`
	Servers        []AgentServer `yaml:"servers"`
	// Interval — reconciliation (slot lists at the agents, registration,
	// delivery of parameters).
	Interval Duration `yaml:"interval"`
	// RenewInterval — renewal of the lease of own slots (POST /v1/renew);
	// noticeably more often than the agent's lease term (peers.lease_ttl, 24h
	// by default). Earlier — if a slot expires sooner than this interval.
	RenewInterval Duration `yaml:"renew_interval"`
	// OrphanAfter — a slot without an instance (name outside the expected set
	// and no such instance visible) or not used by the instance for longer
	// than this is deleted.
	OrphanAfter Duration `yaml:"orphan_after"`
	// ActiveHandshake — a slot with a handshake fresher than this is never
	// deleted (traffic flows, so the key is alive somewhere), only flagged.
	ActiveHandshake Duration `yaml:"active_handshake"`
	// PendingGrace — how long an instance's managed upstream may wait for
	// parameters before this becomes the issues[] entry account_pending
	// (degraded).
	PendingGrace Duration `yaml:"pending_grace"`
	// RequestTimeout — the time limit of one request to an agent or instance.
	RequestTimeout Duration `yaml:"request_timeout"`
	// RetryMax — the upper limit of the retry backoff after errors of an
	// agent or instance (starts at interval, doubles).
	RetryMax Duration `yaml:"retry_max"`
	// Label — a human-readable label of the slot at the agent (may become
	// part of the entry name in the Amnezia app); "" — no label.
	Label string `yaml:"label"`
	// Decommission — take out of service: release all of this cluster's slots
	// at the agents and stop registering and renewing (the operator switches
	// this on when an Egress object is deleted, before removing the
	// finalizer). The result is /status accounts.decommissioned.
	Decommission bool `yaml:"decommission"`
	// Leaving — servers taken out of the egress whose slots of this cluster
	// are still to be released (the operator writes them when a server is
	// removed from the Egress object, and drops them once the release is
	// reported or its time is up): the controller registers and renews
	// nothing there, waits until no instance reports the upstream any more
	// (at most leaveUseWait from since), then releases the cluster's slots
	// at the agent and reports it in /status accounts.leaving. An entry
	// whose upstream is also in servers (the server was added back) or
	// whose agent is the agent of a server (renamed) releases nothing.
	Leaving []LeavingServer `yaml:"leaving"`
}

// LeavingServer — a server whose slots are being released (accounts.leaving):
// the agent fields of servers[], and since when it is leaving.
type LeavingServer struct {
	AgentServer `yaml:",inline"`
	// Since — when the server was taken out (RFC 3339): the wait for the
	// instances counts from here. "" — from when this controller first saw
	// the entry.
	Since string `yaml:"since"`
}

// since — Since as a time (zero when empty or not a time).
func (s LeavingServer) since() time.Time {
	t, err := time.Parse(time.RFC3339, s.Since)
	if err != nil {
		return time.Time{}
	}
	return t
}

// leavingActive — the leaving servers whose upstream is not in servers (a
// server added back is a server again), each upstream once.
func (a *Accounts) leavingActive() []LeavingServer {
	var out []LeavingServer
	for _, l := range a.Leaving {
		if slices.ContainsFunc(a.Servers, func(s AgentServer) bool { return s.Upstream == l.Upstream }) ||
			slices.ContainsFunc(out, func(o LeavingServer) bool { return o.Upstream == l.Upstream }) {
			continue
		}
		out = append(out, l)
	}
	return out
}

// sharedAgent — the upstream of a server whose agent is the agent of the
// leaving server l ("" — none): the server was renamed, its slots (named
// after the cluster and the instance, not the server) are the ones in use.
func (a *Accounts) sharedAgent(l LeavingServer) string {
	for _, s := range a.Servers {
		if sameAgent(s.Agent, l.Agent) {
			return s.Upstream
		}
	}
	return ""
}

// sameAgent reports whether two agent URLs name the same agent (a trailing
// slash and the case of the scheme and host do not matter).
func sameAgent(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimSuffix(s, "/")) }
	return norm(a) == norm(b)
}

// AccountsTLS — the controller's own key pair and what agents are verified
// with.
//
// The client side (cert_file, key_file) is a certificate from a CA (Vault PKI
// pki-agents, role peers-client) or a self-signed one (`watari controller
// keygen`): the controller does not care, the agent verifies it. The files
// are re-read on the fly (a certificate from Vault lives for a day).
//
// Agent verification is set per server: the CA (ca_file — shared by all
// servers) and/or fingerprints of the agent's public key (servers[].pins and
// the server's entry in server_pins_file). With fingerprints the agent is
// accepted by fingerprint; with both a CA and fingerprints — by either of the
// two (a transition without downtime). ca_file is optional if every server
// has fingerprints.
type AccountsTLS struct {
	CertFile string `yaml:"cert_file"`
	KeyFile  string `yaml:"key_file"`
	CAFile   string `yaml:"ca_file"`
	// ServerPinsFile — a YAML file "upstream → fingerprints of the agent's
	// key" (`vpn-1: [sha256:…]`); re-read on the fly (once per
	// reconciliation, on change). Fingerprints from the file are added to
	// servers[].pins.
	ServerPinsFile string `yaml:"server_pins_file"`
}

// AgentServer — the bannin agent of one VPN server.
type AgentServer struct {
	Upstream string `yaml:"upstream"` // upstream name at the instances (vpn-1)
	Agent    string `yaml:"agent"`    // https://host:port of the agent — directly, not through egress
	// ServerName — the name in the agent's certificate for CA verification; "" — the host from agent.
	ServerName string `yaml:"server_name"`
	// Pins — fingerprints of the agent's public key ("sha256:…" from `peers
	// keygen` / `bannin fingerprint`); several — while the key is being
	// rotated.
	Pins []string `yaml:"pins"`
	// JoinTokenFile — a file with a one-time join token of this agent
	// (`bannin token create` on the server): when the agent does not know the
	// controller's key, the controller presents the token and the agent
	// registers it by itself. The file is read when needed; absent or empty —
	// no token. "" — not used.
	JoinTokenFile string `yaml:"join_token_file"`
	// Held — slots of the cluster have been seen at this agent (the operator
	// remembers it in status.peers.slotsHeldAt and writes it on
	// decommission): an agent that does not answer during decommission is
	// waited for. Without it (and without such a slot seen by this replica)
	// an agent that does not answer holds nothing to release, and
	// decommission does not wait for it.
	Held bool `yaml:"held"`
}

// applyDefaults — default values of the unset fields of the accounts block.
func (a *Accounts) applyDefaults() {
	def := func(d *Duration, v time.Duration) {
		if *d == 0 {
			*d = Duration(v)
		}
	}
	if a.InstancePrefix == "" {
		a.InstancePrefix = "watari"
	}
	def(&a.Interval, 30*time.Second)
	def(&a.RenewInterval, time.Hour)
	def(&a.OrphanAfter, 30*time.Minute)
	def(&a.ActiveHandshake, 3*time.Minute)
	def(&a.PendingGrace, 2*time.Minute)
	def(&a.RequestTimeout, 15*time.Second)
	def(&a.RetryMax, time.Minute)
}

var clusterRe = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// validAgentURL reports whether s is https://host[:port] without a path.
func validAgentURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.User == nil
}

// validate — errors of the accounts block (certificate files are not read
// here: CI does not have them).
func (a *Accounts) validate() []error {
	var errs []error
	add := func(e *i18n.Error) { errs = append(errs, e) }
	if !clusterRe.MatchString(a.Cluster) {
		add(i18n.Errorf("ctlconfig.accounts.cluster", "value", strconv.Quote(a.Cluster)))
	}
	if !nameRe.MatchString(a.InstancePrefix) {
		add(i18n.Errorf("ctlconfig.accounts.instance_prefix", "value", strconv.Quote(a.InstancePrefix)))
	}
	if a.TLS.CertFile == "" || a.TLS.KeyFile == "" {
		add(i18n.Errorf("ctlconfig.accounts.tls_pair"))
	}
	if a.TLS.CAFile == "" && a.TLS.ServerPinsFile == "" {
		var without []string
		for _, s := range a.Servers {
			if len(s.Pins) == 0 {
				without = append(without, s.Upstream)
			}
		}
		for _, s := range a.Leaving {
			if len(s.Pins) == 0 {
				without = append(without, s.Upstream)
			}
		}
		if len(without) > 0 {
			add(i18n.Errorf("ctlconfig.accounts.ca_file", "upstreams", strings.Join(without, ", ")))
		}
	}
	if a.TLS.ServerPinsFile != "" && !filepath.IsAbs(a.TLS.ServerPinsFile) {
		add(i18n.Errorf("ctlconfig.accounts.pins_file_path", "value", strconv.Quote(a.TLS.ServerPinsFile)))
	}
	if len(a.Servers) == 0 && len(a.Leaving) == 0 {
		add(i18n.Errorf("ctlconfig.accounts.servers"))
	}
	seen := map[string]bool{}
	for i, s := range a.Servers {
		if !nameRe.MatchString(s.Upstream) {
			add(i18n.Errorf("ctlconfig.accounts.server_upstream", "i", i, "value", strconv.Quote(s.Upstream)))
		}
		if seen[s.Upstream] {
			add(i18n.Errorf("ctlconfig.accounts.server_upstream_dup", "i", i, "value", strconv.Quote(s.Upstream)))
		}
		seen[s.Upstream] = true
		if !validAgentURL(s.Agent) {
			add(i18n.Errorf("ctlconfig.accounts.server_agent", "i", i, "value", strconv.Quote(s.Agent)))
		}
		if s.ServerName != "" && !config.ValidHostname(s.ServerName) {
			if _, err := netip.ParseAddr(s.ServerName); err != nil {
				add(i18n.Errorf("ctlconfig.accounts.server_name", "i", i, "value", strconv.Quote(s.ServerName)))
			}
		}
		if _, err := parsePinList(s.Pins); err != nil {
			add(i18n.Wrap(err, "ctlconfig.accounts.server_pins", "i", i))
		}
		if s.JoinTokenFile != "" && !filepath.IsAbs(s.JoinTokenFile) {
			add(i18n.Errorf("ctlconfig.accounts.join_token_file", "i", i, "value", strconv.Quote(s.JoinTokenFile)))
		}
	}
	for i, s := range a.Leaving {
		if !nameRe.MatchString(s.Upstream) {
			add(i18n.Errorf("ctlconfig.accounts.leaving_upstream", "i", i, "value", strconv.Quote(s.Upstream)))
		}
		if !validAgentURL(s.Agent) {
			add(i18n.Errorf("ctlconfig.accounts.leaving_agent", "i", i, "value", strconv.Quote(s.Agent)))
		}
		if s.ServerName != "" && !config.ValidHostname(s.ServerName) {
			if _, err := netip.ParseAddr(s.ServerName); err != nil {
				add(i18n.Errorf("ctlconfig.accounts.leaving_server_name", "i", i, "value", strconv.Quote(s.ServerName)))
			}
		}
		if _, err := parsePinList(s.Pins); err != nil {
			add(i18n.Wrap(err, "ctlconfig.accounts.leaving_pins", "i", i))
		}
		if s.Since != "" && s.since().IsZero() {
			add(i18n.Errorf("ctlconfig.accounts.leaving_since", "i", i, "value", strconv.Quote(s.Since)))
		}
	}
	if a.Interval.D() < time.Second {
		add(i18n.Errorf("ctlconfig.accounts.interval"))
	}
	if a.RenewInterval.D() < time.Minute || a.RenewInterval.D() > 6*time.Hour {
		add(i18n.Errorf("ctlconfig.accounts.renew_interval"))
	}
	if a.OrphanAfter.D() < time.Minute {
		add(i18n.Errorf("ctlconfig.accounts.orphan_after"))
	}
	if a.ActiveHandshake.D() < 0 {
		add(i18n.Errorf("ctlconfig.accounts.active_handshake"))
	}
	if a.PendingGrace < a.Interval {
		add(i18n.Errorf("ctlconfig.accounts.pending_grace"))
	}
	if a.RequestTimeout.D() <= 0 || a.RequestTimeout.D() > time.Minute {
		add(i18n.Errorf("ctlconfig.accounts.request_timeout"))
	}
	if a.RetryMax < a.Interval {
		add(i18n.Errorf("ctlconfig.accounts.retry_max"))
	}
	if len([]rune(a.Label)) > 64 || strings.ContainsAny(a.Label, "\n\r\t") || strings.TrimSpace(a.Label) != a.Label {
		add(i18n.Errorf("ctlconfig.accounts.label"))
	}
	return errs
}

// Alert — the controller's Telegram alert: a critical verdict lasts longer
// than hold (no healthy tunnel at any instance, or no instance answers). The
// message is sent by trying paths — through the instances' proxies, directly
// to the addresses of api.telegram.org from DNS, to fallback addresses,
// through additional proxies — until the first success.
type Alert struct {
	Enabled bool `yaml:"enabled"`
	// As for the instances' notifications (notify.telegram): the token comes
	// from a file mounted from a secret.
	TokenFile string `yaml:"token_file"`
	ChatID    string `yaml:"chat_id"`
	ThreadID  int    `yaml:"thread_id"`
	Prefix    string `yaml:"prefix"`
	// Language — language of the alert messages; "" — the controller
	// language.
	Language string `yaml:"language"`

	Hold   Duration `yaml:"hold"`   // how long critical (and recovery) must last
	Repeat Duration `yaml:"repeat"` // the "still down" repeat; 0 — no repeats

	AttemptTimeout Duration `yaml:"attempt_timeout"` // one attempt (one path)
	Stagger        Duration `yaml:"stagger"`         // after how long without an answer to start the next path
	Parallel       int      `yaml:"parallel"`        // at most this many attempts at a time
	RoundTimeout   Duration `yaml:"round_timeout"`   // the limit for one round over the paths
	RetryMin       Duration `yaml:"retry_min"`       // backoff after a failed round (doubles)
	RetryMax       Duration `yaml:"retry_max"`

	// APIHost / APIPort — the Bot API: the name for TLS (SNI, certificate
	// verification) and Host on every path, the port for direct paths.
	APIHost string     `yaml:"api_host"`
	APIPort int        `yaml:"api_port"`
	Paths   AlertPaths `yaml:"paths"`
	Peers   AlertPeers `yaml:"peers"`
}

// AlertPaths — the sending paths in the order they are tried.
type AlertPaths struct {
	EgressPods        bool     `yaml:"egress_pods"`        // the HTTP proxy of every instance at the pod address
	ProxyPort         int      `yaml:"proxy_port"`         // the instances' HTTP proxy port
	EgressService     string   `yaml:"egress_service"`     // the shared proxy address host:port; "" — none
	DirectDNS         bool     `yaml:"direct_dns"`         // directly to every address of api_host from DNS
	FallbackAddresses []string `yaml:"fallback_addresses"` // directly to fallback addresses (address or address:port)
	Proxies           []string `yaml:"proxies"`            // additional HTTP proxies http://host:port
}

// AlertPeers — the other controller replicas: one sends (the lowest address
// among those answering /healthz).
type AlertPeers struct {
	DNS  string `yaml:"dns"`  // name of the (headless) Service of the controller replicas; "" — a single replica
	Port int    `yaml:"port"` // the replicas' service port
}

// DefaultFallbackAddresses — the addresses of api.telegram.org (A and AAAA)
// as of December 2026; all from Telegram's networks (AS62041) published in
// https://core.telegram.org/resources/cidr.txt (149.154.160.0/20,
// 2001:67c:4e8::/48). A response at such an address cannot be forged: TLS
// with the SNI api.telegram.org and certificate verification.
var DefaultFallbackAddresses = []string{"149.154.166.110", "149.154.167.220", "2001:67c:4e8:f004::9"}

// UpstreamRef — an upstream in the controller configuration: only the name.
type UpstreamRef struct {
	Name string `yaml:"name"`
	// removed — keys of the former description override (title, hosting,
	// city, country, exit_ip, location) found in the file: this is an error
	// with a clear explanation (see Validate), not silently ignored.
	removed []string
}

// removedUpstreamKeys — fields of the upstream description override removed
// in contract v3.
var removedUpstreamKeys = []string{"title", "hosting", "city", "country", "exit_ip", "location"}

// UnmarshalYAML parses an element of upstreams: only the key name is known;
// removed fields are recorded for a clear error, others are an unknown key.
func (u *UpstreamRef) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return i18n.Errorf("ctlconfig.upstreams.not_object", "line", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		switch {
		case k.Value == "name":
			if err := v.Decode(&u.Name); err != nil {
				return err
			}
		case slices.Contains(removedUpstreamKeys, k.Value):
			u.removed = append(u.removed, k.Value)
		default:
			return i18n.Errorf("ctlconfig.upstreams.unknown_key", "line", k.Line, "key", strconv.Quote(k.Value))
		}
	}
	return nil
}

// Discovery — how to find the instances: DNS of a headless Service (all
// addresses, including those of instances that are not ready) or a static
// list of addresses.
//
// In dns mode the instance names come from the SRV records of the headless
// Service (_<port_name>._tcp.<dns>): for StatefulSet pods the record target is
// the stable pod name (egress-0.egress-headless…), so the instance name is
// known from the first cycle, even before its /status answers. If SRV does not
// answer — addresses only (A/AAAA), the name comes from the instance's
// response.
type Discovery struct {
	DNS  string `yaml:"dns"`
	Port int    `yaml:"port"`
	// PortName — the Service port name for the SRV query; "" — no SRV.
	PortName string   `yaml:"port_name"`
	Static   []string `yaml:"static"`
}

// Poll — polling of the instances.
type Poll struct {
	Interval Duration `yaml:"interval"`
	Timeout  Duration `yaml:"timeout"`
	// StaleAfter — instance data older than this is considered stale and the
	// instance unreachable. 0 — three intervals.
	StaleAfter Duration `yaml:"stale_after"`
	// ForgetAfter — how long to show an instance that disappeared from
	// discovery.
	ForgetAfter Duration `yaml:"forget_after"`
	// UnknownAfter — the poll cycle has not completed for longer than this:
	// verdict unknown, /healthz returns 503 (liveness restarts a hung
	// controller). 0 — max(3 × interval, interval + 2 × timeout).
	UnknownAfter Duration `yaml:"unknown_after"`
}

// Check — /check.
type Check struct {
	// MaxWait — the upper limit of the wait parameter.
	MaxWait Duration `yaml:"max_wait"`
	// MaxWaiters — how many /check?wait= requests may wait at the same time;
	// beyond that — 429 with Retry-After.
	MaxWaiters int `yaml:"max_waiters"`
}

// VerdictRules — what, besides the state of instances and tunnels, affects
// the verdict.
type VerdictRules struct {
	// DegradeOn — kinds of discrepancies (country_mismatch, …) that turn the
	// verdict into degraded. Empty (default) — discrepancies are informational
	// only.
	DegradeOn []string `yaml:"degrade_on"`
}

// Reload — re-reading of the configuration file.
type Reload struct {
	Interval Duration `yaml:"interval"`
}

// DefaultConfig — the default values.
func DefaultConfig() Config {
	return Config{
		LogLevel:          "info",
		Listen:            ":9090",
		ExpectedInstances: 1,
		Discovery:         Discovery{Port: 9090, PortName: "admin"},
		Poll: Poll{
			Interval:    Duration(5 * time.Second),
			Timeout:     Duration(3 * time.Second),
			ForgetAfter: Duration(10 * time.Minute),
		},
		Check: Check{MaxWait: Duration(10 * time.Minute), MaxWaiters: 64},
		Alert: Alert{
			Prefix:         "watari",
			Hold:           Duration(time.Minute),
			Repeat:         Duration(30 * time.Minute),
			AttemptTimeout: Duration(5 * time.Second),
			Stagger:        Duration(time.Second),
			Parallel:       3,
			RoundTimeout:   Duration(30 * time.Second),
			RetryMin:       Duration(15 * time.Second),
			RetryMax:       Duration(5 * time.Minute),
			APIHost:        "api.telegram.org",
			APIPort:        443,
			Paths: AlertPaths{
				EgressPods: true, ProxyPort: 8888, EgressService: "watari.watari.svc.cluster.local.:8888",
				DirectDNS: true, FallbackAddresses: slices.Clone(DefaultFallbackAddresses),
			},
			Peers: AlertPeers{Port: 9090},
		},
		Reload:   Reload{Interval: Duration(5 * time.Second)},
		Replicas: Replicas{Port: 9090},
	}
}

// LoadConfig reads and validates the file. Errors are localizable
// (i18n.Text renders them in the reader's language).
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the path is set by the operator
	if err != nil {
		return nil, i18n.Wrap(err, "ctlconfig.read")
	}
	return ParseConfig(data)
}

// ParseConfig parses YAML on top of the defaults; an unknown key is an error.
// Errors are localizable (i18n.Text); a validation error lists every problem
// at once, one per line.
//
// This is the check of a file (`controller -check`, what the operator
// renders); the running controller loads with ParseConfigTolerant.
func ParseConfig(data []byte) (*Config, error) { return parseConfig(data, true) }

// ParseConfigTolerant is ParseConfig that survives unknown keys (see
// config.ParseTolerant): when unknown keys are the only thing wrong, the
// rest is applied and their paths are returned.
func ParseConfigTolerant(data []byte) (*Config, []string, error) {
	cfg, err := parseConfig(data, true)
	if err == nil {
		return cfg, nil, nil
	}
	unknown := config.UnknownKeys(data, err)
	if len(unknown) == 0 {
		return nil, nil, err
	}
	cfg, err = parseConfig(data, false)
	if err != nil {
		return nil, nil, err
	}
	return cfg, unknown, nil
}

func parseConfig(data []byte, strict bool) (*Config, error) {
	cfg := DefaultConfig()
	cfg.ExpectedInstances = expectedUnset
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(strict)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, i18n.Wrap(err, "ctlconfig.parse")
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, i18n.Errorf("ctlconfig.multiple_documents")
	}
	if cfg.Poll.StaleAfter == 0 {
		cfg.Poll.StaleAfter = 3 * cfg.Poll.Interval
	}
	if cfg.Poll.UnknownAfter == 0 {
		cfg.Poll.UnknownAfter = max(3*cfg.Poll.Interval, cfg.Poll.minUnknownAfter())
	}
	if cfg.Accounts != nil {
		cfg.Accounts.applyDefaults()
	}
	if cfg.UI != nil {
		cfg.UI.ApplyDefaults()
	}
	cfg.expectedSet = cfg.ExpectedInstances != expectedUnset
	switch {
	case cfg.expectedSet:
	case cfg.Scaling != nil:
		cfg.ExpectedInstances = 0 // derived from scaling
	default:
		cfg.ExpectedInstances = 1
	}
	if cfg.Scaling != nil {
		cfg.Scaling.applyDefaults()
	}
	if cfg.Rollout != nil {
		cfg.Rollout.applyDefaults()
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	// portNameRe — a Service port name (RFC 6335): up to 15 characters, at least one letter.
	portNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,13}[a-z0-9])?$`)
)

// minUnknownAfter — the worst gap between the ends of two poll cycles: the
// interval plus a whole cycle (DNS and polling the instances — each up to
// timeout).
func (p Poll) minUnknownAfter() Duration { return p.Interval + 2*p.Timeout }

// Validate collects all errors at once. The result renders every error in
// the reader's language (i18n.Text), one per line.
func (c *Config) Validate() error {
	var errs []error
	add := func(e *i18n.Error) { errs = append(errs, e) }

	if _, err := i18n.ParseStrict(c.Language); err != nil {
		add(i18n.Wrap(err, "ctlconfig.language"))
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		add(i18n.Errorf("ctlconfig.log_level", "value", strconv.Quote(c.LogLevel)))
	}
	if c.Listen == "" {
		add(i18n.Errorf("ctlconfig.listen"))
	}
	if (c.Scaling == nil || c.expectedSet) && c.ExpectedInstances < 1 {
		add(i18n.Errorf("ctlconfig.expected_instances"))
	}
	seen := map[string]bool{}
	for i, u := range c.Upstreams {
		if !nameRe.MatchString(u.Name) {
			add(i18n.Errorf("ctlconfig.upstreams.name", "i", i, "value", strconv.Quote(u.Name)))
		}
		if seen[u.Name] {
			add(i18n.Errorf("ctlconfig.upstreams.name_dup", "i", i, "value", strconv.Quote(u.Name)))
		}
		seen[u.Name] = true
		if len(u.removed) > 0 {
			add(i18n.Errorf("ctlconfig.upstreams.removed", "i", i, "name", u.Name, "fields", strings.Join(u.removed, ", ")))
		}
	}

	d := c.Discovery
	switch {
	case d.DNS == "" && len(d.Static) == 0:
		add(i18n.Errorf("ctlconfig.discovery.none"))
	case d.DNS != "" && len(d.Static) > 0:
		add(i18n.Errorf("ctlconfig.discovery.both"))
	}
	if d.DNS != "" && (d.Port < 1 || d.Port > 65535) {
		add(i18n.Errorf("ctlconfig.discovery.port", "value", d.Port))
	}
	if d.PortName != "" && (!portNameRe.MatchString(d.PortName) || strings.Trim(d.PortName, "0123456789-") == "") {
		add(i18n.Errorf("ctlconfig.discovery.port_name", "value", strconv.Quote(d.PortName)))
	}
	for _, s := range d.Static {
		host, port, err := net.SplitHostPort(s)
		if err != nil || host == "" {
			add(i18n.Errorf("ctlconfig.discovery.static", "value", strconv.Quote(s)))
			continue
		}
		if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
			add(i18n.Errorf("ctlconfig.discovery.static_port", "value", strconv.Quote(s)))
		}
	}

	p := c.Poll
	if p.Interval.D() < 100*time.Millisecond {
		add(i18n.Errorf("ctlconfig.poll.interval"))
	}
	if p.Timeout.D() <= 0 || p.Timeout > p.Interval {
		add(i18n.Errorf("ctlconfig.poll.timeout"))
	}
	if p.StaleAfter < p.Interval {
		add(i18n.Errorf("ctlconfig.poll.stale_after"))
	}
	if p.ForgetAfter < p.StaleAfter {
		add(i18n.Errorf("ctlconfig.poll.forget_after"))
	}
	if p.UnknownAfter < p.minUnknownAfter() {
		add(i18n.Errorf("ctlconfig.poll.unknown_after", "min", p.minUnknownAfter().D().String()))
	}
	if c.Check.MaxWait.D() <= 0 || c.Check.MaxWait.D() > time.Hour {
		add(i18n.Errorf("ctlconfig.check.max_wait"))
	}
	if c.Check.MaxWaiters < 1 || c.Check.MaxWaiters > 10000 {
		add(i18n.Errorf("ctlconfig.check.max_waiters"))
	}
	seenKind := map[string]bool{}
	for _, k := range c.Verdict.DegradeOn {
		switch {
		case !slices.Contains(DiscrepancyKinds, k):
			add(i18n.Errorf("ctlconfig.verdict.degrade_on", "value", strconv.Quote(k), "kinds", strings.Join(DiscrepancyKinds, ", ")))
		case seenKind[k]:
			add(i18n.Errorf("ctlconfig.verdict.degrade_on_dup", "value", strconv.Quote(k)))
		}
		seenKind[k] = true
	}
	if c.Reload.Interval.D() < 10*time.Millisecond {
		add(i18n.Errorf("ctlconfig.reload.interval"))
	}
	errs = append(errs, c.Alert.validate()...)
	if c.Replicas.DNS != "" && (c.Replicas.Port < 1 || c.Replicas.Port > 65535) {
		add(i18n.Errorf("ctlconfig.replicas.port"))
	}
	if c.Accounts != nil {
		errs = append(errs, c.Accounts.validate()...)
	}
	if c.UI != nil {
		errs = append(errs, c.UI.Validate(c.Listen)...)
	}
	if c.MetricsListen != "" {
		if port, err := listenPort(c.MetricsListen); err != nil {
			add(i18n.Errorf("ctlconfig.metrics_listen_bad", "value", strconv.Quote(c.MetricsListen)))
		} else if port != 0 { // port 0 — any free port (tests)
			others := []struct{ field, addr string }{{"listen", c.Listen}}
			if c.UI != nil && c.UI.Enabled {
				others = append(others, struct{ field, addr string }{"ui.listen", c.UI.Listen})
			}
			for _, o := range others {
				if p, err := listenPort(o.addr); err == nil && p == port {
					add(i18n.Errorf("ctlconfig.metrics_listen_same", "value", strconv.Quote(c.MetricsListen), "field", o.field))
				}
			}
		}
	}
	if c.Rollout != nil {
		errs = append(errs, c.Rollout.validate(c.Scaling)...)
	}
	if c.Scaling != nil {
		errs = append(errs, c.Scaling.validate(c.ExpectedInstances, c.expectedSet, c.Accounts)...)
	}
	return joinErrors(errs)
}

// configErrors — several errors at once. Like errors.Join (one error per
// line, errors.Is/As look into every one), but every error is rendered in the
// reader's language.
type configErrors []error

// joinErrors — nil for no errors, otherwise configErrors.
func joinErrors(errs []error) error {
	var out configErrors
	for _, e := range errs {
		if e != nil {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (e configErrors) Error() string { return e.Localize(i18n.Default) }

// Localize implements i18n.Localizer.
func (e configErrors) Localize(l i18n.Lang) string {
	out := make([]string, len(e))
	for i, err := range e {
		out[i] = i18n.Text(l, err)
	}
	return strings.Join(out, "\n")
}

func (e configErrors) Unwrap() []error { return e }

// degrades — whether a discrepancy of this kind turns the verdict into degraded.
func (c *Config) degrades(kind string) bool { return slices.Contains(c.Verdict.DegradeOn, kind) }

// validate — errors of the alert block. The form is always checked, the
// required fields only when enabled. The token file is not read here (CI does
// not have it).
func (a *Alert) validate() []error {
	var errs []error
	add := func(e *i18n.Error) { errs = append(errs, e) }
	if _, err := i18n.ParseStrict(a.Language); err != nil {
		add(i18n.Wrap(err, "ctlconfig.alert.language"))
	}
	if a.Enabled {
		if a.TokenFile == "" {
			add(i18n.Errorf("ctlconfig.alert.token_file"))
		}
		if a.ChatID == "" {
			add(i18n.Errorf("ctlconfig.alert.chat_id"))
		}
	}
	if a.Hold < 0 {
		add(i18n.Errorf("ctlconfig.alert.hold"))
	}
	if a.Repeat != 0 && a.Repeat.D() < time.Minute {
		add(i18n.Errorf("ctlconfig.alert.repeat"))
	}
	if a.AttemptTimeout.D() <= 0 {
		add(i18n.Errorf("ctlconfig.alert.attempt_timeout"))
	}
	if a.Stagger.D() <= 0 {
		add(i18n.Errorf("ctlconfig.alert.stagger"))
	}
	if a.Parallel < 1 || a.Parallel > 32 {
		add(i18n.Errorf("ctlconfig.alert.parallel"))
	}
	if a.RoundTimeout < a.AttemptTimeout {
		add(i18n.Errorf("ctlconfig.alert.round_timeout"))
	}
	if a.RetryMin.D() <= 0 || a.RetryMax < a.RetryMin {
		add(i18n.Errorf("ctlconfig.alert.retry"))
	}
	if !config.ValidHostname(strings.TrimSuffix(a.APIHost, ".")) {
		add(i18n.Errorf("ctlconfig.alert.api_host", "value", strconv.Quote(a.APIHost)))
	}
	if a.APIPort < 1 || a.APIPort > 65535 {
		add(i18n.Errorf("ctlconfig.alert.api_port"))
	}
	p := a.Paths
	if p.EgressPods && (p.ProxyPort < 1 || p.ProxyPort > 65535) {
		add(i18n.Errorf("ctlconfig.alert.proxy_port"))
	}
	if p.EgressService != "" {
		if h, port, err := net.SplitHostPort(p.EgressService); err != nil || h == "" || port == "" {
			add(i18n.Errorf("ctlconfig.alert.egress_service", "value", strconv.Quote(p.EgressService)))
		}
	}
	for _, f := range p.FallbackAddresses {
		if _, err := parseFallback(f, a.APIPort); err != nil {
			add(i18n.Wrap(err, "ctlconfig.alert.fallback_addresses"))
		}
	}
	for _, x := range p.Proxies {
		// No credentials in the address: the configuration is shown in the
		// web UI and /api/config, which hide values by key name only.
		if u, err := url.Parse(x); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			add(i18n.Errorf("ctlconfig.alert.proxies", "value", strconv.Quote(x)))
		}
	}
	if !p.EgressPods && p.EgressService == "" && !p.DirectDNS && len(p.FallbackAddresses) == 0 && len(p.Proxies) == 0 {
		add(i18n.Errorf("ctlconfig.alert.paths"))
	}
	if a.Peers.DNS != "" && (a.Peers.Port < 1 || a.Peers.Port > 65535) {
		add(i18n.Errorf("ctlconfig.alert.peers_port"))
	}
	return errs
}

// parseFallback — a fallback address: "address" (the port is api_port) or
// "address:port".
func parseFallback(s string, port int) (netip.AddrPort, error) {
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return ap, nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.AddrPort{}, i18n.Errorf("ctlconfig.alert.fallback_address", "value", strconv.Quote(s))
	}
	return netip.AddrPortFrom(a.Unmap(), uint16(port)), nil //nolint:gosec // the port is validated in validate
}

// listenPort returns the port of a listen address (host:port or :port).
func listenPort(s string) (int, error) {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return 0, err
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 0 || p > 65535 {
		return 0, fmt.Errorf("port %q", port)
	}
	return p, nil
}
