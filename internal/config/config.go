// Package config is the schema, defaults and validation of the service
// configuration.
//
// The configuration is one YAML file. Unknown keys are an error (a typo in a
// parameter name must not silently turn into the default value). The file
// holds no secrets: for each upstream it only names the path to the
// AmneziaWG config file that contains the key.
//
// Errors are localizable (i18n): err.Error() is English, i18n.Text renders
// them in the language of the command (-check-config) or the service.
package config

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Tunnel selection policies.
const (
	PolicyRoundRobin   = "round_robin"
	PolicyLeastLatency = "least_latency"
)

// Placeholders in the key file path template.
const (
	PlaceholderInstance = "{instance}"
	PlaceholderUpstream = "{upstream}"
)

// DefaultTunnelConfigFile is the default path template of the AmneziaWG config.
const DefaultTunnelConfigFile = "/etc/egress/tunnels/{instance}.{upstream}.conf"

// Duration is a time.Duration written in YAML as a Go duration string: "5s", "1m30s".
type Duration time.Duration

// UnmarshalYAML parses a duration from a string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return i18n.Errorf("config.yaml.duration_type", "line", n.Line)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return i18n.Wrap(err, "config.yaml.duration", "line", n.Line, "value", strconv.Quote(s))
	}
	*d = Duration(v)
	return nil
}

// MarshalYAML writes the duration as a string.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Prefix is a CIDR network; a single address without a mask means /32 (/128).
type Prefix struct{ netip.Prefix }

// UnmarshalYAML parses a network or an address.
func (p *Prefix) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return i18n.Errorf("config.yaml.prefix_type", "line", n.Line)
	}
	v, err := ParsePrefix(s)
	if err != nil {
		return i18n.Wrap(err, "config.yaml.line", "line", n.Line)
	}
	p.Prefix = v
	return nil
}

// MarshalYAML writes the network as a string.
func (p Prefix) MarshalYAML() (any, error) { return p.String(), nil }

// ParsePrefix parses a CIDR network or a single address.
func ParsePrefix(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, i18n.Wrap(err, "config.network", "value", strconv.Quote(s))
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, i18n.Wrap(err, "config.address", "value", strconv.Quote(s))
	}
	return netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()), nil
}

// Config is the whole service configuration.
type Config struct {
	// Instance is the instance name. Empty: the EGRESS_INSTANCE variable,
	// then the host name (in a StatefulSet that is the pod name: egress-0,
	// egress-1…).
	Instance string `yaml:"instance"`
	// Language — language of human-readable texts: /status and /check when
	// the request does not ask for one, notifications, command output.
	// en | ru; "" — en. Overridden by the -lang flag and EGRESS_LANG.
	Language  string     `yaml:"language"`
	LogLevel  string     `yaml:"log_level"`
	Listen    Listen     `yaml:"listen"`
	Tunnels   Tunnels    `yaml:"tunnels"`
	Upstreams []Upstream `yaml:"upstreams"`
	Selection Selection  `yaml:"selection"`
	Health    Health     `yaml:"health"`
	Proxy     Proxy      `yaml:"proxy"`
	Reload    Reload     `yaml:"reload"`
	Shutdown  Shutdown   `yaml:"shutdown"`
	Notify    Notify     `yaml:"notify"`
	// ExitDetection detects the actual exit address and country of each
	// tunnel (optional; on by default, cloudflare-trace).
	ExitDetection ExitDetection `yaml:"exit_detection"`
	// Managed configures managed upstreams (key_source: managed): the state
	// directory and the notification about a long wait for registration.
	Managed Managed `yaml:"managed"`
}

// Upstream key sources (upstreams[].key_source).
const (
	// KeySourceFile: the key comes from a file (a secret), as before; the default.
	KeySourceFile = "file"
	// KeySourceManaged: the instance creates the key itself; the controller
	// sends the server parameters after registering a slot with the peers
	// agent.
	KeySourceManaged = "managed"
)

// Managed holds the common parameters of managed upstreams.
type Managed struct {
	// StateDir is the state directory: keys and the last received parameters
	// of managed upstreams (files 0600). A container restart brings tunnels
	// up at once, without the controller. In production it is an emptyDir
	// with medium: Memory (re-creating the pod means a new key). "" — process
	// memory only.
	StateDir string `yaml:"state_dir"`
	// AlertAfter: an upstream waiting for parameters from the controller
	// longer than this triggers a ⚠️ Telegram notification (one per waiting
	// episode). 0 — no notification.
	AlertAfter Duration `yaml:"alert_after"`
}

// Listen holds the listen addresses. An empty string turns a listener off
// (except http and admin, which are required).
type Listen struct {
	HTTP   string `yaml:"http"`
	SOCKS5 string `yaml:"socks5"`
	Admin  string `yaml:"admin"`
	// Metrics is a separate read-only port that serves only GET /metrics
	// (the same metrics as on the admin port): it can be opened to a scraper
	// without opening the service endpoints. Off by default.
	Metrics string `yaml:"metrics"`
}

// Tunnels holds the common tunnel parameters.
type Tunnels struct {
	// ConfigFile is the default AmneziaWG config path template for all upstreams.
	ConfigFile string `yaml:"config_file"`
	// DNS lists the name servers on the far side of the tunnel. Empty: from
	// the DNS line of the AmneziaWG config, and if there is none there,
	// 1.1.1.1 and 1.0.0.1.
	DNS []string `yaml:"dns"`
	// MTU of the internal network stack. 0 — from the AmneziaWG config or 1280.
	MTU int `yaml:"mtu"`
	// DNSCacheTTL is how long to remember a far-side DNS answer. 0 — no cache.
	DNSCacheTTL Duration `yaml:"dns_cache_ttl"`
	// EndpointResolveInterval is how often to resolve the server name again
	// (Endpoint from the key file or upstreams[].endpoint) with the system
	// resolver. If the address changed, the peer address is changed on the
	// fly, without re-creating the tunnel. 0 — only when the tunnel is
	// brought up and when it became unhealthy.
	EndpointResolveInterval Duration `yaml:"endpoint_resolve_interval"`
	// MissingKeyReloads is how many reloads in a row the key file may be
	// missing (or unreadable) before a running tunnel is stopped. Until then
	// the tunnel keeps working with the previous key. 1 — stop at once.
	MissingKeyReloads int `yaml:"missing_key_reloads"`
}

// Upstream is one upstream (a VPN server).
type Upstream struct {
	Name string `yaml:"name"`
	// ConfigFile is the path to the AmneziaWG config; empty — tunnels.config_file.
	// Accepts the {instance} and {upstream} placeholders.
	ConfigFile string `yaml:"config_file"`
	// Endpoint is the server address: "name:port", "address:port" or just a
	// name/address (then the port comes from the key file). If set, it
	// OVERRIDES the Endpoint in the key file: the server address is
	// described once per upstream, and changing it does not require
	// re-issuing keys. Empty — Endpoint from the key file.
	Endpoint string `yaml:"endpoint"`

	// Server description for people and the controller: what cannot be
	// measured. Does not affect the proxy; applied on the fly.
	Title   string `yaml:"title"`   // human-readable server name
	Hosting string `yaml:"hosting"` // hosting provider
	City    string `yaml:"city"`    // city
	// Country is the expected exit country, an ISO 3166-1 alpha-2 code (SE,
	// NL, FR). It is compared with the actual country found by exit_detection.
	Country string `yaml:"country"`

	// KeySource says where the tunnel key comes from: file (the default; the
	// file at config_file) or managed (the instance creates the key, the
	// controller sends the parameters). Applied on the fly.
	KeySource string `yaml:"key_source"`
	// ServerPublicKey is the pinned server public key (base64), required for
	// managed: the instance accepts parameters from the controller only if
	// the server key in them equals this one. Not a secret (a public key).
	ServerPublicKey string `yaml:"server_public_key"`
}

// Managed reports whether the upstream uses a managed key.
func (u Upstream) Managed() bool { return u.KeySource == KeySourceManaged }

// Response formats of the exit detection service.
const (
	ExitFormatCloudflareTrace = "cloudflare-trace" // key=value lines: ip=, loc=, colo=
	ExitFormatPlainIP         = "plain-ip"         // the body is just the address
	ExitFormatJSON            = "json"             // a JSON object; field names in json_fields
)

// DefaultExitDetectionURL is the default exit detection service.
const DefaultExitDetectionURL = "https://www.cloudflare.com/cdn-cgi/trace"

// ExitDetection detects the actual internet exit address and country of
// each tunnel: a GET request through the tunnel to a service that answers
// "where the request came from". Does not affect tunnel health.
type ExitDetection struct {
	Enabled bool   `yaml:"enabled"`
	URL     string `yaml:"url"`
	Format  string `yaml:"format"`
	// JSONFields names the top-level fields for format: json.
	JSONFields ExitJSONFields `yaml:"json_fields"`
	// Interval is how often to detect (less often than health probes); out
	// of turn after a tunnel recovers and after the server address changes.
	Interval Duration `yaml:"interval"`
	Timeout  Duration `yaml:"timeout"`
}

// ExitJSONFields says which response fields mean what. An empty name means
// there is no such field.
type ExitJSONFields struct {
	IP      string `yaml:"ip"`
	Country string `yaml:"country"`
	Colo    string `yaml:"colo"`
}

// Selection is the rule for choosing a tunnel for a new connection.
type Selection struct {
	Policy string `yaml:"policy"`
}

// Health configures tunnel probes.
type Health struct {
	// Targets are the probe addresses: https://… A real GET request goes
	// through each tunnel the same way client traffic does (the name is
	// resolved on the far side, TLS with certificate verification). A tunnel
	// passes the probe if at least one address answered: an outage of one
	// external service does not declare the tunnel dead. Only the probe
	// decides healthy / unhealthy; the handshake age is informational.
	Targets []string `yaml:"targets"`
	// ExpectStatus lists the response codes that count as success. Empty —
	// any HTTP response.
	ExpectStatus []int    `yaml:"expect_status"`
	Interval     Duration `yaml:"interval"`
	Timeout      Duration `yaml:"timeout"`
	// Fall — failures in a row before "unhealthy"; Rise — successes in a row
	// before "healthy".
	Fall int `yaml:"fall"`
	Rise int `yaml:"rise"`
	// CloseStalled: while a tunnel is unhealthy, close its connections that
	// have received no bytes for longer than timeout (live ones are left
	// alone): clients quickly reconnect through a healthy tunnel instead of
	// hanging until proxy.idle_timeout.
	CloseStalled bool `yaml:"close_stalled"`
}

// Proxy holds the proxy limits and rules (common to HTTP and SOCKS5).
type Proxy struct {
	MaxConnections    int      `yaml:"max_connections"`
	ConnectTimeout    Duration `yaml:"connect_timeout"`
	IdleTimeout       Duration `yaml:"idle_timeout"`
	ReadHeaderTimeout Duration `yaml:"read_header_timeout"`
	// ResponseHeaderTimeout is how long a plain HTTP request (absolute URI)
	// waits for the response headers of the destination after the request is
	// sent; then the client gets 504. Not set or 0: no limit (opt-in: a
	// non-streaming request to an LLM API can wait minutes for its headers).
	// CONNECT and SOCKS5 are covered by idle_timeout.
	ResponseHeaderTimeout Duration `yaml:"response_header_timeout"`
	// MaxConnectionsPerClient limits the simultaneous connections of one
	// client address (an IPv6 /64 network counts as one client), so that one
	// client cannot take the whole of max_connections. Not set or 0: no
	// limit (opt-in hardening).
	MaxConnectionsPerClient *int     `yaml:"max_connections_per_client"`
	AllowedClients          []Prefix `yaml:"allowed_clients"`
	ConnectPorts            []uint16 `yaml:"connect_ports"`
	// AllowedDestinations are exceptions to the ban on private, loopback and
	// link-local destinations.
	AllowedDestinations []Prefix `yaml:"allowed_destinations"`
}

// PerClientLimit is the effective limit of simultaneous connections of one
// client address: max_connections_per_client; 0 (also when it is not set)
// means no limit.
func (p Proxy) PerClientLimit() int {
	if p.MaxConnectionsPerClient != nil {
		return *p.MaxConnectionsPerClient
	}
	return 0
}

// Reload configures re-reading the configuration and the keys.
type Reload struct {
	Interval Duration `yaml:"interval"`
}

// Shutdown configures the SIGTERM shutdown.
type Shutdown struct {
	// Timeout is how long to wait for current connections before closing
	// them forcibly.
	Timeout Duration `yaml:"timeout"`
}

// Notify configures notifications.
type Notify struct {
	Telegram Telegram `yaml:"telegram"`
	Queue    Queue    `yaml:"queue"`
}

// Notification queue store modes.
const (
	QueueMemory = "memory"
	QueueRedis  = "redis"
)

// Queue is the notification queue. memory — in process memory (the default,
// for one instance); redis — shared by several instances: an event of an
// instance without tunnels is delivered by any other one, and identical
// events of different instances are merged into one message. Redis is only
// needed for notifications: its unavailability affects neither the proxy
// nor readiness — the notifier temporarily switches to memory.
type Queue struct {
	Store string `yaml:"store"`
	// Size is the limit of the in-memory queue (and of the messages of one
	// group in Redis); on overflow old events are folded into "N events
	// skipped".
	Size int `yaml:"size"`
	// MergeWindow is the window for merging identical events of different
	// instances (redis).
	MergeWindow Duration `yaml:"merge_window"`
	// MaxAge: an event older than this is not sent as fresh but goes into the
	// summary "while notifications were unavailable…".
	MaxAge Duration `yaml:"max_age"`
	// Lease is how long an instance holds a group of events it is working
	// on; if it dies, the group returns to the queue when the lease expires.
	Lease Duration `yaml:"lease"`
	Redis Redis    `yaml:"redis"`
}

// Redis is the connection to Redis for the shared queue: one address (addr)
// or Sentinel (sentinel_addrs + master_name).
type Redis struct {
	Addr          string   `yaml:"addr"`
	SentinelAddrs []string `yaml:"sentinel_addrs"`
	MasterName    string   `yaml:"master_name"`
	Username      string   `yaml:"username"`
	// PasswordFile is the file with the Redis password (and the Sentinel
	// password, if it is the same).
	PasswordFile string `yaml:"password_file"`
	DB           int    `yaml:"db"`
	KeyPrefix    string `yaml:"key_prefix"`
	// Timeout is the deadline of one operation (connect, read, write).
	Timeout Duration `yaml:"timeout"`
	// TLS is the encryption of the connections to Redis and Sentinel (off by
	// default: the queue then goes over the cluster network in the clear,
	// the password included).
	TLS RedisTLS `yaml:"tls"`
}

// RedisTLS configures TLS to Redis (and Sentinel).
type RedisTLS struct {
	Enabled bool `yaml:"enabled"`
	// CAFile is a PEM file with the certificate authorities the server
	// certificate is checked against. Empty: the system roots of the image.
	CAFile string `yaml:"ca_file"`
	// ServerName is the name expected in the server certificate. Empty: the
	// host of the address being connected to.
	ServerName string `yaml:"server_name"`
	// InsecureSkipVerify turns the certificate check off: encryption without
	// authentication of the server. Off by default.
	InsecureSkipVerify bool `yaml:"insecure_skip_verify"`
}

// Telegram configures notifications through the Bot API (sendMessage).
// Messages go through a healthy tunnel: Telegram is not reachable directly
// from the cluster.
type Telegram struct {
	Enabled bool `yaml:"enabled"`
	// TokenFile is the file with the bot token (a secret goes in a file, not
	// in the configuration). It is read on every send: changing the token
	// does not require a restart.
	TokenFile string `yaml:"token_file"`
	ChatID    string `yaml:"chat_id"`
	// ThreadID is the topic (message_thread_id) in a chat with topics; 0 — no topic.
	ThreadID int64 `yaml:"thread_id"`
	// SilentRecovery sends recoveries without sound (disable_notification).
	SilentRecovery bool `yaml:"silent_recovery"`
	// Language — language of the notifications; "" — the instance language.
	Language string `yaml:"language"`
	// Hold: a loss is reported only if the state (already confirmed by the
	// probe threshold) lasts longer than this.
	Hold Duration `yaml:"hold"`
	// MinInterval: at most one loss message per upstream per interval; when
	// flapping, one summary.
	MinInterval Duration `yaml:"min_interval"`
	// Prefix starts every message, for example "cluster-a".
	Prefix string `yaml:"prefix"`
	// NotifyStart reports instance starts.
	NotifyStart bool `yaml:"notify_start"`
	// Timeout is the deadline of one Bot API request.
	Timeout Duration `yaml:"timeout"`
	// MaxAttempts is the number of attempts to send one message (with a
	// growing backoff).
	MaxAttempts int `yaml:"max_attempts"`
	// APIURL is the Bot API address (for tests and mirrors).
	APIURL string `yaml:"api_url"`
}

// Default returns the configuration with all defaults and an empty list
// of upstreams.
func Default() Config {
	return Config{
		LogLevel: "info",
		Listen:   Listen{HTTP: ":8888", SOCKS5: ":1080", Admin: ":9090"},
		Tunnels: Tunnels{
			ConfigFile:              DefaultTunnelConfigFile,
			DNSCacheTTL:             Duration(30 * time.Second),
			EndpointResolveInterval: Duration(5 * time.Minute),
			MissingKeyReloads:       3,
		},
		ExitDetection: ExitDetection{
			Enabled:    true,
			URL:        DefaultExitDetectionURL,
			Format:     ExitFormatCloudflareTrace,
			JSONFields: ExitJSONFields{IP: "ip", Country: "country"},
			Interval:   Duration(5 * time.Minute),
			Timeout:    Duration(10 * time.Second),
		},
		Selection: Selection{Policy: PolicyRoundRobin},
		Managed:   Managed{AlertAfter: Duration(10 * time.Minute)},
		Health: Health{
			Targets:  []string{"https://api.telegram.org/", "https://www.cloudflare.com/cdn-cgi/trace"},
			Interval: Duration(5 * time.Second),
			Timeout:  Duration(5 * time.Second),
			Fall:     2,
			Rise:     2,

			CloseStalled: true,
		},
		Proxy: Proxy{
			MaxConnections:    1024,
			ConnectTimeout:    Duration(3 * time.Second),
			IdleTimeout:       Duration(10 * time.Minute),
			ReadHeaderTimeout: Duration(10 * time.Second),
			AllowedClients: []Prefix{
				{netip.MustParsePrefix("10.0.0.0/8")},
				{netip.MustParsePrefix("172.16.0.0/12")},
				{netip.MustParsePrefix("192.168.0.0/16")},
				{netip.MustParsePrefix("127.0.0.0/8")},
				{netip.MustParsePrefix("::1/128")},
			},
			ConnectPorts: []uint16{443, 563},
		},
		Reload:   Reload{Interval: Duration(5 * time.Second)},
		Shutdown: Shutdown{Timeout: Duration(25 * time.Second)},
		Notify: Notify{Telegram: Telegram{
			SilentRecovery: true,
			Hold:           Duration(45 * time.Second),
			MinInterval:    Duration(10 * time.Minute),
			Timeout:        Duration(10 * time.Second),
			MaxAttempts:    5,
			APIURL:         "https://api.telegram.org",
		},
			Queue: Queue{
				Store:       QueueMemory,
				Size:        50,
				MergeWindow: Duration(20 * time.Second),
				MaxAge:      Duration(15 * time.Minute),
				Lease:       Duration(30 * time.Second),
				Redis:       Redis{KeyPrefix: "egress:", Timeout: Duration(500 * time.Millisecond)},
			},
		},
	}
}

// Load reads and validates a configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // the path is set by the operator
	if err != nil {
		return nil, i18n.Wrap(err, "config.read")
	}
	return Parse(data)
}

// PeekLanguage returns the "language" value of a configuration file without
// validating anything else ("" if the file cannot be read or parsed). The
// command line uses it to choose its own language before the configuration
// is loaded, so that the errors of a broken file are already in the
// configured language.
func PeekLanguage(path string) string {
	data, err := os.ReadFile(path) //nolint:gosec // the path is set by the operator
	if err != nil {
		return ""
	}
	var v struct {
		Language string `yaml:"language"`
	}
	if yaml.Unmarshal(data, &v) != nil {
		return ""
	}
	return v.Language
}

// Lang is the language of the instance: EGRESS_LANG (set from -lang by the
// command line), then "language", then English.
func (c *Config) Lang() i18n.Lang { return i18n.ServiceLang(c.Language) }

// Parse decodes YAML on top of the defaults and validates the result.
// Lists (targets, allowed_clients, connect_ports…), if set, replace the
// defaults entirely.
//
// An unknown key is an error here: this is the check of a file (-check,
// -check-config, what the operator renders). The running service loads with
// ParseTolerant.
func Parse(data []byte) (*Config, error) { return parse(data, true) }

func parse(data []byte, strict bool) (*Config, error) {
	cfg := Default()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(strict)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, i18n.Wrap(err, "config.parse")
	}
	// A second document in the file is almost certainly a layout mistake.
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, i18n.Errorf("config.multiple_documents")
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var (
	nameRe    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	countryRe = regexp.MustCompile(`^[A-Za-z]{2}$`)
	labelRe   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// ParseEndpoint parses a server address: "name:port", "address:port",
// "[v6]:port" or just a name/address (port = 0 — the port comes from the key
// file). A name is a DNS name (letters, digits, hyphens, dots; a trailing
// dot is allowed).
func ParseEndpoint(s string) (host string, port uint16, err error) {
	s = strings.TrimSpace(s)
	host = s
	if h, p, e := net.SplitHostPort(s); e == nil {
		n, perr := strconv.ParseUint(p, 10, 16)
		if perr != nil || n == 0 {
			return "", 0, i18n.Errorf("config.endpoint.port", "value", strconv.Quote(s), "port", strconv.Quote(p))
		}
		host, port = h, uint16(n)
	} else if strings.Count(s, ":") == 1 {
		return "", 0, i18n.Errorf("config.endpoint.form", "value", strconv.Quote(s))
	}
	if host == "" {
		return "", 0, i18n.Errorf("config.endpoint.no_host", "value", strconv.Quote(s))
	}
	if _, aerr := netip.ParseAddr(host); aerr == nil {
		return host, port, nil
	}
	if !ValidHostname(host) {
		return "", 0, i18n.Errorf("config.endpoint.bad_host", "value", strconv.Quote(s), "host", strconv.Quote(host))
	}
	return host, port, nil
}

// ValidHostname reports whether h is a valid DNS name (a trailing dot is allowed).
func ValidHostname(h string) bool {
	h = strings.TrimSuffix(h, ".")
	if h == "" || len(h) > 253 {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if !labelRe.MatchString(l) {
			return false
		}
	}
	return true
}

// Errors is a list of configuration errors reported together. Error() is
// English, one error per line; Localize renders each error in the given
// language. errors.Is and errors.As see every element.
type Errors []error

func (e Errors) Error() string { return e.Localize(i18n.Default) }

// Localize implements i18n.Localizer.
func (e Errors) Localize(l i18n.Lang) string {
	lines := make([]string, len(e))
	for i, err := range e {
		lines[i] = i18n.Text(l, err)
	}
	return strings.Join(lines, "\n")
}

// Unwrap returns the individual errors.
func (e Errors) Unwrap() []error { return e }

// ErrorMessage turns an error into a message that can travel between
// processes (i18n.Encode): Errors become one nested message with one line
// per error, anything else is i18n.ErrMessage.
func ErrorMessage(err error) i18n.Message {
	var errs Errors
	if !errors.As(err, &errs) || len(errs) == 0 || errs.Error() != err.Error() {
		return i18n.ErrMessage(err)
	}
	m := i18n.ErrMessage(errs[len(errs)-1])
	for i := len(errs) - 2; i >= 0; i-- {
		m = i18n.M("config.lines", "first", i18n.ErrMessage(errs[i]), "rest", m)
	}
	return m
}

func q(s string) string { return strconv.Quote(s) }

// Validate checks the configuration and collects all errors at once.
func (c *Config) Validate() error {
	var errs Errors
	add := func(err error) { errs = append(errs, err) }
	wrap := func(err error, field string) { errs = append(errs, i18n.Wrap(err, "config.field", "field", field)) }
	atLeast := func(field, min string) { add(i18n.Errorf("config.at_least", "field", field, "min", min)) }
	positive := func(field string) { add(i18n.Errorf("config.positive", "field", field)) }
	negative := func(field string) { add(i18n.Errorf("config.negative", "field", field)) }

	if _, err := i18n.ParseStrict(c.Language); err != nil {
		wrap(err, "language")
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		add(i18n.Errorf("config.log_level", "value", q(c.LogLevel)))
	}
	if c.Instance != "" && !nameRe.MatchString(c.Instance) {
		add(i18n.Errorf("config.name", "field", "instance", "value", q(c.Instance)))
	}
	if c.Listen.HTTP == "" {
		add(i18n.Errorf("config.required", "field", "listen.http"))
	}
	if c.Listen.Admin == "" {
		add(i18n.Errorf("config.required", "field", "listen.admin"))
	}
	seenListen := map[string]string{}
	for _, l := range []struct{ k, v string }{{"http", c.Listen.HTTP}, {"socks5", c.Listen.SOCKS5}, {"admin", c.Listen.Admin}, {"metrics", c.Listen.Metrics}} {
		if l.v == "" || strings.HasSuffix(l.v, ":0") { // port 0 — any free port (tests)
			continue
		}
		if prev, ok := seenListen[l.v]; ok {
			add(i18n.Errorf("config.listen_same", "a", prev, "b", l.k, "addr", q(l.v)))
		}
		seenListen[l.v] = l.k
	}

	if len(c.Upstreams) == 0 {
		add(i18n.Errorf("config.upstreams_empty"))
	}
	names := map[string]bool{}
	for i, u := range c.Upstreams {
		field := func(f string) string { return "upstreams[" + strconv.Itoa(i) + "]." + f }
		if !nameRe.MatchString(u.Name) {
			add(i18n.Errorf("config.name", "field", field("name"), "value", q(u.Name)))
		}
		if names[u.Name] {
			add(i18n.Errorf("config.name_repeated", "field", field("name"), "value", q(u.Name)))
		}
		names[u.Name] = true
		if err := checkTemplate(u.ConfigFile); u.ConfigFile != "" && err != nil {
			wrap(err, field("config_file"))
		}
		if u.Endpoint != "" {
			if _, _, err := ParseEndpoint(u.Endpoint); err != nil {
				wrap(err, field("endpoint"))
			}
		}
		if u.Country != "" && !countryRe.MatchString(u.Country) {
			add(i18n.Errorf("config.country", "field", field("country"), "value", q(u.Country)))
		}
		switch u.KeySource {
		case "", KeySourceFile:
			if u.ServerPublicKey != "" {
				add(i18n.Errorf("config.server_public_key.file", "field", field("server_public_key")))
			}
		case KeySourceManaged:
			if u.ServerPublicKey == "" {
				add(i18n.Errorf("config.server_public_key.required", "field", field("server_public_key")))
			} else if !validPublicKey(u.ServerPublicKey) {
				add(i18n.Errorf("config.server_public_key.bad", "field", field("server_public_key")))
			}
		default:
			add(i18n.Errorf("config.one_of", "field", field("key_source"), "value", q(u.KeySource),
				"allowed", i18n.List{KeySourceFile, KeySourceManaged}))
		}
		for _, m := range []struct{ k, v string }{{"title", u.Title}, {"hosting", u.Hosting}, {"city", u.City}} {
			if len([]rune(m.v)) > 100 || strings.ContainsAny(m.v, "\n\r") {
				add(i18n.Errorf("config.one_line", "field", field(m.k)))
			}
		}
	}
	if d := c.Managed.StateDir; d != "" && !strings.HasPrefix(d, "/") {
		add(i18n.Errorf("config.absolute_path", "field", "managed.state_dir", "value", q(d)))
	}
	if c.Managed.AlertAfter < 0 {
		negative("managed.alert_after")
	}
	if c.Tunnels.ConfigFile == "" {
		add(i18n.Errorf("config.not_empty", "field", "tunnels.config_file"))
	} else if err := checkTemplate(c.Tunnels.ConfigFile); err != nil {
		wrap(err, "tunnels.config_file")
	}
	for _, s := range c.Tunnels.DNS {
		if _, err := netip.ParseAddr(s); err != nil {
			add(i18n.Errorf("config.not_address", "field", "tunnels.dns", "value", q(s)))
		}
	}
	if c.Tunnels.MTU != 0 && (c.Tunnels.MTU < 576 || c.Tunnels.MTU > 9000) {
		add(i18n.Errorf("config.mtu", "field", "tunnels.mtu", "value", c.Tunnels.MTU))
	}
	if c.Tunnels.DNSCacheTTL < 0 {
		add(i18n.Errorf("config.dns_cache_ttl_negative"))
	}
	if iv := c.Tunnels.EndpointResolveInterval.D(); iv < 0 || iv > 0 && iv < time.Second {
		add(i18n.Errorf("config.endpoint_resolve_interval"))
	}
	if c.Tunnels.MissingKeyReloads < 1 {
		atLeast("tunnels.missing_key_reloads", "1")
	}
	if e := c.ExitDetection; e.Enabled {
		if _, err := ParseTarget(e.URL); err != nil {
			wrap(err, "exit_detection.url")
		}
		switch e.Format {
		case ExitFormatCloudflareTrace, ExitFormatPlainIP:
		case ExitFormatJSON:
			if e.JSONFields.IP == "" {
				add(i18n.Errorf("config.exit_json_ip"))
			}
		default:
			add(i18n.Errorf("config.one_of", "field", "exit_detection.format", "value", q(e.Format),
				"allowed", i18n.List{ExitFormatCloudflareTrace, ExitFormatPlainIP, ExitFormatJSON}))
		}
		if e.Interval.D() < time.Second {
			atLeast("exit_detection.interval", "1s")
		}
		if e.Timeout.D() <= 0 {
			positive("exit_detection.timeout")
		}
	}

	switch c.Selection.Policy {
	case PolicyRoundRobin, PolicyLeastLatency:
	default:
		add(i18n.Errorf("config.one_of", "field", "selection.policy", "value", q(c.Selection.Policy),
			"allowed", i18n.List{PolicyRoundRobin, PolicyLeastLatency}))
	}

	h := c.Health
	if len(h.Targets) == 0 {
		add(i18n.Errorf("config.targets_empty"))
	}
	for _, t := range h.Targets {
		if _, err := ParseTarget(t); err != nil {
			wrap(err, "health.targets")
		}
	}
	if h.Interval.D() < 10*time.Millisecond {
		atLeast("health.interval", "10ms")
	}
	if h.Timeout.D() <= 0 {
		positive("health.timeout")
	}
	if h.Fall < 1 {
		atLeast("health.fall", "1")
	}
	if h.Rise < 1 {
		atLeast("health.rise", "1")
	}
	for _, code := range h.ExpectStatus {
		if code < 100 || code > 599 {
			add(i18n.Errorf("config.http_status", "value", code))
		}
	}

	p := c.Proxy
	if p.MaxConnections < 1 {
		atLeast("proxy.max_connections", "1")
	}
	if p.ConnectTimeout.D() <= 0 {
		positive("proxy.connect_timeout")
	}
	if p.IdleTimeout.D() <= 0 {
		positive("proxy.idle_timeout")
	}
	if p.ReadHeaderTimeout.D() <= 0 {
		positive("proxy.read_header_timeout")
	}
	if p.ResponseHeaderTimeout.D() < 0 {
		atLeast("proxy.response_header_timeout", "0")
	}
	if p.MaxConnectionsPerClient != nil && *p.MaxConnectionsPerClient < 0 {
		atLeast("proxy.max_connections_per_client", "0")
	}
	if len(p.AllowedClients) == 0 {
		add(i18n.Errorf("config.allowed_clients_empty"))
	}
	if len(p.ConnectPorts) == 0 {
		add(i18n.Errorf("config.connect_ports_empty"))
	}
	if slices.Contains(p.ConnectPorts, 0) {
		add(i18n.Errorf("config.connect_port_zero"))
	}

	if c.Reload.Interval.D() < 10*time.Millisecond {
		atLeast("reload.interval", "10ms")
	}
	if c.Shutdown.Timeout < 0 {
		negative("shutdown.timeout")
	}
	if _, err := i18n.ParseStrict(c.Notify.Telegram.Language); err != nil {
		wrap(err, "notify.telegram.language")
	}
	if tg := c.Notify.Telegram; tg.Enabled {
		if tg.TokenFile == "" {
			add(i18n.Errorf("config.required_with_notify", "field", "notify.telegram.token_file"))
		}
		if tg.ChatID == "" {
			add(i18n.Errorf("config.required_with_notify", "field", "notify.telegram.chat_id"))
		}
		if tg.Hold < 0 || tg.MinInterval < 0 || tg.Timeout.D() <= 0 {
			add(i18n.Errorf("config.telegram_durations"))
		}
		if tg.MaxAttempts < 1 {
			atLeast("notify.telegram.max_attempts", "1")
		}
		qc := c.Notify.Queue
		switch qc.Store {
		case QueueMemory:
		case QueueRedis:
			if (qc.Redis.Addr == "") == (len(qc.Redis.SentinelAddrs) == 0) {
				add(i18n.Errorf("config.redis_addr"))
			}
			if len(qc.Redis.SentinelAddrs) > 0 && qc.Redis.MasterName == "" {
				add(i18n.Errorf("config.redis_master_name"))
			}
			if qc.Redis.Timeout.D() <= 0 {
				add(i18n.Errorf("config.redis_timeout"))
			}
			if t := qc.Redis.TLS; !t.Enabled && (t.CAFile != "" || t.ServerName != "" || t.InsecureSkipVerify) {
				add(i18n.Errorf("config.redis_tls_disabled"))
			}
		default:
			add(i18n.Errorf("config.one_of", "field", "notify.queue.store", "value", q(qc.Store),
				"allowed", i18n.List{QueueMemory, QueueRedis}))
		}
		if qc.Size < 1 || qc.MergeWindow < 0 || qc.MaxAge.D() <= 0 || qc.Lease.D() <= 0 {
			add(i18n.Errorf("config.queue_limits"))
		}
		if u, err := url.Parse(tg.APIURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			add(i18n.Errorf("config.api_url", "value", q(tg.APIURL)))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

// validPublicKey: a WireGuard/AmneziaWG public key is canonical base64 of 32 bytes.
func validPublicKey(s string) bool {
	if len(s) != 44 {
		return false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == 32 && base64.StdEncoding.EncodeToString(b) == s
}

func checkTemplate(t string) error {
	rest := strings.NewReplacer(PlaceholderInstance, "", PlaceholderUpstream, "").Replace(t)
	if strings.ContainsAny(rest, "{}") {
		return i18n.Errorf("config.template", "value", q(t), "instance", PlaceholderInstance, "upstream", PlaceholderUpstream)
	}
	return nil
}

// TunnelConfigPath is the path to the AmneziaWG config of upstream u for
// the given instance.
func (c *Config) TunnelConfigPath(u Upstream, instance string) string {
	t := u.ConfigFile
	if t == "" {
		t = c.Tunnels.ConfigFile
	}
	return strings.NewReplacer(PlaceholderInstance, instance, PlaceholderUpstream, u.Name).Replace(t)
}

// ResolveInstance determines the instance name: from the configuration, from
// the EGRESS_INSTANCE variable, from the host name.
func ResolveInstance(cfg string, getenv func(string) string, hostname func() (string, error)) (string, error) {
	name := cfg
	if name == "" {
		name = getenv("EGRESS_INSTANCE")
	}
	if name == "" {
		h, err := hostname()
		if err != nil {
			return "", i18n.Wrap(err, "config.instance_unknown")
		}
		name = strings.ToLower(strings.SplitN(h, ".", 2)[0])
	}
	if !nameRe.MatchString(name) {
		return "", i18n.Errorf("config.instance_invalid", "value", q(name))
	}
	return name, nil
}
