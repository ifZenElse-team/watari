package main

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
)

// writeRejected writes the list the service keeps into the state directory
// of the config.
func writeRejected(t *testing.T, cfg string, ss ...rejected.Source) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(cfg), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rejected.File{Version: 1, UpdatedAt: time.Now(), Sources: ss})
	if err := os.WriteFile(rejected.Path(dir), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func refused(addr string, ago time.Duration, n int, reason string) rejected.Source {
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC).Add(-ago)
	return rejected.Source{Address: netip.MustParseAddr(addr), Reason: reason, FirstSeen: at.Add(-time.Hour), LastSeen: at, Connections: n}
}

// bannin rejected lists the refused addresses with times, marks the ones
// the config admits by now, and says what to do; -json for automation; an
// empty list says where the addresses show up.
func TestRejectedCommand(t *testing.T) {
	cfg := pinnedConfig(t, true)
	if code, out, _ := bannin(t, "rejected", "-config", cfg); code != 0 || !strings.Contains(out, "no address has been refused recently") ||
		!strings.Contains(out, "rejected: source address not allowed") {
		t.Fatalf("empty: %d %s", code, out)
	}
	writeRejected(t, cfg, refused("198.51.100.7", 0, 5, rejected.ReasonSource), refused("203.0.113.9", time.Minute, 1, rejected.ReasonSource))
	code, out, errs := bannin(t, "rejected", "-config", cfg)
	if code != 0 || !strings.Contains(out, "198.51.100.7") || !strings.Contains(out, "2026-12-13 10:00:00 UTC") ||
		!strings.Contains(out, "in no allowed_sources") || !strings.Contains(out, "admitted by the config now") ||
		!strings.Contains(out, "-source 198.51.100.7/32") {
		t.Fatalf("list: %d\n%s%s", code, out, errs)
	}
	if strings.Index(out, "198.51.100.7") > strings.Index(out, "203.0.113.9") {
		t.Fatalf("the most recent first:\n%s", out)
	}
	code, out, _ = bannin(t, "rejected", "-config", cfg, "-json")
	var got struct {
		Sources []rejectedView `json:"sources"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || len(got.Sources) != 2 || got.Sources[0].SourceFlag != "198.51.100.7/32" ||
		got.Sources[0].Admitted || !got.Sources[1].Admitted {
		t.Fatalf("-json: %d %s", code, out)
	}
	if code, _, _ := bannin(t, "rejected", "-config", cfg, "x"); code != 2 {
		t.Fatalf("an argument: %d", code)
	}
}

// bannin client add without -source shows the recently refused addresses
// that the config does not admit and the command with -source; it applies
// none of them (#33).
func TestClientAddSuggestsRefusedSources(t *testing.T) {
	cfg := pinnedConfig(t, true)
	writeRejected(t, cfg, refused("198.51.100.7", 0, 5, rejected.ReasonSource), refused("203.0.113.9", time.Minute, 1, rejected.ReasonSource))
	code, out, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east")
	if code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	want := "bannin client add -update -config " + cfg + " -name east -key " + testPin("B") + " -cluster east -source 198.51.100.7/32"
	if !strings.Contains(errs, "198.51.100.7  last 2026-12-13 10:00:00 UTC, 5 connections") || !strings.Contains(errs, want) ||
		strings.Contains(errs, "203.0.113.9") {
		t.Fatalf("suggestion:\n%s", errs)
	}
	b, _ := os.ReadFile(filepath.Join(filepath.Dir(cfg), "clients.d", "east.yaml"))
	if strings.Contains(string(b), "198.51.100.7") || strings.Contains(out, "198.51.100.7") {
		t.Fatalf("an address was applied:\n%s", b)
	}
	// With -source: nothing to suggest.
	_, _, errs = bannin(t, "client", "add", "-config", cfg, "-name", "west", "-key", testPin("C"), "-cluster", "west", "-source", "192.0.2.1/32")
	if strings.Contains(errs, "refused recently") {
		t.Fatalf("with -source:\n%s", errs)
	}
}
