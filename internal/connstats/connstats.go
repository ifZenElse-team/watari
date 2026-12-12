// Package connstats is the connection statistics of a server (upstream):
// connections established through its tunnel, those that ended abnormally
// after being established, by cause, and fixed-bucket histograms of the time
// to establish a connection, of the time to the first byte from the
// destination and of the response-header time of plain HTTP requests.
//
// An instance keeps one Recorder per upstream and reports its Stats in
// /status (upstreams[].conn_stats); the controller subtracts consecutive
// answers into per-minute windows (Vec). Everything is counters: there is no
// per-connection history anywhere, and the buckets are fixed, so that
// answers of different instances (and of an instance before and after a
// restart) add up.
package connstats

import (
	"math"
	"sync/atomic"
	"time"
)

// Buckets are the upper bounds of every histogram, in seconds. They are part
// of the /status contract: a reader adds up only histograms with the same
// bounds (Stats.Vec refuses others).
var Buckets = []float64{0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 30}

// nb is the number of counters of a histogram: the buckets and the overflow
// (above the last bound).
const nb = 10

// SlowAfter is the bound above which a first byte or response headers count
// as slow (one of Buckets).
const SlowAfter = 8.0

// slowFrom is the index of the first bucket above SlowAfter.
const slowFrom = 7

// Causes of an abnormal end of an established connection (machine values:
// the cause metric label and the keys of abnormal in /status). Only what
// the proxy can know is counted: the end of a stream that had data in both
// directions cannot be told from a normal close and is not counted.
const (
	// CauseReset: the destination side reset the connection (RST, or a
	// write into a connection it had closed).
	CauseReset = "reset"
	// CauseTimeout: the TCP stack gave up (retransmission or keepalive
	// timeout), not the proxy's own idle timeout.
	CauseTimeout = "timeout"
	// CauseNoData: the connection ended without a single byte from the
	// destination after the client had sent data (EOF before any payload,
	// a client that gave up waiting, the idle timeout before an answer).
	CauseNoData = "no_data"
	// CauseIdle: closed by proxy.idle_timeout after data had come from the
	// destination.
	CauseIdle = "idle_timeout"
)

// Causes lists every cause in a stable order.
var Causes = []string{CauseReset, CauseTimeout, CauseNoData, CauseIdle}

// CauseIndex is the position of cause in Causes; -1: unknown.
func CauseIndex(cause string) int {
	for i, c := range Causes {
		if c == cause {
			return i
		}
	}
	return -1
}

// Histogram is a lock-free fixed-bucket histogram (Buckets).
type Histogram struct {
	counts [nb]atomic.Uint64
	sumUs  atomic.Uint64 // microseconds
}

// Observe records one duration (a negative one counts as zero).
func (h *Histogram) Observe(d time.Duration) {
	d = max(d, 0)
	s := d.Seconds()
	i := 0
	for i < len(Buckets) && s > Buckets[i] {
		i++
	}
	h.counts[i].Add(1)
	h.sumUs.Add(uint64(d.Microseconds())) //nolint:gosec // d >= 0
}

// Snapshot is the histogram's current state.
func (h *Histogram) Snapshot() Hist {
	out := Hist{Buckets: Buckets, Counts: make([]uint64, nb)}
	for i := range h.counts {
		out.Counts[i] = h.counts[i].Load()
		out.Count += out.Counts[i]
	}
	out.SumSeconds = float64(h.sumUs.Load()) / 1e6
	return out
}

// Hist is a histogram in /status.
type Hist struct {
	// Buckets: upper bounds in seconds.
	Buckets []float64 `json:"buckets"`
	// Counts: observations per bucket, not cumulative: counts[i] are those
	// above buckets[i-1] and at most buckets[i]; the last one (one more
	// than the bounds) those above the last bound.
	Counts     []uint64 `json:"counts"`
	Count      uint64   `json:"count"`
	SumSeconds float64  `json:"sum_seconds"`
}

// Stats is the block upstreams[].conn_stats of an instance's /status:
// counters since the instance started.
type Stats struct {
	// Established: connections established through the tunnel (the same
	// number as connections_total).
	Established uint64 `json:"established"`
	// Abnormal: established connections that ended abnormally, by cause
	// (every cause is present).
	Abnormal map[string]uint64 `json:"abnormal"`
	// Connect: the time to establish a connection through the tunnel (the
	// far-side name resolution and the TCP handshake with the destination).
	Connect Hist `json:"connect_seconds"`
	// FirstByte: the time from the first bytes of the client (or from the
	// connection, when the destination speaks first) to the first byte
	// from the destination.
	FirstByte Hist `json:"first_byte_seconds"`
	// ResponseHeader: plain HTTP requests (not CONNECT), the time from the
	// request written to the first byte of the response.
	ResponseHeader Hist `json:"response_header_seconds"`
}

// Recorder counts the connections of one upstream; safe for concurrent use.
type Recorder struct {
	established    atomic.Uint64
	abnormal       [4]atomic.Uint64
	connect        Histogram
	firstByte      Histogram
	responseHeader Histogram
}

// Established records a connection established in d.
func (r *Recorder) Established(d time.Duration) {
	r.established.Add(1)
	r.connect.Observe(d)
}

// FirstByte records the time to the first byte from the destination.
func (r *Recorder) FirstByte(d time.Duration) { r.firstByte.Observe(d) }

// ResponseHeader records the response-header time of a plain HTTP request.
func (r *Recorder) ResponseHeader(d time.Duration) { r.responseHeader.Observe(d) }

// Ended records an abnormal end (an unknown cause is ignored).
func (r *Recorder) Ended(cause string) {
	if i := CauseIndex(cause); i >= 0 {
		r.abnormal[i].Add(1)
	}
}

// Stats is the recorder's current state.
func (r *Recorder) Stats() Stats {
	s := Stats{Established: r.established.Load(), Abnormal: make(map[string]uint64, len(Causes)),
		Connect: r.connect.Snapshot(), FirstByte: r.firstByte.Snapshot(), ResponseHeader: r.responseHeader.Snapshot()}
	for i, c := range Causes {
		s.Abnormal[c] = r.abnormal[i].Load()
	}
	return s
}

// Vec is Stats as a flat array of counters, for arithmetic: established,
// the causes, then each histogram's buckets and its sum in microseconds.
type Vec [vecLen]uint64

const (
	offCauses = 1
	offHists  = offCauses + 4
	histLen   = nb + 1 // buckets and the sum
	vecLen    = offHists + 3*histLen
)

// Histogram positions in a Vec.
const (
	HistConnect = iota
	HistFirstByte
	HistResponseHeader
)

// Vec converts the block; false: its buckets are not Buckets (an instance
// of another version), and it cannot be added to others.
func (s *Stats) Vec() (Vec, bool) {
	var v Vec
	v[0] = s.Established
	for i, c := range Causes {
		v[offCauses+i] = s.Abnormal[c]
	}
	for i, h := range []*Hist{&s.Connect, &s.FirstByte, &s.ResponseHeader} {
		if !sameBuckets(h.Buckets) || len(h.Counts) != nb {
			return Vec{}, false
		}
		off := offHists + i*histLen
		copy(v[off:off+nb], h.Counts)
		v[off+nb] = uint64(math.Round(max(h.SumSeconds, 0) * 1e6))
	}
	return v, true
}

func sameBuckets(b []float64) bool {
	if len(b) != len(Buckets) {
		return false
	}
	for i := range b {
		if b[i] != Buckets[i] {
			return false
		}
	}
	return true
}

// Less reports that some counter of v is below the same counter of p: the
// instance restarted (its counters began again) between the two answers.
func (v *Vec) Less(p *Vec) bool {
	for i := range v {
		if v[i] < p[i] {
			return true
		}
	}
	return false
}

// Sub is v - p (counter by counter; the caller checks Less first).
func (v *Vec) Sub(p *Vec) Vec {
	var out Vec
	for i := range v {
		out[i] = v[i] - p[i]
	}
	return out
}

// Add adds d to v.
func (v *Vec) Add(d *Vec) {
	for i := range v {
		v[i] += d[i]
	}
}

// IsZero reports that nothing was counted.
func (v *Vec) IsZero() bool { return *v == Vec{} }

// Established is the number of established connections.
func (v *Vec) Established() uint64 { return v[0] }

// Abnormal is the number of abnormal ends of a cause (index in Causes).
func (v *Vec) Abnormal(i int) uint64 { return v[offCauses+i] }

// AbnormalTotal is the number of abnormal ends of all causes.
func (v *Vec) AbnormalTotal() uint64 {
	var n uint64
	for i := range Causes {
		n += v[offCauses+i]
	}
	return n
}

// Buckets returns histogram h's per-bucket counts (nb of them, the last is
// the overflow) and its sum in seconds.
func (v *Vec) Buckets(h int) ([]uint64, float64) {
	off := offHists + h*histLen
	return v[off : off+nb], float64(v[off+nb]) / 1e6
}

// Count is the number of observations of histogram h.
func (v *Vec) Count(h int) uint64 {
	b, _ := v.Buckets(h)
	var n uint64
	for _, c := range b {
		n += c
	}
	return n
}

// Slow is the number of observations of histogram h above SlowAfter.
func (v *Vec) Slow(h int) uint64 {
	b, _ := v.Buckets(h)
	var n uint64
	for _, c := range b[slowFrom:] {
		n += c
	}
	return n
}

// Quantile estimates the q-quantile of histogram h in seconds, linearly
// within the bucket (from 0 for the first one); an estimate that falls above
// the last bound is the last bound. false: no observations.
func (v *Vec) Quantile(h int, q float64) (float64, bool) {
	b, _ := v.Buckets(h)
	total := v.Count(h)
	if total == 0 {
		return 0, false
	}
	rank := q * float64(total)
	var cum float64
	for i, c := range b {
		if c == 0 {
			continue
		}
		if cum+float64(c) >= rank {
			if i >= len(Buckets) {
				return Buckets[len(Buckets)-1], true
			}
			lo := 0.0
			if i > 0 {
				lo = Buckets[i-1]
			}
			return lo + (Buckets[i]-lo)*(rank-cum)/float64(c), true
		}
		cum += float64(c)
	}
	return Buckets[len(Buckets)-1], true
}
