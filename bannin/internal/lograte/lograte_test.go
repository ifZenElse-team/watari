package lograte

import (
	"testing"
	"time"
)

// A key repeated every 10 s: one record a minute, each carrying how many
// were left out since the previous one; another key is independent; a nil
// limiter writes everything.
func TestAllow(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	l := &Limiter{Now: func() time.Time { return now }}
	var written []int
	for range 19 { // 3 minutes of attempts every 10 s
		if ok, skipped := l.Allow("a"); ok {
			written = append(written, skipped)
		}
		now = now.Add(10 * time.Second)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("the first record of another key was left out")
	}
	if len(written) != 4 || written[0] != 0 || written[1] != 5 || written[2] != 5 || written[3] != 5 {
		t.Fatalf("records: %v, want [0 5 5 5]", written)
	}
	var nl *Limiter
	if ok, _ := nl.Allow("a"); !ok {
		t.Fatal("a nil limiter left a record out")
	}
}

// The memory is bounded: old keys are forgotten when it is full.
func TestAllowBounded(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	l := &Limiter{Now: func() time.Time { return now }}
	for i := range maxKeys {
		l.Allow(string(rune(i)))
	}
	now = now.Add(Window)
	l.Allow("new")
	if len(l.keys) != 1 {
		t.Fatalf("%d keys kept, want the new one only", len(l.keys))
	}
}
