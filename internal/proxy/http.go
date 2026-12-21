package proxy

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/upstream"
)

const kindHTTP = "http"

// ServeHTTP accepts HTTP proxy connections on l until Shutdown.
func (s *Server) ServeHTTP(l net.Listener) error {
	hs := &http.Server{
		Handler:           http.HandlerFunc(s.handleHTTP),
		ReadHeaderTimeout: s.headerTO,
		// No IdleTimeout: http.Server reads it once, and the idle timeout
		// must follow a configuration reload. Idle keep-alive connections
		// are closed by trackIdle with the current proxy.idle_timeout.
		ConnState: s.trackIdle,
		ErrorLog:  nil,
	}
	s.mu.Lock()
	s.httpSrvs = append(s.httpSrvs, hs)
	s.mu.Unlock()
	al := &admitListener{Listener: l, s: s, kind: kindHTTP, reject: s.rejectHTTP}
	s.track(al)
	// http.Server itself retries Accept after temporary errors (EMFILE etc.)
	// with a backoff of up to 1 s; if it returned an error, the listener is
	// dead.
	err := hs.Serve(al)
	if errors.Is(err, http.ErrServerClosed) || s.closing.Load() {
		return nil
	}
	s.listenerFailed(kindHTTP, err)
	return err
}

// admitListener filters out clients from networks that are not allowed and
// over the limit before the connection reaches http.Server or SOCKS5.
type admitListener struct {
	net.Listener
	s      *Server
	kind   string
	reject func(net.Conn, string)
}

func (l *admitListener) Accept() (net.Conn, error) {
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				l.s.metrics.acceptErr(l.kind)
			}
			return nil, err
		}
		if c, ok := l.s.admit(raw, l.kind, l.reject); ok {
			l.s.metrics.active.WithLabelValues(l.kind).Inc()
			return &countedConn{clientConn: c, dec: func() { l.s.metrics.active.WithLabelValues(l.kind).Dec() }}, nil
		}
	}
}

type countedConn struct {
	*clientConn
	once atomic.Bool
	dec  func()
}

func (c *countedConn) Close() error {
	if c.once.CompareAndSwap(false, true) {
		c.dec()
	}
	return c.clientConn.Close()
}

// rejectHTTP answers a connection refused before any request was read. The
// per-client limit says what happened, in the instance language (there is no
// request to take a language from).
func (s *Server) rejectHTTP(c net.Conn, result string) {
	status, text := http.StatusForbidden, ""
	switch result {
	case resultLimit:
		status = http.StatusServiceUnavailable
	case resultClientLimit:
		status = http.StatusServiceUnavailable
		l := s.pol().Lang
		if l == "" {
			l = i18n.Default
		}
		text = i18n.T(l, "proxy.http.client_limit")
	}
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	writeStatus(c, status, text)
}

// writeStatus writes a minimal response; text "" means the status text.
func writeStatus(c net.Conn, status int, text string) {
	if text == "" {
		text = http.StatusText(status)
	}
	_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s\n",
		status, http.StatusText(status), len(text)+1, text)
}

// lang is the language of an error response: ?lang=, Accept-Language, then the
// instance language.
func (s *Server) lang(r *http.Request) i18n.Lang {
	def := s.pol().Lang
	if def == "" {
		def = i18n.Default
	}
	return i18n.FromRequest(r, def)
}

// httpError answers with a text error in the request language.
func (s *Server) httpError(w http.ResponseWriter, r *http.Request, status int, msg i18n.Message) {
	l := s.lang(r)
	i18n.SetHeaders(w, l, false)
	http.Error(w, msg.In(l), status)
}

func statusFor(result string) int {
	switch result {
	case resultForbidden, resultPortDenied, resultClientDenied:
		return http.StatusForbidden
	case resultNoUpstream, resultLimit, resultClientLimit:
		return http.StatusServiceUnavailable
	case resultTimeout:
		return http.StatusGatewayTimeout
	case resultBadRequest:
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	// The whole handler, from connecting to the destination to the end of the
	// relay or the response, is accounted in s.wg: a forced shutdown waits for
	// requests still dialing through a tunnel, for plain HTTP requests and for
	// upgrades.
	if !s.enter() {
		s.httpError(w, r, http.StatusServiceUnavailable, i18n.M("proxy.http.shutting_down"))
		return
	}
	defer s.wg.Done()
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}
	s.handleForward(w, r)
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	client := r.RemoteAddr
	host, port, err := splitHostPort(r.Host, 0)
	if err != nil || port == 0 {
		s.finish(kindHTTP, "CONNECT", client, r.Host, "", resultBadRequest, start, 0, 0, err)
		s.httpError(w, r, http.StatusBadRequest, i18n.M("proxy.http.connect_need_hostport"))
		return
	}
	dest := net.JoinHostPort(host, strconv.Itoa(int(port)))
	if !slices.Contains(s.pol().ConnectPorts, port) {
		s.finish(kindHTTP, "CONNECT", client, dest, "", resultPortDenied, start, 0, 0, nil)
		s.httpError(w, r, http.StatusForbidden, i18n.M("proxy.http.connect_port_denied"))
		return
	}
	dialStart := time.Now()
	up, err := s.dialer.Dial(r.Context(), host, port)
	if err != nil {
		res := classify(err)
		s.finish(kindHTTP, "CONNECT", client, dest, "", res, start, 0, 0, err)
		s.httpError(w, r, statusFor(res), errorText(res))
		return
	}
	connectD := time.Since(dialStart)
	s.metrics.dial(kindHTTP, connectD)
	// The connection through the tunnel is made; if the client's connection
	// cannot be taken over or answered, the request still gets its finish
	// line (#121), as a failed connection.
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = up.Close()
		s.finishWith(connAttrs(up, connectD), kindHTTP, "CONNECT", client, dest, upstream.UpstreamOf(up), resultUpstreamError, start, 0, 0, errNoHijack)
		s.httpError(w, r, http.StatusInternalServerError, i18n.M("proxy.http.cannot_hijack"))
		return
	}
	c, brw, err := hj.Hijack()
	if err != nil {
		_ = up.Close()
		s.finishWith(connAttrs(up, connectD), kindHTTP, "CONNECT", client, dest, upstream.UpstreamOf(up), resultUpstreamError, start, 0, 0, err)
		return
	}
	_ = c.SetDeadline(time.Time{})
	if _, err := c.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		_ = up.Close()
		_ = c.Close()
		s.finishWith(connAttrs(up, connectD), kindHTTP, "CONNECT", client, dest, upstream.UpstreamOf(up), resultUpstreamError, start, 0, 0, err)
		return
	}
	// The client may have sent the start of TLS right after the headers: it is already buffered.
	pre, _ := brw.Peek(brw.Reader.Buffered())
	upB, downB, ok := s.relay(c, up, pre)
	if !ok {
		return
	}
	s.finishWith(connAttrs(up, connectD), kindHTTP, "CONNECT", client, dest, upstream.UpstreamOf(up), resultOK, start, upB, downB, nil)
}

// errNoHijack: the client's connection cannot be taken over for a CONNECT
// tunnel (an HTTP/2 connection).
var errNoHijack = errors.New("the client connection does not support Hijack")

// errorText is the client-facing text of a failed connection outcome.
func errorText(result string) i18n.Message {
	switch result {
	case resultForbidden:
		return i18n.M("proxy.http.forbidden")
	case resultNoUpstream:
		return i18n.M("proxy.http.no_upstream")
	case resultTimeout:
		return i18n.M("proxy.http.timeout")
	default:
		return i18n.M("proxy.http.upstream_error")
	}
}

// handleForward serves a plain request with an absolute URI (http://host/path).
func (s *Server) handleForward(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if !r.URL.IsAbs() || r.URL.Scheme != "http" || r.URL.Host == "" {
		s.finish(kindHTTP, r.Method, r.RemoteAddr, r.Host, "", resultBadRequest, start, 0, 0, nil)
		s.httpError(w, r, http.StatusBadRequest, i18n.M("proxy.http.not_proxy_request"))
		return
	}
	// Only host:port goes to the log: the path and parameters may contain tokens.
	host, port, err := splitHostPort(r.URL.Host, 80)
	if err != nil {
		s.finish(kindHTTP, r.Method, r.RemoteAddr, r.URL.Host, "", resultBadRequest, start, 0, 0, err)
		s.httpError(w, r, http.StatusBadRequest, i18n.M("proxy.http.bad_address"))
		return
	}
	dest := net.JoinHostPort(host, strconv.Itoa(int(port)))
	var upName atomic.Value
	upName.Store("")
	var dialErr atomic.Value
	var hdr headerTimer
	trace := &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) {
			upName.Store(upstream.UpstreamOf(i.Conn))
			hdr.gotConn(i.Conn)
		},
		WroteRequest:         func(httptrace.WroteRequestInfo) { hdr.wrote() },
		GotFirstResponseByte: hdr.firstByte,
	}
	ctx := httptrace.WithClientTrace(r.Context(), trace)
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = pr.In.URL
			pr.Out.Host = pr.In.Host
		},
		Transport:     s.transport.Load(),
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			res := classify(err)
			dialErr.Store(err)
			s.httpError(w, r, statusFor(res), errorText(res))
		},
		ErrorLog: nil,
	}
	sw := &statusWriter{ResponseWriter: w}
	rp.ServeHTTP(sw, r.WithContext(ctx))
	res := resultOK
	var ferr error
	if e, ok := dialErr.Load().(error); ok {
		res, ferr = classify(e), e
	}
	var extra []slog.Attr
	if d, ok := hdr.result(); ok {
		extra = []slog.Attr{slog.Int64("response_header_ms", d.Milliseconds())}
	}
	s.finishWith(extra, kindHTTP, r.Method, r.RemoteAddr, dest, upName.Load().(string), res, start, max(r.ContentLength, 0), sw.n, ferr)
}

// headerTimer times the response headers of a plain HTTP request: from the
// request written to the first byte of the response, and records the time
// in the statistics of the upstream the request went through.
type headerTimer struct {
	mu    sync.Mutex
	conn  net.Conn
	sent  time.Time
	d     time.Duration
	known bool
}

func (h *headerTimer) gotConn(c net.Conn) {
	h.mu.Lock()
	h.conn = c
	h.mu.Unlock()
}

func (h *headerTimer) wrote() {
	h.mu.Lock()
	h.sent = time.Now()
	h.mu.Unlock()
}

func (h *headerTimer) firstByte() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sent.IsZero() || h.conn == nil {
		return
	}
	h.d, h.known = time.Since(h.sent), true
	upstream.ObserveResponseHeader(h.conn, h.d)
}

func (h *headerTimer) result() (time.Duration, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.d, h.known
}

type statusWriter struct {
	http.ResponseWriter
	n int64
}

func (w *statusWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.n += int64(n)
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// checkHost rejects an IPv6 address with a zone (fe80::1%eth0): a zone only
// makes sense on this machine, it cannot go through a tunnel, and comparing an
// address with a zone against forbidden networks is unreliable. Names never
// contain "%". The error goes to the log only.
func checkHost(host string) error {
	if strings.Contains(host, "%") {
		return fmt.Errorf("%w: %q: an IPv6 address with a zone is not accepted", upstream.ErrBadDestination, host)
	}
	return nil
}

// splitHostPort parses host[:port]; defPort is used when no port is given (0: the port is required).
// Errors go to the log only.
func splitHostPort(hp string, defPort uint16) (string, uint16, error) {
	host, ps, err := net.SplitHostPort(hp)
	if err != nil {
		if defPort == 0 || strings.Contains(strings.Trim(hp, "[]"), ":") && !strings.HasPrefix(hp, "[") {
			return "", 0, fmt.Errorf("address %q: %w", hp, err)
		}
		host = strings.Trim(hp, "[]")
		if err := checkHost(host); err != nil {
			return "", 0, err
		}
		return host, defPort, nil
	}
	if host == "" {
		return "", 0, fmt.Errorf("address %q: empty name", hp)
	}
	if err := checkHost(host); err != nil {
		return "", 0, err
	}
	p, err := strconv.ParseUint(ps, 10, 16)
	if err != nil || p == 0 {
		return "", 0, fmt.Errorf("address %q: invalid port", hp)
	}
	return host, uint16(p), nil
}
