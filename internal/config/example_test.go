package config

import (
	"os"
	"testing"

	"go.yaml.in/yaml/v3"
)

// The example configuration in deploy/k8s must pass validation.
func TestDeployExampleConfig(t *testing.T) {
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
	c, err := Parse([]byte(cm.Data["config.yaml"]))
	if err != nil {
		t.Fatalf("example from deploy/k8s/configmap.yaml: %v", err)
	}
	if got := c.TunnelConfigPath(c.Upstreams[1], "egress-2"); got != "/etc/watari/tunnels/egress-2.vpn-2.conf" {
		t.Errorf("key path: %s", got)
	}
}
