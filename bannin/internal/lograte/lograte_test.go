package lograte

import (
	"fmt"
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

// maxKeys is a hard cap: a stream of new keys against a full table of fresh
// entries is not tracked (left out, reported through OnFull at most once a
// window), the table never grows beyond the cap and is swept at most once
// every sweepEvery; once the entries are a window old, new keys fit again.
func TestAllowHardCap(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var reports []int
	l := &Limiter{Now: func() time.Time { return now }, OnFull: func(n int) { reports = append(reports, n) }}
	for i := range maxKeys {
		if ok, _ := l.Allow(fmt.Sprint("k", i)); !ok {
			t.Fatalf("key %d of %d left out", i, maxKeys)
		}
	}
	sweeps := 0
	for i := range 3 * maxKeys { // a new key every 10 ms for two minutes
		before := l.sweptAt
		if ok, _ := l.Allow(fmt.Sprint("new", i)); ok && now.Sub(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)) < Window {
			t.Fatalf("a new key tracked in a table full of fresh entries (%s)", now)
		}
		if l.sweptAt != before {
			sweeps++
		}
		if len(l.keys) > maxKeys {
			t.Fatalf("%d keys, over the cap %d", len(l.keys), maxKeys)
		}
		now = now.Add(10 * time.Millisecond)
	}
	// 3*maxKeys*10ms = 122.88 s: a sweep at most every 10 s.
	if sweeps == 0 || sweeps > 13 {
		t.Fatalf("%d sweeps in two minutes, want at most one every %s", sweeps, sweepEvery)
	}
	// The first left-out record is reported at once, then at most once a
	// window: the entries of the start are swept away at 60 s, the new keys
	// fill the table again by about 101 s, and the next left-out record is
	// the second report.
	if len(reports) != 2 || reports[0] != 1 || reports[1] < 1000 {
		t.Fatalf("OnFull reports: %v", reports)
	}
}

// One source writes PerSource records a window, then one summary, then
// nothing; the next window's first record carries how many were left out.
// Sources are independent; the table of sources is capped, the sources
// beyond it share one budget.
func TestSources(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	s := &Sources{Now: func() time.Time { return now }}
	writes, summaries := 0, 0
	for range 1000 {
		switch v := s.Take("198.51.100.7"); {
		case v.Write:
			writes++
		case v.Summary:
			summaries++
		}
	}
	if writes != PerSource || summaries != 1 {
		t.Fatalf("one source, 1000 records in a window: %d written, %d summaries", writes, summaries)
	}
	if v := s.Take("198.51.100.8"); !v.Write || v.Left != 0 {
		t.Fatalf("another source: %+v", v)
	}
	now = now.Add(Window)
	if v := s.Take("198.51.100.7"); !v.Write || v.Left != 1000-PerSource {
		t.Fatalf("the next window: %+v, want a record with Left %d", v, 1000-PerSource)
	}
	if v := s.Take("198.51.100.7"); !v.Write || v.Left != 0 {
		t.Fatalf("the count is reported once: %+v", v)
	}

	// Many sources at once (IPv6 addresses are cheap): the table stays at
	// the cap, and those beyond it together write at most PerSource
	// records and one summary a window.
	s = &Sources{Now: func() time.Time { return now }}
	writes, summaries = 0, 0
	for i := range 3 * maxKeys {
		v := s.Take(fmt.Sprintf("2001:db8::%x", i))
		if i >= maxKeys-1 {
			if v.Write {
				writes++
			}
			if v.Summary {
				summaries++
			}
		}
		if len(s.srcs) > maxKeys {
			t.Fatalf("%d sources, over the cap %d", len(s.srcs), maxKeys)
		}
	}
	if writes != PerSource || summaries != 1 {
		t.Fatalf("sources beyond the cap: %d written, %d summaries", writes, summaries)
	}
	var nilS *Sources
	if v := nilS.Take("x"); !v.Write {
		t.Fatal("a nil Sources left a record out")
	}
}
