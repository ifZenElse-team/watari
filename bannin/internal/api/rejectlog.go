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
// reported once at the end of the period. The metric
// bannin_rejected_total{reason="source"} still counts every connection.
type rejectLog struct {
	log    *slog.Logger
	window time.Duration
	// after schedules the end of a period (time.AfterFunc; replaced in tests).
	after func(time.Duration, func())

	mu         sync.Mutex
	open       bool // a period is running
	seen       map[netip.Addr]struct{}
	untracked  int // connections of addresses beyond rejectTrackedSources
	logged     int // records written in this period
	suppressed int // connections without a record in this period
}

func newRejectLog(log *slog.Logger) *rejectLog {
	return &rejectLog{log: log, window: rejectWindow, after: func(d time.Duration, f func()) { time.AfterFunc(d, f) }}
}

// reject records one closed connection. remote is the address as the
// listener reports it; addr is its parsed form (the zero value when it could
// not be parsed).
func (l *rejectLog) reject(remote string, addr netip.Addr) {
	addr = addr.Unmap()
	l.mu.Lock()
	if !l.open {
		l.open, l.seen = true, map[netip.Addr]struct{}{}
		l.after(l.window, l.flush)
	}
	_, known := l.seen[addr]
	switch {
	case known:
	case len(l.seen) < rejectTrackedSources:
		l.seen[addr] = struct{}{}
	default:
		l.untracked++
	}
	first := !known && l.logged < rejectLoggedSources
	if first {
		l.logged++
	} else {
		l.suppressed++
	}
	l.mu.Unlock()
	if first {
		l.log.Warn("rejected: source address not allowed", "remote", remote)
	}
}

// flush ends the period: one summary record when some connections had no
// record of their own.
func (l *rejectLog) flush() {
	l.mu.Lock()
	suppressed, sources, more := l.suppressed, len(l.seen), l.untracked > 0
	l.open, l.seen, l.untracked, l.logged, l.suppressed = false, nil, 0, 0, 0
	l.mu.Unlock()
	if suppressed == 0 {
		return
	}
	args := []any{"connections", suppressed, "sources", sources, "period", l.window.String()}
	if more {
		args = append(args, "sources_at_least", true)
	}
	l.log.Warn("rejected: source address not allowed: more connections without a record of their own", args...)
}
