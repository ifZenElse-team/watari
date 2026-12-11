// Package proxy is the HTTP proxy (CONNECT and plain requests with an absolute
// URI) and SOCKS5 (CONNECT only, no authentication) on top of the tunnel pool.
//
// Each accepted connection is served by its own goroutine; tunneled
// connections (CONNECT, SOCKS5) are relayed by two goroutines, one per
// direction. The limit of concurrent connections is shared by both protocols.
// The rules (client networks, CONNECT ports, limits) change on the fly: they
// live behind an atomic.Pointer and are read for every new connection.
//
// Error responses to HTTP clients are in the request language (?lang=,
// Accept-Language), falling back to the instance language (Policy.Lang):
// CONNECT clients rarely send Accept-Language. Errors in the log are English.
package proxy

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/netpolicy"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

// Dialer connects to a destination through a tunnel. The name is resolved on
// the far side of the tunnel.
type Dialer interface {
	Dial(ctx context.Context, host string, port uint16) (net.Conn, error)
}

// Policy holds the proxy rules; they change on a configuration reload.
type Policy struct {
	Clients        *netpolicy.Clients
	ConnectPorts   []uint16
	MaxConnections int
	IdleTimeout    time.Duration
	// Lang is the instance language: error responses use it when the request
	// asks for no language (empty: English).
	Lang i18n.Lang
}

// PolicyFrom builds the rules from the configuration.
func PolicyFrom(c *config.Config) Policy {
	nets := make([]netip.Prefix, 0, len(c.Proxy.AllowedClients))
	for _, p := range c.Proxy.AllowedClients {
		nets = append(nets, p.Prefix)
	}
	return Policy{
		Clients:        netpolicy.NewClients(nets),
		ConnectPorts:   slices.Clone(c.Proxy.ConnectPorts),
		MaxConnections: c.Proxy.MaxConnections,
		IdleTimeout:    c.Proxy.IdleTimeout.D(),
		Lang:           i18n.ServiceLang(c.Language),
	}
}

// Connection outcomes: the result label of metrics and a log field.
const (
	resultOK            = "ok"
	resultForbidden     = "forbidden"      // destination in a forbidden network
	resultPortDenied    = "port_denied"    // CONNECT port not allowed
	resultClientDenied  = "client_denied"  // client not from an allowed network
	resultLimit         = "limit"          // connection limit exceeded
	resultNoUpstream    = "no_upstream"    // no healthy tunnels
	resultTimeout       = "timeout"        // did not connect in time
	resultUpstreamError = "upstream_error" // the connection failed
	resultBadRequest    = "bad_request"
)

// Server is both proxies and the shared connection accounting.
type Server struct {
	dialer    Dialer
	log       *slog.Logger
	policy    atomic.Pointer[Policy]
	headerTO  time.Duration
	metrics   *metrics
	transport *http.Transport
	active    atomic.Int64
	mu        sync.Mutex
	conns     map[*clientConn]struct{}
	listeners []net.Listener
	httpSrvs  []*http.Server
	wg        sync.WaitGroup // connection handlers (Add through enter, before connecting to the destination)
	drained   bool           // under mu: wg.Wait has started, no more Add
	closing   atomic.Bool
	failure   atomic.Pointer[i18n.Message] // a listener stopped not because of Shutdown
	base      context.Context              // cancelled on forced shutdown
	cancel    context.CancelFunc
}

// Options are the parameters set at start.
type Options struct {
	ReadHeaderTimeout time.Duration
	Registerer        prometheus.Registerer
}

// New creates the proxy.
func New(d Dialer, p Policy, opt Options, log *slog.Logger) *Server {
	s := &Server{
		dialer:   d,
		log:      log,
		headerTO: opt.ReadHeaderTimeout,
		metrics:  newMetrics(opt.Registerer),
		conns:    map[*clientConn]struct{}{},
	}
	s.base, s.cancel = context.WithCancel(context.Background())
	if s.headerTO <= 0 {
		s.headerTO = 10 * time.Second
	}
	s.policy.Store(&p)
	s.transport = &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			host, port, err := splitHostPort(addr, 80)
			if err != nil {
				return nil, err
			}
			// Transport dials in its own goroutine and may go on after the
			// client's request is cancelled: such dials are accounted too.
			if !s.enter() {
				return nil, errors.New("proxy is shutting down")
			}
			defer s.wg.Done()
			return d.Dial(ctx, host, port)
		},
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return s
}

// enter accounts for a handler in s.wg; false: shutdown is already waiting for
// handlers (new ones do not start: Add after Wait has begun is not allowed).
func (s *Server) enter() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drained {
		return false
	}
	s.wg.Add(1)
	return true
}

// waitHandlers waits for all accounted handlers; there will be no new ones after it.
func (s *Server) waitHandlers() {
	s.mu.Lock()
	s.drained = true
	s.mu.Unlock()
	s.wg.Wait()
}

// listenerFailed records that a listener stopped by itself (not by Shutdown).
func (s *Server) listenerFailed(kind string, err error) {
	msg := i18n.M("proxy.listener_stopped", "proxy", kind, "error", err)
	s.failure.Store(&msg)
	s.log.Error("proxy listener stopped, no new connections accepted", "proxy", kind, "error", err)
}

// Failure is why the proxy does not accept connections, in English ("": it
// does). A listener that stopped not because of Shutdown does not recover by
// itself: the instance must become "not ready" so that the Service stops
// sending clients to it, and liveness/restart decide the rest.
func (s *Server) Failure() string { return s.FailureIn(i18n.Default) }

// FailureIn is Failure in language l.
func (s *Server) FailureIn(l i18n.Lang) string { return s.FailureMsg().In(l) }

// FailureMsg is Failure as a message (zero: the proxy accepts connections).
func (s *Server) FailureMsg() i18n.Message {
	if p := s.failure.Load(); p != nil {
		return *p
	}
	return i18n.Message{}
}

// SetPolicy changes the rules; they apply to new connections.
func (s *Server) SetPolicy(p Policy) { s.policy.Store(&p) }

func (s *Server) pol() *Policy { return s.policy.Load() }

// ActiveConnections is how many client connections are open now.
func (s *Server) ActiveConnections() int64 { return s.active.Load() }

// clientConn is an accepted client connection, accounted in the limit and for
// shutdown.
type clientConn struct {
	net.Conn
	s    *Server
	once sync.Once
}

func (c *clientConn) Close() error {
	c.once.Do(func() {
		c.s.mu.Lock()
		delete(c.s.conns, c)
		c.s.mu.Unlock()
		c.s.active.Add(-1)
	})
	return c.Conn.Close()
}

func (c *clientConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// admit checks the client and the limit. A refusal means the reject answer
// (each protocol has its own) and closing the connection.
func (s *Server) admit(raw net.Conn, kind string, reject func(net.Conn, string)) (*clientConn, bool) {
	p := s.pol()
	addr := remoteAddr(raw)
	if !p.Clients.Allowed(addr) {
		s.metrics.conn(kind, resultClientDenied)
		s.log.Warn("client not from an allowed network", "proxy", kind, "client", addr.String())
		go func() { reject(raw, resultClientDenied); _ = raw.Close() }()
		return nil, false
	}
	if n := s.active.Add(1); n > int64(p.MaxConnections) || s.closing.Load() {
		s.active.Add(-1)
		s.metrics.conn(kind, resultLimit)
		s.log.Warn("concurrent connection limit exceeded", "proxy", kind, "client", addr.String(), "limit", p.MaxConnections)
		go func() { reject(raw, resultLimit); _ = raw.Close() }()
		return nil, false
	}
	c := &clientConn{Conn: raw, s: s}
	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	return c, true
}

func remoteAddr(c net.Conn) netip.Addr {
	if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return ta.AddrPort().Addr().Unmap()
	}
	ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

// Shutdown stops accepting connections, waits for the current ones until the
// ctx deadline and closes the rest forcibly.
func (s *Server) Shutdown(ctx context.Context) {
	s.closing.Store(true)
	s.mu.Lock()
	ls, srvs := s.listeners, s.httpSrvs
	s.mu.Unlock()
	for _, l := range ls {
		_ = l.Close()
	}
	// http.Server closes idle keep-alive connections.
	for _, h := range srvs {
		go func() { _ = h.Shutdown(ctx) }()
	}
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for s.active.Load() > 0 {
		select {
		case <-ctx.Done():
			s.mu.Lock()
			left := make([]*clientConn, 0, len(s.conns))
			for c := range s.conns {
				left = append(left, c)
			}
			s.mu.Unlock()
			s.log.Warn("shutdown deadline expired, closing connections forcibly", "connections", len(left))
			s.cancel()
			for _, c := range left {
				_ = c.Close()
			}
			s.waitHandlers()
			s.transport.CloseIdleConnections()
			return
		case <-t.C:
		}
	}
	s.waitHandlers()
	s.transport.CloseIdleConnections()
}

func (s *Server) track(l net.Listener) {
	s.mu.Lock()
	s.listeners = append(s.listeners, l)
	s.mu.Unlock()
}

// classify maps a connection error to an outcome.
func classify(err error) string {
	switch {
	case errors.Is(err, upstream.ErrForbidden):
		return resultForbidden
	case errors.Is(err, upstream.ErrBadDestination):
		return resultBadRequest
	case errors.Is(err, upstream.ErrNoUpstream):
		return resultNoUpstream
	case upstream.IsTimeout(err):
		return resultTimeout
	default:
		return resultUpstreamError
	}
}

// relay copies data both ways until the end or until idle for longer than
// idle. It returns the bytes from the client (up) and to the client (down).
func relay(client, dst net.Conn, idle time.Duration) (up, down int64) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	var wg sync.WaitGroup
	var once sync.Once
	closeBoth := func() {
		once.Do(func() { _ = client.Close(); _ = dst.Close() })
	}
	pipe := func(to, from net.Conn, n *int64) {
		defer wg.Done()
		bp := bufPool.Get().(*[]byte)
		defer bufPool.Put(bp)
		buf := *bp
		for {
			_ = from.SetReadDeadline(time.Now().Add(idle))
			k, err := from.Read(buf)
			if k > 0 {
				last.Store(time.Now().UnixNano())
				_ = to.SetWriteDeadline(time.Now().Add(idle))
				if _, werr := to.Write(buf[:k]); werr != nil {
					closeBoth()
					return
				}
				*n += int64(k)
			}
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() &&
					time.Since(time.Unix(0, last.Load())) < idle {
					continue // the other direction is alive
				}
				if errors.Is(err, io.EOF) {
					if cw, ok := to.(interface{ CloseWrite() error }); ok {
						_ = cw.CloseWrite()
						return
					}
				}
				closeBoth()
				return
			}
		}
	}
	wg.Add(2)
	go pipe(dst, client, &up)
	go pipe(client, dst, &down)
	wg.Wait()
	closeBoth()
	return up, down
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}
