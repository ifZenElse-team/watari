package upstream

import (
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// trackedConn is a client connection through a tunnel: it counts bytes,
// remembers when bytes last came in and is registered with the upstream (so
// that the tunnel's connections can be closed before the tunnel is closed or
// when it is unhealthy).
type trackedConn struct {
	net.Conn
	u      *Upstream
	t      Tunnel       // the tunnel it was established through
	lastIn atomic.Int64 // UnixNano of the last incoming bytes (initially the time it was established)
	once   sync.Once
}

func newTrackedConn(c net.Conn, u *Upstream, t Tunnel) *trackedConn {
	tc := &trackedConn{Conn: c, u: u, t: t}
	tc.lastIn.Store(time.Now().UnixNano())
	u.connMu.Lock()
	if u.conns == nil {
		u.conns = map[*trackedConn]struct{}{}
	}
	u.conns[tc] = struct{}{}
	u.connMu.Unlock()
	return tc
}

func (c *trackedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.lastIn.Store(time.Now().UnixNano())
		c.u.bytesIn.Add(uint64(n)) //nolint:gosec // n > 0
	}
	return n, err
}

func (c *trackedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.u.bytesOut.Add(uint64(n)) //nolint:gosec // n >= 0
	return n, err
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.u.active.Add(-1)
		c.u.connMu.Lock()
		delete(c.u.conns, c)
		c.u.connMu.Unlock()
	})
	return c.Conn.Close()
}

// CloseWrite half-closes the connection if the underlying one supports it.
func (c *trackedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Upstream is the upstream the connection goes through.
func (c *trackedConn) Upstream() string { return c.u.name }

// UpstreamOf returns the upstream name of a connection obtained from the pool.
func UpstreamOf(c net.Conn) string {
	if t, ok := c.(interface{ Upstream() string }); ok {
		return t.Upstream()
	}
	return ""
}

// closeConns closes the upstream's connections through tunnel t for which
// match returns true (nil: all of them). It returns how many were closed.
func (u *Upstream) closeConns(t Tunnel, match func(*trackedConn) bool) int {
	u.connMu.Lock()
	var list []*trackedConn
	for c := range u.conns {
		if c.t == t && (match == nil || match(c)) {
			list = append(list, c)
		}
	}
	u.connMu.Unlock()
	for _, c := range list {
		_ = c.Close()
	}
	return len(list)
}

// Quiet period before closing a tunnel (variables for tests).
var (
	drainQuiet = 200 * time.Millisecond // the outgoing counter does not grow for this long…
	drainMax   = 2 * time.Second        // …but we wait no longer than this
)

// drainAndClose closes the client connections through the tunnel, waits until
// their FIN/RST are gone (the device's outgoing counter stays still for
// drainQuiet, at most drainMax) and only then closes the tunnel: this way the
// close does not hit a stream of outgoing packets, and the server sees the
// connections closed properly.
func (u *Upstream) drainAndClose(t Tunnel) {
	if n := u.closeConns(t, nil); n > 0 {
		u.log.Info("connections through the tunnel closed before closing it", "connections", n)
		waitQuiet(t)
	}
	_ = t.Close()
}

func waitQuiet(t Tunnel) {
	deadline := time.Now().Add(drainMax)
	last := t.Stats().TxBytes
	quietSince := time.Now()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for now := range tick.C {
		if now.After(deadline) {
			return
		}
		if tx := t.Stats().TxBytes; tx != last {
			last, quietSince = tx, now
			continue
		}
		if now.Sub(quietSince) >= drainQuiet {
			return
		}
	}
}

// closeStalled closes the connections of an unhealthy tunnel that received no
// bytes for longer than idle. Live ones (data flowing) are left alone.
func (u *Upstream) closeStalled(t Tunnel, idle time.Duration) {
	cut := time.Now().Add(-idle).UnixNano()
	n := u.closeConns(t, func(c *trackedConn) bool { return c.lastIn.Load() < cut })
	if n > 0 {
		u.stalledClosed.Add(uint64(n)) //nolint:gosec // n > 0
		u.log.Warn("tunnel unhealthy: closed connections without incoming data", "connections", n, "idle_over", idle.String())
	}
}
