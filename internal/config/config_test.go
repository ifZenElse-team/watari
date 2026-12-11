package config

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const minimal = `
upstreams:
  - name: vpn-2
`

func TestParseMinimalDefaults(t *testing.T) {
	c, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen.HTTP != ":8888" || c.Listen.SOCKS5 != ":1080" || c.Listen.Admin != ":9090" || c.Listen.Metrics != "" {
		t.Errorf("default listen: %+v", c.Listen)
	}
	if c.Selection.Policy != PolicyRoundRobin {
		t.Errorf("policy = %q", c.Selection.Policy)
	}
	if got := c.Proxy.ConnectPorts; len(got) != 2 || got[0] != 443 || got[1] != 563 {
		t.Errorf("connect_ports = %v, want [443 563] as in tinyproxy", got)
	}
	if c.Health.Fall != 2 || c.Health.Rise != 2 || c.Health.Interval.D() != 5*time.Second {
		t.Errorf("default health: %+v", c.Health)
	}
	if got := c.TunnelConfigPath(c.Upstreams[0], "egress-1"); got != "/etc/watari/tunnels/egress-1.vpn-2.conf" {
		t.Errorf("key path = %q", got)
	}
}

func TestParseFull(t *testing.T) {
	src := `
instance: egress-0
log_level: debug
listen: {http: ":8080", socks5: "", admin: ":9100"}
tunnels:
  config_file: /keys/{upstream}/{instance}.conf
  dns: [9.9.9.9]
  mtu: 1380
  dns_cache_ttl: 0s
upstreams:
  - name: a
  - name: b
    config_file: /other/{instance}-b.conf
selection: {policy: least_latency}
health:
  targets: [https://example.com/, "https://example.org:8443/x", http://1.2.3.4/]
  expect_status: [200, 204]
  interval: 2s
  timeout: 1500ms
  fall: 3
  rise: 1
proxy:
  max_connections: 10
  connect_timeout: 3s
  idle_timeout: 1m
  allowed_clients: [10.42.0.0/16, 127.0.0.1]
  connect_ports: [443]
  allowed_destinations: [10.8.1.1/32]
reload: {interval: 1s}
shutdown: {timeout: 0s}
`
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen.SOCKS5 != "" {
		t.Error("an empty string must turn socks5 off")
	}
	if got := c.TunnelConfigPath(c.Upstreams[0], "egress-0"); got != "/keys/a/egress-0.conf" {
		t.Errorf("path a = %q", got)
	}
	if got := c.TunnelConfigPath(c.Upstreams[1], "egress-0"); got != "/other/egress-0-b.conf" {
		t.Errorf("path b = %q", got)
	}
	if c.Health.Timeout.D() != 1500*time.Millisecond || c.Health.Fall != 3 {
		t.Errorf("health: %+v", c.Health)
	}
	// Lists replace the defaults entirely.
	if len(c.Proxy.AllowedClients) != 2 || c.Proxy.AllowedClients[1].Prefix != netip.MustParsePrefix("127.0.0.1/32") {
		t.Errorf("allowed_clients = %v", c.Proxy.AllowedClients)
	}
	if len(c.Proxy.ConnectPorts) != 1 || len(c.Health.Targets) != 3 {
		t.Errorf("lists: %v %v", c.Proxy.ConnectPorts, c.Health.Targets)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"unknown key":        {"upstreams: [{name: a}]\nproxi: {}\n", "proxi"},
		"unknown nested key": {"upstreams: [{name: a, key: x}]\n", "key"},
		"no upstreams":       {"log_level: info\n", "upstreams"},
		"repeated name":      {"upstreams: [{name: a}, {name: a}]\n", "is repeated"},
		"bad name":           {"upstreams: [{name: A_1}]\n", "upstreams[0].name"},
		"policy":             {"upstreams: [{name: a}]\nselection: {policy: random}\n", "selection.policy"},
		"template":           {"upstreams:\n  - name: a\n    config_file: \"/x/{pod}.conf\"\n", "placeholders"},
		"duration":           {"upstreams: [{name: a}]\nhealth: {interval: 5}\n", "duration"},
		"network":            {"upstreams: [{name: a}]\nproxy: {allowed_clients: [10.0.0.0/33]}\n", "network"},
		"empty clients":      {"upstreams: [{name: a}]\nproxy: {allowed_clients: []}\n", "allowed_clients"},
		"target":             {"upstreams: [{name: a}]\nhealth: {targets: [\"tls://x:443\"]}\n", "health.targets"},
		"code":               {"upstreams: [{name: a}]\nhealth: {expect_status: [99]}\n", "expect_status"},
		"telegram no token":  {"upstreams: [{name: a}]\nnotify: {telegram: {enabled: true, chat_id: \"1\"}}\n", "token_file"},
		"telegram no chat":   {"upstreams: [{name: a}]\nnotify: {telegram: {enabled: true, token_file: /t}}\n", "chat_id"},
		"port 0":             {"upstreams: [{name: a}]\nproxy: {connect_ports: [0]}\n", "port 0"},
		"two documents":      {"upstreams: [{name: a}]\n---\nupstreams: [{name: b}]\n", "more than one"},
		"one address twice":  {"upstreams: [{name: a}]\nlisten: {http: ':1', admin: ':1'}\n", "the same address"},
		"level":              {"upstreams: [{name: a}]\nlog_level: trace\n", "log_level"},
		"dns":                {"upstreams: [{name: a}]\ntunnels: {dns: [dns.google]}\n", "tunnels.dns"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestValidateCollectsAll(t *testing.T) {
	_, err := Parse([]byte("upstreams: [{name: a}]\nhealth: {fall: 0, rise: 0}\nproxy: {max_connections: 0}\n"))
	if err == nil {
		t.Fatal("an error is required")
	}
	for _, want := range []string{"health.fall", "health.rise", "proxy.max_connections"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
}

func TestResolveInstance(t *testing.T) {
	env := func(v string) func(string) string { return func(string) string { return v } }
	host := func(h string, err error) func() (string, error) { return func() (string, error) { return h, err } }

	if got, _ := ResolveInstance("egress-9", env("x"), host("y", nil)); got != "egress-9" {
		t.Errorf("from the configuration: %q", got)
	}
	if got, _ := ResolveInstance("", env("egress-1"), host("y", nil)); got != "egress-1" {
		t.Errorf("from the environment: %q", got)
	}
	if got, _ := ResolveInstance("", env(""), host("Egress-2.egress.svc", nil)); got != "egress-2" {
		t.Errorf("from the host name: %q", got)
	}
	if _, err := ResolveInstance("", env(""), host("", errors.New("none"))); err == nil {
		t.Error("an error is required without a host name")
	}
	if _, err := ResolveInstance("", env("bad/name"), host("", nil)); err == nil {
		t.Error("an invalid name must be rejected")
	}
}

func TestParseTarget(t *testing.T) {
	ok := map[string]Target{
		"https://api.anthropic.com/":    {URL: "https://api.anthropic.com/", Host: "api.anthropic.com", Port: "443"},
		"http://example.com:8080/x":     {URL: "http://example.com:8080/x", Host: "example.com", Port: "8080"},
		"https://[2001:db8::1]/cdn-cgi": {URL: "https://[2001:db8::1]/cdn-cgi", Host: "2001:db8::1", Port: "443"},
	}
	for s, want := range ok {
		got, err := ParseTarget(s)
		if err != nil || got != want || got.String() != s {
			t.Errorf("%s: %+v, %v", s, got, err)
		}
	}
	for _, s := range []string{"tls://host:443", "tcp://host:22", "ftp://host/", "nohost", "https://user:pw@host/", "https://"} {
		if _, err := ParseTarget(s); err == nil {
			t.Errorf("%s: an error is required", s)
		}
	}
}

func TestParsePrefix(t *testing.T) {
	p, err := ParsePrefix("10.1.2.3/8")
	if err != nil || p.String() != "10.0.0.0/8" {
		t.Errorf("masking: %v %v", p, err)
	}
	p, err = ParsePrefix("::ffff:127.0.0.1")
	if err != nil || p.String() != "127.0.0.1/32" {
		t.Errorf("mapped address: %v %v", p, err)
	}
}

func TestManagedUpstreamConfig(t *testing.T) {
	const pin = "HIgo9xNzJMWLKASShiTqIybxZ0U3wGLiUeJ1PKf8ykw="
	ok := `
upstreams:
  - {name: vpn-1, key_source: managed, server_public_key: "` + pin + `"}
  - {name: vpn-2}
  - {name: vpn-3, key_source: file}
managed: {state_dir: /run/watari/state}
`
	c, err := Parse([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if !c.Upstreams[0].Managed() || c.Upstreams[1].Managed() || c.Upstreams[2].Managed() {
		t.Fatal("Managed()")
	}
	if c.Managed.AlertAfter.D() != 10*time.Minute || c.Managed.StateDir != "/run/watari/state" {
		t.Fatalf("managed: %+v", c.Managed)
	}
	for name, bad := range map[string]string{
		"no pinned key":  "upstreams: [{name: vpn-1, key_source: managed}]",
		"bad key":        "upstreams: [{name: vpn-1, key_source: managed, server_public_key: abc}]",
		"unknown source": "upstreams: [{name: vpn-1, key_source: vault}]",
		"key on file":    `upstreams: [{name: vpn-1, server_public_key: "` + pin + `"}]`,
		"relative dir":   "upstreams: [{name: vpn-1}]\nmanaged: {state_dir: state}",
		"negative alert": "upstreams: [{name: vpn-1}]\nmanaged: {alert_after: -1s}",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s: no error found", name)
		}
	}
}

// listen.metrics is optional (off by default) and must not repeat another
// listen address.
func TestListenMetrics(t *testing.T) {
	c, err := Parse([]byte("listen: {metrics: \":9091\"}\n" + minimal))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen.Metrics != ":9091" || c.Listen.Admin != ":9090" {
		t.Errorf("listen: %+v", c.Listen)
	}
	for field, addr := range map[string]string{"admin": ":9090", "http": ":8888", "socks5": ":1080"} {
		_, err := Parse([]byte("listen: {metrics: \"" + addr + "\"}\n" + minimal))
		if err == nil || !strings.Contains(err.Error(), "listen."+field+" and listen.metrics") {
			t.Errorf("metrics on the %s address %s: %v", field, addr, err)
		}
	}
	// Port 0 (any free port, tests) may repeat.
	if _, err := Parse([]byte("listen: {admin: \"127.0.0.1:0\", metrics: \"127.0.0.1:0\"}\n" + minimal)); err != nil {
		t.Errorf("port 0 twice: %v", err)
	}
}
