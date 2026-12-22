package upstream

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ifZenElse-team/watari/internal/connstats"
)

// trackedConn is a client connection through a tunnel: it counts bytes,
// remembers when bytes last came in and is registered with the upstream (so
// that the tunnel's connections can be closed before the tunnel is closed or
// when it is unhealthy). It also gathers the facts of the connection
// statistics (connstats): the time to the first byte from the destination
// and how the connection ended. That is a few atomic operations per Read and
// Write and no allocation.
type trackedConn struct {
	net.Conn
	u      *Upstream
	t      Tunnel       // the tunnel it was established through
	lastIn atomic.Int64 // UnixNano of the last incoming bytes (initially the time it was established)
	once   sync.Once

	est      time.Time    // when it was established (the pool clock)
	firstOut atomic.Int64 // nanoseconds from est to the first bytes written, + 1; 0: none yet
	firstIn  atomic.Int64 // the time to the first byte read in nanoseconds, + 1; 0: none yet
	nIn      atomic.Int64 // payload bytes from the destination
	nOut     atomic.Int64 // payload bytes to the destination
	cause    atomic.Int32 // index in connstats.Causes + 1 of an error seen; 0: none
	idle     atomic.Bool  // the proxy closes it for proxy.idle_timeout
	aborted  atomic.Bool  // closed by the upstream itself (the tunnel closes, a stalled connection)
	ended    atomic.Int32 // the cause recorded at Close (index + 1); 0: a normal end
}

func newTrackedConn(c net.Conn, u *Upstream, t Tunnel, est time.Time) *trackedConn {
	tc := &trackedConn{Conn: c, u: u, t: t, est: est}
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
		if c.nIn.Add(int64(n)) == int64(n) {
			c.gotFirstByte()
		}
	}
	if err != nil {
		c.noteErr(err)
	}
	return n, err
}

// gotFirstByte records the time to the first byte from the destination:
// from the client's first bytes, or from the connection when the
// destination spoke first.
func (c *trackedConn) gotFirstByte() {
	d := c.u.pool.now().Sub(c.est)
	if out := c.firstOut.Load(); out > 0 {
		d -= time.Duration(out - 1)
	}
	d = max(d, 0)
	c.firstIn.Store(int64(d) + 1)
	c.u.cstats.FirstByte(d)
}

func (c *trackedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	c.u.bytesOut.Add(uint64(n)) //nolint:gosec // n >= 0
	if n > 0 && c.nOut.Add(int64(n)) == int64(n) {
		c.firstOut.Store(int64(max(c.u.pool.now().Sub(c.est), 0)) + 1)
	}
	if err != nil {
		c.noteErr(err)
	}
	return n, err
}

// noteErr remembers the first error that tells an abnormal end: a reset or a
// timeout of the TCP stack. The end of the stream, the proxy's own deadlines
// (the idle timeout is told by MarkIdle) and a connection closed here are
// not such errors.
func (c *trackedConn) noteErr(err error) {
	if cause := causeOf(err); cause != "" {
		c.cause.CompareAndSwap(0, int32(connstats.CauseIndex(cause))+1) //nolint:gosec // a small index
	}
}

// causeOf classifies an error of a connection to the destination; "": not an
// abnormal end by itself.
func causeOf(err error) string {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
		return ""
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNABORTED) {
		return connstats.CauseReset
	}
	if errors.Is(err, syscall.ETIMEDOUT) {
		return connstats.CauseTimeout
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "" // a deadline (gVisor reports its deadlines as "i/o timeout")
	}
	// gVisor's own errors are texts: "connection reset by peer",
	// "connection aborted", "broken pipe", "operation timed out".
	switch msg := err.Error(); {
	case strings.Contains(msg, "reset by peer"), strings.Contains(msg, "connection aborted"), strings.Contains(msg, "broken pipe"):
		return connstats.CauseReset
	case strings.Contains(msg, "timed out"):
		return connstats.CauseTimeout
	}
	return ""
}

// endCause is how the connection ended ("": normally, or nothing can be
// said). An error the stack reported comes first; then a connection that
// got nothing from the destination although the client sent data; then the
// proxy's idle timeout.
func (c *trackedConn) endCause() string {
	if c.aborted.Load() {
		return ""
	}
	if i := c.cause.Load(); i > 0 {
		return connstats.Causes[i-1]
	}
	if c.nIn.Load() == 0 && c.nOut.Load() > 0 {
		return connstats.CauseNoData
	}
	if c.idle.Load() {
		return connstats.CauseIdle
	}
	return ""
}

func (c *trackedConn) Close() error {
	c.once.Do(func() {
		c.u.active.Add(-1)
		c.u.connMu.Lock()
		delete(c.u.conns, c)
		c.u.connMu.Unlock()
		if cause := c.endCause(); cause != "" {
			c.ended.Store(int32(connstats.CauseIndex(cause)) + 1) //nolint:gosec // a small index
			c.u.cstats.Ended(cause)
		}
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

// Facts are what a connection from the pool tells about itself, for the
// proxy's log line.
type Facts struct {
	// FirstByte: the time to the first byte from the destination (from the
	// client's first bytes, or from the connection when the destination
	// spoke first); valid when HasFirstByte.
	FirstByte    time.Duration
	HasFirstByte bool
	// End: the abnormal end cause (connstats.Causes); "": a normal end.
	// Known after Close.
	End string
}

// FactsOf returns the facts of a connection from the pool (zero for any
// other connection).
func FactsOf(c net.Conn) Facts {
	tc, ok := c.(*trackedConn)
	if !ok {
		return Facts{}
	}
	var f Facts
	if v := tc.firstIn.Load(); v > 0 {
		f.FirstByte, f.HasFirstByte = time.Duration(v-1), true
	}
	if i := tc.ended.Load(); i > 0 {
		f.End = connstats.Causes[i-1]
	}
	return f
}

// MarkIdle tells a connection from the pool that the proxy closes it for its
// idle timeout; call it before Close (any other connection: nothing).
func MarkIdle(c net.Conn) {
	if tc, ok := c.(*trackedConn); ok {
		tc.idle.Store(true)
	}
}

// ObserveResponseHeader records the response-header time of a plain HTTP
// request sent over a connection from the pool (any other connection:
// nothing).
func ObserveResponseHeader(c net.Conn, d time.Duration) {
	if tc, ok := c.(*trackedConn); ok {
		tc.u.cstats.ResponseHeader(d)
	}
}

// closeConns closes the upstream's connections through tunnel t for which
// match returns true (nil: all of them). It returns how many were closed.
// Such connections are not counted as abnormal ends: the upstream closed
// them itself (and counts the stalled ones on its own).
func (u *Upstream) closeConns(t Tunnel, match func(*trackedConn) bool) int {
	u.connMu.Lock()
	var list []*trackedConn
	for c := range u.conns {
		if c.t == t && (match == nil || match(c)) {
			c.aborted.Store(true)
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
// traffic are the log attributes of the outage (traffic.attrs).
func (u *Upstream) closeStalled(t Tunnel, idle time.Duration, traffic []any) {
	cut := time.Now().Add(-idle).UnixNano()
	n := u.closeConns(t, func(c *trackedConn) bool { return c.lastIn.Load() < cut })
	if n > 0 {
		u.stalledClosed.Add(uint64(n)) //nolint:gosec // n > 0
		u.log.Warn("tunnel unhealthy: closed connections without incoming data",
			append([]any{"connections", n, "idle_over", idle.String()}, traffic...)...)
	}
}
