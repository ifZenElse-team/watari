package proxy_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/proxy"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// testCert is a self-signed certificate for dst.test.
func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "dst.test"}, DNSNames: []string{"dst.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

// h2Client is an HTTP/2 client that reaches dst.test through the proxy.
func h2Client(t *testing.T, e *env, pool *x509.CertPool) *http.Client {
	t.Helper()
	tr := &http.Transport{
		Proxy:             http.ProxyURL(&url.URL{Scheme: "http", Host: e.http}),
		ForceAttemptHTTP2: true,
		TLSClientConfig:   &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS13},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: testwait.Budget(testwait.Default)}
}

// HTTP/2 frames (RFC 9113), as much as pingServer needs.
const (
	h2Preface   = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"
	h2Headers   = 1
	h2Settings  = 4
	h2Ping      = 6
	h2Ack       = 1 // SETTINGS, PING
	h2EndStream = 1
	h2EndHdrs   = 4
)

func h2Frame(w io.Writer, typ, flags byte, stream uint32, payload []byte) {
	h := make([]byte, 9, 9+len(payload))
	h[0], h[1], h[2] = byte(len(payload)>>16), byte(len(payload)>>8), byte(len(payload))
	h[3], h[4] = typ, flags
	binary.BigEndian.PutUint32(h[5:], stream)
	_, _ = w.Write(append(h, payload...))
}

// pingServer is an HTTP/2 server that, like a CDN, sends a PING with every
// response (in the same TLS record): the client acknowledges each response.
// It counts the PING acknowledgements.
func pingServer(t *testing.T, cert tls.Certificate) (port uint16, acks *atomic.Int64) {
	t.Helper()
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	acks = &atomic.Int64{}
	serve := func(c net.Conn) {
		defer func() { _ = c.Close() }()
		if _, err := io.ReadFull(c, make([]byte, len(h2Preface))); err != nil {
			return
		}
		bw := bufio.NewWriter(c)
		h2Frame(bw, h2Settings, 0, 0, nil)
		_ = bw.Flush()
		hdr := make([]byte, 9)
		for n := byte(0); ; n++ {
			if _, err := io.ReadFull(c, hdr); err != nil {
				return
			}
			payload := make([]byte, int(hdr[0])<<16|int(hdr[1])<<8|int(hdr[2]))
			if _, err := io.ReadFull(c, payload); err != nil {
				return
			}
			typ, flags, stream := hdr[3], hdr[4], binary.BigEndian.Uint32(hdr[5:])&(1<<31-1)
			switch {
			case typ == h2Settings && flags&h2Ack == 0:
				h2Frame(bw, h2Settings, h2Ack, 0, nil)
			case typ == h2Ping && flags&h2Ack != 0:
				acks.Add(1)
			case typ == h2Headers:
				// ":status: 204" is entry 9 of the HPACK static table.
				h2Frame(bw, h2Headers, h2EndStream|h2EndHdrs, stream, []byte{0x80 | 9})
				h2Frame(bw, h2Ping, 0, 0, []byte{n, 0, 0, 0, 0, 0, 0, 0})
			}
			_ = bw.Flush()
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return uint16(l.Addr().(*net.TCPAddr).Port), acks //nolint:gosec // a port
}

// drainWait is long enough for the drain to have closed a tunnel it takes
// for idle.
const drainWait = time.Second

func allowPort(port uint16) func(*proxy.Policy) {
	return func(p *proxy.Policy) { p.ConnectPorts = append(p.ConnectPorts, port) }
}

// shutdownAsync starts Shutdown with a deadline of a minute.
func shutdownAsync(e *env) (done chan struct{}, started time.Time) {
	done = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	go func() { defer cancel(); e.srv.Shutdown(ctx); close(done) }()
	return done, time.Now()
}

// #66: an HTTP/2 client that answers every response with a PING
// acknowledgement (curl, Go and others do so with a server that pings)
// never left its tunnel quiet after a response, and a replaced instance cut
// it at the shutdown deadline. Once the tunnel has shown those bytes as
// acknowledgements, it is closed early in the drain.
func TestShutdownClosesHTTP2TunnelThatAcknowledges(t *testing.T) {
	cert, pool := testCert(t)
	port, acks := pingServer(t, cert)
	e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
	c := h2Client(t, e, pool)
	u := "https://dst.test:" + strconv.Itoa(int(port)) + "/"
	for range 4 {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent || resp.ProtoMajor != 2 {
			t.Fatalf("%s %d", resp.Proto, resp.StatusCode)
		}
		time.Sleep(400 * time.Millisecond) // a client that asks every 0.4 s
	}
	if acks.Load() < 4 {
		t.Fatalf("the client acknowledged %d PINGs, want one per response", acks.Load())
	}
	done, start := shutdownAsync(e)
	select {
	case <-done:
	case <-time.After(testwait.Budget(5 * time.Second)):
		t.Fatal("the HTTP/2 tunnel idle after a response was not closed early")
	}
	t.Logf("drained in %v", time.Since(start))
}

// #66: a request in flight is not cut. After a request with a body the
// server's last bytes are its WINDOW_UPDATE frames, while the response is
// still to come; the direction rule took the tunnel for idle.
func TestShutdownKeepsHTTP2RequestInFlight(t *testing.T) {
	cert, pool := testCert(t)
	read := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		read <- struct{}{}
		time.Sleep(1500 * time.Millisecond) // thinking
		_, _ = io.WriteString(w, strconv.FormatInt(n, 10))
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
	e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
	c := h2Client(t, e, pool)
	u := "https://dst.test:" + strconv.Itoa(int(port)) + "/"
	body := bytes.Repeat([]byte("x"), 1<<20)
	type result struct {
		body string
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := c.Post(u, "application/octet-stream", bytes.NewReader(body))
		if err != nil {
			res <- result{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		res <- result{string(b), err}
	}()
	<-read
	time.Sleep(500 * time.Millisecond) // the tunnel is quiet, the response still to come
	done, _ := shutdownAsync(e)
	r := <-res
	if r.err != nil || r.body != strconv.Itoa(len(body)) {
		t.Fatalf("the request in flight: %q %v", r.body, r.err)
	}
	select {
	case <-done:
	case <-time.After(testwait.Budget(5 * time.Second)):
		t.Fatal("the HTTP/2 tunnel idle after the response was not closed early")
	}
}

// #66: HTTP/2 multiplexes requests on one connection. A response that came
// while another request waited looks like the end of the last request; a
// client that has sent a request while another one waited is taken for one
// that multiplexes, and its tunnel is left to the deadline.
func TestShutdownKeepsMultiplexedRequest(t *testing.T) {
	cert, pool := testCert(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(2 * time.Second)
		}
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
	e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
	c := h2Client(t, e, pool)
	u := "https://dst.test:" + strconv.Itoa(int(port))
	get := func(path string) (string, error) {
		resp, err := c.Get(u + path)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}
	if b, err := get("/fast"); err != nil || b != "/fast" {
		t.Fatal(b, err)
	}
	time.Sleep(400 * time.Millisecond)
	slow := make(chan error, 1)
	go func() {
		b, err := get("/slow")
		if err == nil && b != "/slow" {
			err = fmt.Errorf("body %q", b)
		}
		slow <- err
	}()
	time.Sleep(200 * time.Millisecond)
	if b, err := get("/fast"); err != nil || b != "/fast" { // the last response while /slow waits
		t.Fatal(b, err)
	}
	time.Sleep(400 * time.Millisecond)
	done, _ := shutdownAsync(e)
	if err := <-slow; err != nil {
		t.Fatalf("the request that waited: %v", err)
	}
	select {
	case <-done:
		t.Fatal("a tunnel that multiplexes requests was closed early")
	case <-time.After(drainWait):
	}
}

// #90, #94: a client whose next request is due when a response ends — a
// response slower than its interval (curl --rate 1/s and an answer of
// 1.1–1.9 s, measured in production), a long poll — has a request in flight
// all the time: its tunnel never waits quiet for a request, and the drain
// cut it at the deadline. While draining, the client's next request after a
// whole response is held; the server stays quiet, so the request is not
// passed on and the tunnel is closed. No request the destination answered
// is lost: every request the server handled got its answer to the client.
func TestShutdownClosesBackToBackClientAtNextRequest(t *testing.T) {
	for _, c := range []struct {
		name  string
		h2    bool
		delay time.Duration
		ping  time.Duration // the server pings a connection quiet this long (0: never)
	}{
		{"HTTP/2, answers slower than the client's interval", true, 400 * time.Millisecond, 0},
		{"HTTP/1.1, a long poll", false, time.Second, 0},
		{"HTTP/2, a long poll", true, time.Second, 0},
		// The server pings while it holds the poll, and when the client's
		// next poll, held, has not reached it (e2e: the PING came 13 ms into
		// the hold, the poll was passed on, the tunnel cut at the deadline).
		{"HTTP/2, a long poll, the server pings", true, time.Second, 150 * time.Millisecond},
	} {
		t.Run(c.name, func(t *testing.T) {
			cert, pool := testCert(t)
			var handled atomic.Int64
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				time.Sleep(c.delay)
				handled.Add(1)
				_, _ = io.WriteString(w, r.URL.RawQuery)
			}))
			srv.EnableHTTP2 = c.h2
			if c.ping > 0 {
				srv.Config.HTTP2 = &http.HTTP2Config{SendPingTimeout: c.ping, PingTimeout: 10 * time.Second}
			}
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
			srv.StartTLS()
			t.Cleanup(srv.Close)
			port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
			e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
			cl := h2Client(t, e, pool)
			if !c.h2 {
				tr := cl.Transport.(*http.Transport)
				tr.ForceAttemptHTTP2 = false
				tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
			}
			u := "https://dst.test:" + strconv.Itoa(int(port)) + "/?n="
			var answered atomic.Int64
			stop := make(chan struct{})
			loop := make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-stop:
				default:
					close(stop)
				}
				<-loop
			})
			go func() { // one request after another, on one pooled connection
				defer close(loop)
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					resp, err := cl.Get(u + strconv.Itoa(i))
					if err != nil {
						time.Sleep(10 * time.Millisecond) // the proxy is shut down: no new tunnel
						continue
					}
					b, err := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if err == nil && string(b) == "n="+strconv.Itoa(i) {
						answered.Add(1)
					}
				}
			}()
			testwait.For(t, "four answers", func() bool { return answered.Load() >= 4 })
			done, start := shutdownAsync(e)
			select {
			case <-done:
			case <-time.After(testwait.Budget(c.delay + 3*time.Second)):
				t.Fatal("the tunnel of a client that always has a request in flight was left to the deadline")
			}
			t.Logf("drained in %v", time.Since(start))
			close(stop)
			<-loop
			if h, a := handled.Load(), answered.Load(); h != a {
				t.Errorf("the server handled %d requests, the client got %d answers: a request was cut after it reached the server", h, a)
			}
		})
	}
}

// While draining, a request sent on an HTTP/2 connection while another
// response still streams is held only until the server's next bytes: it is
// passed on, and both requests get their answers.
func TestShutdownPassesRequestWhileAResponseStreams(t *testing.T) {
	cert, pool := testCert(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream" {
			time.Sleep(400 * time.Millisecond)
			_, _ = io.WriteString(w, r.URL.Path)
			return
		}
		time.Sleep(400 * time.Millisecond)
		for i := range 30 {
			_, _ = fmt.Fprintf(w, "%d\n", i)
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
	e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
	c := h2Client(t, e, pool)
	u := "https://dst.test:" + strconv.Itoa(int(port))
	get := func(path string) (string, error) {
		resp, err := c.Get(u + path)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}
	for i := range 4 { // answers on the tunnel, one after another
		if b, err := get("/a" + strconv.Itoa(i)); err != nil || b != "/a"+strconv.Itoa(i) {
			t.Fatal(b, err)
		}
	}
	resp, err := c.Get(u + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	done, _ := shutdownAsync(e)
	if b, err := get("/b"); err != nil || b != "/b" { // sent while /stream goes on
		t.Fatalf("the request sent while a response streamed: %q %v", b, err)
	}
	rest, err := io.ReadAll(br)
	if err != nil || !bytes.HasSuffix(rest, []byte("29\n")) {
		t.Fatalf("the streaming response: %q %v", rest, err)
	}
	select {
	case <-done:
	case <-time.After(testwait.Budget(5 * time.Second)):
		t.Fatal("the tunnel was not closed early after both responses")
	}
}

// eagerConn sends its client's request (CONNECT, or the SOCKS5 greeting and
// request) together with the first bytes written to it — the start of the
// TLS handshake — and skips the proxy's answer of reply bytes before the
// first read: a client that does not wait for the proxy's answer, so that
// the handshake reaches the proxy in the same read as the request.
type eagerConn struct {
	net.Conn
	req   []byte
	reply int // bytes of the proxy's answer to skip; -1: up to an empty line
	br    *bufio.Reader
}

func (c *eagerConn) Write(p []byte) (int, error) {
	if c.req != nil {
		b := append(c.req, p...)
		c.req = nil
		if _, err := c.Conn.Write(b); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *eagerConn) Read(p []byte) (int, error) {
	if c.br == nil {
		c.br = bufio.NewReader(c.Conn)
		if c.reply < 0 {
			for {
				line, err := c.br.ReadString('\n')
				if err != nil {
					return 0, err
				}
				if line == "\r\n" {
					break
				}
			}
		} else if _, err := io.ReadFull(c.br, make([]byte, c.reply)); err != nil {
			return 0, err
		}
	}
	return c.br.Read(p)
}

// #100: the start of the TLS handshake that came in the same read as the
// CONNECT or SOCKS5 request was passed on before the relay, unseen by the
// drain: it followed the records from the middle, gave up on them, and an
// HTTP/2 client that acknowledges every response was left to the deadline.
func TestShutdownClosesTunnelWhoseHandshakeCameWithTheRequest(t *testing.T) {
	for _, socks := range []bool{false, true} {
		name := "CONNECT"
		if socks {
			name = "SOCKS5"
		}
		t.Run(name, func(t *testing.T) {
			cert, pool := testCert(t)
			port, _ := pingServer(t, cert)
			e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
			dest := "dst.test:" + strconv.Itoa(int(port))
			tr := &http.Transport{
				ForceAttemptHTTP2: true,
				DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					ec := &eagerConn{reply: -1}
					addr := e.http
					if socks {
						addr = e.socks
						ec.reply = 2 + 10 // the method, then the request's reply
						ec.req = append([]byte{5, 1, 0, 5, 1, 0, 3, byte(len("dst.test"))}, "dst.test"...)
						ec.req = binary.BigEndian.AppendUint16(ec.req, port)
					} else {
						ec.req = []byte("CONNECT " + dest + " HTTP/1.1\r\nHost: " + dest + "\r\n\r\n")
					}
					c, err := d.DialContext(ctx, "tcp", addr)
					if err != nil {
						return nil, err
					}
					ec.Conn = c
					tc := tls.Client(ec, &tls.Config{
						ServerName: "dst.test", RootCAs: pool, NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13,
					})
					if err := tc.HandshakeContext(ctx); err != nil {
						_ = c.Close()
						return nil, err
					}
					return tc, nil
				},
			}
			t.Cleanup(tr.CloseIdleConnections)
			c := &http.Client{Transport: tr, Timeout: testwait.Budget(testwait.Default)}
			for range 4 {
				resp, err := c.Get("https://" + dest + "/")
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.ProtoMajor != 2 {
					t.Fatalf("%s %d", resp.Proto, resp.StatusCode)
				}
				time.Sleep(400 * time.Millisecond)
			}
			done, start := shutdownAsync(e)
			select {
			case <-done:
			case <-time.After(testwait.Budget(2 * time.Second)):
				t.Fatal("the tunnel whose handshake came with the request was not closed early")
			}
			t.Logf("drained in %v", time.Since(start))
		})
	}
}

// #117: what a client that polls back to back with POST over HTTP/1.1 sees
// when its instance stops (aiogram on aiohttp: every Bot API call, getUpdates
// too, is a POST, which neither aiohttp nor Go's net/http sends again).
//   - The poll in flight is not closed early: it gets its whole answer,
//     however long the server holds it within the shutdown deadline.
//   - The client sends its next poll at once, so the tunnel never waits
//     quiet between two polls; that next poll is held and the tunnel closed
//     without passing it on. It never reaches the server, and the client
//     gets an error before any response byte: one failed poll per tunnel,
//     whatever the poll's length and shutdown.timeout (the error of #117 with
//     a poll of 10 s and a timeout of 25 s). A client that retries it, or
//     uses GET, loses nothing (TestShutdownClosesBackToBackClientAtNextRequest).
//   - A poll held past the deadline is cut there: it reached the server,
//     and its answer is lost.
func TestShutdownLongPollPOST(t *testing.T) {
	const hold = 600 * time.Millisecond // above answerWait: a whole answer
	cert, pool := testCert(t)
	var handled atomic.Int64
	got := make(chan struct{}, 16)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		got <- struct{}{}
		d := hold
		if r.URL.Query().Get("long") != "" {
			d = 3 * time.Second
		}
		time.Sleep(d)
		handled.Add(1)
		_, _ = io.WriteString(w, r.URL.RawQuery)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port) //nolint:gosec // a port
	e := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
	cl := h2Client(t, e, pool)
	tr := cl.Transport.(*http.Transport)
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	u := "https://dst.test:" + strconv.Itoa(int(port)) + "/?"

	// Polls one after another on one connection until the first error.
	var answered atomic.Int64
	failed := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			q := "n=" + strconv.Itoa(i)
			resp, err := cl.Post(u+q, "application/json", bytes.NewReader([]byte(`{"timeout":10}`)))
			if err != nil {
				failed <- err
				return
			}
			b, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || string(b) != q {
				failed <- fmt.Errorf("answer %q: %w", b, err)
				return
			}
			answered.Add(1)
		}
	}()
	testwait.For(t, "four answers", func() bool { return answered.Load() >= 4 })
	for len(got) > 0 {
		<-got
	}
	<-got // a poll is in flight
	inFlight := answered.Load() + 1
	start := time.Now()
	done, _ := shutdownAsync(e)
	var err error
	select {
	case err = <-failed:
	case <-time.After(testwait.Budget(5 * time.Second)):
		t.Fatal("the client's next poll was neither passed on nor failed")
	}
	if answered.Load() < inFlight {
		t.Fatalf("the poll in flight was cut (answered %d, want %d): %v", answered.Load(), inFlight, err)
	}
	select {
	case <-done:
	case <-time.After(testwait.Budget(5 * time.Second)):
		t.Fatal("the tunnel was left to the shutdown deadline")
	}
	t.Logf("drained in %v; the next poll: %v", time.Since(start), err)
	if h, a := handled.Load(), answered.Load(); h != a {
		t.Fatalf("the server handled %d polls, the client got %d answers: the failed poll had reached the server", h, a)
	}

	// A poll held past the deadline is cut there.
	e2 := setup(t, opts{upstreams: []string{"a"}, policy: allowPort(port)})
	cl2 := h2Client(t, e2, pool)
	tr2 := cl2.Transport.(*http.Transport)
	tr2.ForceAttemptHTTP2 = false
	tr2.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	res := make(chan error, 1)
	go func() {
		resp, err := cl2.Post(u+"long=1", "application/json", bytes.NewReader([]byte(`{"timeout":10}`)))
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		res <- err
	}()
	<-got
	before := handled.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	cutAt := time.Now()
	e2.srv.Shutdown(ctx)
	if err := <-res; err == nil {
		t.Fatal("a poll held past the shutdown deadline got its answer")
	}
	if d := time.Since(cutAt); d > testwait.Budget(2*time.Second) {
		t.Fatalf("the poll was cut %v after the shutdown began, not at the deadline", d)
	}
	testwait.For(t, "the server answered the cut poll", func() bool { return handled.Load() > before })
}
