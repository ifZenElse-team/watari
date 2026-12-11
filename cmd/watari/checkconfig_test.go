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
	t.Setenv("EGRESS_INSTANCE", "")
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

// Warnings do not change the exit code.
func TestCheckConfigWarnings(t *testing.T) {
	text := `
tunnels: {config_file: "/etc/egress/tunnels/{upstream}.conf"}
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
