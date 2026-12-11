package webui

import (
	"net/netip"
	"sync"
	"time"
)

// Login attempt limits.
//
//   - Per client address (IPv6 — per /64 network): the first freeFails
//     failures have no delay, then the pause doubles (1 s, 2 s, 4 s … up to
//     maxLockout); while it lasts the answer is 429 with Retry-After and the
//     password is not even checked. The count is reset by a successful login
//     or after failMemory without failures.
//   - Per replica: a "bucket" of attempts (globalBurst, refilled one per
//     globalRefill) — guessing from many addresses runs into it.
//   - Every failure is answered no earlier than failDelay — sequential
//     guessing over one connection is slow even without a lockout.
const (
	freeFails    = 3
	maxLockout   = 15 * time.Minute
	failMemory   = time.Hour
	globalBurst  = 20
	globalRefill = 3 * time.Second
	failDelay    = time.Second
	maxTracked   = 4096
)

type ipState struct {
	fails int
	last  time.Time
	until time.Time
}

type limiter struct {
	mu     sync.Mutex
	per    map[netip.Prefix]*ipState
	tokens float64
	filled time.Time
}

func newLimiter() *limiter { return &limiter{per: map[netip.Prefix]*ipState{}, tokens: globalBurst} }

func clientKey(a netip.Addr) netip.Prefix {
	a = a.Unmap()
	bits := a.BitLen()
	if a.Is6() {
		bits = 64
	}
	p, _ := a.Prefix(bits)
	return p
}

// allow reports whether the password may be checked now; otherwise how long
// to wait and whose limit it is.
func (l *limiter) allow(a netip.Addr, now time.Time) (wait time.Duration, global bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if st := l.per[clientKey(a)]; st != nil && now.Before(st.until) {
		return st.until.Sub(now), false
	}
	if !l.filled.IsZero() {
		l.tokens = min(globalBurst, l.tokens+float64(now.Sub(l.filled))/float64(globalRefill))
	}
	l.filled = now
	if l.tokens < 1 {
		return time.Duration((1 - l.tokens) * float64(globalRefill)), true
	}
	l.tokens--
	return 0, false
}

// fail records a failure from an address; returns the pause until the next attempt.
func (l *limiter) fail(a netip.Addr, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := clientKey(a)
	st := l.per[k]
	if st == nil {
		if len(l.per) >= maxTracked {
			l.pruneLocked(now)
		}
		if len(l.per) >= maxTracked {
			return 0 // memory is bounded; the per-replica limit still applies
		}
		st = &ipState{}
		l.per[k] = st
	}
	if now.Sub(st.last) > failMemory {
		st.fails = 0
	}
	st.fails++
	st.last = now
	if st.fails > freeFails {
		d := time.Second << min(st.fails-freeFails-1, 20)
		st.until = now.Add(min(d, maxLockout))
		return min(d, maxLockout)
	}
	return 0
}

// success: a successful login resets the address's count.
func (l *limiter) success(a netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.per, clientKey(a))
}

func (l *limiter) pruneLocked(now time.Time) {
	for k, st := range l.per {
		if now.After(st.until) && now.Sub(st.last) > failMemory {
			delete(l.per, k)
		}
	}
}
