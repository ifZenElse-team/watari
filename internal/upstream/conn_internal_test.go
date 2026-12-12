package upstream

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/connstats"
)

// scriptConn is a destination connection whose reads and writes return what
// the test says.
type scriptConn struct {
	net.Conn
	readErr  error
	read     []byte
	writeErr error
}

func (c *scriptConn) Read(b []byte) (int, error) {
	if len(c.read) > 0 {
		n := copy(b, c.read)
		c.read = c.read[n:]
		return n, nil
	}
	return 0, c.readErr
}

func (c *scriptConn) Write(b []byte) (int, error) {
	if c.writeErr != nil {
		return 0, c.writeErr
	}
	return len(b), nil
}

func (c *scriptConn) Close() error { return nil }

// fakeClock is a clock the test moves.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) add(d time.Duration) {
	f.mu.Lock()
	f.t = f.t.Add(d)
	f.mu.Unlock()
}

func testUpstream(clk *fakeClock) *Upstream {
	p := &Pool{}
	p.SetClock(clk.now)
	return &Upstream{pool: p, name: "a"}
}

// The time to the first byte runs from the client's first bytes, or from the
// connection when the destination speaks first.
func TestConnFirstByte(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	u := testUpstream(clk)

	c := newTrackedConn(&scriptConn{read: []byte("answer"), readErr: io.EOF}, u, nil, clk.now())
	clk.add(time.Second) // the client is quiet for a second (a pre-opened connection)
	_, _ = c.Write([]byte("request"))
	clk.add(3 * time.Second)
	_, _ = c.Read(make([]byte, 64))
	clk.add(time.Second)
	_, _ = c.Read(make([]byte, 64)) // a second read is not a first byte
	if f := FactsOf(c); !f.HasFirstByte || f.FirstByte != 3*time.Second {
		t.Fatalf("facts: %+v", f)
	}
	_ = c.Close()

	c = newTrackedConn(&scriptConn{read: []byte("220 hello"), readErr: io.EOF}, u, nil, clk.now())
	clk.add(500 * time.Millisecond) // the destination speaks first
	_, _ = c.Read(make([]byte, 64))
	if f := FactsOf(c); f.FirstByte != 500*time.Millisecond {
		t.Fatalf("server first: %+v", f)
	}
	_ = c.Close()

	s := u.cstats.Stats()
	// 0.5 s is on the bound of (0.25, 0.5]; 3 s is in (2, 4].
	if s.FirstByte.Count != 2 || s.FirstByte.Counts[2] != 1 || s.FirstByte.Counts[5] != 1 {
		t.Errorf("first byte histogram: %+v", s.FirstByte)
	}
	for _, cause := range connstats.Causes {
		if s.Abnormal[cause] != 0 {
			t.Errorf("normal ends counted: %v", s.Abnormal)
		}
	}
}

func TestConnEndCause(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	cases := []struct {
		name      string
		conn      *scriptConn
		write     bool
		idle      bool
		aborted   bool
		wantCause string
	}{
		{"eof before any byte after a request", &scriptConn{readErr: io.EOF}, true, false, false, connstats.CauseNoData},
		{"eof without a request", &scriptConn{readErr: io.EOF}, false, false, false, ""},
		{"eof after data", &scriptConn{read: []byte("x"), readErr: io.EOF}, true, false, false, ""},
		{"reset", &scriptConn{read: []byte("x"), readErr: fmt.Errorf("read: %w", syscall.ECONNRESET)}, true, false, false, connstats.CauseReset},
		{"reset in gVisor words", &scriptConn{readErr: errors.New("connection reset by peer")}, true, false, false, connstats.CauseReset},
		{"broken pipe on write", &scriptConn{readErr: io.EOF, writeErr: syscall.EPIPE}, true, false, false, connstats.CauseReset},
		{"stack timeout", &scriptConn{read: []byte("x"), readErr: errors.New("operation timed out")}, true, false, false, connstats.CauseTimeout},
		{"own deadline is not a timeout", &scriptConn{read: []byte("x"), readErr: os.ErrDeadlineExceeded}, true, true, false, connstats.CauseIdle},
		{"idle without an answer is no_data", &scriptConn{readErr: os.ErrDeadlineExceeded}, true, true, false, connstats.CauseNoData},
		{"closed by the upstream itself", &scriptConn{readErr: io.EOF}, true, false, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := testUpstream(clk)
			c := newTrackedConn(tc.conn, u, nil, clk.now())
			if tc.write {
				_, _ = c.Write([]byte("request"))
			}
			_, _ = c.Read(make([]byte, 64))
			_, _ = c.Read(make([]byte, 64))
			if tc.idle {
				MarkIdle(c)
			}
			if tc.aborted {
				c.aborted.Store(true)
			}
			_ = c.Close()
			_ = c.Close() // counted once
			if got := FactsOf(c).End; got != tc.wantCause {
				t.Fatalf("end %q, want %q", got, tc.wantCause)
			}
			s := u.cstats.Stats()
			var total uint64
			for _, n := range s.Abnormal {
				total += n
			}
			if tc.wantCause == "" && total != 0 || tc.wantCause != "" && (total != 1 || s.Abnormal[tc.wantCause] != 1) {
				t.Errorf("counted: %v", s.Abnormal)
			}
		})
	}
}

func TestResponseHeaderAndOtherConns(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	u := testUpstream(clk)
	c := newTrackedConn(&scriptConn{readErr: io.EOF}, u, nil, clk.now())
	ObserveResponseHeader(c, 2*time.Second)
	if s := u.cstats.Stats(); s.ResponseHeader.Count != 1 {
		t.Errorf("response header: %+v", s.ResponseHeader)
	}
	// Connections not from the pool: nothing happens.
	var other net.Conn = &scriptConn{}
	ObserveResponseHeader(other, time.Second)
	MarkIdle(other)
	if f := FactsOf(other); f != (Facts{}) {
		t.Errorf("facts of a foreign connection: %+v", f)
	}
}
