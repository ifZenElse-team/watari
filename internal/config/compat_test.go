package config

import (
	"strings"
	"testing"
	"time"
)

// A production configuration of the previous form (gitops repository,
// infrastructure/controllers/egress/configmap.yaml as of 2026-12-09; chat_id
// replaced) is accepted unchanged and gets the new defaults.
const previousProduction = `
log_level: info
listen:
  http: ":8888"
  socks5: ":1080"
  admin: ":9090"
tunnels:
  config_file: /etc/watari/tunnels/{instance}.{upstream}.conf
  dns: [1.1.1.1, 1.0.0.1]
upstreams:
  - name: vpn-1
  - name: vpn-2
  - name: vpn-3
selection:
  policy: round_robin
health:
  targets:
    - https://www.cloudflare.com/cdn-cgi/trace
    - https://www.gstatic.com/generate_204
  interval: 15s
  timeout: 5s
  fall: 2
  rise: 2
proxy:
  max_connections: 1024
  connect_timeout: 5s
  idle_timeout: 10m
  allowed_clients: [10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16]
  connect_ports: [443, 563]
shutdown:
  timeout: 25s
notify:
  telegram:
    enabled: true
    token_file: /etc/watari/telegram/token
    chat_id: "-100XXXXXXXXXX"
    thread_id: 42
    prefix: cluster-a
    hold: 45s
    min_interval: 10m
    silent_recovery: true
  queue:
    store: redis
    redis:
      sentinel_addrs: [sentinel.redis.example:26379]
      master_name: mymaster
      key_prefix: "egress:"
`

func TestPreviousProductionConfigAccepted(t *testing.T) {
	c, err := Parse([]byte(previousProduction))
	if err != nil {
		t.Fatalf("the previous production configuration was rejected: %v", err)
	}
	if len(c.Upstreams) != 3 || c.Upstreams[1].Endpoint != "" || c.Upstreams[1].Title != "" || c.Upstreams[1].Country != "" {
		t.Errorf("upstreams: %+v", c.Upstreams)
	}
	if c.Tunnels.EndpointResolveInterval.D() != 5*time.Minute {
		t.Errorf("default endpoint_resolve_interval: %v", c.Tunnels.EndpointResolveInterval)
	}
	e := c.ExitDetection
	if !e.Enabled || e.URL != DefaultExitDetectionURL || e.Format != ExitFormatCloudflareTrace || e.Interval.D() != 5*time.Minute {
		t.Errorf("default exit_detection: %+v", e)
	}
}

func TestUpstreamEndpointAndMeta(t *testing.T) {
	c, err := Parse([]byte(`
upstreams:
  - name: vpn-1
    endpoint: "amnezia-01.infra.example.space:33355"
    title: VPN-01
    hosting: HostCo
    city: Amsterdam
    country: nl
  - name: vpn-2
    endpoint: amnezia-02.infra.example.space.
  - name: vpn-3
    endpoint: "[2001:db8::1]:51820"
  - name: vpn-4
    endpoint: 192.0.2.4
tunnels:
  endpoint_resolve_interval: 0s
exit_detection:
  url: https://ifconfig.example/json?token=x
  format: json
  json_fields: {ip: ip, country: country_iso}
  interval: 10m
  timeout: 3s
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Upstreams[0].Country != "nl" || c.Upstreams[0].Hosting != "HostCo" {
		t.Errorf("description: %+v", c.Upstreams[0])
	}
	if c.Tunnels.EndpointResolveInterval != 0 || c.ExitDetection.Format != ExitFormatJSON {
		t.Errorf("%+v %+v", c.Tunnels, c.ExitDetection)
	}
}

func TestUpstreamEndpointAndMetaErrors(t *testing.T) {
	cases := map[string]string{
		"endpoint: port":         "upstreams: [{name: a, endpoint: \"host.example:0\"}]",
		"endpoint: port letters": "upstreams: [{name: a, endpoint: \"host.example:x\"}]",
		"endpoint: name":         "upstreams: [{name: a, endpoint: \"bad_name.example:1\"}]",
		"endpoint: empty":        "upstreams: [{name: a, endpoint: \":51820\"}]",
		"country":                "upstreams: [{name: a, country: Sweden}]",
		"country alpha-3":        "upstreams: [{name: a, country: SWE}]",
		"title newline":          "upstreams: [{name: a, title: \"a\\nb\"}]",
		"resolve interval":       "upstreams: [{name: a}]\ntunnels: {endpoint_resolve_interval: 10ms}",
		"exit format":            "upstreams: [{name: a}]\nexit_detection: {format: xml}",
		"exit url":               "upstreams: [{name: a}]\nexit_detection: {url: \"ftp://x\"}",
		"exit url user":          "upstreams: [{name: a}]\nexit_detection: {url: \"https://u:p@x/\"}",
		"exit json without ip":   "upstreams: [{name: a}]\nexit_detection: {format: json, json_fields: {ip: \"\"}}",
		"exit interval":          "upstreams: [{name: a}]\nexit_detection: {interval: 10ms}",
		"exit unknown":           "upstreams: [{name: a}]\nexit_detection: {urls: []}",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); err == nil {
				t.Fatal("an error is required")
			}
		})
	}
	// Disabled detection does not check the other fields.
	if _, err := Parse([]byte("upstreams: [{name: a}]\nexit_detection: {enabled: false, format: xml}")); err != nil {
		t.Errorf("disabled: %v", err)
	}
}

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		in   string
		host string
		port uint16
		bad  bool
	}{
		{"amnezia-02.example:33355", "amnezia-02.example", 33355, false},
		{"amnezia-02.example.:33355", "amnezia-02.example.", 33355, false},
		{"amnezia-02.example", "amnezia-02.example", 0, false},
		{"192.0.2.1:51820", "192.0.2.1", 51820, false},
		{"192.0.2.1", "192.0.2.1", 0, false},
		{"[2001:db8::1]:51820", "2001:db8::1", 51820, false},
		{"2001:db8::1", "2001:db8::1", 0, false},
		{"host:70000", "", 0, true},
		{"-bad.example:1", "", 0, true},
		{"a..b:1", "", 0, true},
		{"", "", 0, true},
	}
	for _, c := range cases {
		h, p, err := ParseEndpoint(c.in)
		if (err != nil) != c.bad || h != c.host || p != c.port {
			t.Errorf("%q: %q %d %v", c.in, h, p, err)
		}
	}
}

func TestTargetDisplayHidesQuery(t *testing.T) {
	tg, err := ParseTarget("https://ipinfo.example/json?token=SECRET#frag")
	if err != nil {
		t.Fatal(err)
	}
	if d := tg.Display(); strings.Contains(d, "SECRET") || d != "https://ipinfo.example/json" {
		t.Errorf("Display = %q", d)
	}
}
