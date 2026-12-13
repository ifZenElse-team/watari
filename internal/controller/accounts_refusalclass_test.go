package controller

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/internal/peerstest"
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
		{"dial reset", get(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNRESET}), false, ""},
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

// closingAgent accepts connections and closes them as an agent's source
// filter does, at the moment and in the way mode says.
func closingAgent(t *testing.T, mode string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			tc := c.(*net.TCPConn)
			switch mode {
			case "partial", "partial-rst":
				_ = tc.SetReadDeadline(time.Now().Add(5 * time.Second))
				buf := make([]byte, 20) // part of the ClientHello
				_, _ = io.ReadFull(tc, buf)
			}
			if mode == "rst" || mode == "partial-rst" {
				_ = tc.SetLinger(0) // close with RST
			}
			_ = tc.Close()
		}
	})
	return ln.Addr().String()
}

// countingTLS is a client TLS config that counts the handshakes that reached
// the agent's certificate (as agentTrust does for the controller).
func countingTLS(n *atomic.Int64, certs ...tls.Certificate) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, Certificates: certs, // #nosec G402 -- the test counts, the agent is a fake
		VerifyConnection: func(tls.ConnectionState) error { n.Add(1); return nil }}
}

// A real socket closed by the agent at different moments (right after the
// accept, after part of the ClientHello, with a FIN or an RST): every
// attempt is the source filter, whatever the transport reports. A key the
// agent does not accept over HTTP/2 (TLS 1.3: the client's side of the
// handshake ends before the agent judges the certificate) is always the key.
func TestAgentRefusalFromRealSockets(t *testing.T) {
	const attempts = 30
	call := func(t *testing.T, url string, tc *tls.Config) error {
		cl, err := client.New(url, tc)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		_, err = cl.List(ctx, client.WithoutLive())
		if err == nil {
			t.Fatal("the agent let the client in")
		}
		return err
	}
	for _, mode := range []string{"close", "partial", "rst", "partial-rst"} {
		t.Run(mode, func(t *testing.T) {
			url := "https://" + closingAgent(t, mode)
			forms := map[string]int{}
			for done, tries := 0, 0; done < attempts; tries++ {
				if tries == 3*attempts {
					t.Fatalf("only %d of %d connections were made: %v", done, tries, forms)
				}
				var n atomic.Int64
				err := call(t, url, countingTLS(&n))
				var op *net.OpError
				if errors.As(err, &op) && op.Op == "dial" {
					// No connection was made (a loaded machine drops a SYN
					// after a burst of resets): nothing the agent closed,
					// and rightly unreachable.
					forms["dial (not counted)"]++
					continue
				}
				done++
				if got := agentRefusal(err, n.Load() > 0); got != refusalSource {
					t.Fatalf("%v (handshook %v): %q, want %q", err, n.Load() > 0, got, refusalSource)
				}
				forms[errForm(err)]++
			}
			t.Logf("forms seen: %v", forms)
		})
	}
	t.Run("key over HTTP/2", func(t *testing.T) {
		agent := peerstest.New(t)
		agent.SetClientMode(peerstest.ModePinned, peerstest.RandomPin(t))
		pair, err := tls.LoadX509KeyPair(agent.CertFile, agent.KeyFile)
		if err != nil {
			t.Fatal(err)
		}
		forms := map[string]int{}
		for range attempts {
			var n atomic.Int64
			err := call(t, agent.URL(), countingTLS(&n, pair))
			if got := agentRefusal(err, n.Load() > 0); got != refusalKey {
				t.Fatalf("%v (handshook %v): %q, want %q", err, n.Load() > 0, got, refusalKey)
			}
			forms[errForm(err)]++
		}
		t.Logf("forms seen: %v", forms)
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
			addr := closingAgent(t, mode)
			tc, _ := newRefusalEnv(t, func(*peerstest.Agent) string { return "https://" + addr }, false, false)
			for i := range 20 {
				rep := tc.round(t)
				ag := findUpstream(rep, "vpn-1").Agent
				if hasIssue(rep, IssueAgentUnreachable) != nil || hasIssue(rep, IssueAwaitingRegistration) == nil || ag.Refused != refusalSource {
					t.Fatalf("attempt %d: refused %q, issues %v", i+1, ag.Refused, issuesView(rep))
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
