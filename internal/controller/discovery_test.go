package controller

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// dnsConfig is discovery by DNS on port 9090.
func dnsConfig(expected int) string {
	return "listen: \"127.0.0.1:0\"\nexpected_instances: " + itoa(expected) + `
discovery: {dns: egress-headless.egress.svc.cluster.local, port: 9090}
poll: {interval: 1s, timeout: 500ms, stale_after: 15s, forget_after: 1m}
reload: {interval: 1h}
`
}

// podNet is a fake "pod network": address 10.42.0.N:9090 from the DNS answer
// is routed to a fake instance (or nowhere: "the pod does not listen").
type podNet struct {
	mu sync.Mutex
	m  map[string]string
}

func (p *podNet) set(podAddr string, f *fakeInstance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f == nil {
		delete(p.m, podAddr)
		return
	}
	p.m[podAddr] = f.addr()
}

func (p *podNet) client() *http.Client {
	d := &net.Dialer{}
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			p.mu.Lock()
			real, ok := p.m[addr]
			p.mu.Unlock()
			if !ok {
				return nil, fmt.Errorf("dial tcp %s: connect: connection refused", addr)
			}
			return d.DialContext(ctx, network, real)
		},
	}}
}

func newDNSCtl(t *testing.T, expected int) (*testCtl, *fakeResolver, *podNet) {
	t.Helper()
	res := &fakeResolver{}
	pn := &podNet{m: map[string]string{}}
	tc := newCtlOpts(t, dnsConfig(expected), Options{Resolver: res, Client: pn.client()})
	return tc, res, pn
}

func TestDiscoveryDNSChanges(t *testing.T) {
	tc, res, pn := newDNSCtl(t, 2)
	pn.set("10.42.0.1:9090", newFake(t, "egress-0", "v1", allUp))
	res.set([]string{"10.42.0.1"}, nil)

	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "1 of 2 visible")
	if r.Controller.Discovery.Mode != "dns" || strings.Join(r.Controller.Discovery.Addresses, ",") != "10.42.0.1:9090" {
		t.Errorf("discovery: %+v", r.Controller.Discovery)
	}

	// A second address appeared and does not answer yet (the pod is starting).
	res.set([]string{"10.42.0.2", "10.42.0.1"}, nil)
	r = tc.cycleNow(t)
	if r.Summary.InstancesVisible != 2 || findInstance(r, "10.42.0.2:9090") == nil {
		t.Fatalf("the new address was not picked up: %+v", r.Instances)
	}
	wantVerdict(t, r, VerdictDegraded, "10.42.0.2:9090 is not answering")

	// It answered: the name comes from its /status.
	pn.set("10.42.0.2:9090", newFake(t, "egress-1", "v1", allUp))
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if in := findInstance(r, "egress-1"); in == nil || in.Address != "10.42.0.2:9090" || in.NameSource != NameFromStatus {
		t.Fatalf("egress-1: %+v", r.Instances)
	}

	// A DNS error (not "no such name"): the previous list is kept.
	res.set(nil, &net.DNSError{Err: "server misbehaving", Name: "egress-headless", IsTemporary: true})
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if r.Summary.InstancesVisible != 2 || r.Controller.Discovery.LastError == "" {
		t.Fatalf("the list must be kept on a DNS error: %+v / %+v", r.Summary, r.Controller.Discovery)
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "server misbehaving") {
		t.Errorf("notes: %v", r.Notes)
	}

	// A nameless address gone from DNS is removed at once.
	res.set([]string{"10.42.0.1", "10.42.0.2", "10.42.0.9"}, nil)
	tc.cycleNow(t)
	res.set([]string{"10.42.0.1", "10.42.0.2"}, nil)
	if r = tc.cycleNow(t); len(r.Instances) != 2 {
		t.Fatalf("a nameless gone address must disappear: %+v", r.Instances)
	}

	// "No such name": there are no instances at all; the known ones are shown as gone.
	res.set(nil, &net.DNSError{Err: "no such host", Name: "egress-headless", IsNotFound: true})
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictCritical, "no instance found")
	if in := findInstance(r, "egress-0"); in == nil || in.State != InstanceGone || in.InDiscovery || r.Summary.InstancesMissing != 2 {
		t.Fatalf("a gone instance is shown as gone: %+v", r.Instances)
	}

	// After forget_after it is forgotten.
	tc.clk.Add(2 * time.Minute)
	if r = tc.cycleNow(t); len(r.Instances) != 0 {
		t.Fatalf("must be forgotten: %+v", r.Instances)
	}
}

// The pod was recreated with a new address: the old address drops out of
// DNS, the new one answers with the same name; the report has one row with
// the new address.
func TestDiscoveryPodNewAddress(t *testing.T) {
	tc, res, pn := newDNSCtl(t, 1)
	pn.set("10.42.0.1:9090", newFake(t, "egress-0", "v1", allUp))
	res.set([]string{"10.42.0.1"}, nil)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")

	// A restart: the new address is already in DNS (publishNotReadyAddresses), the old one is not yet.
	pn.set("10.42.0.1:9090", nil)
	res.set([]string{"10.42.0.7"}, nil)
	r := tc.cycleNow(t)
	if in := findInstance(r, "egress-0"); in == nil || in.State != InstanceGone {
		t.Fatalf("gone: %+v", r.Instances)
	}
	wantVerdict(t, r, VerdictCritical, "no instance is answering")

	pn.set("10.42.0.7:9090", newFake(t, "egress-0", "v2", allUp))
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if len(r.Instances) != 1 || r.Instances[0].Address != "10.42.0.7:9090" || r.Instances[0].Version != "v2" {
		t.Fatalf("after recreation: %+v", r.Instances)
	}
}

func TestDNSResolverUsed(t *testing.T) {
	res := &fakeResolver{}
	res.set(nil, errors.New("boom"))
	tc := newCtlOpts(t, dnsConfig(1), Options{Resolver: res})
	r := tc.cycleNow(t)
	if res.asks != 1 || r.Controller.Discovery.LastError != "boom" {
		t.Errorf("resolver: %d %+v", res.asks, r.Controller.Discovery)
	}
	// Nothing found since the start: unknown within the startup window
	// (#82), then critical.
	wantVerdict(t, r, VerdictUnknown, "has not found any instance yet: instance discovery failed (boom)")
	tc.clk.Add(16 * time.Second)
	wantVerdict(t, tc.cycleNow(t), VerdictCritical, "no instance found (boom)")
}

func TestConfigValidation(t *testing.T) {
	ok := "discovery: {static: [\"127.0.0.1:9090\"]}\n"
	c, err := ParseConfig([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if c.Poll.Interval.D() != 5*time.Second || c.Poll.Timeout.D() != 3*time.Second || c.Poll.StaleAfter.D() != 15*time.Second ||
		c.Check.MaxWait.D() != 10*time.Minute || c.Listen != ":9090" || c.ExpectedInstances != 1 {
		t.Errorf("defaults: %+v", c)
	}
	for name, text := range map[string]string{
		"unknown key":        ok + "pol: {}\n",
		"no discovery":       "expected_instances: 3\n",
		"dns and static":     "discovery: {dns: a.b, static: [\"1.2.3.4:1\"]}\n",
		"bad address":        "discovery: {static: [\"no-port\"]}\n",
		"bad port":           "discovery: {dns: a.b, port: 0}\n",
		"timeout > interval": ok + "poll: {interval: 1s, timeout: 2s}\n",
		"stale < interval":   ok + "poll: {interval: 10s, timeout: 1s, stale_after: 5s}\n",
		"forget < stale":     ok + "poll: {stale_after: 30s, forget_after: 10s}\n",
		"expected 0":         ok + "expected_instances: 0\n",
		"upstream name":      ok + "upstreams: [{name: VPN_1}]\n",
		"repeated upstream":  ok + "upstreams: [{name: vpn-1}, {name: vpn-1}]\n",
		"max_wait":           ok + "check: {max_wait: 2h}\n",
		"two documents":      ok + "---\n{}\n",
		"log_level":          ok + "log_level: loud\n",
	} {
		if _, err := ParseConfig([]byte(text)); err == nil {
			t.Errorf("%s: an error was expected", name)
		}
	}
}

// The example from deploy/k8s must pass validation.
func TestDeployExampleControllerConfig(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/k8s/controller.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	found := false
	for {
		var doc struct {
			Kind string            `yaml:"kind"`
			Data map[string]string `yaml:"data"`
		}
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc.Kind != "ConfigMap" {
			continue
		}
		found = true
		c, err := ParseConfig([]byte(doc.Data["controller.yaml"]))
		if err != nil {
			t.Fatalf("controller example: %v", err)
		}
		if c.Scaling == nil || c.Scaling.Mode != ScaleFixed || c.Scaling.Count != 3 || c.Scaling.Manage ||
			c.ExpectedInstances != 0 || len(c.Upstreams) != 3 || c.Discovery.DNS == "" {
			t.Errorf("example: %+v (scaling %+v)", c, c.Scaling)
		}
		// The agents' fingerprint file is a key of the same ConfigMap (mounted next to it).
		pf, ok := doc.Data["peers-pins.yaml"]
		if !ok || c.Accounts == nil || c.Accounts.TLS.ServerPinsFile != "/etc/watari-controller/peers-pins.yaml" {
			t.Errorf("example: peers-pins.yaml and accounts.tls.server_pins_file")
		}
		if _, err := parsePinsFile([]byte(pf)); err != nil {
			t.Errorf("example peers-pins.yaml: %v", err)
		}
	}
	if !found {
		t.Fatal("deploy/k8s/controller.yaml has no ConfigMap")
	}
}

func TestReloadOnTheFly(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	tc := newCtl(t, staticConfig(1, f.addr()), nil)
	wantVerdict(t, tc.cycleNow(t), VerdictOK, "")

	writeConfig(t, tc.path, staticConfig(2, f.addr()))
	tc.reloadOnce()
	wantVerdict(t, tc.cycleNow(t), VerdictDegraded, "1 of 2 visible")

	// An invalid one is not applied, the previous one works, the error is visible.
	writeConfig(t, tc.path, staticConfig(2, f.addr())+"verdict: {degrade_on: [bogus]}\n")
	tc.reloadOnce()
	r := tc.cycleNow(t)
	wantVerdict(t, r, VerdictDegraded, "1 of 2 visible")
	if !strings.Contains(r.Controller.ConfigError, "bogus") {
		t.Errorf("config_error: %q", r.Controller.ConfigError)
	}
	writeConfig(t, tc.path, staticConfig(1, f.addr()))
	tc.reloadOnce()
	r = tc.cycleNow(t)
	wantVerdict(t, r, VerdictOK, "")
	if r.Controller.ConfigError != "" {
		t.Errorf("the error must be cleared: %q", r.Controller.ConfigError)
	}
}

// A full run: the service port, the background loop, the stop.
func TestStartShutdown(t *testing.T) {
	f := newFake(t, "egress-0", "v1", allUp)
	cfg := strings.Replace(staticConfig(1, f.addr()), "interval: 1s, timeout: 500ms", "interval: 100ms, timeout: 100ms", 1)
	tc := newCtl(t, cfg, nil)
	if err := tc.Start(); err != nil {
		t.Fatal(err)
	}
	defer tc.Shutdown(t.Context())
	code, body := get(t, "http://"+tc.Addr()+"/check?wait=3s")
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
}
