package api

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"
)

// A flood of connections from addresses that are not allowed is a bounded
// number of log records: the first connection of an address (for a few
// addresses), then one summary per period.
func TestRejectLogIsBounded(t *testing.T) {
	var buf bytes.Buffer
	var flush func()
	scheduled := 0
	l := newRejectLog(slog.New(slog.NewJSONHandler(&buf, nil)))
	l.after = func(_ time.Duration, f func()) { scheduled++; flush = f }
	clock := time.Date(2026, 12, 12, 10, 0, 5, 0, time.UTC)
	l.now = func() time.Time { return clock }
	count := func(msg string) int { return strings.Count(buf.String(), msg) }
	const first, summary = `"msg":"rejected: source address not allowed"`, "further connections in this period, not logged one by one"

	one := netip.MustParseAddr("198.51.100.7")
	for i := range 1000 {
		l.reject(fmt.Sprintf("198.51.100.7:%d", 1024+i), one)
	}
	if n := count(first); n != 1 {
		t.Fatalf("one address, 1000 connections: %d records", n)
	}
	// Many addresses: only the first few get a record of their own.
	for i := range 300 {
		a := netip.AddrFrom4([4]byte{203, 0, 113, byte(i)})
		l.reject(a.String()+":1", a)
		l.reject(a.String()+":2", netip.AddrFrom16(a.As16())) // the IPv4-mapped form is the same source
	}
	if n := count(first); n != rejectLoggedSources {
		t.Fatalf("%d records for distinct addresses, want %d", n, rejectLoggedSources)
	}
	if scheduled != 1 || count(summary) != 0 {
		t.Fatalf("scheduled %d, summaries %d", scheduled, count(summary))
	}
	clock = clock.Add(time.Minute)
	flush()
	// 999 more from the first address; 2 from each of the 9 other logged
	// addresses less their logged one, 2 from each of the 247 others.
	want := fmt.Sprintf(`"connections":%d,"sources":%d,"from":"2026-12-12T10:00:05Z","to":"2026-12-12T10:01:05Z"`,
		1000+600-rejectLoggedSources, 1+256)
	if count(summary) != 1 || !strings.Contains(buf.String(), want) {
		t.Fatalf("summary: want %s in\n%s", want, buf.String()[strings.LastIndex(buf.String(), "{"):])
	}
	// The next period right away (a cluster awaiting its registration asks
	// every few seconds): the address of the previous one gets no record of
	// its own again, its connection is in the summary.
	buf.Reset()
	l.reject("198.51.100.7:9", one)
	if count(first) != 0 || scheduled != 2 {
		t.Fatalf("next period: %d records, scheduled %d", count(first), scheduled)
	}
	clock = clock.Add(time.Minute)
	flush()
	if count(summary) != 1 || !strings.Contains(buf.String(), `"connections":1,"sources":1`) {
		t.Fatalf("next period's summary:\n%s", buf.String())
	}
	// After a quiet period a period starts with a record again; a period
	// without suppressed connections has no summary.
	buf.Reset()
	clock = clock.Add(2 * time.Minute)
	l.reject("198.51.100.7:10", one)
	if count(first) != 1 || scheduled != 3 {
		t.Fatalf("after a quiet period: %d records, scheduled %d", count(first), scheduled)
	}
	flush()
	if count(summary) != 0 {
		t.Fatal("a summary without suppressed connections")
	}
}

// A cluster that awaits its registration and is asked every 10 s: one
// record of its own, then one summary a minute (not a record and a summary
// every minute).
func TestRejectLogSteadyStream(t *testing.T) {
	var buf bytes.Buffer
	var flush func()
	l := newRejectLog(slog.New(slog.NewJSONHandler(&buf, nil)))
	clock := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return clock }
	var due time.Time
	l.after = func(d time.Duration, f func()) { flush, due = f, clock.Add(d) }
	a := netip.MustParseAddr("198.51.100.7")
	for range 60 { // ten minutes
		if flush != nil && !clock.Before(due) {
			f := flush
			flush = nil
			f()
		}
		l.reject("198.51.100.7:1", a)
		clock = clock.Add(10 * time.Second)
	}
	own := strings.Count(buf.String(), `"msg":"rejected: source address not allowed"`)
	sums := strings.Count(buf.String(), "not logged one by one")
	if own != 1 || sums < 8 || sums > 10 {
		t.Fatalf("%d records of its own and %d summaries in ten minutes", own, sums)
	}
}

// Connections refused before the address was admitted (a client registered
// with -source in the same period) are not summarised as if they were fresh
// refusals; the others still are.
func TestRejectLogSkipsAddressesAdmittedSince(t *testing.T) {
	var buf bytes.Buffer
	var flush func()
	l := newRejectLog(slog.New(slog.NewJSONHandler(&buf, nil)))
	l.after = func(_ time.Duration, f func()) { flush = f }
	admitted := map[netip.Addr]bool{}
	l.admitted = func(a netip.Addr) bool { return admitted[a] }
	const summary = "not logged one by one"

	cluster, scanner := netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("203.0.113.9")
	for i := range 3 {
		l.reject(fmt.Sprintf("198.51.100.7:%d", 1024+i), cluster)
	}
	admitted[cluster] = true // bannin client add -source 198.51.100.7/32, applied
	flush()
	if strings.Contains(buf.String(), summary) {
		t.Fatalf("a summary of refusals of an address admitted since:\n%s", buf.String())
	}

	for i := range 3 {
		l.reject(fmt.Sprintf("203.0.113.9:%d", 1024+i), scanner)
		l.reject(fmt.Sprintf("[::ffff:198.51.100.7]:%d", 2048+i), netip.AddrFrom16(cluster.As16()))
	}
	flush()
	if !strings.Contains(buf.String(), summary) || !strings.Contains(buf.String(), `"connections":2,"sources":1`) {
		t.Fatalf("the summary of the address still refused:\n%s", buf.String())
	}
}
