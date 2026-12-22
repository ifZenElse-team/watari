// Package upstream is the set of upstreams (tunnels) and the choice of a
// tunnel for each new connection.
//
// The pool executes what it is given: the list of upstreams with the contents
// of their key files and the probe settings. It never changes the set of
// upstreams itself and decides nothing beyond "which healthy tunnel to use for
// this connection".
//
// Concurrency. Each upstream has its own probe goroutine (it lives as long as
// the tunnel is up). Picking a tunnel for a connection takes no locks: the
// list of healthy upstreams is an immutable slice behind an atomic.Pointer,
// rebuilt when health changes. Changing the set (Apply) and start retries
// (Retry) are called from the single reload goroutine and serialized by
// applyMu.
//
// Human-readable texts (problem, last_error, server.resolve_error,
// exit.error in /status) are kept as i18n messages and rendered in the
// reader's language by StatusIn, together with their codes and parameters.
package upstream

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/netpolicy"
)

// Tunnel is a running tunnel: TCP connections and DNS on the far side.
type Tunnel interface {
	DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error)
	LookupHost(ctx context.Context, host string) ([]netip.Addr, error)
	Stats() TunnelStats
	// SetEndpoint changes the server address on the fly, without recreating the tunnel.
	SetEndpoint(addr netip.AddrPort) error
	Close() error
}

// TunnelStats are the device counters.
type TunnelStats struct {
	LastHandshake time.Time
	RxBytes       uint64 // authenticated packets received
	TxBytes       uint64 // UDP payload the socket accepted, handshakes and keepalives included
	SendErrors    uint64 // failed sends (their bytes are not in TxBytes)
}

// StartOptions are tunnel start parameters on top of the key file.
type StartOptions struct {
	Name   string
	DNS    []netip.Addr
	MTU    int
	Logger *slog.Logger
	// Endpoint is the server address already resolved by the pool (the pool
	// resolves the name and watches it for changes). Always set.
	Endpoint netip.AddrPort
}

// KeyInfo is what the pool needs to know from a key file.
type KeyInfo struct {
	Endpoint string // server address from the file: host:port (host is a name or an address)
	Peers    int    // number of [Peer] sections
}

// Backend validates key files and starts tunnels: AmneziaWG in production, a
// fake in tests.
type Backend interface {
	// Inspect validates the contents of a key file without starting anything
	// and returns the server address from it. A localizable error
	// (*i18n.Error) keeps its code in /status.
	Inspect(data []byte) (KeyInfo, error)
	Start(ctx context.Context, data []byte, opt StartOptions) (Tunnel, error)
}

// KeyChecker is an optional Backend capability: validate a new key file on a
// device without bringing it up (configuration without start). It is needed
// before a running tunnel is stopped: a file that passed Inspect may still be
// rejected by the device itself.
type KeyChecker interface {
	Check(ctx context.Context, data []byte, opt StartOptions) error
}

// Resolver is the system resolver for server names (cluster DNS, not through
// the tunnel). net.DefaultResolver fits; tests use a fake.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Meta is the server description from the configuration (what cannot be measured).
type Meta struct {
	Title   string
	Hosting string
	City    string
	Country string // expected country, ISO 3166-1 alpha-2, upper case
}

// Desired is the desired state of one upstream: the name, the path and
// contents of the key file (or the error reading it), the server address
// override and the description.
type Desired struct {
	Name string
	Path string
	Data []byte
	Err  error
	// Endpoint is upstreams[].endpoint: it overrides the Endpoint of the key
	// file ("host:port", or "host" with the port from the file). Empty: from
	// the file.
	Endpoint string
	Meta     Meta
	// Waiting: there is no tunnel data yet, and that is not an error: a
	// managed upstream is waiting for parameters from the controller. A
	// running tunnel (for example, on the previous key file while the
	// upstream moves to a managed key) keeps working until the data arrives;
	// without one the upstream is "unavailable" with this reason.
	//
	// WaitingMsg is the same reason as a localizable message; when set it
	// takes precedence over Waiting (which then may stay empty).
	Waiting    string
	WaitingMsg i18n.Message
	// Managed: Data was assembled by the instance (a managed key) rather than
	// read from a file; /status shows server.source managed instead of
	// key_file.
	Managed bool
}

// ExitSettings configure exit detection (exit_detection).
type ExitSettings struct {
	Enabled  bool
	Target   config.Target
	Format   string
	Fields   config.ExitJSONFields
	Interval time.Duration
	Timeout  time.Duration
}

// Settings are the pool parameters that change on a configuration reload.
type Settings struct {
	Policy         string
	Targets        []config.Target
	Interval       time.Duration
	Timeout        time.Duration
	Rise, Fall     int
	ExpectStatus   []int // empty: any HTTP response
	ConnectTimeout time.Duration
	DNSCacheTTL    time.Duration
	Destinations   *netpolicy.Destinations
	// TunnelDNS and MTU are part of the tunnel "fingerprint": changing them restarts the tunnels.
	TunnelDNS []netip.Addr
	MTU       int
	// ResolveInterval is how often the server name is re-resolved; 0: only on
	// start and when unhealthy.
	ResolveInterval time.Duration
	Exit            ExitSettings
	// CloseStalled: on an unhealthy tunnel, close connections that received
	// no bytes for longer than Timeout (health.close_stalled).
	CloseStalled bool
	// MissingKeyReloads is how many consecutive reloads a running tunnel
	// survives without its key file (tunnels.missing_key_reloads); 0 and 1
	// mean it stops at once.
	MissingKeyReloads int
}

// SettingsFrom builds the pool settings from the configuration.
func SettingsFrom(c *config.Config) Settings {
	s := Settings{
		Policy:         c.Selection.Policy,
		Interval:       c.Health.Interval.D(),
		Timeout:        c.Health.Timeout.D(),
		Rise:           c.Health.Rise,
		Fall:           c.Health.Fall,
		ExpectStatus:   c.Health.ExpectStatus,
		ConnectTimeout: c.Proxy.ConnectTimeout.D(),
		DNSCacheTTL:    c.Tunnels.DNSCacheTTL.D(),
		MTU:            c.Tunnels.MTU,

		ResolveInterval: c.Tunnels.EndpointResolveInterval.D(),

		CloseStalled:      c.Health.CloseStalled,
		MissingKeyReloads: c.Tunnels.MissingKeyReloads,
	}
	if e := c.ExitDetection; e.Enabled {
		if tg, err := config.ParseTarget(e.URL); err == nil {
			s.Exit = ExitSettings{Enabled: true, Target: tg, Format: e.Format, Fields: e.JSONFields,
				Interval: e.Interval.D(), Timeout: e.Timeout.D()}
		}
	}
	for _, t := range c.Health.Targets {
		if pt, err := config.ParseTarget(t); err == nil {
			s.Targets = append(s.Targets, pt)
		}
	}
	for _, d := range c.Tunnels.DNS {
		if a, err := netip.ParseAddr(d); err == nil {
			s.TunnelDNS = append(s.TunnelDNS, a)
		}
	}
	ex := make([]netip.Prefix, 0, len(c.Proxy.AllowedDestinations))
	for _, p := range c.Proxy.AllowedDestinations {
		ex = append(ex, p.Prefix)
	}
	s.Destinations = netpolicy.NewDestinations(ex)
	return s
}

// DesiredFor returns the address override and the description of an upstream
// from the configuration (without the key file: the caller reads it).
func DesiredFor(u config.Upstream) Desired {
	return Desired{
		Name:     u.Name,
		Endpoint: u.Endpoint,
		Meta:     Meta{Title: u.Title, Hosting: u.Hosting, City: u.City, Country: strings.ToUpper(u.Country)},
	}
}

// Connection errors. The proxy maps them to response codes for the client.
var (
	// ErrNoUpstream: no healthy tunnel at all (503).
	ErrNoUpstream = i18n.Errorf("upstream.err.no_healthy")
	// ErrForbidden: the destination is in a forbidden network (403).
	ErrForbidden = i18n.Errorf("upstream.err.forbidden")
	// ErrBadDestination: the destination address is invalid as such, for
	// example an IPv6 address with a zone (fe80::1%eth0): a zone only makes
	// sense on this machine and cannot go through a tunnel (400).
	ErrBadDestination = i18n.Errorf("upstream.err.bad_destination")
	// errUnavailable: the upstream has no running tunnel right now.
	errUnavailable = i18n.Errorf("upstream.err.unavailable")
)

// IsTimeout reports whether a deadline expired (504).
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// IsRefused reports whether the destination refused the connection (TCP RST):
// the answer came through the tunnel, so the tunnel is alive and the problem
// is the destination. gVisor returns the text "connection was refused", the
// system stack ECONNREFUSED.
func IsRefused(err error) bool {
	return err != nil && (errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(err.Error(), "refused"))
}

// IsDestinationError reports a failure on the destination side rather than
// the tunnel: the name does not exist (an answer from the far-side DNS) or the
// destination answered with RST. Such a failure is not retried through
// another tunnel, does not request an extra probe and is not recorded as the
// upstream's error.
func IsDestinationError(err error) bool { return IsNotFound(err) || IsRefused(err) }

// IsNotFound reports that the destination name does not exist (an answer from the far-side DNS).
func IsNotFound(err error) bool {
	var de *net.DNSError
	return errors.As(err, &de) && de.IsNotFound
}

// waitingMsg is the waiting reason of d (zero: not waiting).
func (d Desired) waitingMsg() i18n.Message {
	if !d.WaitingMsg.IsZero() {
		return d.WaitingMsg
	}
	if d.Waiting != "" {
		return i18n.Plain(d.Waiting)
	}
	return i18n.Message{}
}
