// Package config is the agent configuration (YAML). An unknown key, a second
// document or an invalid value is an error that lists all problems at once.
// The file holds no secrets — only paths to certificate files and public key
// fingerprints.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// Config is the agent configuration.
type Config struct {
	Server  Server   `yaml:"server"`
	Amnezia Amnezia  `yaml:"amnezia"`
	Peers   Peers    `yaml:"peers"`
	State   State    `yaml:"state"`
	Listen  Listen   `yaml:"listen"`
	TLS     TLS      `yaml:"tls"`
	Clients []Client `yaml:"clients"`
	Sources []string `yaml:"allowed_sources"`
	// Include — glob patterns of additional files (absolute, or relative to
	// the directory of this file) that may hold only clients and
	// allowed_sources; their entries are appended to the lists above. See
	// include.go.
	Include  []string `yaml:"include"`
	Limits   Limits   `yaml:"limits"`
	ReadOnly bool     `yaml:"read_only"`
	LogLevel string   `yaml:"log_level"`
	// Language of human-readable output: "en" or "ru"; empty — English (see
	// package i18n for the full selection order). Logs are always English.
	Language string `yaml:"language"`

	sources []netip.Prefix
	// admitted — allowed_sources and the allowed_sources of every client:
	// what the connection filter lets through to TLS.
	admitted []netip.Prefix
	// Set by Load: the main file, the included files that were read (display
	// names, in reading order) and, for each allowed_sources entry, the
	// included file it comes from ("" — the main file).
	path        string
	files       []string
	sourceFiles []string
}

// Server describes the server for replicas.
type Server struct {
	Name                string   `yaml:"name"`
	Endpoint            string   `yaml:"endpoint"`
	DNS                 []string `yaml:"dns"`
	MTU                 int      `yaml:"mtu"`
	ClientAllowedIPs    string   `yaml:"client_allowed_ips"`
	PersistentKeepalive string   `yaml:"persistent_keepalive"`
}

// Amnezia is where and how the Amnezia server is set up.
type Amnezia struct {
	Docker           string        `yaml:"docker"`
	Container        string        `yaml:"container"`
	ContainerPattern string        `yaml:"container_pattern"`
	Interface        string        `yaml:"interface"`
	Dir              string        `yaml:"dir"`
	ConfigFile       string        `yaml:"config_file"`
	ClientsTable     string        `yaml:"clients_table"`
	AWG              string        `yaml:"awg"`
	ExecTimeout      time.Duration `yaml:"exec_timeout"`
}

// Peers is the slot model.
type Peers struct {
	MaxSlots           int           `yaml:"max_slots"`
	LeaseTTL           time.Duration `yaml:"lease_ttl"`
	StartupGrace       time.Duration `yaml:"startup_grace"`
	NameTemplate       string        `yaml:"name_template"`
	Allocation         string        `yaml:"allocation"`
	Exclude            []string      `yaml:"exclude"`
	ReconcileInterval  time.Duration `yaml:"reconcile_interval"`
	LeaseCheckInterval time.Duration `yaml:"lease_check_interval"`

	exclude []netip.Addr
}

// State is the state directory.
type State struct {
	Dir     string `yaml:"dir"`
	Backups int    `yaml:"backups"`
}

// Listen holds the listen addresses.
type Listen struct {
	API   string `yaml:"api"`
	Local string `yaml:"local"`
}

// TLS modes (tls.mode).
const (
	// ModeCA — the client certificate is issued by a CA (tls.client_ca_file);
	// the client is identified by URI SAN or CN.
	ModeCA = "ca"
	// ModePinned — no CA: the client is identified by its public key
	// fingerprint (clients[].public_key_sha256); certificate chain and
	// validity are not checked.
	ModePinned = "pinned"
	// ModeMixed — both kinds of clients are accepted (switching modes
	// without downtime).
	ModeMixed = "mixed"
)

// TLS is the mode and the certificate files.
type TLS struct {
	// Mode — pinned | ca | mixed; required.
	Mode         string `yaml:"mode"`
	CertFile     string `yaml:"cert_file"`
	KeyFile      string `yaml:"key_file"`
	ClientCAFile string `yaml:"client_ca_file"`
}

// UsesCA reports whether the mode checks clients against a CA (ca, mixed).
func (t TLS) UsesCA() bool { return t.Mode == ModeCA || t.Mode == ModeMixed }

// UsesPins reports whether the mode accepts clients by fingerprint (pinned, mixed).
func (t TLS) UsesPins() bool { return t.Mode == ModePinned || t.Mode == ModeMixed }

// Client is an allowed client (controller) and the clusters whose slots it manages.
type Client struct {
	// Name — client label for the log (required with public_key_sha256).
	Name string `yaml:"name"`
	// URI — exact URI SAN of the client certificate (ca and mixed modes; preferred).
	URI string `yaml:"uri"`
	// CN — exact Common Name (when URI is not set; ca and mixed modes).
	CN string `yaml:"cn"`
	// PublicKeySHA256 — client public key fingerprints "sha256:…" (pinned
	// and mixed modes). Several — while a key is being rotated.
	PublicKeySHA256 []string `yaml:"public_key_sha256"`
	Clusters        []string `yaml:"clusters"`
	// MaxSlots — limit of slots in the clusters of this client (0: no own
	// limit, only peers.max_slots).
	MaxSlots int `yaml:"max_slots"`
	// Sources — CIDRs this client connects from. When set, requests of the
	// client are accepted only from them (not from the common
	// allowed_sources, and not from the addresses of other clients); when
	// absent, from the common allowed_sources.
	Sources []string `yaml:"allowed_sources"`

	pins    []client.Pin
	sources []netip.Prefix
	// file — the included file the entry comes from (display name: relative
	// to the directory of the main file when inside it); "" — the main file.
	file string
}

// File returns the included file the client is defined in (relative to the
// directory of the main config when inside it); "" — the main config file.
func (c Client) File() string { return c.file }

// Identity is the client name for the log (when authenticated by a CA
// certificate) and the rate limiter key.
func (c Client) Identity() string {
	switch {
	case c.URI != "":
		return c.URI
	case c.CN != "":
		return "cn=" + c.CN
	default:
		return "name=" + c.Name
	}
}

// PinIdentity is the client name for the log when authenticated by a pinned
// key: the label from the config and the short fingerprint of the presented key.
func (c Client) PinIdentity(p client.Pin) string {
	label := c.Name
	if label == "" {
		label = c.Identity()
	}
	return label + "@" + p.Short()
}

// Pins returns the parsed fingerprints.
func (c Client) Pins() []client.Pin { return c.pins }

// Limits are the API limits.
type Limits struct {
	RequestsPerMinute int   `yaml:"requests_per_minute"`
	Burst             int   `yaml:"burst"`
	MaxBodyBytes      int64 `yaml:"max_body_bytes"`
	MaxRenewSlots     int   `yaml:"max_renew_slots"`
}

// Defaults returns the default values.
func Defaults() *Config {
	return &Config{
		Server: Server{
			DNS:                 []string{"1.1.1.1", "1.0.0.1"},
			ClientAllowedIPs:    "0.0.0.0/0, ::/0",
			PersistentKeepalive: "25",
		},
		Amnezia: Amnezia{
			Docker:           "/usr/bin/docker",
			ContainerPattern: "^amnezia-awg",
			Dir:              "/opt/amnezia/awg",
			AWG:              "awg",
			ExecTimeout:      15 * time.Second,
		},
		Peers: Peers{
			MaxSlots:           32,
			LeaseTTL:           24 * time.Hour,
			StartupGrace:       time.Hour,
			NameTemplate:       "watari · {cluster} · {instance}",
			Allocation:         "after_last",
			ReconcileInterval:  time.Minute,
			LeaseCheckInterval: time.Minute,
		},
		State:    State{Dir: "/var/lib/bannin", Backups: 20},
		Listen:   Listen{API: ":7443", Local: "127.0.0.1:9201"},
		Limits:   Limits{RequestsPerMinute: 120, Burst: 30, MaxBodyBytes: 4096, MaxRenewSlots: 256},
		LogLevel: "info",
	}
}

// Error is a configuration error: every problem found, each a localizable
// message. Error() is English.
type Error struct {
	Problems []i18n.Message
	Cause    error // YAML syntax error and the like (English, from the parser)
}

func (e *Error) Error() string { return e.Localize(i18n.Default) }

// Localize renders the error in l: "config: problem; problem; …".
func (e *Error) Localize(l i18n.Lang) string {
	parts := make([]string, 0, len(e.Problems)+1)
	for _, p := range e.Problems {
		parts = append(parts, p.In(l))
	}
	if e.Cause != nil {
		parts = append(parts, e.Cause.Error())
	}
	return i18n.T(l, "config.error", "problems", strings.Join(parts, "; "))
}

func (e *Error) Unwrap() error { return e.Cause }

// Load reads the file and the files it includes, and validates the result.
func Load(path string) (*Config, error) { return LoadOverlay(path, nil) }

// LoadOverlay is Load with some included files replaced in memory: for a
// path in ov its content is taken from ov instead of the disk (a file that
// does not exist yet is added if an include pattern matches its path); a nil
// content means the file is absent. This is how `bannin client add` and
// `bannin client remove` validate a change before making it.
func LoadOverlay(path string, ov Overlay) (*Config, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the config path is set by the administrator
	if err != nil {
		return nil, err
	}
	c, err := decode(b)
	if err != nil {
		return nil, err
	}
	c.path = path
	if err := c.readIncludes(ov); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// Parse parses and validates a configuration given as text. There is no file
// for relative include patterns to start from, so include is only checked
// for syntax and not followed: use Load for a configuration on disk.
func Parse(b []byte) (*Config, error) {
	c, err := decode(b)
	if err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// decode reads the main document: defaults, strict keys, one document.
func decode(b []byte) (*Config, error) {
	c := Defaults()
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, &Error{Problems: []i18n.Message{i18n.M("config.empty")}}
		}
		return nil, &Error{Cause: err}
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, &Error{Problems: []i18n.Message{i18n.M("config.multiple_documents")}}
	}
	return c, nil
}

// PeekLanguage returns the "language" value of a config file without
// validating it (to report config errors in the configured language). Any
// problem — empty result.
func PeekLanguage(path string) string {
	b, err := os.ReadFile(path) // #nosec G304 -- the config path is set by the administrator
	if err != nil {
		return ""
	}
	var v struct {
		Language string `yaml:"language"`
	}
	if yaml.Unmarshal(b, &v) != nil {
		return ""
	}
	return v.Language
}

// PeekStateDir reads state.dir from the main config file without validating
// it (the default when it is not set; "" when the file cannot be read).
func PeekStateDir(path string) string {
	b, err := os.ReadFile(path) // #nosec G304 -- the config path is set by the administrator
	if err != nil {
		return ""
	}
	var v struct {
		State struct {
			Dir string `yaml:"dir"`
		} `yaml:"state"`
	}
	if yaml.Unmarshal(b, &v) != nil {
		return ""
	}
	if v.State.Dir == "" {
		return Defaults().State.Dir
	}
	return v.State.Dir
}

var (
	nameRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
	clusterRe  = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	endpointRe = regexp.MustCompile(`^[a-zA-Z0-9.-]{1,253}(:[0-9]{1,5})?$|^\[[0-9a-fA-F:]+\](:[0-9]{1,5})?$`)
	keepRe     = regexp.MustCompile(`^([0-9]{1,5}(-[0-9]{1,5})?)?$`)
)

// Validate checks the configuration and collects all problems.
func (c *Config) Validate() error {
	var errs []i18n.Message
	add := func(m i18n.Message) { errs = append(errs, m) }

	if !nameRe.MatchString(c.Server.Name) {
		add(i18n.M("config.server.name"))
	}
	if c.Server.Endpoint != "" && !endpointRe.MatchString(c.Server.Endpoint) {
		add(i18n.M("config.server.endpoint"))
	}
	for _, d := range c.Server.DNS {
		if _, err := netip.ParseAddr(d); err != nil {
			add(i18n.M("config.server.dns", "value", fmt.Sprintf("%q", d)))
		}
	}
	if c.Server.MTU != 0 && (c.Server.MTU < 576 || c.Server.MTU > 9000) {
		add(i18n.M("config.server.mtu"))
	}
	for _, p := range strings.Split(c.Server.ClientAllowedIPs, ",") {
		if _, err := netip.ParsePrefix(strings.TrimSpace(p)); err != nil {
			add(i18n.M("config.server.client_allowed_ips", "value", fmt.Sprintf("%q", strings.TrimSpace(p))))
		}
	}
	if !keepRe.MatchString(c.Server.PersistentKeepalive) {
		add(i18n.M("config.server.persistent_keepalive"))
	}

	a := &c.Amnezia
	if !host.ValidCommand(a.Docker) {
		add(i18n.M("config.amnezia.docker"))
	}
	if a.Container != "" && !host.ValidContainer(a.Container) {
		add(i18n.M("config.invalid_name", "field", "amnezia.container"))
	}
	if _, err := regexp.Compile(a.ContainerPattern); err != nil || a.ContainerPattern == "" {
		add(i18n.M("config.amnezia.container_pattern"))
	}
	if a.Interface != "" && !host.ValidInterface(a.Interface) {
		add(i18n.M("config.invalid_name", "field", "amnezia.interface"))
	}
	if !host.ValidPath(a.Dir) {
		add(i18n.M("config.absolute_path", "field", "amnezia.dir"))
	}
	if a.ConfigFile != "" && !host.ValidPath(a.ConfigFile) {
		add(i18n.M("config.absolute_path", "field", "amnezia.config_file"))
	}
	if a.ClientsTable != "" && !host.ValidPath(a.ClientsTable) {
		add(i18n.M("config.absolute_path", "field", "amnezia.clients_table"))
	}
	if !host.ValidCommand(a.AWG) {
		add(i18n.M("config.amnezia.awg"))
	}
	if a.ExecTimeout < time.Second || a.ExecTimeout > 2*time.Minute {
		add(i18n.M("config.range", "field", "amnezia.exec_timeout", "range", "1s…2m"))
	}

	p := &c.Peers
	if p.MaxSlots < 1 || p.MaxSlots > 250 {
		add(i18n.M("config.range", "field", "peers.max_slots", "range", "1…250"))
	}
	if p.LeaseTTL < 10*time.Minute {
		add(i18n.M("config.peers.lease_ttl"))
	}
	if p.StartupGrace < 0 || p.StartupGrace > 7*24*time.Hour {
		add(i18n.M("config.range", "field", "peers.startup_grace", "range", "0…168h"))
	}
	if !strings.Contains(p.NameTemplate, "{cluster}") || !strings.Contains(p.NameTemplate, "{instance}") || len(p.NameTemplate) > 200 {
		add(i18n.M("config.peers.name_template"))
	}
	if p.Allocation != "after_last" && p.Allocation != "lowest_free" {
		add(i18n.M("config.one_of", "field", "peers.allocation", "values", "after_last | lowest_free"))
	}
	p.exclude = nil
	for _, e := range p.Exclude {
		ad, err := netip.ParseAddr(e)
		if err != nil || !ad.Is4() {
			add(i18n.M("config.peers.exclude", "value", fmt.Sprintf("%q", e)))
			continue
		}
		p.exclude = append(p.exclude, ad)
	}
	if p.ReconcileInterval < 10*time.Second || p.ReconcileInterval > time.Hour {
		add(i18n.M("config.range", "field", "peers.reconcile_interval", "range", "10s…1h"))
	}
	if p.LeaseCheckInterval < 10*time.Second || p.LeaseCheckInterval > time.Hour {
		add(i18n.M("config.range", "field", "peers.lease_check_interval", "range", "10s…1h"))
	}

	if !strings.HasPrefix(c.State.Dir, "/") {
		add(i18n.M("config.absolute_path", "field", "state.dir"))
	}
	if c.State.Backups < 0 || c.State.Backups > 1000 {
		add(i18n.M("config.range", "field", "state.backups", "range", "0…1000"))
	}

	if _, _, err := net.SplitHostPort(c.Listen.API); err != nil {
		add(i18n.M("config.host_port", "field", "listen.api"))
	}
	if h, _, err := net.SplitHostPort(c.Listen.Local); err != nil {
		add(i18n.M("config.host_port", "field", "listen.local"))
	} else if ip, err := netip.ParseAddr(h); err != nil || !ip.IsLoopback() {
		add(i18n.M("config.listen.local_loopback"))
	}

	switch c.TLS.Mode {
	case ModeCA, ModePinned, ModeMixed:
	case "":
		add(i18n.M("config.tls.mode_required"))
	default:
		add(i18n.M("config.one_of", "field", "tls.mode", "values", "ca | pinned | mixed"))
	}
	if c.TLS.CertFile == "" || c.TLS.KeyFile == "" {
		add(i18n.M("config.tls.cert_key"))
	}
	if c.TLS.UsesCA() && c.TLS.ClientCAFile == "" {
		add(i18n.M("config.tls.client_ca_required", "mode", c.TLS.Mode))
	}
	if c.TLS.Mode == ModePinned && c.TLS.ClientCAFile != "" {
		add(i18n.M("config.tls.client_ca_pinned"))
	}

	for _, p := range c.Include {
		if _, err := filepath.Match(p, ""); err != nil || p == "" {
			add(i18n.M("config.include.pattern", "value", fmt.Sprintf("%q", p)))
		}
	}

	// No clients at all is a valid state: a new agent is installed and runs
	// read-only before any cluster exists to be registered (the cluster
	// needs the agent fingerprint first, and only then has the key and the
	// cluster name that `bannin client add` or a join token register). Such
	// an agent admits nobody; NoClients lets the service and `bannin check`
	// say so.
	seen := map[string]bool{}
	seenName := map[string]bool{}
	seenPin := map[client.Pin]int{}
	// A cluster belongs to one client: a controller treats every slot of its
	// cluster as its own, so two clients of one cluster would delete each
	// other's slots.
	seenCluster := map[string]int{}
	needCommon := false
	for n := range c.Clients {
		cl := &c.Clients[n]
		// Problems name the entry by its index in its own file; for an
		// included file the file is named first.
		i := c.localIndex(n)
		add := func(m i18n.Message) { add(inFile(cl.file, m)) }
		byCert := cl.URI != "" || cl.CN != ""
		byPin := len(cl.PublicKeySHA256) > 0
		if cl.URI != "" && cl.CN != "" {
			add(i18n.M("config.clients.uri_or_cn", "i", i))
		}
		switch c.TLS.Mode {
		case ModeCA:
			if !byCert {
				add(i18n.M("config.clients.uri_or_cn", "i", i))
			}
			if byPin {
				add(i18n.M("config.clients.pins_not_in_ca", "i", i))
			}
		case ModePinned:
			if byCert {
				add(i18n.M("config.clients.cert_in_pinned", "i", i))
			}
			if !byPin {
				add(i18n.M("config.clients.pins_required", "i", i))
			}
		case ModeMixed:
			if !byCert && !byPin {
				add(i18n.M("config.clients.mixed_any", "i", i))
			}
		}
		if cl.URI != "" && (!strings.Contains(cl.URI, ":") || strings.ContainsAny(cl.URI, " \t\n")) {
			add(i18n.M("config.clients.uri", "i", i))
		}
		if cl.Name != "" && !nameRe.MatchString(cl.Name) {
			add(i18n.M("config.clients.name", "i", i))
		}
		if byPin && cl.Name == "" {
			add(i18n.M("config.clients.name_required", "i", i))
		}
		if cl.Name != "" {
			if seenName[cl.Name] {
				add(i18n.M("config.clients.duplicate_name", "i", i, "name", cl.Name))
			}
			seenName[cl.Name] = true
		}
		if seen[cl.Identity()] {
			add(i18n.M("config.clients.duplicate", "i", i, "identity", cl.Identity()))
		}
		seen[cl.Identity()] = true
		cl.pins = nil
		if byPin {
			pins, err := client.ParsePins(cl.PublicKeySHA256)
			if err != nil {
				add(i18n.M("config.clients.pins_invalid", "i", i, "error", err))
			}
			for _, p := range pins {
				if j, ok := seenPin[p]; ok {
					add(i18n.M("config.clients.pin_shared", "i", i, "pin", p.Short(), "other", c.clientRef(n, j)))
				}
				seenPin[p] = n
			}
			cl.pins = pins
		}
		if len(cl.Clusters) == 0 {
			add(i18n.M("config.clients.clusters_none", "i", i))
		}
		for _, k := range cl.Clusters {
			if !clusterRe.MatchString(k) {
				add(i18n.M("config.clients.cluster", "i", i, "value", fmt.Sprintf("%q", k)))
				continue
			}
			if j, ok := seenCluster[k]; ok && j != n {
				add(i18n.M("config.clients.cluster_shared", "i", i, "value", k, "other", c.clientRef(n, j)))
			}
			seenCluster[k] = n
		}
		if cl.MaxSlots < 0 || cl.MaxSlots > 250 {
			add(i18n.M("config.range", "field", fmt.Sprintf("clients[%d].max_slots", i), "range", "0…250"))
		}
		cl.sources = nil
		for _, s := range cl.Sources {
			pfx, err := netip.ParsePrefix(s)
			if err != nil {
				add(i18n.M("config.clients.source", "i", i, "value", fmt.Sprintf("%q", s)))
				continue
			}
			cl.sources = append(cl.sources, pfx.Masked())
		}
		if len(cl.Sources) == 0 {
			needCommon = true
		}
	}

	// The common list may be empty only when every client has a list of
	// its own (or there is no client yet: then nobody is admitted).
	c.sources = nil
	if len(c.Sources) == 0 && needCommon {
		add(i18n.M("config.allowed_sources.none"))
	}
	for n, s := range c.Sources {
		pfx, err := netip.ParsePrefix(s)
		if err != nil {
			file := ""
			if n < len(c.sourceFiles) {
				file = c.sourceFiles[n]
			}
			add(inFile(file, i18n.M("config.allowed_sources.cidr", "value", fmt.Sprintf("%q", s))))
			continue
		}
		c.sources = append(c.sources, pfx.Masked())
	}
	c.admitted = append([]netip.Prefix(nil), c.sources...)
	for n := range c.Clients {
		c.admitted = append(c.admitted, c.Clients[n].sources...)
	}

	l := &c.Limits
	if l.RequestsPerMinute < 1 || l.RequestsPerMinute > 100000 {
		add(i18n.M("config.range", "field", "limits.requests_per_minute", "range", "1…100000"))
	}
	if l.Burst < 1 || l.Burst > 10000 {
		add(i18n.M("config.range", "field", "limits.burst", "range", "1…10000"))
	}
	if l.MaxBodyBytes < 256 || l.MaxBodyBytes > 1<<20 {
		add(i18n.M("config.range", "field", "limits.max_body_bytes", "range", "256…1048576"))
	}
	if l.MaxRenewSlots < 1 || l.MaxRenewSlots > 10000 {
		add(i18n.M("config.range", "field", "limits.max_renew_slots", "range", "1…10000"))
	}
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		add(i18n.M("config.one_of", "field", "log_level", "values", "debug | info | warn | error"))
	}
	if c.Language != "" {
		if c.Language != string(i18n.EN) && c.Language != string(i18n.RU) {
			add(i18n.M("config.one_of", "field", "language", "values", "en | ru"))
		}
	}
	if len(errs) > 0 {
		return &Error{Problems: errs}
	}
	return nil
}

// Lang returns the configured language (Default when not set).
func (c *Config) Lang() i18n.Lang {
	if l, ok := i18n.Parse(c.Language); ok {
		return l
	}
	return i18n.Default
}

// SourceAllowed reports whether a connection from the address is accepted at
// all: it is in allowed_sources or in the allowed_sources of some client.
// Which client may use it is decided per request (ClientSourceAllowed).
func (c *Config) SourceAllowed(a netip.Addr) bool { return contains(c.admitted, a) }

// ClientSourceAllowed reports whether the client may make requests from the
// address: a client with allowed_sources of its own — only from them; any
// other client — only from the common allowed_sources. So the key of one
// client is not accepted from the addresses listed for another.
func (c *Config) ClientSourceAllowed(cl Client, a netip.Addr) bool {
	if len(cl.sources) > 0 {
		return contains(cl.sources, a)
	}
	return contains(c.sources, a)
}

func contains(list []netip.Prefix, a netip.Addr) bool {
	a = a.Unmap()
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// NoClients reports whether the configuration has no client yet: the agent
// runs, but every API request is refused until a cluster is registered
// (`bannin client add` or a join token).
func (c *Config) NoClients() bool { return len(c.Clients) == 0 }

// Unlimited returns the clients without max_slots when the server has more
// than one client: each of them can take every slot of peers.max_slots and
// leave the others none. Empty — one client, or every client has a limit.
func (c *Config) Unlimited() []string {
	if len(c.Clients) < 2 {
		return nil
	}
	var out []string
	for _, cl := range c.Clients {
		if cl.MaxSlots == 0 {
			out = append(out, cl.Identity())
		}
	}
	return out
}

// ExcludedAddrs returns the addresses that are never allocated.
func (c *Config) ExcludedAddrs() []netip.Addr { return c.Peers.exclude }

// ConfigPath returns the path to the interface config.
func (a *Amnezia) ConfigPath(iface string) string {
	if a.ConfigFile != "" {
		return a.ConfigFile
	}
	return a.Dir + "/" + iface + ".conf"
}

// TablePath returns the path to the clients table.
func (a *Amnezia) TablePath() string {
	if a.ClientsTable != "" {
		return a.ClientsTable
	}
	return a.Dir + "/clientsTable"
}

// ClientName returns the clients-table entry name built from the template.
func (p *Peers) ClientName(cluster, instance, label string) string {
	r := strings.NewReplacer("{cluster}", cluster, "{instance}", instance, "{label}", label)
	return strings.TrimSpace(r.Replace(p.NameTemplate))
}

// ClientByPin returns the client rule for a public key fingerprint (pinned
// and mixed modes). Constant-time comparison; all rules are examined.
func (c *Config) ClientByPin(p client.Pin) (Client, bool) {
	found, ok := Client{}, false
	for _, cl := range c.Clients {
		if len(cl.pins) > 0 && client.MatchPin(p, cl.pins) && !ok {
			found, ok = cl, true
		}
	}
	return found, ok
}

// RestartOnly lists what takes effect only after a service restart (on a
// live reload these fields keep their previous values and a warning is logged).
var RestartOnly = []string{"listen", "state.dir", "amnezia", "peers.reconcile_interval", "peers.lease_check_interval"}

// ForReload returns the new config to apply live: fields from RestartOnly
// are taken from the previous config (old); their changes are listed in ignored.
func ForReload(old, next *Config) (merged *Config, ignored []string) {
	m := *next
	if m.Listen != old.Listen {
		ignored = append(ignored, "listen")
		m.Listen = old.Listen
	}
	if m.State.Dir != old.State.Dir {
		ignored = append(ignored, "state.dir")
		m.State.Dir = old.State.Dir
	}
	if m.Amnezia != old.Amnezia {
		ignored = append(ignored, "amnezia")
		m.Amnezia = old.Amnezia
	}
	if m.Peers.ReconcileInterval != old.Peers.ReconcileInterval {
		ignored = append(ignored, "peers.reconcile_interval")
		m.Peers.ReconcileInterval = old.Peers.ReconcileInterval
	}
	if m.Peers.LeaseCheckInterval != old.Peers.LeaseCheckInterval {
		ignored = append(ignored, "peers.lease_check_interval")
		m.Peers.LeaseCheckInterval = old.Peers.LeaseCheckInterval
	}
	return &m, ignored
}

// ClientByIdentity returns the client rule for a certificate's URI SAN or CN
// (CA authentication: ca and mixed modes).
func (c *Config) ClientByIdentity(uris []string, cn string) (Client, bool) {
	for _, cl := range c.Clients {
		if cl.URI != "" {
			for _, u := range uris {
				if u == cl.URI {
					return cl, true
				}
			}
			continue
		}
		if cl.CN != "" && cl.CN == cn {
			return cl, true
		}
	}
	return Client{}, false
}
