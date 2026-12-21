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

func refusedKey(addr, pin string, n int) rejected.Identity {
	at := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	return rejected.Identity{Address: netip.MustParseAddr(addr), Reason: rejected.ReasonIdentity, Mode: "pinned",
		PublicKeySHA256: pin, CN: "watari-controller", FirstSeen: at.Add(-5 * time.Minute), LastSeen: at, Connections: n}
}

func writeRejectedFile(t *testing.T, cfg string, f rejected.File) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(cfg), "state")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.Version, f.UpdatedAt = 1, time.Now()
	b, _ := json.Marshal(f)
	if err := os.WriteFile(rejected.Path(dir), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Round 3 of 1.9.0-rc.4: a cluster whose address is admitted but whose key
// is not registered (its object was recreated: a new key) was refused in
// the handshake, and `bannin rejected` only showed its address as
// "admitted by the config now". The refused keys are listed too, with the
// command that registers each: -update of the client registered for that
// address, or a new client; one registered by now is said so. -json gains
// "identities"; the existing fields are unchanged.
func TestRejectedListsRefusedIdentities(t *testing.T) {
	cfg := pinnedConfig(t, true)
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east",
		"-max-slots", "4", "-source", "198.51.100.7/32"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	src := refused("198.51.100.7", 10*time.Minute, 12, rejected.ReasonSource)
	writeRejectedFile(t, cfg, rejected.File{Sources: []rejected.Source{src}, Identities: []rejected.Identity{
		refusedKey("198.51.100.7", testPin("C"), 11),
		refusedKey("192.0.2.5", testPin("D"), 3),
		refusedKey("203.0.113.6", testPin("A"), 2),
	}})
	code, out, errs := bannin(t, "rejected", "-config", cfg)
	// #104: never the refused key as the replacement of a registered
	// client's key: a placeholder to fill from the cluster's own report.
	update := "bannin client add -update -config " + cfg + " -name east -key KEY -cluster east -max-slots 4 -source 198.51.100.7/32"
	add := "bannin client add -config " + cfg + " -name NAME -key " + testPin("D") + " -cluster CLUSTER -source 192.0.2.5/32"
	for _, want := range []string{
		"admitted by the config now, but its key is refused (see below)",
		"Refused client keys and certificates",
		testPin("C"), "not registered; client east has this address with another identity",
		"registered by now (client demo-controller)",
		update, add, "status.peers.registerCommand", "deleted and created again", "replace KEY with it",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s%s", want, out, errs)
		}
	}
	if code != 0 || strings.Count(out, "bannin client add") != 2 { // the source is admitted: no advice for it
		t.Errorf("exit %d, %d commands:\n%s", code, strings.Count(out, "bannin client add"), out)
	}

	_, out, _ = bannin(t, "rejected", "-config", cfg, "-json")
	var got struct {
		Sources    []rejectedView `json:"sources"`
		Identities []identityView `json:"identities"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Sources) != 1 || !got.Sources[0].Admitted || len(got.Identities) != 3 {
		t.Fatalf("-json: %v\n%s", err, out)
	}
	if id := got.Identities[0]; id.Reason != "identity" || id.PublicKeySHA256 != testPin("C") || id.Client != "east" || id.Command != update ||
		id.Placeholder != "KEY" || id.Registered || id.Connections != 11 || id.CN != "watari-controller" {
		t.Errorf("identity for east: %+v", id)
	}
	if id := got.Identities[2]; !id.Registered || id.RegisteredAs != "demo-controller" || id.Command != "" {
		t.Errorf("registered by now: %+v", id)
	}
	var raw map[string][]map[string]any
	_ = json.Unmarshal([]byte(out), &raw)
	for _, k := range []string{"address", "reason", "first_seen", "last_seen", "connections", "admitted", "source_flag"} {
		if _, ok := raw["sources"][0][k]; !ok {
			t.Errorf("sources[] lost %q: %v", k, raw["sources"][0])
		}
	}

	// Only identities: no "no address has been refused" sentence, no
	// source table.
	writeRejectedFile(t, cfg, rejected.File{Identities: []rejected.Identity{refusedKey("192.0.2.5", testPin("D"), 3)}})
	_, out, _ = bannin(t, "rejected", "-config", cfg)
	if strings.Contains(out, "no address has been refused") || strings.Contains(out, "WHY") || !strings.Contains(out, add) {
		t.Errorf("identities only:\n%s", out)
	}
	_, out, _ = bannin(t, "rejected", "-config", cfg, "-json")
	if !strings.Contains(out, `"sources": []`) {
		t.Errorf("an empty sources list is still there:\n%s", out)
	}
}

// #53: the address row said "its key is refused" while the identity table
// listed the refused key as registered by now: an OLDER refused key of the
// same address (a previous object, deleted and created again) drove it.
// Now the row counts only refusals still unresolved and not older than the
// address's last refusal; an older key of a client that has a newer one
// registered from that address is marked superseded, without a command.
func TestRejectedStaleKeyNotRefusedNow(t *testing.T) {
	cfg := pinnedConfig(t, true)
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east",
		"-source", "198.51.100.7/32"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	older := refusedKey("198.51.100.7", testPin("C"), 5)
	older.FirstSeen, older.LastSeen = older.FirstSeen.Add(-time.Hour), older.LastSeen.Add(-time.Hour)
	writeRejectedFile(t, cfg, rejected.File{
		Sources:    []rejected.Source{refused("198.51.100.7", 10*time.Minute, 12, rejected.ReasonSource)},
		Identities: []rejected.Identity{refusedKey("198.51.100.7", testPin("B"), 3), older},
	})
	code, out, _ := bannin(t, "rejected", "-config", cfg)
	if code != 0 || strings.Contains(out, "its key is refused") || !strings.Contains(out, "admitted by the config now") ||
		!strings.Contains(out, "superseded: client east has a newer key from this address registered") ||
		!strings.Contains(out, "registered by now (client east)") || strings.Contains(out, "bannin client add") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	_, out, _ = bannin(t, "rejected", "-config", cfg, "-json")
	var got struct {
		Identities []identityView `json:"identities"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Identities) != 2 {
		t.Fatalf("-json: %v\n%s", err, out)
	}
	if id := got.Identities[1]; !id.Superseded || id.Registered || id.Command != "" || id.Client != "east" {
		t.Errorf("the older key: %+v", id)
	}

	// A key refused before the address's last refusal (an earlier
	// admission of the address) does not make the row "key refused"; one
	// refused after it does.
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "west", "-key", testPin("E"), "-cluster", "west",
		"-source", "192.0.2.5/32"); code != 0 {
		t.Fatalf("add west: %d %s", code, errs)
	}
	key := refusedKey("192.0.2.5", testPin("D"), 2)
	src := rejected.Source{Address: key.Address, Reason: rejected.ReasonSource, FirstSeen: key.LastSeen, LastSeen: key.LastSeen.Add(time.Minute), Connections: 1}
	writeRejectedFile(t, cfg, rejected.File{Sources: []rejected.Source{src}, Identities: []rejected.Identity{key}})
	if _, out, _ = bannin(t, "rejected", "-config", cfg); strings.Contains(out, "its key is refused") {
		t.Errorf("a key refused before the address's last refusal:\n%s", out)
	}
	key.LastSeen = src.LastSeen.Add(time.Minute)
	writeRejectedFile(t, cfg, rejected.File{Sources: []rejected.Source{src}, Identities: []rejected.Identity{key}})
	if _, out, _ = bannin(t, "rejected", "-config", cfg); !strings.Contains(out, "admitted by the config now, but its key is refused (see below)") {
		t.Errorf("a key refused after the address was admitted:\n%s", out)
	}
}

// #121: `bannin rejected -json` writes <, > and & as they are (not as
// \u003c …), like the other -json outputs; the fields stay the same.
func TestRejectedJSONDoesNotEscapeHTML(t *testing.T) {
	cfg := pinnedConfig(t, true)
	id := refusedKey("192.0.2.5", testPin("D"), 1)
	id.CN = "a<b>&c"
	writeRejectedFile(t, cfg, rejected.File{Identities: []rejected.Identity{id}})
	code, out, errs := bannin(t, "rejected", "-config", cfg, "-json")
	if code != 0 || !strings.Contains(out, `"a<b>&c"`) || strings.Contains(out, `\u003c`) || strings.Contains(out, `\u0026`) {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	var got struct {
		Identities []identityView `json:"identities"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Identities) != 1 || got.Identities[0].CN != "a<b>&c" {
		t.Fatalf("-json: %v %s", err, out)
	}
}
