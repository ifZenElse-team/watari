package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// testCLI is a command in English writing to the given buffers.
func testCLI(out, errOut *bytes.Buffer) *cli {
	return &cli{lang: i18n.EN, stdout: out, stderr: errOut}
}

func writeFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The example ConfigMap from deploy/k8s passes -check-config without key
// files and an instance name (CI has neither).
func TestCheckConfigDeployExample(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/k8s/configmap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WATARI_INSTANCE", "")
	var out, errOut bytes.Buffer
	if code := testCLI(&out, &errOut).checkConfig(writeFile(t, cm.Data["config.yaml"])); code != 0 {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "the configuration is valid; 3 upstreams (vpn-1, vpn-2, vpn-3)") || strings.Contains(out.String(), "warning") {
		t.Errorf("output:\n%s", out.String())
	}
}

// All errors at once, exit code 1.
func TestCheckConfigErrors(t *testing.T) {
	bad := `
listen: {http: ":8888", admin: ":9090"}
upstreams: [{name: vpn-1}]
health:
  targets: ["ftp://example.com/", "https:///path"]
proxy:
  allowed_clients: []
  connect_ports: []
`
	var out, errOut bytes.Buffer
	if code := testCLI(&out, &errOut).checkConfig(writeFile(t, bad)); code != 1 {
		t.Fatalf("code %d", code)
	}
	for _, want := range []string{"ftp://example.com/", "https:///path", "proxy.allowed_clients", "proxy.connect_ports"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("no %q in:\n%s", want, errOut.String())
		}
	}
	if code := testCLI(&out, &errOut).checkConfig(filepath.Join(t.TempDir(), "missing.yaml")); code != 1 {
		t.Errorf("missing file: code %d", code)
	}
}

// The running services skip configuration keys they do not know (a file
// written for a newer version), but the explicit checks stay strict: a typo
// in a key is an error for -check-config, -check and `controller -check`.
func TestChecksRefuseUnknownKeys(t *testing.T) {
	instance := "upstreams: [{name: vpn-1}]\nhealht: {interval: 5s}\n"
	controller := "listen: \":9090\"\nupstreams: [{name: vpn-1}]\ndiscovery: {static: [\"127.0.0.1:1\"]}\nexpected_instances: 1\npol: {interval: 5s}\n"
	for name, c := range map[string]struct {
		run  func(c *cli, path string) int
		text string
		want string
	}{
		"-check-config":     {(*cli).checkConfig, instance, "healht"},
		"-check":            {(*cli).check, instance, "healht"},
		"controller -check": {(*cli).controllerCheck, controller, "pol"},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			if code := c.run(testCLI(&out, &errOut), writeFile(t, c.text)); code != 1 {
				t.Fatalf("code %d, stdout:\n%s", code, out.String())
			}
			if !strings.Contains(errOut.String(), c.want) {
				t.Fatalf("the unknown key is not named:\n%s", errOut.String())
			}
		})
	}
}

// `controller -check` refuses the removed scaling mode per-node with a
// message naming daemonset and the changelog, in the language of the
// command.
func TestControllerCheckRefusesPerNode(t *testing.T) {
	text := "listen: \":9090\"\nupstreams: [{name: vpn-1}]\ndiscovery: {static: [\"127.0.0.1:1\"]}\n" +
		"scaling: {mode: per-node, manage: true, statefulset: egress, change_interval: 2m, node_grace: 2m}\n"
	for _, l := range i18n.Supported {
		var out, errOut bytes.Buffer
		c := testCLI(&out, &errOut)
		c.lang = l
		if code := c.controllerCheck(writeFile(t, text)); code != 1 {
			t.Fatalf("%s: code %d, stdout:\n%s", l, code, out.String())
		}
		if want := i18n.T(l, "scaling.config.per_node_removed"); !strings.Contains(errOut.String(), want) {
			t.Fatalf("%s: no %q in:\n%s", l, want, errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	testCLI(&out, &errOut).controllerCheck(writeFile(t, text))
	for _, want := range []string{"per-node was removed in 1.9.0", "scaling.mode: daemonset", "CHANGELOG.md"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("no %q in:\n%s", want, errOut.String())
		}
	}
}

// Warnings do not change the exit code.
func TestCheckConfigWarnings(t *testing.T) {
	text := `
tunnels: {config_file: "/etc/watari/tunnels/{upstream}.conf"}
upstreams: [{name: vpn-1}]
health:
  targets: ["http://example.com/", "https://1.1.1.1/", "http://example.com/"]
`
	var out, errOut bytes.Buffer
	if code := testCLI(&out, &errOut).checkConfig(writeFile(t, text)); code != 0 {
		t.Fatalf("code %d: %s", code, errOut.String())
	}
	for _, want := range []string{"without TLS", "an address instead of a name", "is repeated", "has no {instance}"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("no %q in:\n%s", want, out.String())
		}
	}
}

// -check with a managed upstream: there is no key file for it (the
// controller delivers the key), so it is not read and the check passes; a
// key file upstream next to it is still checked.
func TestCheckSkipsManagedUpstreams(t *testing.T) {
	dir := t.TempDir()
	cfg := `
instance: egress-0
upstreams:
  - {name: vpn-1, key_source: managed, server_public_key: "HIgo9xNzJMWLKASShiTqIybxZ0U3wGLiUeJ1PKf8ykw="}
managed: {state_dir: /run/watari/state}
tunnels: {config_file: "` + dir + `/{instance}-{upstream}.conf"}
`
	var out, errOut bytes.Buffer
	if code := testCLI(&out, &errOut).check(writeFile(t, cfg)); code != 0 {
		t.Fatalf("code %d:\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "vpn-1") || !strings.Contains(out.String(), "managed: the key comes from the controller") || strings.Contains(out.String(), "unreadable") {
		t.Errorf("output:\n%s", out.String())
	}

	// A key file upstream without its file still fails the check.
	out.Reset()
	cfg = strings.Replace(cfg, "managed: {state_dir", "  - {name: vpn-2}\nmanaged: {state_dir", 1)
	if code := testCLI(&out, &errOut).check(writeFile(t, cfg)); code != 2 {
		t.Fatalf("code %d, want 2:\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "egress-0-vpn-2.conf: unreadable") {
		t.Errorf("output:\n%s", out.String())
	}
}
