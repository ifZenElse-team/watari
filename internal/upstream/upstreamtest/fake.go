// Package upstreamtest is a fake "tunnel" for tests without a VPN network.
//
// The key file of a fake tunnel is one line with a name ("fake:a"); after "@"
// comes the server address ("fake:a@vpn.example:51820"; without it 127.0.0.1:51820);
// a line starting with "invalid" fails validation. The tunnel connects
// directly to local addresses and resolves *.test names to 127.0.0.1.
//
// Like a real one, the tunnel keeps track of its connections and cuts them on
// Close; they can be "stalled" (StallExisting, Conn.Stall): data stops flowing, as
// through a dead tunnel. The handshake is "fresh" while the tunnel is in Up or
// RefuseDest mode, and freezes in the Fail/Blackhole modes.
package upstreamtest

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/internal/awg"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// Mode is the tunnel behaviour.
type Mode int32

// Modes.
const (
	Up         Mode = iota // connections go through
	Fail                   // connections fail at once: a tunnel failure
	Blackhole              // connections hang until the deadline (like a dead server)
	RefuseDest             // the destination answers RST (connection refused): the tunnel is alive
)

// Backend is a fake Backend. It tracks started tunnels by file name.
type Backend struct {
	mu      sync.Mutex
	tunnels map[string]*Tunnel // by file contents
	starts  map[string]int
	// Resolve is what to return for a name; nil: 127.0.0.1 for *.test.
	Resolve func(host string) ([]netip.Addr, error)
	// StartErr is the start error for a file (if set).
	StartErr func(data string) error
	// SetEndpointErr is the server address change error (if set).
	SetEndpointErr func(addr netip.AddrPort) error
	// CheckErr is the error of checking a file on the device without start (Check).
	CheckErr func(data string) error
	// NoHandshake: tunnels started from now on have had no handshake yet.
	NoHandshake atomic.Bool
	checks      atomic.Int64
	modes       sync.Map // name → Mode, set before start
}

// NewBackend returns an empty fake backend.
func NewBackend() *Backend {
	return &Backend{tunnels: map[string]*Tunnel{}, starts: map[string]int{}}
}

// DefaultEndpoint is the server address of a fake file without "@".
const DefaultEndpoint = "127.0.0.1:51820"

// Inspect rejects "invalid…" contents; the server address follows "@".
// A real AmneziaWG config (a managed key: "[Interface]…") is parsed like the
// real thing; the server address is the Endpoint of the first [Peer].
func (b *Backend) Inspect(data []byte) (upstream.KeyInfo, error) {
	if isAWG(data) {
		c, err := awg.Parse(data)
		if err != nil {
			return upstream.KeyInfo{}, err
		}
		return upstream.KeyInfo{Endpoint: c.Peers[0].Endpoint, Peers: len(c.Peers)}, nil
	}
	if strings.HasPrefix(string(data), "invalid") {
		return upstream.KeyInfo{}, errors.New("fake file is invalid")
	}
	ep := DefaultEndpoint
	if _, after, ok := strings.Cut(strings.TrimSpace(string(data)), "@"); ok {
		ep = after
	}
	return upstream.KeyInfo{Endpoint: ep, Peers: 1}, nil
}

// Check validates a new file without start (upstream.KeyChecker).
func (b *Backend) Check(_ context.Context, data []byte, _ upstream.StartOptions) error {
	b.checks.Add(1)
	if b.CheckErr != nil {
		return b.CheckErr(strings.TrimSpace(string(data)))
	}
	return nil
}

// Checks is how many checks without start there were.
func (b *Backend) Checks() int64 { return b.checks.Load() }

// Start starts a fake tunnel.
func (b *Backend) Start(_ context.Context, data []byte, opt upstream.StartOptions) (upstream.Tunnel, error) {
	key := strings.TrimSpace(string(data))
	if b.StartErr != nil {
		if err := b.StartErr(key); err != nil {
			return nil, err
		}
	}
	t := &Tunnel{Key: key, Name: opt.Name, resolve: b.Resolve, StartEndpoint: opt.Endpoint, SetEndpointErr: b.SetEndpointErr,
		conns: map[*Conn]struct{}{}}
	if isAWG(data) {
		c, err := awg.Parse(data)
		if err != nil {
			return nil, err
		}
		t.PublicKey, t.Addresses = c.PublicKey(), c.Addresses
	}
	t.endpoint = opt.Endpoint
	if !b.NoHandshake.Load() {
		t.hs.Store(time.Now().UnixNano())
	}
	t.connsAtClose.Store(-1)
	if m, ok := b.modes.Load(opt.Name); ok {
		t.mode.Store(int32(m.(Mode)))
	}
	b.mu.Lock()
	b.tunnels[opt.Name] = t
	b.starts[opt.Name]++
	b.mu.Unlock()
	return t, nil
}

// Tunnel returns the last started tunnel of an upstream.
func (b *Backend) Tunnel(name string) *Tunnel {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.tunnels[name]
}

// Starts is how many times the upstream's tunnel was started.
func (b *Backend) Starts(name string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.starts[name]
}

// SetMode sets the mode of the current and future tunnels of an upstream.
func (b *Backend) SetMode(name string, m Mode) {
	b.modes.Store(name, m)
	if t := b.Tunnel(name); t != nil {
		t.SetMode(m)
	}
}

func isAWG(data []byte) bool {
	return strings.HasPrefix(strings.TrimSpace(string(data)), "[Interface]")
}

// Tunnel is a fake tunnel.
type Tunnel struct {
	Key string
	// PublicKey and Addresses: for a tunnel from a real AmneziaWG config
	// (a managed key): the instance's public key and its address in the server network.
	PublicKey string
	Addresses []netip.Addr
	Name      string
	mode      atomic.Int32
	closed    atomic.Bool
	dials     atomic.Int64
	resolve   func(string) ([]netip.Addr, error)

	// StartEndpoint is the server address the tunnel was started with.
	StartEndpoint  netip.AddrPort
	SetEndpointErr func(addr netip.AddrPort) error
	epMu           sync.Mutex
	endpoint       netip.AddrPort
	setEndpoints   []netip.AddrPort

	hs atomic.Int64 // last "handshake", UnixNano
	// ConnsAtClose is how many connections were open at Close (-1: not closed).
	connsAtClose atomic.Int64
	tx           atomic.Uint64
	rx, sendErrs atomic.Uint64
	connsMu      sync.Mutex
	conns        map[*Conn]struct{}
}

// Conn is a connection through a fake tunnel.
type Conn struct {
	net.Conn
	t       *Tunnel
	stalled atomic.Bool
	once    sync.Once
}

// Stall stops data: writes "go nowhere", reads wait for
// close (like a connection through a dead tunnel).
func (c *Conn) Stall() { c.stalled.Store(true) }

func (c *Conn) Read(b []byte) (int, error) {
	for {
		n, err := c.Conn.Read(b)
		if c.stalled.Load() && err == nil {
			continue // what arrives after the tunnel "died" is not delivered
		}
		return n, err
	}
}

func (c *Conn) Write(b []byte) (int, error) {
	if c.stalled.Load() {
		return len(b), nil
	}
	c.t.tx.Add(uint64(len(b)))
	return c.Conn.Write(b)
}

func (c *Conn) Close() error {
	c.once.Do(func() {
		c.t.connsMu.Lock()
		delete(c.t.conns, c)
		c.t.connsMu.Unlock()
	})
	return c.Conn.Close()
}

// CloseWrite half-closes.
func (c *Conn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Conns are the connections through the tunnel open now.
func (t *Tunnel) Conns() []*Conn {
	t.connsMu.Lock()
	defer t.connsMu.Unlock()
	out := make([]*Conn, 0, len(t.conns))
	for c := range t.conns {
		out = append(out, c)
	}
	return out
}

// StallExisting stalls all connections open now (new ones follow the mode).
func (t *Tunnel) StallExisting() {
	for _, c := range t.Conns() {
		c.Stall()
	}
}

// SetEndpoint changes the server address (like UAPI endpoint= in a real one).
func (t *Tunnel) SetEndpoint(addr netip.AddrPort) error {
	if t.SetEndpointErr != nil {
		if err := t.SetEndpointErr(addr); err != nil {
			return err
		}
	}
	t.epMu.Lock()
	defer t.epMu.Unlock()
	t.endpoint = addr
	t.setEndpoints = append(t.setEndpoints, addr)
	return nil
}

// Endpoint is the current server address.
func (t *Tunnel) Endpoint() netip.AddrPort {
	t.epMu.Lock()
	defer t.epMu.Unlock()
	return t.endpoint
}

// SetEndpoints are all server address changes in order.
func (t *Tunnel) SetEndpoints() []netip.AddrPort {
	t.epMu.Lock()
	defer t.epMu.Unlock()
	return append([]netip.AddrPort(nil), t.setEndpoints...)
}

// SetMode changes the behaviour.
func (t *Tunnel) SetMode(m Mode) { t.mode.Store(int32(m)) }

// Closed reports whether it is closed.
func (t *Tunnel) Closed() bool { return t.closed.Load() }

// Dials is how many dial attempts there were.
func (t *Tunnel) Dials() int64 { return t.dials.Load() }

// DialContext connects to a local address depending on the mode.
func (t *Tunnel) DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	t.dials.Add(1)
	if t.closed.Load() {
		return nil, errors.New("tunnel closed")
	}
	switch Mode(t.mode.Load()) {
	case Fail:
		return nil, &net.OpError{Op: "connect", Net: "tcp", Err: errors.New("fake tunnel: connection failed")}
	case RefuseDest:
		return nil, &net.OpError{Op: "connect", Net: "tcp", Err: errors.New("connection was refused")}
	case Blackhole:
		<-ctx.Done()
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ctx.Err()}
	}
	var d net.Dialer
	nc, err := d.DialContext(ctx, "tcp", addr.String())
	if err != nil {
		return nil, err
	}
	c := &Conn{Conn: nc, t: t}
	t.connsMu.Lock()
	if t.closed.Load() {
		t.connsMu.Unlock()
		_ = nc.Close()
		return nil, errors.New("tunnel closed")
	}
	t.conns[c] = struct{}{}
	t.connsMu.Unlock()
	return c, nil
}

// LookupHost: *.test → 127.0.0.1, otherwise "no such host".
func (t *Tunnel) LookupHost(ctx context.Context, host string) ([]netip.Addr, error) {
	if Mode(t.mode.Load()) == Blackhole {
		<-ctx.Done()
		return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
	}
	if t.resolve != nil {
		return t.resolve(host)
	}
	if strings.HasSuffix(host, ".test") {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// Stats: the handshake is "fresh" while the tunnel is alive (Up, RefuseDest); in the
// Fail and Blackhole modes, the time of the last live moment. TxBytes are the bytes
// written to connections.
func (t *Tunnel) Stats() upstream.TunnelStats {
	if m := Mode(t.mode.Load()); m == Up || m == RefuseDest {
		t.hs.Store(time.Now().UnixNano())
	}
	var hs time.Time
	if v := t.hs.Load(); v > 0 {
		hs = time.Unix(0, v)
	}
	return upstream.TunnelStats{LastHandshake: hs, RxBytes: 1 + t.rx.Load(), TxBytes: 2 + t.tx.Load(), SendErrors: t.sendErrs.Load()}
}

// AddTraffic grows the device counters: bytes sent and received, failed sends.
func (t *Tunnel) AddTraffic(tx, rx, sendErrs uint64) {
	t.tx.Add(tx)
	t.rx.Add(rx)
	t.sendErrs.Add(sendErrs)
}

// ConnsAtClose is how many connections were open at Close (-1: not closed yet).
func (t *Tunnel) ConnsAtClose() int64 { return t.connsAtClose.Load() }

// SetHandshake sets the time of the last handshake (zero: none).
func (t *Tunnel) SetHandshake(at time.Time) {
	if at.IsZero() {
		t.hs.Store(0)
		return
	}
	t.hs.Store(at.UnixNano())
}

// Close closes the tunnel and cuts its connections (like a real one).
func (t *Tunnel) Close() error {
	t.connsMu.Lock()
	if !t.closed.Swap(true) {
		t.connsAtClose.Store(int64(len(t.conns)))
	}
	t.connsMu.Unlock()
	for _, c := range t.Conns() {
		_ = c.Close()
	}
	return nil
}
