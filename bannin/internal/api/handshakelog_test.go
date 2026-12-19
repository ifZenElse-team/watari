package api

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/lograte"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
)

// #113: a peer that presents a fresh self-signed key on every handshake
// makes a new limiter key every time. From one address that is still at
// most lograte.PerSource records and one summary a minute; the next minute's
// first record says how many were left out. The same key repeated is still
// one record a minute, and another address is not held back by the first.
func TestRejectedHandshakesBoundedPerSource(t *testing.T) {
	var buf bytes.Buffer
	clock := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	m := metrics.New()
	srv := &Server{log: slog.New(slog.NewJSONHandler(&buf, nil)), m: m,
		repeats: &lograte.Limiter{Now: now}, handshakes: &lograte.Sources{Now: now}}
	srv.cfg.Store(&config.Config{TLS: config.TLS{Mode: config.ModePinned}})
	count := func(s string) int { return strings.Count(buf.String(), s) }
	const record, summary = `"msg":"rejected: client not allowed"`, "more refused handshakes from this address, not logged one by one"

	leaves := make([]*x509.Certificate, 40)
	for i := range leaves {
		leaves[i] = newLeaf(t, fmt.Sprint("fresh-", i))
	}
	flooder := netip.MustParseAddr("198.51.100.7")
	for _, leaf := range leaves {
		srv.reject("identity", leaf, flooder, false)
	}
	if n, s := count(record), count(summary); n != lograte.PerSource || s != 1 {
		t.Fatalf("40 fresh keys from one address: %d records and %d summaries, want %d and 1:\n%s", n, s, lograte.PerSource, buf.String())
	}
	// The IPv4-mapped form is the same address.
	srv.reject("identity", newLeaf(t, "mapped"), netip.AddrFrom16(flooder.As16()), false)
	if n := count(record); n != lograte.PerSource {
		t.Fatalf("the IPv4-mapped form of the address got a record of its own")
	}
	other := netip.MustParseAddr("203.0.113.9")
	srv.reject("identity", leaves[0], other, false)
	if n := count(record); n != lograte.PerSource {
		t.Fatalf("the same key again within a minute (another address) is a record: %d", n)
	}
	srv.reject("identity", newLeaf(t, "other"), other, false)
	if n := count(record); n != lograte.PerSource+1 {
		t.Fatalf("another address is held back by the first one: %d records", n)
	}
	var metric strings.Builder
	_, _ = m.WriteTo(&metric)
	if !strings.Contains(metric.String(), `bannin_rejected_total{reason="identity"} 43`) {
		t.Errorf("every refusal is still counted:\n%s", metric.String())
	}

	clock = clock.Add(time.Minute)
	buf.Reset()
	srv.reject("identity", newLeaf(t, "next"), flooder, false)
	// 40 - 5 written, + 1 IPv4-mapped = 36 left out in the previous minute.
	if count(record) != 1 || !strings.Contains(buf.String(), `"not_logged_before":36`) {
		t.Fatalf("the next minute: want one record with not_logged_before 36:\n%s", buf.String())
	}
}

func newLeaf(t *testing.T, name string) *x509.Certificate {
	t.Helper()
	c, _, _, err := client.GenerateKeyPair(client.KeygenOptions{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(c)
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return leaf
}
