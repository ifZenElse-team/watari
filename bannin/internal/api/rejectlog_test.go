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
	count := func(msg string) int { return strings.Count(buf.String(), msg) }
	const first, summary = `"msg":"rejected: source address not allowed"`, "more connections without a record"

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
	flush()
	want := fmt.Sprintf(`"connections":%d,"sources":%d,"period":"1m0s"`, 1000+600-rejectLoggedSources, 1+256)
	if count(summary) != 1 || !strings.Contains(buf.String(), want) {
		t.Fatalf("summary: want %s in\n%s", want, buf.String()[strings.LastIndex(buf.String(), "{"):])
	}
	// A new period starts with a record again; a quiet period has no summary.
	buf.Reset()
	l.reject("198.51.100.7:9", one)
	if count(first) != 1 || scheduled != 2 {
		t.Fatalf("new period: %d records, scheduled %d", count(first), scheduled)
	}
	flush()
	if count(summary) != 0 {
		t.Fatal("a summary without suppressed connections")
	}
}
