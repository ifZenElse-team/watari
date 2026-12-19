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

// `bannin client add` without -source while the common allowed_sources is
// empty (the quick start): the output leads with what to run — the refused
// addresses and the command with -source, or, before the cluster has
// connected, the command with -source <address> — and ends with the reason
// in one short line, not the validation error of the config.
func TestClientAddWithoutSourceLeadsWithTheFix(t *testing.T) {
	asUser(t, 4242, -1)
	cfg := quickstartConfig(t)
	args := []string{"client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east"}
	check := func(what, first string) {
		t.Helper()
		code, out, errs := bannin(t, args...)
		lines := strings.Split(strings.TrimSpace(errs), "\n")
		if code != 1 || out != "" || !strings.HasPrefix(errs, first) ||
			lines[len(lines)-1] != "nothing written: without -source the client would use the common allowed_sources, which is empty" ||
			strings.Contains(errs, "at least one CIDR") || strings.Contains(errs, "config:") {
			t.Fatalf("%s: %d\nstdout %q\nstderr:\n%s", what, code, out, errs)
		}
		if files := dirFiles(t, filepath.Join(filepath.Dir(cfg), "clients.d")); len(files) != 0 {
			t.Fatalf("%s: written %v", what, files)
		}
	}
	check("nothing refused yet", "no -source: give the address the cluster connects from")
	if _, _, errs := bannin(t, args...); !strings.Contains(errs, "bannin client add -config "+cfg+" -name east -key "+testPin("B")+" -cluster east -source <address>") {
		t.Fatalf("the command to run:\n%s", errs)
	}
	writeRejected(t, cfg, refused("198.51.100.7", 0, 5, rejected.ReasonSource))
	check("an address refused", "no -source; connections from these addresses were refused recently")
	if _, _, errs := bannin(t, args...); !strings.Contains(errs, "-cluster east -source 198.51.100.7/32") {
		t.Fatalf("the command with the refused address:\n%s", errs)
	}
}

// bannin rejected: whether an address is admitted is decided when the list
// is read, against the config as it is then (registered a moment ago:
// admitted at once); the closing advice is given only while a listed address
// is still refused.
func TestRejectedAdmittedAtReadTime(t *testing.T) {
	asUser(t, 4242, -1)
	cfg := quickstartConfig(t)
	writeRejected(t, cfg, refused("198.51.100.7", 0, 5, rejected.ReasonSource))
	view := func() (rejectedJSON, string) {
		t.Helper()
		_, out, _ := bannin(t, "rejected", "-config", cfg, "-json")
		var got rejectedJSON
		if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Sources) != 1 || got.CheckedAt.IsZero() {
			t.Fatalf("-json: %v %s", err, out)
		}
		_, text, _ := bannin(t, "rejected", "-config", cfg)
		return got, text
	}
	const advice = "A cluster that is not registered yet connects from its public address"
	const moved = "A cluster that is already registered and now connects from a new address (its nodes or NAT changed): " +
		"the same command with -update and all its addresses (-source may be repeated); the object in the cluster shows the exact command."
	if got, text := view(); got.Sources[0].Admitted || !strings.Contains(text, advice) || !strings.Contains(text, moved) {
		t.Fatalf("before the registration: %+v\n%s", got, text)
	}
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east",
		"-source", "198.51.100.7/32"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	got, text := view()
	if !got.Sources[0].Admitted || !strings.Contains(text, "admitted by the config now") || strings.Contains(text, advice) {
		t.Fatalf("right after the registration: %+v\n%s", got, text)
	}
	if got.UpdatedAt == nil || got.CheckedAt.Before(*got.UpdatedAt) {
		t.Fatalf("checked_at %v, updated_at %v", got.CheckedAt, got.UpdatedAt)
	}
}

type rejectedJSON struct {
	UpdatedAt *time.Time     `json:"updated_at"`
	CheckedAt time.Time      `json:"checked_at"`
	Sources   []rejectedView `json:"sources"`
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

// #118: `bannin rejected` and `bannin client add` without -source do not
// offer an entry older than the list keeps (rejected.Retention), although a
// file the service has not rewritten since (an older agent's, a stopped
// one's) still has it; -json keeps its fields and lists only the current
// entries. The tests' clock is 2026-12-14 12:00 UTC (TestMain).
func TestRejectedLeavesOutExpiredEntries(t *testing.T) {
	cfg := pinnedConfig(t, true)
	stale := refused("203.0.113.9", rejected.Retention+time.Hour, 7, rejected.ReasonSource)
	writeRejected(t, cfg, refused("198.51.100.7", 0, 5, rejected.ReasonSource), stale)
	code, out, errs := bannin(t, "rejected", "-config", cfg)
	if code != 0 || !strings.Contains(out, "198.51.100.7") || strings.Contains(out, "203.0.113.9") {
		t.Fatalf("text: %d\n%s%s", code, out, errs)
	}
	code, out, _ = bannin(t, "rejected", "-config", cfg, "-json")
	var got map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("-json: %d %s", code, out)
	}
	for _, k := range []string{"updated_at", "checked_at", "sources", "identities"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("-json lost %q: %s", k, out)
		}
	}
	if ss, _ := got["sources"].([]any); len(ss) != 1 || strings.Contains(out, "203.0.113.9") {
		t.Fatalf("-json sources: %s", out)
	}
	_, _, errs = bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east")
	if !strings.Contains(errs, "198.51.100.7") || strings.Contains(errs, "203.0.113.9") {
		t.Fatalf("client add suggests an expired address:\n%s", errs)
	}

	// Only an expired entry: the list is empty.
	writeRejected(t, cfg, stale)
	if _, out, _ := bannin(t, "rejected", "-config", cfg); !strings.Contains(out, "no address has been refused recently") {
		t.Fatalf("only expired:\n%s", out)
	}
}
