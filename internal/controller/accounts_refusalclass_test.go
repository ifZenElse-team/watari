package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/peerstest"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// The forms in which a client sees an agent closing the connection, each
// classified by its cause: before the handshake reached the agent it is the
// source filter, after it the client certificate. What never reached an
// agent stays unreachable.
func TestAgentRefusalClosedForms(t *testing.T) {
	get := func(err error) error { return &url.Error{Op: "Get", URL: "https://192.0.2.10:7443/v1/peers", Err: err} }
	h2 := errors.New("http2: client conn could not be established") // net/http's bundled HTTP/2: a sentinel without a cause
	for _, c := range []struct {
		name      string
		err       error
		handshook bool
		want      string
	}{
		{"EOF before TLS", get(io.EOF), false, refusalSource},
		{"unexpected EOF in the handshake", get(io.ErrUnexpectedEOF), false, refusalSource},
		{"reset on read", get(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}), false, refusalSource},
		{"broken pipe writing the ClientHello", get(&net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}), false, refusalSource},
		{"reset writing the ClientHello", get(&net.OpError{Op: "write", Net: "tcp", Err: syscall.ECONNRESET}), false, refusalSource},
		{"broken pipe, text only", get(errors.New("write tcp 10.42.3.17:55466->192.0.2.10:7443: write: broken pipe")), false, refusalSource},
		{"reset, text only", get(errors.New("read tcp 10.42.3.17:55466->192.0.2.10:7443: read: connection reset by peer")), false, refusalSource},
		{"closed connection", get(fmt.Errorf("write: %w", net.ErrClosed)), false, refusalSource},
		{"HTTP/2 not established, no handshake", get(h2), false, refusalSource},
		{"HTTP/2 not established after the handshake", get(h2), true, refusalKey},
		{"EOF after the handshake", get(io.EOF), true, refusalKey},
		{"broken pipe after the handshake", get(&net.OpError{Op: "write", Net: "tcp", Err: syscall.EPIPE}), true, refusalKey},
		{"certificate alert", get(&net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")}), true, refusalKey},
		{"connection refused", get(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}), false, ""},
		{"dial reset (Linux: the agent closed before connect returned)", get(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNRESET)}), false, refusalSource},
		{"dial refused, as a syscall error", get(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}), false, ""},
		{"dial timed out, as a syscall error", get(&net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ETIMEDOUT)}), false, ""},
		{"no route", get(&net.OpError{Op: "read", Net: "tcp", Err: syscall.EHOSTUNREACH}), false, ""},
		{"DNS", get(&net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host", Name: "vpn-1.example.com"}}), false, ""},
		{"timeout", get(context.DeadlineExceeded), true, ""},
		{"agent certificate rejected", get(errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")), false, ""},
	} {
		if got := agentRefusal(c.err, c.handshook); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// The Linux form of an agent that closes with a reset right after the
// accept: the reset arrives before the client's connect() has returned, and
// the dial itself fails with ECONNRESET. It is the agent closing (the source
// filter), not an agent that is not there; a refused connect, a timeout and
// no route stay unreachable. Deterministic on any system: the dialer returns
// the error Linux gives, through the real client and net/http.
func TestAgentRefusalResetInConnect(t *testing.T) {
	connect := func(errno error) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", errno)}
	}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"connect: reset", connect(syscall.ECONNRESET), refusalSource},
		{"connect: aborted", connect(syscall.ECONNABORTED), refusalSource},
		{"connect: reset, text only", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection reset by peer")}, refusalSource},
		{"connect: refused", connect(syscall.ECONNREFUSED), ""},
		{"connect: timed out", connect(syscall.ETIMEDOUT), ""},
		{"connect: no route", connect(syscall.EHOSTUNREACH), ""},
		{"connect: network unreachable", connect(syscall.ENETUNREACH), ""},
		{"dial: i/o timeout", &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			hc := &http.Client{Transport: &http.Transport{
				ForceAttemptHTTP2: true,
				DialContext:       func(context.Context, string, string) (net.Conn, error) { return nil, c.err },
			}}
			cl, err := client.NewWithHTTPClient("https://192.0.2.10:7443", hc)
			if err != nil {
				t.Fatal(err)
			}
			_, err = cl.List(t.Context(), client.WithoutLive())
			if err == nil {
				t.Fatal("a failed dial let the client in")
			}
			if got := agentRefusal(err, false); got != c.want {
				t.Errorf("%v: %q, want %q", err, got, c.want)
			}
		})
	}
}

// closingServer is a listener that closes every connection it accepts as an
// agent's source filter does, at the moment and in the way mode says. It
// serves the connections one at a time and counts them, so a test knows
// whether an attempt reached it and when it is done with it.
type closingServer struct {
	addr             string
	accepted, closed atomic.Int64
}

// idle reports that the server has closed every connection it accepted.
func (s *closingServer) idle() bool { return s.closed.Load() == s.accepted.Load() }

// closingAgent starts a closingServer (see there).
func closingAgent(t *testing.T, mode string) *closingServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &closingServer{addr: ln.Addr().String()}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			tc := c.(*net.TCPConn)
			switch mode {
			case "partial", "partial-rst":
				// The deadline only bounds a client that never writes.
				_ = tc.SetReadDeadline(testwait.Deadline(t, testwait.Default))
				buf := make([]byte, 20) // part of the ClientHello
				_, _ = io.ReadFull(tc, buf)
			}
			if mode == "rst" || mode == "partial-rst" {
				_ = tc.SetLinger(0) // close with RST
			}
			_ = tc.Close()
			s.closed.Add(1)
		}
	})
	return s
}

// countingTLS is a client TLS config that counts the handshakes that reached
// the agent's certificate (as agentTrust does for the controller).
func countingTLS(n *atomic.Int64, certs ...tls.Certificate) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: certs, // #nosec G402 -- the test counts, the agent is a fake
		VerifyConnection: func(tls.ConnectionState) error { n.Add(1); return nil }}
}

// A real socket closed by the agent at different moments (right after the
// accept, after part of the ClientHello, with a FIN or an RST): every
// attempt that reached the agent is the source filter, whatever the
// transport reports — on Linux an RST right after the accept often fails
// the dial itself ("connect: connection reset by peer"), and that is the
// refusal too. A key the agent does not accept over HTTP/2 (TLS 1.3: the
// client's side of the handshake ends before the agent judges the
// certificate) is always the key.
//
// One attempt at a time: the next one starts when the server has closed
// every connection it accepted. An attempt that never reached the server
// (it accepted nothing: a SYN the system dropped, a dial timed out on a
// loaded machine) is not the agent's doing and is retried, but only a few
// times in a row; the test is bounded in time and fails with what it saw.
func TestAgentRefusalFromRealSockets(t *testing.T) {
	const (
		attempts = 30
		misses   = 3 // attempts in a row that may not reach the server
	)
	call := func(t *testing.T, url string, tc *tls.Config) error {
		cl, err := client.New(url, tc)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithDeadline(t.Context(), testwait.Deadline(t, testwait.Default))
		defer cancel()
		_, err = cl.List(ctx, client.WithoutLive())
		if err == nil {
			t.Fatal("the agent let the client in")
		}
		return err
	}
	// run makes attempts until want has been seen `attempts` times; reached
	// tells whether the attempt that just ended reached the agent.
	run := func(t *testing.T, want string, attempt func() (handshook bool, err error), reached func(err error) bool) {
		forms := map[string]int{}
		end := testwait.Deadline(t, 4*testwait.Default)
		for done, missed := 0, 0; done < attempts; {
			if time.Now().After(end) {
				t.Fatalf("out of time after %d of %d attempts: %v", done, attempts, forms)
			}
			handshook, err := attempt()
			if !reached(err) {
				forms["not reached: "+errForm(err)]++
				if missed++; missed > misses {
					t.Fatalf("%d attempts in a row did not reach the agent, last %v: %v", missed, err, forms)
				}
				continue
			}
			missed = 0
			done++
			forms[errForm(err)]++
			if got := agentRefusal(err, handshook); got != want {
				t.Fatalf("%v (handshook %v): %q, want %q; seen %v", err, handshook, got, want, forms)
			}
		}
		t.Logf("forms seen: %v", forms)
	}
	for _, mode := range []string{"close", "partial", "rst", "partial-rst"} {
		t.Run(mode, func(t *testing.T) {
			srv := closingAgent(t, mode)
			url := "https://" + srv.addr
			var before int64
			run(t, refusalSource, func() (bool, error) {
				testwait.For(t, "the server to close what it accepted", srv.idle)
				before = srv.accepted.Load()
				var n atomic.Int64
				err := call(t, url, countingTLS(&n))
				return n.Load() > 0, err
			}, func(error) bool {
				// The client's error comes after the server's close, except a
				// dial that never reached it; wait for the server to finish.
				testwait.For(t, "the server to close what it accepted", srv.idle)
				return srv.accepted.Load() > before
			})
		})
	}
	t.Run("key over HTTP/2", func(t *testing.T) {
		agent := peerstest.New(t)
		agent.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
		pair, err := tls.LoadX509KeyPair(agent.CertFile, agent.KeyFile)
		if err != nil {
			t.Fatal(err)
		}
		run(t, refusalKey, func() (bool, error) {
			var n atomic.Int64
			err := call(t, agent.URL(), countingTLS(&n, pair))
			return n.Load() > 0, err
		}, func(err error) bool {
			// This agent does not count its connections: a dial error that
			// is not the agent closing (refused, timed out) never reached it.
			var op *net.OpError
			return !errors.As(err, &op) || op.Op != "dial" || resetInConnect(err)
		})
	})
	t.Run("stopped listener", func(t *testing.T) {
		var n atomic.Int64
		if got := agentRefusal(call(t, "https://"+deadAddr(t), countingTLS(&n)), false); got != "" {
			t.Fatalf("nothing listens: %q, want unreachable", got)
		}
	})
}

// errForm is the shape of an error without addresses and ports.
func errForm(err error) string {
	var op *net.OpError
	switch {
	case errors.As(err, &op):
		return op.Op + ": " + op.Err.Error()
	case errors.Is(err, io.EOF):
		return "EOF"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// The controller against agents that close at those moments, an attempt
// every 10 s: always awaiting the registration, the source refusal, never
// agent_unreachable; an agent nobody listens at is unreachable.
func TestRefusalNeverReadsAsUnreachable(t *testing.T) {
	for _, mode := range []string{"close", "partial", "rst", "partial-rst"} {
		t.Run(mode, func(t *testing.T) {
			srv := closingAgent(t, mode)
			tc, _ := newRefusalEnv(t, func(*peerstest.Agent) string { return "https://" + srv.addr }, false, false)
			for i := range 20 {
				// One attempt at a time: the server is done with the previous one.
				testwait.For(t, "the server to close what it accepted", srv.idle)
				rep := tc.round(t)
				ag := findUpstream(rep, "vpn-1").Agent
				if hasIssue(rep, IssueAgentUnreachable) != nil || hasIssue(rep, IssueAwaitingRegistration) == nil || ag.Refused != refusalSource {
					t.Fatalf("attempt %d (the server accepted %d connections): refused %q, issues %v", i+1, srv.accepted.Load(), ag.Refused, issuesView(rep))
				}
				tc.clk.Add(refusalRetry)
			}
		})
	}
	dead := "https://" + deadAddr(t)
	tc, _ := newRefusalEnv(t, func(*peerstest.Agent) string { return dead }, false, false)
	if rep := tc.round(t); hasIssue(rep, IssueAgentUnreachable) == nil || findUpstream(rep, "vpn-1").Agent.Refused != "" {
		t.Fatalf("a stopped agent: %v", issuesView(rep))
	}
}

// One attempt of another kind among refusals of one kind does not change
// the reason (with an attempt every 10 s it would flap and write events);
// two consecutive ones do; the agent letting the cluster in is reported at
// once.
func TestRefusalReasonIsSticky(t *testing.T) {
	tc, agent := newRefusalEnv(t, nil, false, false)
	agent.RefuseSource(true)
	head := func(rep Report) string {
		if len(rep.Issues) == 0 {
			return ""
		}
		return rep.Issues[0].Kind + "|" + findUpstream(rep, "vpn-1").Agent.Refused
	}
	next := func() Report { tc.clk.Add(refusalRetry); return tc.round(t) }
	want := IssueAwaitingRegistration + "|" + refusalSource
	if got := head(tc.round(t)); got != want {
		t.Fatalf("refused: %q", got)
	}
	reason := tc.Report().Reason
	for range 3 {
		// One odd attempt: the agent answers, but with a 503 (an attempt
		// that is not the refusal).
		agent.RefuseSource(false)
		agent.SetDown(true)
		rep := next()
		if got := head(rep); got != want || rep.Reason != reason || hasIssue(rep, IssueAgentUnreachable) != nil {
			t.Fatalf("one odd attempt: %q, reason %q, issues %v", got, rep.Reason, issuesView(rep))
		}
		agent.SetDown(false)
		agent.RefuseSource(true)
		agent.DropConnections()
		if got := head(next()); got != want {
			t.Fatalf("back to the refusal: %q", got)
		}
	}
	// Two consecutive attempts of the other kind: the reason changes.
	agent.RefuseSource(false)
	agent.SetDown(true)
	next()
	if rep := next(); hasIssue(rep, IssueAgentUnreachable) == nil || findUpstream(rep, "vpn-1").Agent.Refused != "" {
		t.Fatalf("two attempts unreachable: %v", issuesView(rep))
	}
	// Let in: at the next attempt (an unreachable agent is backed off), at once.
	agent.SetDown(false)
	if rep := tc.retry(t); !findUpstream(rep, "vpn-1").Agent.Reachable || hasIssue(rep, IssueAgentUnreachable) != nil {
		t.Fatalf("let in: %v", issuesView(rep))
	}
}
