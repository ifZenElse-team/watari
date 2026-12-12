package config

import (
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
)

func TestExampleConfigValid(t *testing.T) {
	b, err := os.ReadFile("../../deploy/config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(b)
	if err != nil {
		t.Fatalf("the example config does not validate: %v", err)
	}
	if c.Peers.LeaseTTL.Hours() != 24 || c.Peers.MaxSlots != 32 || c.Amnezia.ConfigPath("awg0") != "/opt/amnezia/awg/awg0.conf" ||
		c.Amnezia.TablePath() != "/opt/amnezia/awg/clientsTable" {
		t.Fatalf("%+v", c)
	}
	// As shipped: no client and no source yet, read-only for the first run.
	if !c.NoClients() || !c.ReadOnly || c.SourceAllowed(netip.MustParseAddr("203.0.113.27")) {
		t.Fatalf("the example must start without clients, read-only: %+v", c)
	}
	if got := c.Peers.ClientName("demo", "egress-1", ""); got != "watari · demo · egress-1" {
		t.Fatal(got)
	}
	// The commented client and sources, uncommented, are valid as written.
	var out []string
	block := false // in the commented lines right after an empty list
	for _, line := range strings.Split(string(b), "\n") {
		switch {
		case line == "clients: []" || line == "allowed_sources: []":
			line, block = strings.TrimSuffix(line, " []"), true
		case block && strings.HasPrefix(line, "#  "):
			line = line[1:]
		default:
			block = false
		}
		out = append(out, line)
	}
	c, err = Parse([]byte(strings.Join(out, "\n")))
	if err != nil {
		t.Fatalf("the example with its client uncommented: %v", err)
	}
	if !c.SourceAllowed(netip.MustParseAddr("203.0.113.27")) || c.SourceAllowed(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("allowed_sources")
	}
	if !c.SourceAllowed(netip.MustParseAddr("::ffff:203.0.113.27")) {
		t.Fatal("IPv4 address in IPv6 form")
	}
	p, _ := client.ParsePin(pin1)
	if cl, ok := c.ClientByPin(p); !ok || cl.Name != "demo-controller" || len(cl.Clusters) != 1 || cl.Clusters[0] != "demo" || cl.MaxSlots != 16 {
		t.Fatalf("client by pin: %+v %v", cl, ok)
	}
}

// The CA-mode client rules (the alternative in the example config).
func TestCAClientRules(t *testing.T) {
	c, err := Parse([]byte(`
server: {name: vpn1}
tls: {mode: ca, cert_file: /etc/bannin/tls/server.crt, key_file: /etc/bannin/tls/server.key, client_ca_file: /etc/bannin/tls/client-ca.crt}
clients:
  - uri: spiffe://example/demo/watari-controller
    clusters: [demo]
allowed_sources: [203.0.113.0/24]
`))
	if err != nil {
		t.Fatal(err)
	}
	cl, ok := c.ClientByIdentity([]string{"spiffe://example/demo/watari-controller"}, "")
	if !ok || cl.Clusters[0] != "demo" {
		t.Fatal("client by URI")
	}
	if _, ok := c.ClientByIdentity(nil, "spiffe://example/demo/watari-controller"); ok {
		t.Fatal("a URI rule must not match by CN")
	}
}

const minimal = `
server: {name: vpn1}
tls: {mode: ca, cert_file: /a, key_file: /b, client_ca_file: /c}
clients: [{uri: "spiffe://x/y", clusters: [c1]}]
allowed_sources: [10.0.0.0/8]
`

func TestErrors(t *testing.T) {
	cases := map[string]string{
		"unknown key":             minimal + "unknown: 1\n",
		"second document":         minimal + "---\nx: 1\n",
		"local not loopback":      minimal + "listen: {local: \"0.0.0.0:9201\"}\n",
		"uri and cn":              strings.Replace(minimal, `{uri: "spiffe://x/y", clusters: [c1]}`, `{uri: "spiffe://x/y", cn: "x", clusters: [c1]}`, 1),
		"cluster":                 strings.Replace(minimal, "[c1]", "[C_1]", 1),
		"no sources":              strings.Replace(minimal, "allowed_sources: [10.0.0.0/8]", "allowed_sources: []", 1),
		"path with ..":            minimal + "amnezia: {dir: /opt/../etc}\n",
		"container":               minimal + "amnezia: {container: \"a;b\"}\n",
		"template w/o {instance}": minimal + "peers: {name_template: \"x {cluster}\"}\n",
		"lease_ttl":               minimal + "peers: {lease_ttl: 1m}\n",
		"allocation":              minimal + "peers: {allocation: random}\n",
		"empty":                   "",
		"language":                minimal + "language: de\n",
	}
	for name, in := range cases {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if _, err := Parse([]byte(minimal)); err != nil {
		t.Fatalf("minimal config: %v", err)
	}
	// all problems at once
	_, err := Parse([]byte("server: {name: \"\"}\nallowed_sources: [x]\n"))
	if err == nil || !strings.Contains(err.Error(), "server.name") || !strings.Contains(err.Error(), "allowed_sources") || !strings.Contains(err.Error(), "cert_file") {
		t.Fatalf("expected a list of problems: %v", err)
	}
}

// An agent without any client is a valid configuration: it is installed and
// run before a cluster exists to be registered. It admits nobody; the rest
// of the config is validated as always.
func TestNoClients(t *testing.T) {
	const none = "server: {name: vpn1}\ntls: {mode: pinned, cert_file: /a, key_file: /b}\ninclude: [\"clients.d/*.yaml\"]\n"
	for name, in := range map[string]string{
		"absent":        none,
		"empty list":    none + "clients: []\n",
		"with sources":  none + "allowed_sources: [203.0.113.0/24]\n",
		"empty sources": none + "allowed_sources: []\n",
		"ca mode":       "server: {name: vpn1}\ntls: {mode: ca, cert_file: /a, key_file: /b, client_ca_file: /c}\n",
	} {
		c, err := Parse([]byte(in))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !c.NoClients() {
			t.Fatalf("%s: NoClients", name)
		}
		if name != "with sources" && c.SourceAllowed(netip.MustParseAddr("203.0.113.1")) {
			t.Fatalf("%s: an agent without clients and sources must admit nobody", name)
		}
	}
	if c, _ := Parse([]byte(minimal)); c.NoClients() {
		t.Fatal("NoClients with a client")
	}
	// Everything else is still checked.
	for name, in := range map[string]string{
		"no tls files": "server: {name: vpn1}\ntls: {mode: pinned}\n",
		"bad source":   none + "allowed_sources: [nope]\n",
		"bad include":  "server: {name: vpn1}\ntls: {mode: pinned, cert_file: /a, key_file: /b}\ninclude: [\"[\"]\n",
		"no name":      "tls: {mode: pinned, cert_file: /a, key_file: /b}\n",
		"unknown key":  none + "client: []\n",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// The first client without a list of its own still needs the common one.
	if _, err := Parse([]byte(none + "clients: [{name: a, public_key_sha256: [\"sha256:" + strings.Repeat("A", 43) + "=\"], clusters: [a]}]\n")); err == nil ||
		!strings.Contains(err.Error(), "allowed_sources") {
		t.Fatalf("a client without any source: %v", err)
	}
}

// tls.mode is required, and the error names the values.
func TestTLSModeRequired(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(minimal, "mode: ca, ", "", 1)))
	if err == nil || !strings.Contains(err.Error(), "tls.mode is required") ||
		!strings.Contains(err.Error(), "pinned") || !strings.Contains(err.Error(), "ca (") {
		t.Fatalf("a config without tls.mode: %v", err)
	}
}

// ca mode: clients by URI SAN or CN, a client CA is required.
func TestCAMode(t *testing.T) {
	c, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.TLS.Mode != ModeCA || !c.TLS.UsesCA() || c.TLS.UsesPins() {
		t.Fatalf("mode: %q", c.TLS.Mode)
	}
	if cl, ok := c.ClientByIdentity([]string{"spiffe://x/y"}, ""); !ok || cl.Identity() != "spiffe://x/y" {
		t.Fatal("client by URI")
	}
	if _, err := Parse([]byte(strings.Replace(minimal, ", client_ca_file: /c", "", 1))); err == nil {
		t.Fatal("ca mode without a CA must be an error")
	}
}

const pin1 = "sha256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
const pin2 = "sha256:LCa0a2j/xo/5m0U8HTBBNBNCLXBkg7+g+YpeiGJm564="

const pinnedCfg = `
server: {name: vpn1}
tls: {mode: pinned, cert_file: /a, key_file: /b}
clients:
  - name: demo-ctl
    public_key_sha256: ["` + pin1 + `"]
    clusters: [demo]
allowed_sources: [10.0.0.0/8]
`

func TestPinnedConfig(t *testing.T) {
	c, err := Parse([]byte(pinnedCfg))
	if err != nil {
		t.Fatal(err)
	}
	p, _ := client.ParsePin(pin1)
	cl, ok := c.ClientByPin(p)
	if !ok || cl.Name != "demo-ctl" || cl.Identity() != "name=demo-ctl" || !strings.HasPrefix(cl.PinIdentity(p), "demo-ctl@sha256:") {
		t.Fatalf("%+v %v", cl, ok)
	}
	q, _ := client.ParsePin(pin2)
	if _, ok := c.ClientByPin(q); ok {
		t.Fatal("unknown pin")
	}
	// hex notation of the same fingerprint
	hexPin := "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if _, err := Parse([]byte(strings.Replace(pinnedCfg, pin1, hexPin, 1))); err != nil {
		t.Fatalf("hex: %v", err)
	}
	cases := map[string]string{
		"CA in pinned":         strings.Replace(pinnedCfg, "key_file: /b}", "key_file: /b, client_ca_file: /c}", 1),
		"uri in pinned":        strings.Replace(pinnedCfg, "  - name: demo-ctl\n", "  - name: demo-ctl\n    uri: spiffe://x/y\n", 1),
		"no pins":              strings.Replace(pinnedCfg, `    public_key_sha256: ["`+pin1+`"]`+"\n", "", 1),
		"no name":              strings.Replace(pinnedCfg, "  - name: demo-ctl\n    public", "  - public", 1),
		"bad pin":              strings.Replace(pinnedCfg, pin1, "sha256:abc", 1),
		"no prefix":            strings.Replace(pinnedCfg, pin1, pin1[7:], 1),
		"duplicate pin":        strings.Replace(pinnedCfg, `["`+pin1+`"]`, `["`+pin1+`", "`+pin1+`"]`, 1),
		"unknown mode":         strings.Replace(pinnedCfg, "mode: pinned", "mode: none", 1),
		"pin in ca mode":       strings.Replace(minimal, `{uri: "spiffe://x/y", clusters: [c1]}`, `{uri: "spiffe://x/y", public_key_sha256: ["`+pin1+`"], name: a, clusters: [c1]}`, 1),
		"one key in two rules": pinnedCfg + "", // filled in below
		"name with a space":    strings.Replace(pinnedCfg, "name: demo-ctl", "name: \"a b\"", 1),
		"mixed without CA":     strings.Replace(pinnedCfg, "mode: pinned", "mode: mixed", 1),
		"mixed: empty rule":    strings.Replace(strings.Replace(pinnedCfg, "mode: pinned, cert_file: /a, key_file: /b", "mode: mixed, cert_file: /a, key_file: /b, client_ca_file: /c", 1), `    public_key_sha256: ["`+pin1+`"]`+"\n", "", 1),
	}
	cases["one key in two rules"] = strings.Replace(pinnedCfg, "allowed_sources", "  - {name: other, public_key_sha256: [\""+pin1+"\"], clusters: [x]}\nallowed_sources", 1)
	for name, in := range cases {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestMixedConfig(t *testing.T) {
	in := `
server: {name: vpn1}
tls: {mode: mixed, cert_file: /a, key_file: /b, client_ca_file: /c}
clients:
  - {uri: "spiffe://x/ctl", clusters: [c1]}
  - {name: ctl-pinned, public_key_sha256: ["` + pin1 + `", "` + pin2 + `"], clusters: [c3]}
  - {name: both, uri: "spiffe://x/both", public_key_sha256: ["sha256//` + pin2[7:] + `"], clusters: [c2]}
allowed_sources: [10.0.0.0/8]
`
	if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), "is already in clients[1]") {
		t.Fatalf("one key in two rules: %v", err)
	}
	in = strings.Replace(in, `["sha256//`+pin2[7:]+`"]`, `["sha256:`+strings.Repeat("ab", 32)+`"]`, 1)
	c, err := Parse([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if !c.TLS.UsesCA() || !c.TLS.UsesPins() {
		t.Fatal("mixed")
	}
	p2, _ := client.ParsePin(pin2)
	if cl, ok := c.ClientByPin(p2); !ok || cl.Name != "ctl-pinned" {
		t.Fatal("the second pin of the rule")
	}
	if cl, ok := c.ClientByIdentity([]string{"spiffe://x/both"}, ""); !ok || cl.Name != "both" {
		t.Fatal("a rule with uri and pin — matched by uri")
	}
	if _, ok := c.ClientByIdentity(nil, "ctl-pinned"); ok {
		t.Fatal("a pin-only rule must not match by CN")
	}
}

func TestForReload(t *testing.T) {
	old, _ := Parse([]byte(minimal))
	next, _ := Parse([]byte(minimal + `
listen: {api: ":8443"}
amnezia: {container: other}
state: {dir: /tmp/x, backups: 3}
peers: {reconcile_interval: 2m, max_slots: 5}
read_only: true
`))
	m, ignored := ForReload(old, next)
	if strings.Join(ignored, ",") != "listen,state.dir,amnezia,peers.reconcile_interval" {
		t.Fatalf("ignored: %v", ignored)
	}
	if m.Listen != old.Listen || m.Amnezia != old.Amnezia || m.State.Dir != old.State.Dir || m.Peers.ReconcileInterval != old.Peers.ReconcileInterval {
		t.Fatal("restart-only fields must keep their previous values")
	}
	if !m.ReadOnly || m.Peers.MaxSlots != 5 || m.State.Backups != 3 {
		t.Fatal("live-applicable fields must come from the new config")
	}
}
