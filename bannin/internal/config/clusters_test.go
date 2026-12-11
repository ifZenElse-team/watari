package config

import (
	"strings"
	"testing"
)

// A cluster belongs to one client; several keys of one client are fine.
func TestClusterOfOneClient(t *testing.T) {
	two := func(second string) string {
		return strings.Replace(minimal, `clients: [{uri: "spiffe://x/y", clusters: [c1]}]`,
			`clients: [{uri: "spiffe://x/y", clusters: [c1, c2]}, {uri: "spiffe://x/z", clusters: `+second+`}]`, 1)
	}
	if _, err := Parse([]byte(two("[c3]"))); err != nil {
		t.Fatalf("different clusters: %v", err)
	}
	_, err := Parse([]byte(two("[c3, c2]")))
	if err == nil {
		t.Fatal("a cluster under two clients must be rejected")
	}
	if got := err.Error(); !strings.Contains(got, "clients[1].clusters: c2 is already in clients[0]") {
		t.Fatalf("message: %s", got)
	}
	// the same cluster listed twice by one client is not a conflict
	if _, err := Parse([]byte(strings.Replace(minimal, "[c1]", "[c1, c1]", 1))); err != nil {
		t.Fatalf("repeat inside one client: %v", err)
	}
	// one client with two keys (rotation) and one cluster
	pinned := `
server: {name: vpn1}
tls: {mode: pinned, cert_file: /a, key_file: /b}
clients:
  - name: ctl
    public_key_sha256: ["sha256:` + strings.Repeat("ab", 32) + `", "sha256:` + strings.Repeat("cd", 32) + `"]
    clusters: [c1]
allowed_sources: [10.0.0.0/8]
`
	if _, err := Parse([]byte(pinned)); err != nil {
		t.Fatalf("two keys of one client: %v", err)
	}
}

func TestClientMaxSlots(t *testing.T) {
	with := func(v string) string {
		return strings.Replace(minimal, "clusters: [c1]}", "clusters: [c1], max_slots: "+v+"}", 1)
	}
	c, err := Parse([]byte(minimal))
	if err != nil || c.Clients[0].MaxSlots != 0 {
		t.Fatalf("absent: %v", err)
	}
	for _, v := range []string{"0", "1", "250"} {
		if _, err := Parse([]byte(with(v))); err != nil {
			t.Errorf("max_slots %s: %v", v, err)
		}
	}
	if c, _ := Parse([]byte(with("7"))); c == nil || c.Clients[0].MaxSlots != 7 {
		t.Fatal("max_slots is not read")
	}
	for _, v := range []string{"-1", "251"} {
		_, err := Parse([]byte(with(v)))
		if err == nil || !strings.Contains(err.Error(), "clients[0].max_slots") {
			t.Errorf("max_slots %s: %v", v, err)
		}
	}
}
