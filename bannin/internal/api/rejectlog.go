package api

import (
	"log/slog"
	"net/netip"
	"sync"
	"time"
)

// Limits of the log of connections from addresses that are not allowed. The
// API port is public: every scanner connection would otherwise be a WARN
// record of its own.
const (
	// rejectWindow — the period of one summary.
	rejectWindow = time.Minute
	// rejectLoggedSources — how many distinct addresses get a record of
	// their own within one period.
	rejectLoggedSources = 10
	// rejectTrackedSources bounds the memory of one period.
	rejectTrackedSources = 4096
)

// rejectLog writes the log of connections closed by the source filter: the
// first connection of an address within a period is a record of its own (for
// at most rejectLoggedSources addresses), everything else is counted and
// reported once at the end of the period, with the times the period covers.
// An address refused in the previous period too (a cluster that awaits its
// registration asks again every few seconds) gets no record of its own
// again: its connections go into the summary, so a steady stream of one
// address is one record a minute.
// Connections from an address that the config admits by the end of the
// period (a client registered in the meantime) are left out of the summary:
// they were refused before the change, and the summary would read as a fresh
// refusal of a client that already works. The metric
// bannin_rejected_total{reason="source"} still counts every connection.
type rejectLog struct {
	log    *slog.Logger
	window time.Duration
	// after schedules the end of a period (time.AfterFunc; replaced in tests).
	after func(time.Duration, func())
	// now is the clock (replaced in tests).
	now func() time.Time
	// admitted reports whether the current config admits an address; nil —
	// nothing is admitted.
	admitted func(netip.Addr) bool
	// onFlush runs at the end of every period (the list of recently refused
	// addresses writes what it holds back); nil — nothing. Set before the
	// listener serves.
	onFlush func()

	mu    sync.Mutex
	open  bool      // a period is running
	start time.Time // when the period started (its first refused connection)
	// seen holds, per address of this period, the connections without a
	// record of their own.
	seen      map[netip.Addr]int
	untracked int // connections of addresses beyond rejectTrackedSources
	logged    int // records written in this period
	// prev holds the addresses of the previous period and end when it
	// ended: an address of a period that ended just before this one started
	// gets no record of its own.
	prev map[netip.Addr]bool
	end  time.Time
}

func newRejectLog(log *slog.Logger) *rejectLog {
	return &rejectLog{log: log, window: rejectWindow, now: time.Now,
		after: func(d time.Duration, f func()) { time.AfterFunc(d, f) }}
}

// reject records one closed connection. remote is the address as the
// listener reports it; addr is its parsed form (the zero value when it could
// not be parsed).
func (l *rejectLog) reject(remote string, addr netip.Addr) {
	addr = addr.Unmap()
	l.mu.Lock()
	if !l.open {
		l.open, l.start, l.seen = true, l.now(), map[netip.Addr]int{}
		if l.start.Sub(l.end) > l.window {
			l.prev = nil // a quiet period in between: a new stream
		}
		l.after(l.window, l.flush)
	}
	n, known := l.seen[addr]
	first := !known && l.logged < rejectLoggedSources && !l.prev[addr]
	switch {
	case first:
		l.logged++
		l.seen[addr] = 0
	case known:
		l.seen[addr] = n + 1
	case len(l.seen) < rejectTrackedSources:
		l.seen[addr] = 1
	default:
		l.untracked++
	}
	l.mu.Unlock()
	if first {
		l.log.Warn("rejected: source address not allowed", "remote", remote)
	}
}

// flush ends the period: one summary record of the connections that had no
// record of their own, unless there are none (or all of them came from
// addresses admitted by now).
func (l *rejectLog) flush() {
	l.mu.Lock()
	seen, untracked, start := l.seen, l.untracked, l.start
	l.open, l.seen, l.untracked, l.logged = false, nil, 0, 0
	l.prev, l.end = make(map[netip.Addr]bool, len(seen)), l.now()
	for a := range seen {
		l.prev[a] = true
	}
	admitted, onFlush := l.admitted, l.onFlush
	l.mu.Unlock()
	if onFlush != nil {
		onFlush()
	}
	connections, sources := untracked, 0
	for a, n := range seen {
		if n == 0 || (admitted != nil && admitted(a)) {
			continue
		}
		connections += n
		sources++
	}
	if connections == 0 {
		return
	}
	end := l.now()
	args := []any{"connections", connections, "sources", sources,
		"from", start.UTC().Format(time.RFC3339), "to", end.UTC().Format(time.RFC3339)}
	if untracked > 0 {
		args = append(args, "sources_at_least", true)
	}
	l.log.Warn("rejected: source address not allowed: further connections in this period, not logged one by one", args...)
}
