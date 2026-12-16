package proxy

import (
	"encoding/binary"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

// #58: without TLS records to read, a tunnel is idle between requests only
// when its last bytes went to the client (a response delivered) and it has
// been quiet since; a request waiting for its response, or a tunnel that
// has carried nothing yet, is left to finish.
func TestTunnelIdleDirectionRule(t *testing.T) {
	now := t0.Add(time.Minute)
	for _, c := range []struct {
		name     string
		up, down time.Duration // ago; 0: none
		idle     bool
	}{
		{"nothing yet", 0, 0, false},
		{"only a request, no response yet", 10 * time.Second, 0, false},
		{"response delivered, quiet", time.Second, 500 * time.Millisecond, true},
		{"response delivered just now", time.Second, 100 * time.Millisecond, false},
		{"next request sent, waiting", 500 * time.Millisecond, 700 * time.Millisecond, false},
	} {
		tn := &tunnel{}
		// In the order of time, as the relay reads them.
		request := func() {
			if c.up != 0 {
				see(tn, true, []byte("GET / HTTP/1.1\r\n\r\n"), now.Add(-c.up))
			}
		}
		if c.down != 0 && c.down > c.up {
			see(tn, false, []byte("HTTP/1.1 200 OK\r\n\r\n"), now.Add(-c.down))
			request()
		} else {
			request()
			if c.down != 0 {
				see(tn, false, []byte("HTTP/1.1 200 OK\r\n\r\n"), now.Add(-c.down))
			}
		}
		if tn.framing != framingOther && c.up != 0 {
			t.Errorf("%s: plain HTTP taken for TLS records", c.name)
		}
		if got := tn.idleAfterResponse(now, drainQuiet); got != c.idle {
			t.Errorf("%s: idle %v, want %v", c.name, got, c.idle)
		}
	}
}

// see relays b at once.
func see(tn *tunnel, up bool, b []byte, at time.Time) {
	tn.observe(up, b, at)
	tn.passed(up, at)
}

// The drain waits for a write under way (a slow reader), and once it has
// taken the tunnel for idle nothing more is relayed.
func TestTunnelWritesAndClosing(t *testing.T) {
	tn := &tunnel{}
	see(tn, true, []byte("GET / HTTP/1.1\r\n\r\n"), t0)
	tn.observe(false, []byte("HTTP/1.1 200 OK\r\n\r\n"), t0.Add(ms))
	if tn.claimIdle(t0.Add(time.Second), drainQuiet) {
		t.Error("idle while the response is still being written to the client")
	}
	tn.passed(false, t0.Add(900*ms))
	if tn.claimIdle(t0.Add(time.Second), drainQuiet) {
		t.Error("idle before the quiet after the end of the write")
	}
	if !tn.claimIdle(t0.Add(1300*ms), drainQuiet) {
		t.Fatal("not idle after a response written and quiet")
	}
	if tn.observe(true, []byte("GET / HTTP/1.1\r\n\r\n"), t0.Add(1301*ms)) {
		t.Error("a request relayed after the drain took the tunnel for idle")
	}
}

// A destination that answers at once: the server-to-client goroutine reads
// the response, writes it and records that before the client-to-server
// goroutine records the end of the write that passed the request on. The
// response was read after the request, so the tunnel waits for its next
// request (it used to look like a request waiting, and was cut at the
// deadline: TestShutdownClosesTunnelsIdleAfterResponse on a loaded runner).
func TestTunnelIdleWriteEndsOutOfOrder(t *testing.T) {
	plain := func(tn *tunnel, at time.Time) time.Time {
		tn.observe(true, []byte("GET / HTTP/1.1\r\n\r\n"), at)
		tn.observe(false, []byte("HTTP/1.1 200 OK\r\n\r\n"), at.Add(10*time.Microsecond))
		tn.passed(false, at.Add(20*time.Microsecond))
		tn.passed(true, at.Add(30*time.Microsecond)) // the request's write end, recorded last
		return at.Add(30 * time.Microsecond)
	}
	tn := &tunnel{}
	end := plain(tn, t0)
	if tn.idleAfterResponse(end.Add(drainQuiet-ms), drainQuiet) {
		t.Error("idle before the quiet")
	}
	if !tn.idleAfterResponse(end.Add(drainQuiet), drainQuiet) {
		t.Error("a delivered response not taken for idle after the quiet: the order of the write ends counted")
	}
	// The order of the reads still decides: a request read after the
	// response waits, whatever the order of the write ends.
	tn.observe(true, []byte("GET / HTTP/1.1\r\n\r\n"), end.Add(time.Second))
	tn.passed(true, end.Add(time.Second))
	if tn.idleAfterResponse(end.Add(3*time.Second), drainQuiet) {
		t.Error("a request read after the response taken for idle")
	}

	// TLS 1.3: the record rule orders requests and responses by the reads
	// already; the late write end only delays the quiet.
	tn = &tunnel{}
	at := run(tn, t0, steps(handshake13(), cycles(3))).Add(800 * ms)
	tn.observe(true, app(29), at)                        // HEADERS
	tn.observe(false, app(55), at.Add(200*ms))           // the response and a PING
	tn.passed(false, at.Add(200*ms+10*time.Microsecond)) //
	tn.passed(true, at.Add(200*ms+20*time.Microsecond))  // the request's write end, recorded last
	end = run(tn, at.Add(200*ms+20*time.Microsecond), []step{{200 * time.Microsecond, true, app(17)}})
	if tn.framing != framingTLS13 {
		t.Fatalf("framing %d, want TLS 1.3", tn.framing)
	}
	if !tn.idleAfterResponse(end.Add(drainQuiet), drainQuiet) {
		t.Error("TLS 1.3: an acknowledged response not taken for idle after the quiet")
	}
}

// rec is a TLS record of the type with n content bytes.
func rec(typ byte, n int) []byte {
	b := make([]byte, recHeader+n)
	b[0], b[1], b[2] = typ, 3, 3
	binary.BigEndian.PutUint16(b[3:], uint16(n)) //nolint:gosec // test sizes
	return b
}

// app is an encrypted TLS 1.3 record with size bytes of content.
func app(size int) []byte { return rec(recApplicationData, size+tls13Overhead) }

// serverHello is a ServerHello record: the cipher, and the version in
// supported_versions (0: no such extension, as in TLS 1.2).
func serverHello(cipher, version uint16, retry bool) []byte {
	var h []byte
	h = append(h, 3, 3) // legacy_version
	random := make([]byte, 32)
	if retry {
		copy(random, helloRetry[:])
	}
	h = append(h, random...)
	h = append(h, 32) // session id
	h = append(h, make([]byte, 32)...)
	h = binary.BigEndian.AppendUint16(h, cipher)
	h = append(h, 0) // compression
	var ext []byte
	ext = append(ext, 0, 51, 0, 4, 0, 29, 0, 0) // key_share, whatever
	if version != 0 {
		ext = append(ext, 0, 43, 0, 2)
		ext = binary.BigEndian.AppendUint16(ext, version)
	}
	h = binary.BigEndian.AppendUint16(h, uint16(len(ext))) //nolint:gosec // short
	h = append(h, ext...)
	msg := append([]byte{2, 0, byte(len(h) >> 8), byte(len(h))}, h...)
	r := rec(recHandshake, 0)
	binary.BigEndian.PutUint16(r[3:], uint16(len(msg))) //nolint:gosec // short
	return append(r, msg...)
}

// step is bytes of a tunnel dt after the previous step.
type step struct {
	dt time.Duration
	up bool
	b  []byte
}

func run(tn *tunnel, at time.Time, steps []step) time.Time {
	for _, s := range steps {
		at = at.Add(s.dt)
		see(tn, s.up, s.b, at)
	}
	return at
}

const ms = time.Millisecond

// handshake13 is a TLS 1.3 handshake and the start of HTTP/2, as curl does it
// with a CDN (measured; content sizes).
func handshake13() []step {
	return []step{
		{0, true, rec(recHandshake, 300)},
		{200 * ms, false, serverHello(0x1303, 0x0304, false)},
		{0, false, rec(recChangeCipher, 1)},
		{0, false, app(2648)},
		{1 * ms, true, rec(recChangeCipher, 1)},
		{0, true, app(36)},
		{0, true, app(64)},
		{0, true, app(54)},
		{200 * ms, false, app(40)},
		{0, false, app(9)},
		{0, false, app(131)},
		{200 * time.Microsecond, true, app(26)},
	}
}

// cycle is one request of a client that answers every response with a PING
// acknowledgement (curl and a CDN that sends a PING with each response).
func cycle() []step {
	return []step{
		{800 * ms, true, app(29)},  // HEADERS
		{200 * ms, false, app(55)}, // HEADERS and a PING
		{200 * time.Microsecond, true, app(17)},
	}
}

func cycles(n int) []step { return cyclesAck(n, 17) }

// cyclesAck: n cycles whose acknowledgement has ack bytes of content.
func cyclesAck(n, ack int) []step {
	var s []step
	for range n {
		c := cycle()
		c[2].b = app(ack)
		s = append(s, c...)
	}
	return s
}

// body is n DATA records of a request body, sent at once.
func body(n int) []step {
	s := make([]step, n)
	for i := range s {
		s[i] = step{0, true, app(16384)}
	}
	return s
}

func steps(parts ...[]step) []step {
	var s []step
	for _, p := range parts {
		s = append(s, p...)
	}
	return s
}

// #66: an HTTP/2 client answers every response with a few bytes (a PING
// acknowledgement here), so its last bytes are never the server's. The
// record rule takes those bytes for what they are once the tunnel has shown
// them as acknowledgements; a request is never taken for one.
func TestTunnelIdleRecordRule(t *testing.T) {
	for _, c := range []struct {
		name  string
		steps []step
		after time.Duration // the check, after the last step
		idle  bool
	}{
		{"acknowledged response, the size seen twice", steps(handshake13(), cycles(3)), 400 * ms, true},
		{"just after the acknowledgement", steps(handshake13(), cycles(3)), 200 * ms, false},
		{"an acknowledgement's size seen first in the handshake, the first request 170 ms later", steps(handshake13()[:11], []step{
			{200 * time.Microsecond, true, app(22)}, {170 * ms, true, app(34)}, {200 * ms, false, app(60)}, {300 * time.Microsecond, true, app(22)},
		}, cyclesAck(2, 22)), 400 * ms, true}, // measured: curl 8.11 (OpenSSL) and a CDN
		{"the acknowledgement not confirmed yet (two cycles)", steps(handshake13(), cycles(2)), 400 * ms, false},
		{"a request waiting for its response", steps(handshake13(), cycles(3), []step{{800 * ms, true, app(29)}}), 2 * time.Second, false},
		{"a response without an acknowledgement", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(55)},
		}), 400 * ms, true},
		{"a request of an acknowledgement's size, sent at once", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(800)}, {1 * ms, true, app(17)},
		}), 400 * ms, true}, // the residual risk: the tunnel has only seen 17 as an acknowledgement
		{"the same size answered once before", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(800)}, {1 * ms, true, app(17)}, {500 * ms, false, app(40)},
		}, cycles(1)), 400 * ms, false},
		// An acknowledgement's size followed at once by more: the HEADERS of
		// a POST and its DATA, or an acknowledgement and the client's next
		// request. The record after it marks the request; the size's
		// confirmations start over, and two more confirm it again.
		{"an acknowledgement's size followed at once by more (HEADERS, DATA)", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(55)}, {200 * time.Microsecond, true, app(17)},
			{1 * ms, true, app(88)}, {500 * ms, false, app(55)}, {200 * time.Microsecond, true, app(17)},
		}, cycles(1)), 400 * ms, false},
		{"followed at once, then confirmed twice again", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(55)}, {200 * time.Microsecond, true, app(17)},
			{1 * ms, true, app(88)}, {500 * ms, false, app(55)}, {200 * time.Microsecond, true, app(17)},
		}, cycles(2)), 400 * ms, true},
		{"a POST whose HEADERS is an acknowledgement's size, sent right after a response", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(55)}, {200 * time.Microsecond, true, app(17)},
			{500 * time.Microsecond, true, app(17)}, {500 * time.Microsecond, true, app(88)},
		}), 2 * time.Second, false},
		// Measured (1.10.0 final e2e, curl --http2 --rate 1/s through the
		// cluster): a response slower than the client's interval, so its
		// next request is due at once and leaves 0.7 ms after the PING
		// acknowledgement. Refuting 17 for good there left the tunnel to the
		// deadline for the rest of its life.
		{"a slow response: the next request right after the acknowledgement", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {1500 * ms, false, app(55)}, {500 * time.Microsecond, true, app(17)},
			{700 * time.Microsecond, true, app(29)}, {330 * ms, false, app(55)}, {400 * time.Microsecond, true, app(17)},
		}, cycles(2)), 400 * ms, true},
		// The same with a request of a control frames' size (30 bytes: 13 +
		// 17; curl's HEADERS grew with the query): the acknowledgement and
		// the request both wait for the answer, which refutes the request's
		// size only (measured, curl 8.11 and a CDN, 58 s into the tunnel).
		{"a slow response: the acknowledgement and a request of a control size", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {1400 * ms, false, app(55)}, {700 * time.Microsecond, true, app(17)},
			{200 * time.Microsecond, true, app(30)}, {590 * ms, false, app(55)}, {600 * time.Microsecond, true, app(17)},
		}, cycles(2)), 400 * ms, true},
		{"the acknowledgement and a request of a control size, one cycle after", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {1400 * ms, false, app(55)}, {700 * time.Microsecond, true, app(17)},
			{200 * time.Microsecond, true, app(30)}, {590 * ms, false, app(55)}, {600 * time.Microsecond, true, app(17)},
		}, cycles(1)), 400 * ms, false},
		{"the request's size stays a request size", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {1400 * ms, false, app(55)}, {700 * time.Microsecond, true, app(17)},
			{200 * time.Microsecond, true, app(30)}, {590 * ms, false, app(55)}, {600 * time.Microsecond, true, app(17)},
		}, cycles(2), []step{{800 * ms, true, app(29)}, {200 * ms, false, app(55)}, {200 * time.Microsecond, true, app(30)}}), 400 * ms, false},
		{"a slow response, one cycle after", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {1500 * ms, false, app(55)}, {500 * time.Microsecond, true, app(17)},
			{700 * time.Microsecond, true, app(29)}, {330 * ms, false, app(55)}, {400 * time.Microsecond, true, app(17)},
		}, cycles(1)), 400 * ms, false},
		{"an acknowledgement too late", steps(handshake13(), cycles(2), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(55)}, {60 * ms, true, app(17)},
		}), 400 * ms, false},
		{"after a request body only flow control from the server", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(40)}, {0, true, app(16000)}, {1 * ms, false, app(13)}, {0, false, app(26)},
		}), 2 * time.Second, false},
		{"after a 1 MiB body, 72 window updates in one record (a loaded server)", steps(handshake13(), cycles(3),
			[]step{{800 * ms, true, app(40)}}, body(64), []step{{1 * ms, false, app(72 * 13)}}), 2 * time.Second, false},
		{"a response of 65 windows' size after a GET", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(65 * 13)},
		}), 400 * ms, true},
		{"a PING from the server while a request waits", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {5 * time.Second, false, app(17)}, {200 * time.Microsecond, true, app(17)},
		}), 2 * time.Second, false},
		{"a response record half-way", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, false, app(5000)[:1000]},
		}), 2 * time.Second, false},
		{"a POST: HEADERS and DATA records, then the response", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(40)}, {1 * ms, true, app(300)}, {300 * ms, false, app(55)},
		}), 400 * ms, true},
		{"a second request while the first waits (HTTP/2 multiplexing)", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, true, app(31)}, {200 * ms, false, app(55)}, {200 * time.Microsecond, true, app(17)},
		}), 400 * ms, false},
		{"multiplexing seen once: never between requests for sure", steps(handshake13(), cycles(3), []step{
			{800 * ms, true, app(29)}, {200 * ms, true, app(31)}, {200 * ms, false, app(55)}, {2 * time.Second, false, app(60)},
		}, cycles(3)), 400 * ms, false},
		{"a fresh connection: SETTINGS from the server after the first request", []step{
			{0, true, rec(recHandshake, 300)},
			{1 * ms, false, serverHello(0x1301, 0x0304, false)},
			{0, false, rec(recChangeCipher, 1)}, {0, false, app(19)}, {0, false, app(416)}, {0, false, app(80)}, {0, false, app(36)},
			{1 * ms, true, rec(recChangeCipher, 1)}, {0, true, app(36)},
			{0, true, app(70)},
			{1 * ms, false, app(45)},               // SETTINGS, WINDOW_UPDATE
			{100 * time.Microsecond, true, app(9)}, // SETTINGS acknowledgement
		}, time.Second, false},
	} {
		tn := &tunnel{}
		end := run(tn, t0, c.steps)
		if tn.framing != framingTLS13 {
			t.Fatalf("%s: framing %d, want TLS 1.3", c.name, tn.framing)
		}
		if got := tn.idleAfterResponse(end.Add(c.after), drainQuiet); got != c.idle {
			t.Errorf("%s: idle %v, want %v", c.name, got, c.idle)
		}
	}
}

// Whatever the records cannot be read for keeps the direction rule.
func TestTunnelFraming(t *testing.T) {
	tail := steps(cycles(3))
	for _, c := range []struct {
		name  string
		hello []byte
		want  framing
	}{
		{"TLS 1.3", serverHello(0x1301, 0x0304, false), framingTLS13},
		{"TLS 1.2", serverHello(0xc02f, 0, false), framingOther},
		{"TLS 1.3 with an 8-byte tag", serverHello(0x1305, 0x0304, false), framingOther},
		{"a HelloRetryRequest", serverHello(0x1301, 0x0304, true), framingOther},
		{"not a ServerHello", rec(recHandshake, 40), framingOther},
		{"not TLS", []byte("SSH-2.0-OpenSSH_9.9\r\n"), framingOther},
	} {
		tn := &tunnel{}
		end := run(tn, t0, steps([]step{
			{0, true, rec(recHandshake, 300)}, {ms, false, c.hello},
		}, tail))
		if tn.framing != c.want {
			t.Errorf("%s: framing %d, want %d", c.name, tn.framing, c.want)
		}
		// The client's acknowledgement is its last bytes: the direction rule
		// keeps such a tunnel, the record rule lets it go.
		if got, want := tn.idleAfterResponse(end.Add(400*ms), drainQuiet), c.want == framingTLS13; got != want {
			t.Errorf("%s: idle %v, want %v", c.name, got, want)
		}
	}
	// A ServerHello split over reads, records split anywhere.
	tn := &tunnel{}
	var all []step
	for _, s := range steps(handshake13(), cycles(3)) {
		for i := 0; i < len(s.b); i += 3 {
			dt := time.Duration(0)
			if i == 0 {
				dt = s.dt
			}
			all = append(all, step{dt, s.up, s.b[i:min(i+3, len(s.b))]})
		}
	}
	end := run(tn, t0, all)
	if tn.framing != framingTLS13 || !tn.idleAfterResponse(end.Add(400*ms), drainQuiet) {
		t.Errorf("records split over reads: framing %d, idle %v", tn.framing, tn.idleAfterResponse(end.Add(400*ms), drainQuiet))
	}
}

func TestControlSizes(t *testing.T) {
	for n, want := range map[int]bool{9: true, 13: true, 17: true, 26: true, 34: true, 36: true, 68: true,
		0: false, 8: false, 15: false, 29: false, 55: false, 69: false, 1000: false} {
		if isControl(n) != want {
			t.Errorf("isControl(%d) = %v", n, !want)
		}
	}
	for n, want := range map[int]bool{9: true, 13: true, 17: true, 26: true, 30: true, 91: true, 429: true, 64*13 + 17: true,
		0: false, 27: false, 34: false, 55: false, 65 * 13: false, 2648: false} {
		if serverControl(n, maxServerWindows) != want {
			t.Errorf("serverControl(%d) = %v", n, !want)
		}
	}
	if !serverControl(72*13, maxServerWindows+windowsPerChunk*4) || serverControl(73*13, maxServerWindows+windowsPerChunk*4) {
		t.Error("serverControl: the windows allowed by the body records")
	}
	for n, want := range map[int]int{13: 1, 9: 0, 17: 0, 26: 2, 30: 1, 90*13 + 17: 90, 16384: 1259} {
		if w, ok := serverWindows(n); !ok || w != want {
			t.Errorf("serverWindows(%d) = %d, %v; want %d", n, w, ok, want)
		}
	}
}

// #80: a server record taken for control frames does not use up what the
// client's earlier body records allow. A loaded server acknowledges part of
// a body, and the rest of its WINDOW_UPDATE frames piles up into one later
// record; that record is not a response, whatever came in between.
func TestTunnelWindowsOfEarlierBodyRecords(t *testing.T) {
	post := steps(handshake13(), cycles(3), []step{{800 * ms, true, app(40)}}) // HEADERS
	for _, c := range []struct {
		name  string
		steps []step
		idle  bool
	}{
		{"one window, then 72 (measured in #80)", steps(post, body(64), []step{
			{1 * ms, false, app(13)}, {5 * ms, false, app(72 * 13)},
		}), false},
		{"78 and 90 windows after a few small records", steps(post, body(64), []step{
			{1 * ms, false, app(26)}, {0, false, app(13)}, {2 * ms, false, app(78 * 13)}, {2 * ms, false, app(13)},
		}), false},
		{"90 windows, with a PING acknowledgement", steps(post, body(64), []step{
			{1 * ms, false, app(2 * 13)}, {3 * ms, false, app(90*13 + 17)},
		}), false},
		{"windows interleaved with the body", steps(post, body(20), []step{{1 * ms, false, app(13)}}, body(20),
			[]step{{1 * ms, false, app(26)}}, body(24), []step{{1 * ms, false, app(13)}, {2 * ms, false, app(100 * 13)}}), false},
		{"the server's SETTINGS in the middle of the body", steps(post, body(10), []step{
			{1 * ms, false, app(45)}, {0, false, app(13)}, {0, false, app(9)}, {0, false, app(130)},
		}, body(10), []step{{1 * ms, false, app(13)}, {10 * ms, false, app(180 * 13)}}), false},
		{"a fresh tunnel: the server's SETTINGS after ten body records (measured)", []step{
			{0, true, rec(recHandshake, 300)},
			{1 * ms, false, serverHello(0x1301, 0x0304, false)},
			{0, false, rec(recChangeCipher, 1)}, {0, false, app(19)}, {0, false, app(353)}, {0, false, app(79)}, {0, false, app(36)},
			{1 * ms, true, rec(recChangeCipher, 1)}, {0, true, app(36)}, {0, true, app(70)}, {0, true, app(69)},
			{0, true, app(3558)}, {0, true, app(4744)}, {0, true, app(5930)}, {0, true, app(2161)}, {0, true, app(8302)},
			{0, true, app(8091)}, {0, true, app(10674)}, {0, true, app(5719)}, {0, true, app(13046)}, {0, true, app(3346)},
			{1 * ms, false, app(45)}, // SETTINGS, taken for a response
			{1 * ms, true, app(10)},
			{0, true, app(16384)}, {0, true, app(16384)}, {0, true, app(16384)}, {0, true, app(16384)}, {0, true, app(16384)},
			{1 * ms, false, app(13)}, {10 * ms, false, app(130 * 13)},
		}, false},
		{"263 windows for a 1 MiB body in all (measured), more than two a record", steps(post, body(64), []step{
			{1 * ms, false, app(26)}, {0, false, app(26)}, {0, false, app(26)}, {0, false, app(26)},
			{0, false, app(26)}, {0, false, app(26)}, {0, false, app(26)}, {0, false, app(26)},
			{1 * ms, false, app(80 * 13)}, {1 * ms, false, app(94 * 13)}, {5 * ms, false, app(73 * 13)},
		}), false},
		{"more windows than the body allows: a response", steps(post, body(64), []step{
			{1 * ms, false, app(60 * 13)}, {5 * ms, false, app(520 * 13)},
		}), true},
		{"the POST answered, then a GET", steps(post, body(64), []step{
			{1 * ms, false, app(13)}, {5 * ms, false, app(72 * 13)}, {1500 * ms, false, app(60)}, {200 * time.Microsecond, true, app(17)},
		}, cycles(1)), true},
		{"the POST answered: its response is the last", steps(post, body(64), []step{
			{1 * ms, false, app(13)}, {5 * ms, false, app(72 * 13)}, {1500 * ms, false, app(60)}, {200 * time.Microsecond, true, app(17)},
		}), true},
		{"a response clears the allowance: a GET's response of 100 windows' size", steps(post, body(64), []step{
			{1 * ms, false, app(60)}, {200 * time.Microsecond, true, app(17)},
			{800 * ms, true, app(29)}, {200 * ms, false, app(100 * 13)},
		}), true},
	} {
		tn := &tunnel{}
		end := run(tn, t0, c.steps)
		if got := tn.idleAfterResponse(end.Add(2*time.Second), drainQuiet); got != c.idle {
			t.Errorf("%s: idle %v, want %v", c.name, got, c.idle)
		}
	}
}
