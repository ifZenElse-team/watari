package proxy

import (
	"testing"
	"time"
)

// #58: while draining, a tunnel is idle between requests only when its last
// bytes went to the client (a response delivered) and it has been quiet
// since; a request waiting for its response, or a tunnel that has carried
// nothing yet, is left to finish.
func TestTunnelIdleAfterResponse(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) int64 { return now.Add(-ago).UnixNano() }
	for _, c := range []struct {
		name     string
		up, down int64
		idle     bool
	}{
		{"nothing yet", 0, 0, false},
		{"only a request, no response yet", at(10 * time.Second), 0, false},
		{"response delivered, quiet", at(time.Second), at(500 * time.Millisecond), true},
		{"response delivered just now", at(time.Second), at(100 * time.Millisecond), false},
		{"next request sent, waiting", at(500 * time.Millisecond), at(700 * time.Millisecond), false},
		// HTTP/2 inside TLS: the client answers the response at once
		// (WINDOW_UPDATE and the like), its bytes are the last ones.
		{"response answered by the client, quiet", at(999 * time.Millisecond), at(time.Second), true},
		{"response answered by the client just now", at(99 * time.Millisecond), at(100 * time.Millisecond), false},
		{"next request 0.2 s after the response, waiting", at(800 * time.Millisecond), at(time.Second), false},
	} {
		tn := &tunnel{}
		tn.lastUp.Store(c.up)
		tn.lastDown.Store(c.down)
		if got := tn.idleAfterResponse(now, drainQuiet); got != c.idle {
			t.Errorf("%s: idle %v, want %v", c.name, got, c.idle)
		}
	}
}
