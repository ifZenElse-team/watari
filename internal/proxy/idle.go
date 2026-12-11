package proxy

import (
	"net"
	"net/http"
	"time"
)

// Idle keep-alive connections of the HTTP proxy.
//
// http.Server has its own IdleTimeout, but it is a field the server reads
// while serving: it cannot follow a configuration reload. So the server gets
// none, and the proxy closes a connection that stays idle (between requests)
// for longer than the current proxy.idle_timeout itself: the timer starts
// when the server reports the connection idle and stops when a request
// arrives, the connection is taken over (CONNECT) or it closes. The timeout
// in force is the one of the moment the connection became idle.

// idleTimer is what the idle tracking needs of a timer (a *time.Timer).
type idleTimer interface{ Stop() bool }

func realAfterFunc(d time.Duration, f func()) idleTimer { return time.AfterFunc(d, f) }

// idleConn is the part of an accepted connection the idle tracking needs.
type idleConn interface {
	startIdle(d time.Duration)
	stopIdle()
}

// trackIdle is the http.Server.ConnState hook.
func (s *Server) trackIdle(c net.Conn, state http.ConnState) {
	ic, ok := c.(idleConn)
	if !ok {
		return
	}
	if state == http.StateIdle {
		ic.startIdle(s.pol().IdleTimeout)
		return
	}
	ic.stopIdle()
}

// startIdle closes the connection after d unless stopIdle comes first.
func (c *clientConn) startIdle(d time.Duration) {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
	if d <= 0 {
		return
	}
	var t idleTimer
	t = c.s.afterFunc(d, func() {
		c.idleMu.Lock()
		current := c.idleTimer == t
		c.idleMu.Unlock()
		if current {
			// Closing the socket ends the server's wait for the next request;
			// the server then closes the accounted connection.
			_ = c.Conn.Close()
		}
	})
	c.idleTimer = t
}

func (c *clientConn) stopIdle() {
	c.idleMu.Lock()
	defer c.idleMu.Unlock()
	if c.idleTimer != nil {
		c.idleTimer.Stop()
		c.idleTimer = nil
	}
}
