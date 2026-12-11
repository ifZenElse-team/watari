package upstream

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// The connect timeout is shared between the addresses of a name: an address
// that does not answer gets its share, not the whole timeout, so the next
// one is still tried (it used to be left with nothing).
func TestDialEachSharesTheTimeout(t *testing.T) {
	dead := netip.MustParseAddr("192.0.2.1")
	dead2 := netip.MustParseAddr("192.0.2.2")
	live := netip.MustParseAddr("192.0.2.3")
	refusing := netip.MustParseAddr("192.0.2.4")
	type attempt struct {
		addr netip.Addr
		took time.Duration
	}
	run := func(timeout time.Duration, addrs ...netip.Addr) (ok bool, err error, allRefused bool, log []attempt, total time.Duration) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			start := time.Now()
			dial := func(ctx context.Context, ap netip.AddrPort) (net.Conn, error) {
				t0 := time.Now()
				defer func() { log = append(log, attempt{ap.Addr(), time.Since(t0)}) }()
				switch ap.Addr() {
				case live:
					c, _ := net.Pipe()
					return c, nil
				case refusing:
					return nil, &net.OpError{Op: "connect", Net: "tcp", Err: errors.New("connection was refused")}
				}
				<-ctx.Done()
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: ctx.Err()}
			}
			var c net.Conn
			c, err, allRefused = dialEach(ctx, addrs, 443, dial)
			total = time.Since(start)
			if ok = c != nil; ok {
				_ = c.Close()
			}
		})
		return
	}

	// One dead address before a live one: half of the timeout, then success.
	ok, err, _, log, total := run(6*time.Second, dead, live)
	if !ok || err != nil || len(log) != 2 || log[0].took != 3*time.Second || total != 3*time.Second {
		t.Fatalf("dead, live: ok=%v err=%v attempts=%v total=%v", ok, err, log, total)
	}
	// Two dead ones before a live one: a third each (what is left is split again).
	ok, _, _, log, total = run(6*time.Second, dead, dead2, live)
	if !ok || len(log) != 3 || log[0].took != 2*time.Second || log[1].took != 2*time.Second || total != 4*time.Second {
		t.Fatalf("dead, dead, live: ok=%v attempts=%v total=%v", ok, log, total)
	}
	// A single address has the whole timeout, as before.
	ok, err, allRefused, log, total := run(6*time.Second, dead)
	if ok || err == nil || allRefused || len(log) != 1 || total != 6*time.Second {
		t.Fatalf("one dead: ok=%v err=%v attempts=%v total=%v", ok, err, log, total)
	}
	// All dead: the whole timeout is used, every address was tried, the last
	// one with all that was left.
	ok, _, allRefused, log, total = run(6*time.Second, dead, dead2)
	if ok || allRefused || len(log) != 2 || log[1].took != 3*time.Second || total != 6*time.Second {
		t.Fatalf("all dead: ok=%v attempts=%v total=%v", ok, log, total)
	}
	// A short timeout: a share is not cut below a second while that much is
	// left; the addresses the time does not reach are not tried.
	ok, _, _, log, total = run(1500*time.Millisecond, dead, dead2, live)
	if ok || len(log) != 2 || log[0].took != time.Second || log[1].took != 500*time.Millisecond || total != 1500*time.Millisecond {
		t.Fatalf("short timeout: ok=%v attempts=%v total=%v", ok, log, total)
	}
	// Refusals come at once and do not use the time up; "all refused" only
	// when every address refused.
	ok, _, allRefused, log, total = run(6*time.Second, refusing, refusing)
	if ok || !allRefused || len(log) != 2 || total != 0 {
		t.Fatalf("all refusing: ok=%v allRefused=%v attempts=%v total=%v", ok, allRefused, log, total)
	}
	if ok, _, allRefused, _, _ = run(6*time.Second, refusing, dead); ok || allRefused {
		t.Fatalf("refusing, dead: ok=%v allRefused=%v", ok, allRefused)
	}
	if ok, _, _, log, total = run(6*time.Second, refusing, live); !ok || len(log) != 2 || total != 0 {
		t.Fatalf("refusing, live: ok=%v attempts=%v total=%v", ok, log, total)
	}
}
