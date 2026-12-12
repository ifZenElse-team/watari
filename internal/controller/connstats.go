package controller

import (
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ifZenElse-team/watari/internal/connstats"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Connection statistics per server (#37).
//
// Every instance of 1.9.0 or later reports, per upstream, counters since it
// started (upstreams[].conn_stats, see internal/connstats). The controller
// keeps, per instance × upstream, the previous answer and the differences
// between consecutive answers in one-minute slots of a ring (an hour), and
// per upstream the same over two hours (the current and the previous hour).
// That is all its memory: a few hundred bytes per slot, no per-connection
// history. An instance that restarted (its counters went down, or its
// started_at changed) contributes what it counted since the restart.
//
// An instance that does not send the block (older than 1.9.0) is "no data":
// its tunnels have conn_stats null and it is listed in the server's
// instances_without_data, never counted as zeros.

const (
	connSlot       = time.Minute
	connShort      = 5  // minutes: last_5m
	connLong       = 60 // minutes: last_60m
	connPairRing   = connLong
	connServerRing = 2 * connLong // the previous hour too (a single server is compared with it)

	// The note "a server stands out" (connStandsOut).
	connMinConns     = 50   // connections in the hour, of the server and of each one it is compared with
	connMinAbnormal  = 5    // abnormal ends in the hour
	connAbnormalMin  = 0.02 // abnormal share floor
	connSlowP95Floor = 2.0  // seconds: p95 of the first byte floor
	connFactor       = 3.0  // times the baseline
)

// connKey is one instance × upstream.
type connKey struct{ instance, upstream string }

// connRing is per-minute sums of differences; minute[i] is the minute slot
// i holds (0: empty).
type connRing struct {
	minute []int64
	v      []connstats.Vec
}

func newConnRing(n int) *connRing {
	return &connRing{minute: make([]int64, n), v: make([]connstats.Vec, n)}
}

func (r *connRing) add(m int64, d *connstats.Vec) {
	i := int(m % int64(len(r.minute)))
	if r.minute[i] != m {
		r.minute[i], r.v[i] = m, connstats.Vec{}
	}
	r.v[i].Add(d)
}

// sum adds up the minutes from..to (inclusive); since is the earliest minute
// with data, false: no minute has data.
func (r *connRing) sum(from, to int64) (connstats.Vec, int64, bool) {
	var out connstats.Vec
	since, ok := int64(0), false
	for i, m := range r.minute {
		if m == 0 || m < from || m > to {
			continue
		}
		out.Add(&r.v[i])
		if !ok || m < since {
			since = m
		}
		ok = true
	}
	return out, since, ok
}

type connPair struct {
	prev     connstats.Vec
	started  time.Time // the instance's started_at of prev
	ring     *connRing
	total    connstats.Vec // differences since the controller first saw the pair: monotonic (metrics)
	lastSeen time.Time
}

type connServer struct {
	ring     *connRing
	lastSeen time.Time
}

// connTracker holds the windows. Its lock is taken under c.mu (observe from
// applyResult) and alone (view); it calls nothing outside.
type connTracker struct {
	mu      sync.Mutex
	started time.Time // the controller's start: an instance started later is counted from zero
	pairs   map[connKey]*connPair
	servers map[string]*connServer
}

func newConnTracker(started time.Time) *connTracker {
	return &connTracker{started: started, pairs: map[connKey]*connPair{}, servers: map[string]*connServer{}}
}

// setStarted sets the controller's start (before polling begins).
func (t *connTracker) setStarted(at time.Time) {
	t.mu.Lock()
	t.started = at
	t.mu.Unlock()
}

func minuteOf(t time.Time) int64 { return t.Unix() / int64(connSlot/time.Second) }

// observe takes one answer of an instance.
func (t *connTracker) observe(st *instanceStatus, at time.Time) {
	if t == nil || st == nil || st.Instance == "" {
		return
	}
	m := minuteOf(at)
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range st.Upstreams {
		u := &st.Upstreams[i]
		if u.ConnStats == nil {
			continue
		}
		v, ok := u.ConnStats.Vec()
		if !ok {
			continue
		}
		k := connKey{st.Instance, u.Name}
		p := t.pairs[k]
		var d connstats.Vec
		switch {
		case p == nil:
			p = &connPair{ring: newConnRing(connPairRing)}
			t.pairs[k] = p
			// First seen: counted only when the instance started after the
			// controller (everything it counted happened while we watched).
			if st.StartedAt.After(t.started) {
				d = v
			}
		case !st.StartedAt.Equal(p.started) || v.Less(&p.prev):
			d = v // restarted: what it counted since
		default:
			d = v.Sub(&p.prev)
		}
		p.prev, p.started, p.lastSeen = v, st.StartedAt, at
		p.ring.add(m, &d)
		p.total.Add(&d)
		s := t.servers[u.Name]
		if s == nil {
			s = &connServer{ring: newConnRing(connServerRing)}
			t.servers[u.Name] = s
		}
		s.ring.add(m, &d)
		s.lastSeen = at
	}
	t.gcLocked(at)
}

// gcLocked forgets pairs and servers whose windows are empty.
func (t *connTracker) gcLocked(now time.Time) {
	for k, p := range t.pairs {
		if now.Sub(p.lastSeen) > time.Duration(connPairRing+1)*connSlot {
			delete(t.pairs, k)
		}
	}
	for k, s := range t.servers {
		if now.Sub(s.lastSeen) > time.Duration(connServerRing+1)*connSlot {
			delete(t.servers, k)
		}
	}
}

// connWin is a window's sum; since: the earliest minute with data.
type connWin struct {
	v     connstats.Vec
	since time.Time
}

type connPairView struct {
	short, long *connWin
	total       connstats.Vec
}

type connServerView struct {
	short, long, prev *connWin
}

// connView is the windows as of a moment, for the report and metrics.
type connView struct {
	pairs   map[connKey]connPairView
	servers map[string]connServerView
}

func window(r *connRing, from, to int64) *connWin {
	v, since, ok := r.sum(from, to)
	if !ok {
		return nil
	}
	return &connWin{v: v, since: time.Unix(since*int64(connSlot/time.Second), 0).UTC()}
}

func (t *connTracker) view(now time.Time) connView {
	out := connView{pairs: map[connKey]connPairView{}, servers: map[string]connServerView{}}
	if t == nil {
		return out
	}
	m := minuteOf(now)
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, p := range t.pairs {
		out.pairs[k] = connPairView{short: window(p.ring, m-connShort+1, m), long: window(p.ring, m-connLong+1, m), total: p.total}
	}
	for k, s := range t.servers {
		out.servers[k] = connServerView{short: window(s.ring, m-connShort+1, m), long: window(s.ring, m-connLong+1, m),
			prev: window(s.ring, m-2*connLong+1, m-connLong)}
	}
	return out
}

// ConnStats is the connection statistics of a tunnel (tunnels[].conn_stats)
// or of a server over its instances (upstreams[].conn_stats). Null: no
// instance reports them (all are older than 1.9.0, or none is reachable).
type ConnStats struct {
	// Total: since the instances started (the sum of their counters; an
	// instance restart resets its part).
	Total ConnCounts `json:"total"`
	// Last5m, Last60m: over the last 5 and 60 minutes, from the
	// differences between polls (instance restarts accounted for); null:
	// no poll data in that window yet (a controller that has just started).
	Last5m  *ConnCounts `json:"last_5m"`
	Last60m *ConnCounts `json:"last_60m"`
	// Instances: the instances whose numbers are in total (servers only).
	Instances []string `json:"instances,omitempty"`
	// InstancesWithoutData: reachable instances with this server that do
	// not report connection statistics (an older version): not counted
	// (servers only).
	InstancesWithoutData []string `json:"instances_without_data,omitempty"`
	// StandsOut: the server stands out from the others (or from its own
	// previous hour) over the last hour; also a note in issues[]
	// (servers only; absent otherwise).
	StandsOut []ConnOutlier `json:"stands_out,omitempty"`
}

// ConnCounts are connection counters and their derived values.
type ConnCounts struct {
	// Since: the start of the window's data (windows only).
	Since *time.Time `json:"since,omitempty"`
	// Established: connections established through the tunnel.
	Established uint64 `json:"established"`
	// Abnormal: established connections that ended abnormally;
	// AbnormalByCause: by cause (reset, timeout, no_data, idle_timeout).
	Abnormal        uint64            `json:"abnormal"`
	AbnormalByCause map[string]uint64 `json:"abnormal_by_cause"`
	// AbnormalRatio: abnormal / established (null: no connections).
	AbnormalRatio *float64 `json:"abnormal_ratio"`
	// SlowFirstByte: connections whose first byte from the destination
	// came later than 8 s; SlowRatio: their share of those with a first
	// byte (null: none).
	SlowFirstByte uint64   `json:"slow_first_byte"`
	SlowRatio     *float64 `json:"slow_ratio"`
	// Estimates (seconds) from fixed buckets (0.1 … 30 s, linear within a
	// bucket; 30 means "30 or more"); null: no observations.
	ConnectP50Seconds        *float64 `json:"connect_p50_seconds"`
	ConnectP95Seconds        *float64 `json:"connect_p95_seconds"`
	FirstByteP50Seconds      *float64 `json:"first_byte_p50_seconds"`
	FirstByteP95Seconds      *float64 `json:"first_byte_p95_seconds"`
	ResponseHeaderP95Seconds *float64 `json:"response_header_p95_seconds"`
	// ResponseHeaders: plain HTTP requests timed; SlowResponseHeaders:
	// those whose response headers came later than 8 s.
	ResponseHeaders     uint64 `json:"response_headers"`
	SlowResponseHeaders uint64 `json:"slow_response_headers"`
}

// ConnOutlier is one way a server stands out.
type ConnOutlier struct {
	// Kind: abnormal (the share of abnormal ends) or slow (p95 of the time
	// to the first byte).
	Kind string `json:"kind"`
	// Basis: others (the median of the other servers) or previous_hour
	// (the server's own previous hour, when it is the only server with
	// enough connections).
	Basis    string  `json:"basis"`
	Value    float64 `json:"value"`    // the server's value (a share, or seconds)
	Baseline float64 `json:"baseline"` // what it is compared with
	Text     string  `json:"text"`
}

// Outlier kinds and bases.
const (
	ConnOutlierAbnormal = "abnormal"
	ConnOutlierSlow     = "slow"
	ConnBasisOthers     = "others"
	ConnBasisPrevHour   = "previous_hour"
)

// IssueConnStandsOut is the note kind of a server that stands out.
const IssueConnStandsOut = "server_stands_out"

func ratio(n, of uint64) *float64 {
	if of == 0 {
		return nil
	}
	return ptrF(math.Round(float64(n)/float64(of)*10000) / 10000)
}

func quant(v *connstats.Vec, h int, q float64) *float64 {
	x, ok := v.Quantile(h, q)
	if !ok {
		return nil
	}
	return ptrF(math.Round(x*1000) / 1000)
}

func countsOf(v *connstats.Vec, since *time.Time) ConnCounts {
	c := ConnCounts{Since: since, Established: v.Established(), Abnormal: v.AbnormalTotal(),
		AbnormalByCause: make(map[string]uint64, len(connstats.Causes)),
		SlowFirstByte:   v.Slow(connstats.HistFirstByte),
		ResponseHeaders: v.Count(connstats.HistResponseHeader), SlowResponseHeaders: v.Slow(connstats.HistResponseHeader)}
	for i, cause := range connstats.Causes {
		c.AbnormalByCause[cause] = v.Abnormal(i)
	}
	c.AbnormalRatio = ratio(c.Abnormal, c.Established)
	c.SlowRatio = ratio(c.SlowFirstByte, v.Count(connstats.HistFirstByte))
	c.ConnectP50Seconds = quant(v, connstats.HistConnect, .5)
	c.ConnectP95Seconds = quant(v, connstats.HistConnect, .95)
	c.FirstByteP50Seconds = quant(v, connstats.HistFirstByte, .5)
	c.FirstByteP95Seconds = quant(v, connstats.HistFirstByte, .95)
	c.ResponseHeaderP95Seconds = quant(v, connstats.HistResponseHeader, .95)
	return c
}

func winCounts(w *connWin) *ConnCounts {
	if w == nil {
		return nil
	}
	since := w.since
	c := countsOf(&w.v, &since)
	return &c
}

// CellConn is the connection statistics of a matrix cell over the last hour
// (matrix[instance][upstream].conn; absent: no data).
type CellConn struct {
	Established         uint64   `json:"established"`
	Abnormal            uint64   `json:"abnormal"`
	SlowFirstByte       uint64   `json:"slow_first_byte"`
	FirstByteP95Seconds *float64 `json:"first_byte_p95_seconds"`
}

// applyConnStats fills conn_stats of the tunnels, the servers and the matrix
// cells, and adds a note for a server that stands out.
func applyConnStats(rep *Report, in buildInput) {
	l := rep.Lang()
	byName := map[string]*instanceStatus{}
	for _, r := range in.rows {
		if r.t.status != nil && r.fresh {
			if n := r.t.status.Instance; n != "" {
				byName[n] = r.t.status
			}
		}
	}
	type agg struct {
		total   connstats.Vec
		with    []string
		without []string
	}
	aggs := map[string]*agg{}
	for i := range rep.Tunnels {
		tr := &rep.Tunnels[i]
		st := byName[tr.Instance]
		if st == nil || tr.Stale {
			continue
		}
		u := findUp(st, tr.Upstream)
		if u == nil {
			continue
		}
		a := aggs[tr.Upstream]
		if a == nil {
			a = &agg{}
			aggs[tr.Upstream] = a
		}
		var v connstats.Vec
		ok := u.ConnStats != nil
		if ok {
			v, ok = u.ConnStats.Vec()
		}
		if !ok {
			a.without = append(a.without, tr.Instance)
			continue
		}
		a.total.Add(&v)
		a.with = append(a.with, tr.Instance)
		pv := in.conn.pairs[connKey{tr.Instance, tr.Upstream}]
		cs := &ConnStats{Total: countsOf(&v, nil), Last5m: winCounts(pv.short), Last60m: winCounts(pv.long)}
		tr.ConnStats = cs
		if row, ok := rep.Matrix[tr.Instance]; ok {
			if cell, ok := row[tr.Upstream]; ok {
				cc := &CellConn{}
				if pv.long != nil {
					cc.Established, cc.Abnormal = pv.long.v.Established(), pv.long.v.AbnormalTotal()
					cc.SlowFirstByte = pv.long.v.Slow(connstats.HistFirstByte)
					cc.FirstByteP95Seconds = quant(&pv.long.v, connstats.HistFirstByte, .95)
				}
				cell.Conn = cc
				row[tr.Upstream] = cell
			}
		}
	}
	for i := range rep.Upstreams {
		ur := &rep.Upstreams[i]
		a := aggs[ur.Name]
		if a == nil || len(a.with) == 0 {
			continue
		}
		sv := in.conn.servers[ur.Name]
		slices.Sort(a.with)
		slices.Sort(a.without)
		ur.ConnStats = &ConnStats{Total: countsOf(&a.total, nil), Last5m: winCounts(sv.short), Last60m: winCounts(sv.long),
			Instances: a.with, InstancesWithoutData: a.without}
	}
	for _, o := range standsOut(in.conn.servers) {
		for i := range rep.Upstreams {
			ur := &rep.Upstreams[i]
			if ur.Name != o.server || ur.ConnStats == nil {
				continue
			}
			m := o.message()
			ur.ConnStats.StandsOut = append(ur.ConnStats.StandsOut, ConnOutlier{Kind: o.kind, Basis: o.basis,
				Value: round4(o.value), Baseline: round4(o.baseline), Text: m.In(l)})
			rep.addM(SeverityNote, IssueConnStandsOut, m, nil, []string{o.server})
		}
	}
}

func round4(v float64) float64 { return math.Round(v*10000) / 10000 }

// outlier is a server that stands out.
type outlier struct {
	server, kind, basis string
	value, baseline     float64
	n, of               uint64 // abnormal: the abnormal ends and the connections
}

func (o outlier) message() i18n.Message {
	switch {
	case o.kind == ConnOutlierAbnormal && o.basis == ConnBasisOthers:
		return i18n.M("connstats.note.abnormal_others", "upstream", o.server, "share", percent(o.value),
			"abnormal", i18n.Number(o.n), "total", i18n.Number(o.of), "baseline", percent(o.baseline))
	case o.kind == ConnOutlierAbnormal:
		return i18n.M("connstats.note.abnormal_previous", "upstream", o.server, "share", percent(o.value),
			"abnormal", i18n.Number(o.n), "total", i18n.Number(o.of), "baseline", percent(o.baseline))
	case o.basis == ConnBasisOthers:
		return i18n.M("connstats.note.slow_others", "upstream", o.server, "p95", seconds(o.value), "baseline", seconds(o.baseline))
	default:
		return i18n.M("connstats.note.slow_previous", "upstream", o.server, "p95", seconds(o.value), "baseline", seconds(o.baseline))
	}
}

// percent is a share rendered as a percentage with one decimal.
type percent float64

// Localize implements i18n.Localizer.
func (p percent) Localize(l i18n.Lang) string { return i18n.FormatFloat(l, float64(p)*100, 1) + "%" }

// seconds is a duration in seconds rendered with one decimal.
type seconds float64

// Localize implements i18n.Localizer.
func (s seconds) Localize(l i18n.Lang) string {
	return i18n.T(l, "connstats.seconds", "n", i18n.FormatFloat(l, float64(s), 1))
}

// connStat is what the note rule compares, of one server over an hour.
type connStat struct {
	conns, abnormal, firstBytes uint64
	share, p95                  float64
}

func statOf(w *connWin) (connStat, bool) {
	if w == nil {
		return connStat{}, false
	}
	s := connStat{conns: w.v.Established(), abnormal: w.v.AbnormalTotal(), firstBytes: w.v.Count(connstats.HistFirstByte)}
	if s.conns > 0 {
		s.share = float64(s.abnormal) / float64(s.conns)
	}
	s.p95, _ = w.v.Quantile(connstats.HistFirstByte, .95)
	return s, s.conns >= connMinConns
}

func median(xs []float64) float64 {
	sort.Float64s(xs)
	n := len(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

// standsOut applies the note rule over the last hour. A server stands out
//
//   - by abnormal ends: its share of established connections that ended
//     abnormally is at least connAbnormalMin (2%), at least connMinAbnormal (5)
//     of them, and at least connFactor (3) times the baseline;
//   - by slowness: the p95 of its time to the first byte is at least
//     connSlowP95Floor (2 s) and at least 3 times the baseline (with at
//     least connMinConns first bytes);
//
// when it had at least connMinConns (50) connections in the hour. The
// baseline is the median of the other servers with at least as many
// connections; with no such other server, the server's own previous hour
// (with at least as many connections); otherwise nothing is said. The note
// never changes the verdict.
func standsOut(servers map[string]connServerView) []outlier {
	cur := map[string]connStat{}
	names := make([]string, 0, len(servers))
	for name, sv := range servers {
		if s, ok := statOf(sv.long); ok {
			cur[name] = s
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var out []outlier
	for _, name := range names {
		s := cur[name]
		var shares, p95s []float64
		for _, other := range names {
			if other != name {
				shares = append(shares, cur[other].share)
				if cur[other].firstBytes >= connMinConns {
					p95s = append(p95s, cur[other].p95)
				}
			}
		}
		basis := ConnBasisOthers
		var baseShare, baseP95 float64
		haveShare, haveP95 := len(shares) > 0, len(p95s) > 0
		if haveShare {
			baseShare = median(shares)
		}
		if haveP95 {
			baseP95 = median(p95s)
		}
		if !haveShare {
			prev, ok := statOf(servers[name].prev)
			if !ok {
				continue
			}
			basis, baseShare, haveShare = ConnBasisPrevHour, prev.share, true
			baseP95, haveP95 = prev.p95, prev.firstBytes >= connMinConns
		}
		if haveShare && s.abnormal >= connMinAbnormal && s.share >= connAbnormalMin && s.share >= connFactor*baseShare {
			out = append(out, outlier{server: name, kind: ConnOutlierAbnormal, basis: basis, value: s.share, baseline: baseShare,
				n: s.abnormal, of: s.conns})
		}
		if haveP95 && s.firstBytes >= connMinConns && s.p95 >= connSlowP95Floor && s.p95 >= connFactor*baseP95 {
			out = append(out, outlier{server: name, kind: ConnOutlierSlow, basis: basis, value: s.p95, baseline: baseP95})
		}
	}
	return out
}

// optSeconds renders an estimate in seconds ("—": none).
func optSeconds(l i18n.Lang, p *float64) string {
	if p == nil {
		return "—"
	}
	return seconds(*p).Localize(l)
}

// ConnSummary is one line about connection counters in language l (the
// text view and the web UI).
func ConnSummary(l i18n.Lang, c *ConnCounts) string {
	if c == nil {
		return "—"
	}
	share := "—"
	if c.AbnormalRatio != nil {
		share = percent(*c.AbnormalRatio).Localize(l)
	}
	var parts []string
	for _, cause := range connstats.Causes {
		n := c.AbnormalByCause[cause]
		if n == 0 {
			continue
		}
		switch cause {
		case connstats.CauseReset:
			parts = append(parts, i18n.T(l, "connstats.cause.reset", "n", i18n.Number(n)))
		case connstats.CauseTimeout:
			parts = append(parts, i18n.T(l, "connstats.cause.timeout", "n", i18n.Number(n)))
		case connstats.CauseNoData:
			parts = append(parts, i18n.T(l, "connstats.cause.no_data", "n", i18n.Number(n)))
		default:
			parts = append(parts, i18n.T(l, "connstats.cause.idle", "n", i18n.Number(n)))
		}
	}
	causes := ""
	if len(parts) > 0 {
		causes = i18n.T(l, "connstats.summary.causes", "list", strings.Join(parts, ", "))
	}
	s := i18n.T(l, "connstats.summary", "established", i18n.Number(c.Established), "n", c.Established,
		"abnormal", i18n.Number(c.Abnormal), "share", share, "causes", causes,
		"first_byte", optSeconds(l, c.FirstByteP95Seconds), "slow", i18n.Number(c.SlowFirstByte),
		"connect", optSeconds(l, c.ConnectP95Seconds))
	if c.ResponseHeaders > 0 {
		s += i18n.T(l, "connstats.summary.http", "p95", optSeconds(l, c.ResponseHeaderP95Seconds), "slow", i18n.Number(c.SlowResponseHeaders))
	}
	return s
}

// writeConnStats adds the connection statistics of a server to the text
// view (indented under its line).
func writeConnStats(b *strings.Builder, l i18n.Lang, cs *ConnStats) {
	if cs == nil {
		return
	}
	if cs.Last60m != nil {
		b.WriteString("      " + i18n.T(l, "connstats.text.last_hour", "summary", ConnSummary(l, cs.Last60m)) + "\n")
	} else {
		b.WriteString("      " + i18n.T(l, "connstats.text.total", "summary", ConnSummary(l, &cs.Total)) + "\n")
	}
	if len(cs.InstancesWithoutData) > 0 {
		b.WriteString("      " + i18n.T(l, "connstats.text.no_data", "instances", strings.Join(cs.InstancesWithoutData, ", ")) + "\n")
	}
}
