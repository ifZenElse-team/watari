package proxy

import (
	"encoding/binary"
	mathbits "math/bits"
	"net"
	"sync"
	"time"
)

// Draining of the CONNECT and SOCKS5 tunnels on shutdown (#58, #66).
//
// A client keeps a tunnel open and sends request after request through it
// (an HTTP client's connection pool: one TLS session per tunnel). On
// shutdown the proxy waits for the open connections up to the deadline and
// then closes the rest — a request that is in flight at that moment fails
// (the client sees an EOF in the middle of TLS). So while draining, a tunnel
// that waits for its client's next request is closed at once: an idle
// pooled connection that the server closed is dropped by the client before
// reuse (or the request that finds it closed is retried, see the docs), and
// its next request opens a new tunnel through another instance. A tunnel
// with a request waiting for its response — a long poll too — is left to
// finish. The proxy cannot read the requests inside TLS; two rules tell
// "between requests" from "waiting for a response".
//
// The direction rule (#58), for any tunnel: the last bytes read were the
// server's (a response, delivered: no write is under way) and the tunnel
// has been quiet since for drainQuiet. The order is that of the reads, not
// of the ends of the writes, which the two directions record each on its
// own (1.10.0). It fails for HTTP/2 (#66): the client answers a response with
// a few bytes of its own (a PING acknowledgement, WINDOW_UPDATE), so its
// tunnel never qualifies and is cut at the deadline. And it can be wrong
// for HTTP/2 the other way: after a request with a body, the last bytes are
// the server's WINDOW_UPDATE while the response is still to come.
//
// The record rule, for TLS 1.3 tunnels (the ServerHello, the last record
// sent in the clear, tells the version and the cipher; the framing of the
// encrypted records stays visible, and with the AEADs of TLS 1.3 a record
// is its content plus 17 bytes):
//
//   - a server record is a response unless its content may be control
//     frames only (serverWindows: WINDOW_UPDATE frames, with a PING or a
//     SETTINGS acknowledgement at most), as many WINDOW_UPDATE frames as
//     the client's body records not yet acknowledged allow (windowCredit,
//     see windowsPerChunk);
//     a tiny response taken for control frames only defers the close to
//     the next response or the deadline;
//   - a client record is a request, except an acknowledgement: a record
//     that comes, with only such records before it, within ackWindow of the
//     server's last bytes, whose content is the size of 1–4 control frames
//     (SETTINGS acknowledgement, WINDOW_UPDATE or RST_STREAM, PING: 9, 13,
//     17 bytes), and that THIS tunnel has seen as an acknowledgement at
//     least ackConfirmations times since it last saw it followed at once,
//     and never as a request. Seen as an acknowledgement: nothing came from
//     the server after it, and the client's next record came after
//     drainQuiet of silence. Seen as a request: the server answered it —
//     the size is a request size on this tunnel for good; when the records
//     it answered include some taken for requests, only those (an
//     acknowledgement and then a request of a control frames' size, sent
//     together after a slow response), and the rest start over as below.
//     Followed at once:
//     the client went on within requestBurst; that is the HEADERS of a POST
//     before its DATA, or an acknowledgement right before the client's next
//     request (a client whose next request is due when a response ends: a
//     slow response, a queue of requests). Either way the record after it
//     is taken for a request and marks it, so the size is not refuted for
//     good, only its confirmations start over: refuted, one slow response
//     on a pooled connection left that tunnel to the deadline for the rest
//     of its life (1.10.0 final e2e);
//   - a client that sends a request while an earlier one has had no
//     response (more than requestBurst later) multiplexes requests (HTTP/2):
//     the end of one response no longer says the others have ended, and the
//     tunnel is left to the deadline for good;
//   - the tunnel is between requests when its last response came after its
//     last request, no record is half-way, and it has been quiet for
//     drainQuiet.
//
// Sizes alone do not tell an acknowledgement from a request: a request's
// HEADERS on a reused HTTP/2 connection is compressed down to a few bytes
// (measured: 15–20 bytes of content for a repeated GET of Go, 17 — exactly
// a PING acknowledgement — for a repeated POST; an empty DATA frame that
// ends a request body is 9, a SETTINGS acknowledgement). What the record
// rule takes for an acknowledgement is what the client has been seen to
// send, unanswered, right after responses on this very connection. A fresh
// tunnel has seen nothing: its client bytes are requests, and it is left to
// the deadline as before until the client has shown its acknowledgements
// (twice; a pooled connection does that within its first requests).
//
// What remains: requests sent at the same moment on one HTTP/2 connection,
// or one sent after another's response has begun, are not seen as
// multiplexed, and the end of one response looks like the end of all (the
// direction rule had that for every multiplexing client); a request made of
// records of sizes the server has never answered on this tunnel and the
// tunnel has seen as acknowledgements (a GET whose HEADERS is as small as a
// PING acknowledgement, the first such GET), sent within ackWindow of a
// response, is taken for one; when a server answers before
// it has read a request body (a streaming upload) and the client pauses its
// body for more than requestBurst after that, the acknowledgements of the
// records before the pause, more than maxServerWindows beyond what the later
// records allow in one server record, have that record taken for a
// response. Anything else the rules cannot read — TLS 1.2, a TLS 1.3 cipher
// with a short tag, a protocol other than TLS — keeps the direction rule.

// drainQuiet is how long a tunnel must have been quiet after a response to
// be taken for idle between requests: longer than the usual pauses within
// one response, and well below the gap between the requests of a client
// that asks once a second (the case of #58: its tunnel was never quiet for
// long, and was cut at the deadline). A response that pauses for longer
// while the instance stops is cut earlier than at the deadline — it would
// most likely be cut there anyway.
const drainQuiet = 300 * time.Millisecond

// ackWindow is how soon after the server's bytes the client's record must
// come to be an acknowledgement: an HTTP/2 stack sends one as it reads the
// frame (measured: 0.1–0.3 ms), and a client the proxy reaches through the
// cluster network adds well under a millisecond. A slower acknowledgement
// counts as a request; that only defers the close to after the next
// response.
const ackWindow = 50 * time.Millisecond

// requestBurst: the records of one request (HEADERS, then DATA) come within
// it of each other. A client record that comes later, with no response
// since, is another request while the first one waits.
const requestBurst = 50 * time.Millisecond

// ackConfirmations is how many times a size must have been seen as an
// acknowledgement on a tunnel before a record of that size is taken for one.
const ackConfirmations = 2

// drainTick is how often the drain looks for tunnels that became idle: the
// close should reach the client's pool before its next request.
const drainTick = 25 * time.Millisecond

// TLS records.
const (
	recHeader          = 5
	recMax             = 1<<14 + 2048 // the TLS 1.2 limit of a record's content, above that of 1.3
	recChangeCipher    = 20
	recHandshake       = 22
	recApplicationData = 23
	tls13Overhead      = 16 + 1 // the AEAD tag and the inner content type
	// The sizes of the HTTP/2 control frames a client answers a response
	// with: SETTINGS with ACK, WINDOW_UPDATE (RST_STREAM is as long), PING.
	frameSettingsAck = 9
	frameWindow      = 13
	framePing        = 17
	maxControl       = 4 * framePing
	maxServerWindows = 64
	// A server acknowledges the body it has read with two WINDOW_UPDATE
	// frames (the connection's and the stream's) at a time, Go's for every
	// 4 KiB at least (inflowMinRefresh; less only when the window runs
	// low), others for more. When its writes are delayed (a loaded machine)
	// they pile up into one record: measured 65 to 94 after a 1 MiB body,
	// beyond maxServerWindows, also after earlier records that acknowledged
	// a part of the body; and up to 263 for that body in all, more than two
	// for every record of it (#80). So every client record larger than
	// control frames adds two for every 4 KiB of it begun to the tunnel's
	// windowCredit (a smaller one — a request's HEADERS, the header of a
	// DATA frame sent apart — earns none: maxServerWindows covers those), and every server record taken for control frames uses
	// up as many as it holds; what is left still allows that many more in a
	// later record. Only the client's next request after a response clears
	// it (a client record that is not an acknowledgement, more than
	// requestBurst after its previous one): a server writes the
	// acknowledgements of the body it has read before its answer, and an
	// allowance that grew with every upload would take any response record
	// for control frames in the end (a full record, 16 384 bytes, is 1259 of
	// them and a PING acknowledgement). Not the response itself: what looks
	// like one may come in the middle of a body — the server's HTTP/2
	// SETTINGS, which a client does not wait for before sending its first
	// request, measured after ten body records (#80).
	windowsPerChunk = 2
	windowChunk     = 4 << 10
)

// controlSize[n]: n bytes are 1 to 4 control frames.
var controlSize = func() (t [maxControl + 1]bool) {
	var add func(sum, k int)
	add = func(sum, k int) {
		if sum > maxControl || k > 4 {
			return
		}
		if k > 0 {
			t[sum] = true
		}
		for _, f := range []int{frameSettingsAck, frameWindow, framePing} {
			add(sum+f, k+1)
		}
	}
	add(0, 0)
	return t
}()

func isControl(n int) bool { return n >= 0 && n <= maxControl && controlSize[n] }

// serverWindows reports whether n bytes from the server may be control
// frames only — WINDOW_UPDATE frames (a server acknowledges a request body
// with them, many to a record: measured up to 33 on an idle machine) and one
// SETTINGS acknowledgement or PING at most — and how many WINDOW_UPDATE
// frames that is (one number: 9 and 17 are not multiples of 13, nor is
// their difference). A response of such a size is not taken for one: the
// tunnel waits for the next response or the deadline.
func serverWindows(n int) (windows int, ok bool) {
	if n <= 0 {
		return 0, false
	}
	for _, x := range []int{0, frameSettingsAck, framePing} {
		if m := n - x; m >= 0 && m%frameWindow == 0 {
			return m / frameWindow, true
		}
	}
	return 0, false
}

// serverControl reports whether n bytes from the server may be control
// frames only with at most windows WINDOW_UPDATE frames.
func serverControl(n, windows int) bool {
	w, ok := serverWindows(n)
	return ok && w <= windows
}

// framing is what the proxy knows of a tunnel's byte stream.
type framing uint8

const (
	framingUnknown framing = iota // no ServerHello yet: the direction rule
	framingTLS13                  // the record rule
	framingOther                  // not TLS, TLS 1.2 or another cipher: the direction rule
)

// records follows the record boundaries of one direction.
type records struct {
	hdr  [recHeader]byte
	nh   int // header bytes of the next record collected
	left int // content bytes of the current record still to come
	seen bool
}

// halfway: a record has started and not ended.
func (r *records) halfway() bool { return r.nh > 0 || r.left > 0 }

// tunnel is what the drain knows of one relay.
type tunnel struct {
	close func()

	mu               sync.Mutex
	closing          bool      // taken for idle by the drain: nothing more is relayed
	passing          int       // writes under way (observe, then passed)
	lastUp, lastDown time.Time // the last bytes from and to the client (the end of their write)
	// reads, both directions, in the order observe saw them; upRead and
	// downRead: the last one from the client and from the server. The
	// direction rule orders by them, not by lastUp and lastDown: a write
	// ends after the read it passes on, and the other direction's goroutine
	// may read the answer to it, write and record that before this one
	// records the end of its write (a destination that answers at once).
	reads, upRead, downRead uint64
	framing                 framing
	up, down                records
	hello                   []byte // the server's bytes until its first record is whole (framingUnknown)

	seq               uint64    // records so far, both directions
	lastReq, lastResp uint64    // seq of the last request and response records
	chain             bool      // only possible acknowledgements from the client since the last server record
	firm              uint64    // seq of the last client record that cannot be an acknowledgement
	firmAt            time.Time // when it came
	answered          uint64    // seq of the last response or server handshake record
	windowCredit      int       // WINDOW_UPDATE frames the client's body records allow beyond maxServerWindows (windowsPerChunk)
	creditAnswered    bool      // a response since the client's last request record: its next request clears windowCredit
	concurrent        bool      // the client has sent a request while another one waited
	pend              struct {  // the client records since the last server record, if they may be acknowledgements
		sizes [2]uint64 // content sizes, a bit each
		reqs  [2]uint64 // those of them taken for requests (not known as acknowledgements)
		at    time.Time // the last one
	}
	acks    [maxControl + 1]uint8 // by content size: seen as an acknowledgement
	refuted [maxControl + 1]bool  // by content size: seen as (part of) a request
}

// observe accounts for p, just read from the client (up) or the server;
// false: the drain has taken the tunnel for idle, and p must not be passed
// on — whatever the client sends after that decision never reaches the
// destination, so a request that fails on the closed connection is safe to
// retry.
func (t *tunnel) observe(up bool, p []byte, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return false
	}
	t.reads++
	if up {
		t.lastUp, t.upRead = now, t.reads
	} else {
		t.lastDown, t.downRead = now, t.reads
	}
	if t.framing != framingOther {
		t.frame(up, p, now)
	}
	t.passing++
	return true
}

// passed: the bytes of the last observe have been written to the other side
// (or failed to be). A slow reader holds a write for long; until it is done
// the tunnel is busy, and its quiet starts when the write ends.
func (t *tunnel) passed(up bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.passing--
	if up {
		t.lastUp = now
	} else {
		t.lastDown = now
	}
}

// frame follows the TLS records in p.
func (t *tunnel) frame(up bool, p []byte, now time.Time) {
	if !up && t.framing == framingUnknown {
		t.collectHello(p)
	}
	r := &t.down
	if up {
		r = &t.up
	}
	for len(p) > 0 && t.framing != framingOther {
		if r.left > 0 {
			k := min(r.left, len(p))
			r.left -= k
			p = p[k:]
			continue
		}
		k := copy(r.hdr[r.nh:], p)
		r.nh += k
		p = p[k:]
		if r.nh < recHeader {
			return
		}
		typ, n := r.hdr[0], int(binary.BigEndian.Uint16(r.hdr[3:5]))
		r.nh, r.left = 0, n
		if typ < recChangeCipher || typ > recApplicationData || r.hdr[1] != 3 || n > recMax ||
			(!r.seen && typ != recHandshake) {
			t.other() // not TLS records
			return
		}
		r.seen = true
		t.record(up, typ, n, now)
	}
}

// collectHello keeps the server's bytes until its first record is whole,
// then reads the ServerHello in it.
func (t *tunnel) collectHello(p []byte) {
	t.hello = append(t.hello, p...)
	if len(t.hello) < recHeader {
		return
	}
	n := int(binary.BigEndian.Uint16(t.hello[3:5]))
	if n > recMax {
		t.other()
		return
	}
	if len(t.hello) < recHeader+n {
		return
	}
	if t.hello[0] == recHandshake && serverHelloTLS13(t.hello[recHeader:recHeader+n]) {
		t.framing, t.hello = framingTLS13, nil
		return
	}
	t.other()
}

// other gives up on the records: the direction rule from now on.
func (t *tunnel) other() { t.framing, t.hello = framingOther, nil }

// helloRetry is the random of a HelloRetryRequest (RFC 8446 4.1.3).
var helloRetry = [32]byte{
	0xcf, 0x21, 0xad, 0x74, 0xe5, 0x9a, 0x61, 0x11, 0xbe, 0x1d, 0x8c, 0x02, 0x1e, 0x65, 0xb8, 0x91,
	0xc2, 0xa2, 0x11, 0x16, 0x7a, 0xbb, 0x8c, 0x5e, 0x07, 0x9e, 0x09, 0xe2, 0xc8, 0xa8, 0x33, 0x9c,
}

// serverHelloTLS13 reports whether b starts with a ServerHello that chose
// TLS 1.3 and a cipher with a 16-byte tag. A HelloRetryRequest, another
// version or cipher, or anything unexpected is false.
func serverHelloTLS13(b []byte) bool {
	// handshake: type(1) length(3); ServerHello: legacy_version(2) random(32)
	// session_id<1> cipher(2) compression(1) extensions<2>.
	if len(b) < 4+2+32+1 || b[0] != 2 {
		return false
	}
	b = b[4:]
	if [32]byte(b[2:34]) == helloRetry {
		return false
	}
	b = b[34:]
	sid := int(b[0])
	if len(b) < 1+sid+2+1+2 {
		return false
	}
	b = b[1+sid:]
	switch binary.BigEndian.Uint16(b) {
	case 0x1301, 0x1302, 0x1303, 0x1304: // AES-GCM, ChaCha20-Poly1305, AES-CCM: 16-byte tags
	default:
		return false
	}
	b = b[3:]
	el := int(binary.BigEndian.Uint16(b))
	b = b[2:]
	if el > len(b) {
		return false
	}
	b = b[:el]
	for len(b) >= 4 {
		typ, l := binary.BigEndian.Uint16(b), int(binary.BigEndian.Uint16(b[2:]))
		if 4+l > len(b) {
			return false
		}
		if typ == 43 { // supported_versions: the chosen one
			return l == 2 && binary.BigEndian.Uint16(b[4:]) == 0x0304
		}
		b = b[4+l:]
	}
	return false
}

// record accounts for the header of a record of n content bytes.
func (t *tunnel) record(up bool, typ byte, n int, now time.Time) {
	t.seq++
	size := n - tls13Overhead
	if !up {
		t.settle(settledRequest) // the server answered what the client sent last
		t.chain = true
		switch {
		case typ == recHandshake:
			t.answered = t.seq // the ClientHello's answer
		case typ != recApplicationData || size < frameSettingsAck:
			// not a frame
		default:
			if w, ok := serverWindows(size); ok && w <= maxServerWindows+t.windowCredit {
				// Control frames: they acknowledge w of the body's windows,
				// the rest may still come (#80).
				t.windowCredit = max(t.windowCredit-w, 0)
				return
			}
			t.lastResp, t.answered = t.seq, t.seq
			t.creditAnswered = true
		}
		return
	}
	if t.chain && t.framing == framingTLS13 && typ == recApplicationData &&
		now.Sub(t.lastDown) <= ackWindow && isControl(size) {
		t.pend.sizes[size/64] |= 1 << (size % 64)
		t.pend.at = now
		if t.acks[size] < ackConfirmations || t.refuted[size] {
			t.lastReq = t.seq // not known as an acknowledgement on this tunnel: a request
			t.pend.reqs[size/64] |= 1 << (size % 64)
		}
		return
	}
	switch gap := now.Sub(t.pend.at); {
	case gap >= drainQuiet:
		t.settle(settledAck)
	case gap <= requestBurst:
		t.settle(settledFollowed) // HEADERS, then DATA; or an acknowledgement, then the next request
	default:
		t.settle(settledUnknown)
	}
	t.chain = false
	t.lastReq = t.seq
	if t.creditAnswered {
		if now.Sub(t.firmAt) > requestBurst {
			t.windowCredit = 0 // a new request: the last one's body has been answered
		}
		t.creditAnswered = false
	}
	if typ == recApplicationData && size > maxControl { // a DATA record of a body, or a large HEADERS
		t.windowCredit += windowsPerChunk * ((size + windowChunk - 1) / windowChunk)
	}
	// A request while an earlier one has had no response: HTTP/2
	// multiplexing (the records of one request come together).
	if t.firm > t.answered && now.Sub(t.firmAt) > requestBurst {
		t.concurrent = true
	}
	t.firm, t.firmAt = t.seq, now
}

// How the acknowledgement candidates turned out.
type settled uint8

const (
	settledAck      settled = iota // the tunnel went quiet after them
	settledRequest                 // the server answered
	settledFollowed                // the client went on at once
	settledUnknown                 // the client's next record came soon, not at once
)

// settle records how the pending acknowledgement candidates turned out.
// When the server answers candidates some of which were taken for requests,
// those explain the answer: they are refuted, and the others — known
// acknowledgements that came along, an acknowledgement and then a request
// of a control frames' size, as curl sends after a slow response — start
// their confirmations over, as when followed at once. Only an answer to
// candidates all taken for acknowledgements refutes them all.
func (t *tunnel) settle(how settled) {
	reqs := t.pend.reqs != [2]uint64{}
	for i, bits := range t.pend.sizes {
		for ; bits != 0; bits &= bits - 1 {
			s := i*64 + mathbits.TrailingZeros64(bits)
			switch {
			case how == settledRequest && reqs && t.pend.reqs[i]&(1<<(s%64)) == 0:
				t.acks[s] = 0
			case how == settledRequest:
				t.refuted[s] = true
			case how == settledFollowed:
				t.acks[s] = 0
			case how == settledAck:
				t.acks[s] = min(t.acks[s]+1, ackConfirmations)
			}
		}
	}
	t.pend.sizes, t.pend.reqs = [2]uint64{}, [2]uint64{}
}

// idleAfterResponse reports whether the tunnel waits for its client's next
// request and has been quiet for at least quiet.
func (t *tunnel) idleAfterResponse(now time.Time, quiet time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.idle(now, quiet)
}

// claimIdle is idleAfterResponse that, when true, also stops the relay of
// anything more: the caller closes the tunnel.
func (t *tunnel) claimIdle(now time.Time, quiet time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closing = t.closing || t.idle(now, quiet)
	return t.closing
}

func (t *tunnel) idle(now time.Time, quiet time.Duration) bool {
	if t.passing > 0 || t.lastDown.IsZero() || now.Sub(t.lastDown) < quiet || now.Sub(t.lastUp) < quiet {
		return false
	}
	if t.framing != framingTLS13 {
		return t.downRead > t.upRead // the direction rule: the last read was the server's
	}
	return !t.concurrent && t.lastResp > t.lastReq && !t.up.halfway() && !t.down.halfway()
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

func (ts *tunnels) count() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.set)
}

// closeIdle closes the tunnels idle after a response; it returns how many.
func (ts *tunnels) closeIdle(now time.Time, quiet time.Duration) int {
	ts.mu.Lock()
	var idle []*tunnel
	for t := range ts.set {
		if t.claimIdle(now, quiet) {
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
