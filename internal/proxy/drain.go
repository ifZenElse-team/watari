package proxy

import (
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Draining of the CONNECT and SOCKS5 tunnels on shutdown (#58).
//
// A client keeps a tunnel open and sends request after request through it
// (an HTTP client's connection pool: one TLS session per tunnel). On
// shutdown the proxy waits for the open connections up to the deadline and
// then closes the rest — a request that is in flight at that moment fails
// (the client sees an EOF in the middle of TLS). The proxy cannot see the
// requests inside TLS, but it sees the direction of the bytes: a tunnel
// whose last bytes went to the client, quiet since for drainQuiet, has
// delivered a response and waits for the client's next request. Such a
// tunnel is closed at once while draining: an idle pooled connection that
// the server closed is dropped by the client before reuse, and its next
// request opens a new tunnel through another instance. A tunnel whose last
// bytes came from the client (a request waiting for its response — a long
// poll too), or that has carried nothing yet, is left to finish.
//
// A client that speaks HTTP/2 inside the tunnel (curl, browsers, most HTTP
// libraries over TLS) answers every response at once with a few bytes of its
// own — flow control (WINDOW_UPDATE), acknowledgements — so its last bytes
// are always the client's and the rule above never saw it idle: the e2e
// client of #58 (curl, a request a second) kept its tunnel until the
// deadline in every replaced instance and passed only when the cut fell
// between two requests. Bytes from the client within drainAck of the last
// bytes to it are taken for such an answer to the response, not for a new
// request: a client's next request comes later than that (a request a
// second, a pool of idle connections), and a client that sends its next
// request within drainAck of a response and then waits longer than
// drainQuiet would have been cut at the deadline as well.

// drainQuiet is how long a tunnel must have been quiet after bytes to the
// client to be taken for idle between requests: longer than the usual
// pauses within one response, and well below the gap between the requests
// of a client that asks once a second (the case of #58: its tunnel was
// never quiet for long, and was cut at the deadline). A response that
// pauses for longer while the instance stops is cut earlier than at the
// deadline — it would most likely be cut there anyway.
const drainQuiet = 300 * time.Millisecond

// drainAck is how soon after the last bytes to the client its own bytes are
// taken for an answer to that response (HTTP/2 flow control and
// acknowledgements: within a round trip and the client's reaction, about a
// millisecond in a cluster) rather than for its next request.
const drainAck = 50 * time.Millisecond

// tunnel is the direction and time of the last bytes of one relay.
type tunnel struct {
	lastUp, lastDown atomic.Int64 // unix nanoseconds; 0 — none yet
	close            func()
}

// idleAfterResponse reports whether the tunnel has carried a response to the
// client, nothing from it since but its answer to that response (within
// drainAck), and has been quiet for at least quiet.
func (t *tunnel) idleAfterResponse(now time.Time, quiet time.Duration) bool {
	down, up := t.lastDown.Load(), t.lastUp.Load()
	if down == 0 || up-down > int64(drainAck) {
		return false
	}
	return now.Sub(time.Unix(0, max(up, down))) >= quiet
}

// tunnels is the set of open relays of a server.
type tunnels struct {
	mu  sync.Mutex
	set map[*tunnel]struct{}
}

func (ts *tunnels) add(t *tunnel) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.set == nil {
		ts.set = map[*tunnel]struct{}{}
	}
	ts.set[t] = struct{}{}
}

func (ts *tunnels) remove(t *tunnel) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	delete(ts.set, t)
}

// closeIdle closes the tunnels idle after a response; it returns how many.
func (ts *tunnels) closeIdle(now time.Time, quiet time.Duration) int {
	ts.mu.Lock()
	var idle []*tunnel
	for t := range ts.set {
		if t.idleAfterResponse(now, quiet) {
			idle = append(idle, t)
		}
	}
	ts.mu.Unlock()
	for _, t := range idle {
		t.close()
	}
	return len(idle)
}

// relay is the package relay tracked for draining.
func (s *Server) relay(client, dst net.Conn) (up, down int64) {
	t := &tunnel{close: func() { _ = client.Close(); _ = dst.Close() }}
	s.tunnels.add(t)
	defer s.tunnels.remove(t)
	return relayTracked(client, dst, s.pol().IdleTimeout, t)
}
