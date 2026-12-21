package proxy

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/ifZenElse-team/watari/internal/upstream"
)

// Our own SOCKS5 implementation (RFC 1928) rather than a library: only the
// CONNECT command without authentication is needed, about 150 lines. Ready-made
// servers (armon/go-socks5 and its forks) resolve names locally by default,
// which is unacceptable here, pull in extra features (BIND, UDP ASSOCIATE) and
// have not been maintained for a long time. Ours is fully under our control:
// the name goes into the tunnel as is, port rules and reply codes are the same
// as in the HTTP proxy. SOCKS5 has no error texts for clients (only reply
// codes): errors below go to the log only.

const kindSOCKS = "socks5"

// SOCKS5 reply codes.
const (
	socksSucceeded          = 0x00
	socksGeneralFailure     = 0x01
	socksNotAllowed         = 0x02
	socksHostUnreachable    = 0x04
	socksConnRefused        = 0x05
	socksTTLExpired         = 0x06
	socksCmdNotSupported    = 0x07
	socksAddrTypeNotSupport = 0x08
)

// Backoff after an Accept error (variables for tests).
var (
	acceptBackoffMin = 5 * time.Millisecond
	acceptBackoffMax = time.Second
)

// ServeSOCKS5 accepts SOCKS5 connections on l until Shutdown.
//
// An Accept error other than a closed listener is considered temporary
// (EMFILE, ENFILE, ECONNABORTED etc.): a retry with a 5 ms … 1 s backoff, as
// in net/http. A listener closed not through Shutdown is a failure:
// ServeSOCKS5 returns an error and Failure() reports it (the instance is "not
// ready").
func (s *Server) ServeSOCKS5(l net.Listener) error {
	al := &admitListener{Listener: l, s: s, kind: kindSOCKS, reject: s.rejectSOCKS}
	s.track(al)
	var delay time.Duration
	for {
		c, err := al.Accept()
		if err != nil {
			if s.closing.Load() {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				s.listenerFailed(kindSOCKS, err)
				return err
			}
			delay = min(max(delay*2, acceptBackoffMin), acceptBackoffMax)
			s.log.Warn("SOCKS5: accept error, retrying", "error", err, "retry_in", delay.String())
			time.Sleep(delay)
			continue
		}
		delay = 0
		if !s.enter() {
			_ = c.Close()
			continue
		}
		go func() {
			defer s.wg.Done()
			s.handleSOCKS(c)
		}()
	}
}

// rejectSOCKS answers a connection refused over a connection limit with the
// "general failure" reply, so the client sees a refusal rather than a reset:
// SOCKS5 replies only after the client's greeting and request, so both are
// read first, briefly. A client outside the allowed networks gets no answer,
// and neither does anyone while too many refusals are being answered.
func (s *Server) rejectSOCKS(c net.Conn, result string) {
	if result != resultLimit && result != resultClientLimit {
		return
	}
	select {
	case s.politeRejects <- struct{}{}:
		defer func() { <-s.politeRejects }()
	default:
		return
	}
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := socksHandshake(bufio.NewReader(c), c); err == nil {
		_ = writeSocksReply(c, socksGeneralFailure)
	}
}

func (s *Server) handleSOCKS(c net.Conn) {
	defer func() { _ = c.Close() }()
	start := time.Now()
	client := c.RemoteAddr().String()
	_ = c.SetDeadline(time.Now().Add(s.headerTO))
	br := bufio.NewReader(c)

	host, port, err := socksHandshake(br, c)
	if err != nil {
		s.finish(kindSOCKS, "CONNECT", client, "", "", resultBadRequest, start, 0, 0, err)
		return
	}
	dest := net.JoinHostPort(host, strconv.Itoa(int(port)))
	if !slices.Contains(s.pol().ConnectPorts, port) {
		_ = writeSocksReply(c, socksNotAllowed)
		s.finish(kindSOCKS, "CONNECT", client, dest, "", resultPortDenied, start, 0, 0, nil)
		return
	}
	_ = c.SetDeadline(time.Time{})
	dialStart := time.Now()
	up, err := s.dialer.Dial(s.base, host, port)
	if err != nil {
		res := classify(err)
		_ = writeSocksReply(c, socksCode(res, err))
		s.finish(kindSOCKS, "CONNECT", client, dest, "", res, start, 0, 0, err)
		return
	}
	connectD := time.Since(dialStart)
	s.metrics.dial(kindSOCKS, connectD)
	_ = c.SetWriteDeadline(time.Now().Add(s.headerTO))
	if err := writeSocksReply(c, socksSucceeded); err != nil {
		_ = up.Close()
		s.finishWith(connAttrs(up, connectD), kindSOCKS, "CONNECT", client, dest, upstream.UpstreamOf(up), resultUpstreamError, start, 0, 0, err)
		return
	}
	// The client may have sent the start of TLS right behind its request.
	pre, _ := br.Peek(br.Buffered())
	upB, downB, ok := s.relay(c, up, pre)
	if !ok {
		return
	}
	s.finishWith(connAttrs(up, connectD), kindSOCKS, "CONNECT", client, dest, upstream.UpstreamOf(up), resultOK, start, upB, downB, nil)
}

var errSocksNoAcceptable = errors.New("the client offered no method without authentication")

// socksHandshake reads the greeting and the request and returns the
// destination. On a protocol error it answers the client itself.
func socksHandshake(br *bufio.Reader, w io.Writer) (string, uint16, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return "", 0, fmt.Errorf("greeting: %w", err)
	}
	if hdr[0] != 5 {
		return "", 0, fmt.Errorf("protocol version %d, 5 expected", hdr[0])
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return "", 0, fmt.Errorf("greeting: %w", err)
	}
	if !slices.Contains(methods, 0x00) {
		_, _ = w.Write([]byte{5, 0xFF})
		return "", 0, errSocksNoAcceptable
	}
	if _, err := w.Write([]byte{5, 0x00}); err != nil {
		return "", 0, err
	}

	var req [4]byte
	if _, err := io.ReadFull(br, req[:]); err != nil {
		return "", 0, fmt.Errorf("request: %w", err)
	}
	if req[0] != 5 {
		return "", 0, fmt.Errorf("request version %d", req[0])
	}
	var host string
	switch req[3] {
	case 0x01:
		var b [4]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return "", 0, err
		}
		host = netip.AddrFrom4(b).String()
	case 0x04:
		var b [16]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return "", 0, err
		}
		host = netip.AddrFrom16(b).Unmap().String()
	case 0x03:
		n, err := br.ReadByte()
		if err != nil {
			return "", 0, err
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return "", 0, err
		}
		host = string(b)
		if host == "" {
			_ = writeSocksReply(w, socksAddrTypeNotSupport)
			return "", 0, errors.New("empty destination name")
		}
		if err := checkHost(host); err != nil {
			_ = writeSocksReply(w, socksAddrTypeNotSupport)
			return "", 0, err
		}
	default:
		_ = writeSocksReply(w, socksAddrTypeNotSupport)
		return "", 0, fmt.Errorf("address type %d is not supported", req[3])
	}
	var pb [2]byte
	if _, err := io.ReadFull(br, pb[:]); err != nil {
		return "", 0, err
	}
	port := binary.BigEndian.Uint16(pb[:])
	if req[1] != 0x01 {
		_ = writeSocksReply(w, socksCmdNotSupported)
		return "", 0, fmt.Errorf("command %d is not supported (CONNECT only)", req[1])
	}
	if port == 0 {
		_ = writeSocksReply(w, socksNotAllowed)
		return "", 0, errors.New("port 0")
	}
	return host, port, nil
}

// writeSocksReply sends a reply with the address 0.0.0.0:0 (the client has no
// use for the address on the far side of the tunnel).
func writeSocksReply(w io.Writer, code byte) error {
	_, err := w.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}

func socksCode(result string, err error) byte {
	switch result {
	case resultForbidden:
		return socksNotAllowed
	case resultTimeout:
		return socksTTLExpired
	case resultNoUpstream:
		return socksGeneralFailure
	}
	switch {
	case upstream.IsNotFound(err):
		return socksHostUnreachable
	case upstream.IsRefused(err):
		return socksConnRefused
	}
	return socksGeneralFailure
}
