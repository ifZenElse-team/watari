package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/rejected"
)

// #104: a key refused from the address of a registered client east was
// offered as `bannin client add -update -name east -key <that key> …`,
// captioned "if its key changed, replace it". Anyone who can connect from
// that address (a pod behind the cluster's NAT) with a self-signed
// certificate got the operator to hand east's clusters over. The refused
// key is shown, with the warning to compare it with what the cluster
// itself reports, and the command has KEY in its place; no -update command
// carries a key from the list, in the text or in -json.
func TestRejectedNoReadyKeyForRegisteredClient(t *testing.T) {
	cfg := pinnedConfig(t, true)
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east",
		"-source", "198.51.100.0/24"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	attacker := refusedKey("198.51.100.99", testPin("E"), 40)
	writeRejectedFile(t, cfg, rejected.File{Identities: []rejected.Identity{attacker}})
	code, out, _ := bannin(t, "rejected", "-config", cfg)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "bannin client add") && strings.Contains(line, "-update") && strings.Contains(line, testPin("E")) {
			t.Errorf("a ready -update command with the refused key: %s", line)
		}
	}
	for _, want := range []string{
		"-name east -key KEY -cluster east -source 198.51.100.0/24",
		testPin("E"), "no proof", "any pod behind the cluster's NAT",
		"status.peers.registerCommand", "only if they are the same, replace KEY",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	_, out, _ = bannin(t, "rejected", "-config", cfg, "-json")
	var got struct {
		Identities []identityView `json:"identities"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Identities) != 1 {
		t.Fatalf("-json: %v\n%s", err, out)
	}
	if id := got.Identities[0]; id.Client != "east" || id.Placeholder != "KEY" || strings.Contains(id.Command, testPin("E")) ||
		!strings.Contains(id.Command, "-key KEY") || id.PublicKeySHA256 != testPin("E") {
		t.Errorf("-json: %+v", id)
	}

	// A client that is not registered at all: a ready command with the
	// refused key (and NAME, CLUSTER to type), under the same warning; a
	// new client takes no cluster from anyone.
	writeRejectedFile(t, cfg, rejected.File{Identities: []rejected.Identity{refusedKey("203.0.113.9", testPin("D"), 2)}})
	_, out, _ = bannin(t, "rejected", "-config", cfg)
	if !strings.Contains(out, "-name NAME -key "+testPin("D")+" -cluster CLUSTER -source 203.0.113.9/32") ||
		!strings.Contains(out, "register it only if it is the same as the fingerprint the cluster itself reports") ||
		!strings.Contains(out, "do not take the key from this list") {
		t.Errorf("new client:\n%s", out)
	}
}

// mixedConfig is pinnedConfig in tls.mode mixed with a client known by its
// certificate's URI SAN (cluster ca) besides demo-controller by its key.
func mixedConfig(t *testing.T) string {
	t.Helper()
	cfg := pinnedConfig(t, false)
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(b), "tls: {mode: pinned, cert_file: /x, key_file: /x}",
		"tls: {mode: mixed, cert_file: /x, key_file: /x, client_ca_file: /x}", 1)
	s = strings.Replace(s, "clients:\n", "clients:\n  - {name: ca-ctl, uri: \"spiffe://example/ca-ctl\", clusters: [ca]}\n", 1)
	if err := os.WriteFile(cfg, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// #104: the CN and URI SANs of a refused certificate are the peer's own
// text. One with ESC, BEL, newlines and a bidi override (a rejected.json of
// an older service kept them as they came) reached root's terminal: an
// escape sequence, or a line that reads as output of bannin. They are
// printed cleaned and bounded, in the text and in -json. And in mixed mode
// the names of a certificate whose chain was not verified are no proof
// that the attempt belongs to the client registered with those names.
func TestRejectedCleansAndDistrustsNames(t *testing.T) {
	cfg := mixedConfig(t)
	evil := refusedKey("203.0.113.7", testPin("F"), 1)
	evil.Mode = "mixed"
	evil.CN = "ctl\x1b]0;owned\x07\nbannin client add -update -name demo-controller -key " + testPin("F") + "\u202e" + strings.Repeat("x", 500)
	evil.URIs = []string{"spiffe://example/ca-ctl", "spiffe://x/\x1b[2J"}
	writeRejectedFile(t, cfg, rejected.File{Identities: []rejected.Identity{evil}})
	code, out, _ := bannin(t, "rejected", "-config", cfg)
	if code != 0 || strings.ContainsAny(out, "\x1b\x07\u202e") {
		t.Fatalf("exit %d, control characters in:\n%q", code, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "bannin client add -update -name demo-controller") {
			t.Errorf("a forged line: %q", line)
		}
	}
	if !strings.Contains(out, `cn=ctl\x1b]0;owned\a\nbannin client add`) || !strings.Contains(out, `spiffe://x/\x1b[2J`) ||
		strings.Contains(out, strings.Repeat("x", 300)) {
		t.Errorf("not cleaned or not bounded:\n%s", out)
	}
	// Self-signed with the URI of ca-ctl (chain_verified absent): not
	// "registered by now (client ca-ctl)".
	if strings.Contains(out, "registered by now") || !strings.Contains(out, "not registered") {
		t.Errorf("unverified names taken as proof:\n%s", out)
	}
	_, js, _ := bannin(t, "rejected", "-config", cfg, "-json")
	if strings.Contains(js, `\u001b`) || strings.Contains(js, `\u0007`) || strings.Contains(js, "\u202e") {
		t.Errorf("-json has the names as they came:\n%s", js)
	}
	var got struct {
		Identities []identityView `json:"identities"`
	}
	if err := json.Unmarshal([]byte(js), &got); err != nil || len(got.Identities) != 1 || got.Identities[0].Registered {
		t.Fatalf("-json: %v\n%s", err, js)
	}

	// The same names from a certificate the agent verified to its client
	// CA: the client registered with them, by now.
	evil.ChainVerified = true
	writeRejectedFile(t, cfg, rejected.File{Identities: []rejected.Identity{evil}})
	if _, out, _ = bannin(t, "rejected", "-config", cfg); !strings.Contains(out, "registered by now (client ca-ctl)") {
		t.Errorf("verified names:\n%s", out)
	}
}
