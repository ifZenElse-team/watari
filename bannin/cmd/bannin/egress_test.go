package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
	"go.yaml.in/yaml/v3"
)

// egressConfig writes the quick-start config (no clients, read-only) with
// the container and the interface left to detection, and server/listen
// lines of the test's choice; it returns the config path, the fake server
// and the agent fingerprint.
func egressConfig(t *testing.T, server, extra string) (string, *fake.Container, string) {
	t.Helper()
	dir := t.TempDir()
	fk := fake.New("alice")
	prev := newExecutor
	newExecutor = func(*config.Config) host.Executor { return fk }
	t.Cleanup(func() { newExecutor = prev })
	pin, err := client.WriteKeyPair(filepath.Join(dir, "agent.crt"), filepath.Join(dir, "agent.key"),
		client.KeygenOptions{Name: "vpn1", Usage: client.UsageServer}, false)
	if err != nil {
		t.Fatal(err)
	}
	body := `
server: ` + server + `
amnezia: {docker: docker}
state: {dir: ` + filepath.Join(dir, "state") + `}
tls: {mode: pinned, cert_file: ` + filepath.Join(dir, "agent.crt") + `, key_file: ` + filepath.Join(dir, "agent.key") + `}
clients: []
include: [clients.d/*.yaml]
read_only: true
` + extra
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, fk, pin.String()
}

// The entry for spec.servers[] of the Egress object: the endpoint with the
// detected port, the live server key, the agent URL and its fingerprint;
// the same values in -json; without clients, in read_only, as the service
// user or as root, and nothing on the server changes.
func TestEgressEntry(t *testing.T) {
	for _, euid := range []int{4242, 0} {
		asUser(t, euid, -1)
		cfg, fk, pin := egressConfig(t, "{name: VPN_1.example, endpoint: vpn1.example.com}", "")
		code, out, errs := bannin(t, "egress", "-config", cfg)
		if code != 0 || errs != "" {
			t.Fatalf("euid %d: %d\n%s%s", euid, code, out, errs)
		}
		want := `    - name: vpn-1-example
      endpoint: "vpn1.example.com:33355"
      serverPublicKey: "` + fk.PubOf() + `"
      agent:
        url: "https://vpn1.example.com:7443"
        pins: ["` + pin + `"]
`
		if out != want {
			t.Fatalf("euid %d:\n%s\nwant:\n%s", euid, out, want)
		}
		// Pasted under `servers:` it is a valid list of one server.
		var doc struct {
			Servers []struct {
				Name, Endpoint  string
				ServerPublicKey string `yaml:"serverPublicKey"`
				Agent           struct {
					URL  string `yaml:"url"`
					Pins []string
				}
			}
		}
		if err := yaml.Unmarshal([]byte("servers:\n"+out), &doc); err != nil || len(doc.Servers) != 1 ||
			doc.Servers[0].Agent.Pins[0] != pin || doc.Servers[0].Endpoint != "vpn1.example.com:33355" ||
			doc.Servers[0].ServerPublicKey != fk.PubOf() || doc.Servers[0].Agent.URL != "https://vpn1.example.com:7443" {
			t.Fatalf("not YAML of one server: %v %+v", err, doc)
		}

		code, out, _ = bannin(t, "egress", "-config", cfg, "-json")
		var got egressServer
		if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatalf("-json: %d %s", code, out)
		}
		if got.Name != "vpn-1-example" || got.Endpoint != "vpn1.example.com:33355" || got.Agent.URL != "https://vpn1.example.com:7443" ||
			got.ServerPublicKey != fk.PubOf() || len(got.Agent.Pins) != 1 || got.Agent.Pins[0] != pin {
			t.Fatalf("-json differs: %+v", got)
		}
		for _, k := range []string{`"name"`, `"endpoint"`, `"serverPublicKey"`, `"agent"`, `"url"`, `"pins"`} {
			if !strings.Contains(out, k) {
				t.Fatalf("-json without %s: %s", k, out)
			}
		}
		// Only reads: no stdin into the container (file writes), no awg set or syncconf.
		for _, call := range fk.Calls {
			for _, a := range call {
				if a == "-i" || a == "set" || a == "syncconf" {
					t.Fatalf("the command changed the server: %v", call)
				}
			}
		}
		if len(fk.Unknown) != 0 {
			t.Fatalf("commands the fake does not know: %v", fk.Unknown)
		}
	}
}

// An endpoint with its own port keeps it (a port forwarded elsewhere); the
// agent URL takes the API port of listen.api; IPv6 hosts are bracketed;
// ca mode prints no pins and says why.
func TestEgressEndpointForms(t *testing.T) {
	asUser(t, 4242, -1)
	cfg, _, _ := egressConfig(t, "{name: vpn1, endpoint: 'vpn1.example.com:51820'}", "listen: {api: '0.0.0.0:8443'}\n")
	code, out, errs := bannin(t, "egress", "-config", cfg, "-json")
	var got egressServer
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.Endpoint != "vpn1.example.com:51820" ||
		got.Agent.URL != "https://vpn1.example.com:8443" {
		t.Fatalf("%d %s %s", code, out, errs)
	}
	cfg, _, _ = egressConfig(t, "{name: vpn1, endpoint: '[2001:db8::1]'}", "")
	if code, out, errs := bannin(t, "egress", "-config", cfg, "-json"); code != 0 || json.Unmarshal([]byte(out), &got) != nil ||
		got.Endpoint != "[2001:db8::1]:33355" || got.Agent.URL != "https://[2001:db8::1]:7443" {
		t.Fatalf("IPv6: %d %s %s", code, out, errs)
	}

	for in, want := range map[string]string{"vpn1": "vpn1", "VPN_1.example": "vpn-1-example", "-a-": "a", "...": "vpn",
		strings.Repeat("a", 40): strings.Repeat("a", 32)} {
		if got := egressName(in); got != want {
			t.Errorf("egressName(%q) = %q, want %q", in, got, want)
		}
	}
}

// Clear errors: no server.endpoint, no running container (detected or
// configured), no agent certificate.
func TestEgressErrors(t *testing.T) {
	asUser(t, 4242, -1)
	cfg, _, _ := egressConfig(t, "{name: vpn1}", "")
	if code, out, errs := bannin(t, "egress", "-config", cfg); code != 1 || out != "" ||
		!strings.Contains(errs, "server.endpoint is not set in "+cfg+": set it to the public name or address of this server") {
		t.Fatalf("no endpoint: %d %q %s", code, out, errs)
	}

	cfg, fk, _ := egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
	fk.Running = false
	if code, out, errs := bannin(t, "egress", "-config", cfg); code != 1 || out != "" ||
		!strings.Contains(errs, "no running AmneziaWG container matches ^amnezia-awg") || !strings.Contains(errs, "docker ps -a") {
		t.Fatalf("no container: %d %q %s", code, out, errs)
	}

	cfg, fk, _ = egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
	b, _ := os.ReadFile(cfg)
	if err := os.WriteFile(cfg, []byte(strings.Replace(string(b), "amnezia: {docker: docker}",
		"amnezia: {docker: docker, container: "+fake.Name+", interface: "+fake.Iface+"}", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	fk.Running = false
	if code, out, errs := bannin(t, "egress", "-config", cfg); code != 1 || out != "" ||
		!strings.Contains(errs, "the AmneziaWG container "+fake.Name+" is not running") ||
		!strings.Contains(errs, "Start it: docker start "+fake.Name) {
		t.Fatalf("container stopped: %d %q %s", code, out, errs)
	}

	cfg, _, _ = egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
	if err := os.Remove(filepath.Join(filepath.Dir(cfg), "agent.crt")); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := bannin(t, "egress", "-config", cfg); code != 1 || !strings.Contains(errs, "the agent certificate") {
		t.Fatalf("no certificate: %d %s", code, errs)
	}
	if code, _, _ := bannin(t, "egress", "-config", cfg, "extra"); code != 2 {
		t.Fatalf("an argument: %d", code)
	}
	// The same in Russian.
	cfg, fk, _ = egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
	fk.Running = false
	var out, errb strings.Builder
	head, _, _ := strings.Cut(i18n.T(i18n.RU, "egress.no_container", "pattern", "^amnezia-awg"), "(")
	if code := run([]string{"-lang", "ru", "egress", "-config", cfg}, &out, &errb); code != 1 ||
		!strings.HasPrefix(errb.String(), head) {
		t.Fatalf("ru: %d %s", code, errb.String())
	}
}
