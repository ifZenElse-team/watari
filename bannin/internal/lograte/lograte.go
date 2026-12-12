// Package lograte limits repeated log records: the same refusal of the same
// client (a refused handshake, a request outside the client's sources or
// clusters, a refused slot) is one record per key and window, the next one
// carrying how many were left out in between. A controller asks a refusing
// agent again every few seconds while a person registers it; without this,
// every attempt would be a WARN of its own. Metrics still count every one.
package lograte

import (
	"sync"
	"time"
)

// Window is the shortest interval between two records of one key.
const Window = time.Minute

// maxKeys bounds the memory: beyond it, keys not logged within a window are
// forgotten (their next record is a first one again).
const maxKeys = 4096

// Limiter decides which records of a key are written.
type Limiter struct {
	// Now is the clock (replaced in tests).
	Now func() time.Time

	mu   sync.Mutex
	keys map[string]*entry
}

type entry struct {
	at      time.Time // the last record written
	skipped int       // records left out since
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
	defer l.mu.Unlock()
	if l.keys == nil {
		l.keys = map[string]*entry{}
	}
	e, ok := l.keys[key]
	if ok && now.Sub(e.at) < Window {
		e.skipped++
		return false, 0
	}
	if !ok && len(l.keys) >= maxKeys {
		for k, old := range l.keys {
			if now.Sub(old.at) >= Window {
				delete(l.keys, k)
			}
		}
	}
	skipped := 0
	if ok {
		skipped = e.skipped
	}
	l.keys[key] = &entry{at: now}
	return true, skipped
}
