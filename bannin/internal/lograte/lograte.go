// Package lograte limits repeated log records: the same refusal of the same
// client (a refused handshake, a request outside the client's sources or
// clusters, a refused slot) is one record per key and window, the next one
// carrying how many were left out in between. A controller asks a refusing
// agent again every few seconds while a person registers it; without this,
// every attempt would be a WARN of its own. Metrics still count every one.
//
// Sources bounds the records of one source address across keys: a key the
// peer chooses (the fingerprint of a fresh self-signed key on every
// handshake) is new every time, so the per-key limit alone does not bound
// what one address can write.
package lograte

import (
	"sync"
	"time"
)

// Window is the shortest interval between two records of one key.
const Window = time.Minute

// maxKeys bounds the memory: a hard cap on the keys (or sources) tracked.
// When the table is full, the entries not logged within a window are
// forgotten (their next record is a first one again), at most once every
// sweepEvery; a key that still does not fit is not tracked and its record
// is left out (Limiter.OnFull reports how many).
const maxKeys = 4096

// sweepEvery is the shortest interval between two sweeps of a full table:
// a sweep scans the whole table under the lock, so a stream of new keys
// against a full table of fresh entries costs no scan per record.
const sweepEvery = 10 * time.Second

// Limiter decides which records of a key are written.
type Limiter struct {
	// Now is the clock (replaced in tests).
	Now func() time.Time
	// OnFull, if set, is told how many records were left out because the
	// table was full (their keys could not be tracked): at the first such
	// record and then at most once a Window, with the number since the
	// previous call. It runs outside the limiter's lock.
	OnFull func(dropped int)

	mu      sync.Mutex
	keys    map[string]*entry
	sweptAt time.Time
	full    fullCount
}

type entry struct {
	at      time.Time // the last record written
	skipped int       // records left out since
}

// fullCount counts the records of keys that did not fit.
type fullCount struct {
	n          int       // not reported yet
	reportedAt time.Time // the last report (OnFull)
}

// New returns a limiter on the real clock.
func New() *Limiter { return &Limiter{Now: time.Now} }

// Allow reports whether a record of key is written now and, if so, how many
// records of that key were left out since the previous one. A nil limiter
// writes everything.
func (l *Limiter) Allow(key string) (bool, int) {
	if l == nil {
		return true, 0
	}
	now := l.Now()
	l.mu.Lock()
	if l.keys == nil {
		l.keys = map[string]*entry{}
	}
	e, ok := l.keys[key]
	if ok && now.Sub(e.at) < Window {
		e.skipped++
		l.mu.Unlock()
		return false, 0
	}
	if !ok && len(l.keys) >= maxKeys && !sweep(l.keys, maxKeys, &l.sweptAt, now, func(e *entry) time.Time { return e.at }) {
		report := l.full.add(now)
		onFull := l.OnFull
		l.mu.Unlock()
		if report > 0 && onFull != nil {
			onFull(report)
		}
		return false, 0
	}
	skipped := 0
	if ok {
		skipped = e.skipped
	}
	l.keys[key] = &entry{at: now}
	l.mu.Unlock()
	return true, skipped
}

// add counts one record that did not fit and returns the number to report
// now (0: not yet).
func (c *fullCount) add(now time.Time) int {
	c.n++
	if !c.reportedAt.IsZero() && now.Sub(c.reportedAt) < Window {
		return 0
	}
	n := c.n
	c.n, c.reportedAt = 0, now
	return n
}

// sweep makes room in a full table (limit entries): it removes the entries
// whose window (from since) has passed, at most once every sweepEvery. It
// reports whether the table has room now.
func sweep[V any](m map[string]V, limit int, sweptAt *time.Time, now time.Time, since func(V) time.Time) bool {
	if now.Sub(*sweptAt) < sweepEvery {
		return false
	}
	*sweptAt = now
	for k, v := range m {
		if now.Sub(since(v)) >= Window {
			delete(m, k)
		}
	}
	return len(m) < limit
}

// PerSource is how many records one source writes within a Window
// (Sources).
const PerSource = 5

// Sources bounds the records of each source address: the first PerSource
// within a window of that source are written, then one summary record for
// the rest of the window, then nothing until the window ends; the next
// record written carries how many were left out. Sources that do not fit
// in the table (maxKeys, one entry of it kept for them) share one budget,
// the source "" (that of records without a known source too).
type Sources struct {
	// Now is the clock (replaced in tests).
	Now func() time.Time

	mu      sync.Mutex
	srcs    map[string]*source
	sweptAt time.Time
}

type source struct {
	start      time.Time // the window of this source began
	written    int       // records written in it
	summarized bool      // its summary record is written
	left       int       // records left out, not reported yet
}

// Verdict is what to do with one record of a source.
type Verdict struct {
	// Write: write the record. Left is how many records of this source
	// were left out (beyond PerSource) since the last record written.
	Write bool
	Left  int
	// Summary: write one summary record in place of this one (the source
	// is over PerSource in this window; the rest of the window is left out).
	Summary bool
}

// NewSources returns a source limiter on the real clock.
func NewSources() *Sources { return &Sources{Now: time.Now} }

// Take decides about one record of source src ("" when unknown). A nil
// Sources writes everything.
func (s *Sources) Take(src string) Verdict {
	if s == nil {
		return Verdict{Write: true}
	}
	now := s.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.srcs == nil {
		s.srcs = map[string]*source{}
	}
	e, ok := s.srcs[src]
	if !ok && src != "" && len(s.srcs) >= maxKeys-1 && !sweep(s.srcs, maxKeys-1, &s.sweptAt, now, func(e *source) time.Time { return e.start }) {
		src = ""
		e, ok = s.srcs[src]
	}
	if !ok {
		e = &source{start: now}
		s.srcs[src] = e
	}
	if now.Sub(e.start) >= Window {
		e.start, e.written, e.summarized = now, 0, false
	}
	if e.written < PerSource {
		e.written++
		v := Verdict{Write: true, Left: e.left}
		e.left = 0
		return v
	}
	e.left++
	if !e.summarized {
		e.summarized = true
		return Verdict{Summary: true}
	}
	return Verdict{}
}
