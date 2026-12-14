package api

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/lograte"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
)

// Round 3 of 1.9.0-rc.4: every connection refused for its identity left two
// more lines "http: TLS handshake error from …: client not allowed" (the
// http.Server error log), next to the once-a-minute "rejected: client not
// allowed … repeated=N". Those lines are dropped (the refusal is logged and
// counted by reject); other handshake errors and other http.Server messages
// are kept, once a minute per source address and error, with the number
// left out since.
func TestHTTPErrorLogIsRateLimited(t *testing.T) {
	var buf bytes.Buffer
	clock := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	lim := &lograte.Limiter{Now: func() time.Time { return clock }}
	m := metrics.New()
	l := log.New(&slogWriter{log: slog.New(slog.NewJSONHandler(&buf, nil)), m: m, repeats: lim}, "", 0)
	count := func(s string) int { return strings.Count(buf.String(), s) }

	for i := range 20 {
		l.Printf("http: TLS handshake error from 198.51.100.7:%d: client not allowed", 40000+i)
		l.Printf("http: TLS handshake error from [2001:db8::7]:%d: client not allowed", 40000+i)
	}
	if strings.Contains(buf.String(), "client not allowed") {
		t.Fatalf("identity refusals are logged by reject only:\n%s", buf.String())
	}
	var metric strings.Builder
	_, _ = m.WriteTo(&metric)
	if !strings.Contains(metric.String(), `bannin_rejected_total{reason="tls"} 40`) {
		t.Errorf("every failed handshake is still counted:\n%s", metric.String())
	}

	for i := range 5 {
		l.Printf("http: TLS handshake error from 198.51.100.7:%d: tls: client offered only unsupported versions", 41000+i)
	}
	l.Printf("http: TLS handshake error from 198.51.100.8:1: tls: client offered only unsupported versions")
	l.Printf("http: TLS handshake error from 198.51.100.7:2: EOF")
	if n := count("unsupported versions"); n != 2 {
		t.Errorf("%d records of one error from two addresses within a minute, want 2:\n%s", n, buf.String())
	}
	if n := count("EOF"); n != 1 {
		t.Errorf("another error of the same address is a record of its own: %d", n)
	}
	for range 3 {
		l.Printf("http: superfluous response.WriteHeader call")
	}
	if n := count("superfluous"); n != 1 {
		t.Errorf("%d records of a repeated other message, want 1", n)
	}

	clock = clock.Add(time.Minute)
	l.Printf("http: TLS handshake error from 198.51.100.7:9: tls: client offered only unsupported versions")
	if n := count("unsupported versions"); n != 3 || !strings.Contains(buf.String(), `"repeated":4`) {
		t.Errorf("after a minute: one more record with the number left out (4):\n%s", buf.String())
	}
}
