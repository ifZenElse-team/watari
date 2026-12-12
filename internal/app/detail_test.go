package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ifZenElse-team/watari/internal/upstream"
	"github.com/ifZenElse-team/watari/internal/upstream/upstreamtest"
)

type appDNS struct {
	mu  sync.Mutex
	ans map[string]string
}

func (d *appDNS) set(host, addr string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.ans[host] = addr
}

func (d *appDNS) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	a, ok := d.ans[strings.TrimSuffix(host, ".")]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return []netip.Addr{netip.MustParseAddr(a)}, nil
}

type tgMsgs struct {
	mu   sync.Mutex
	text []string
}

func (m *tgMsgs) list() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.text...)
}

// End to end: the server description and the address override from the
// configuration, the server name is resolved, the exit is detected; a server
// address change in DNS changes the peer address without re-creating the
// tunnel and sends an informational ℹ️ notification; the instance /status
// has the new fields, the node comes from WATARI_NODE.
func TestInstanceDetailEndToEnd(t *testing.T) {
	dir := t.TempDir()
	probe := probeServer(t)
	exit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "fl=1\nip=198.51.100.77\nloc=SE\ncolo=ARN\n")
	}))
	t.Cleanup(exit.Close)
	tg := &tgMsgs{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		tg.mu.Lock()
		tg.text = append(tg.text, m.Text)
		tg.mu.Unlock()
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(api.Close)
	tokenFile := filepath.Join(dir, "token")
	writeFile(t, tokenFile, "1:test")
	cfg := filepath.Join(dir, "config.yaml")
	writeFile(t, cfg, fmt.Sprintf(`
listen: {http: "127.0.0.1:0", socks5: "", admin: "127.0.0.1:0"}
tunnels:
  config_file: %s/{instance}.{upstream}.conf
  endpoint_resolve_interval: 1s
upstreams:
  - name: a
    endpoint: "vpn-a.example:33355"
    title: "VPN-02"
    hosting: HostCo
    city: Stockholm
    country: se
health:
  targets: ["http://probe.test:%d/"]
  interval: 50ms
  timeout: 200ms
exit_detection:
  url: "http://exit.test:%d/cdn-cgi/trace?token=SECRET"
  interval: 1h
proxy:
  allowed_destinations: [127.0.0.0/8]
reload: {interval: 50ms}
notify:
  telegram:
    enabled: true
    token_file: %s
    chat_id: "-1"
    api_url: %s
    min_interval: 1s
`, dir, probe, exit.Listener.Addr().(*net.TCPAddr).Port, tokenFile, api.URL))
	writeFile(t, filepath.Join(dir, "egress-0.a.conf"), "fake:a@192.0.2.1:51820")
	dns := &appDNS{ans: map[string]string{"vpn-a.example": "198.51.100.1"}}
	b := upstreamtest.NewBackend()
	a, err := New(Options{
		ConfigPath: cfg, LogOutput: io.Discard,
		Getenv: func(k string) string {
			return map[string]string{"WATARI_INSTANCE": "egress-0", "WATARI_NODE": "node-c"}[k]
		},
		Backend: b, Registry: prometheus.NewRegistry(), Resolver: dns,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		a.Shutdown(ctx)
	})
	ta := &testApp{App: a, dir: dir, b: b, cfg: cfg}
	waitFor(t, "exit detected", func() bool { return upstreamState(ta.status(t), "a").Exit.IP != "" })
	r := ta.status(t)
	if r.Node != "node-c" || r.GeneratedAt.IsZero() || r.GeneratedAt.Location() != time.UTC || r.UptimeSeconds < 0 ||
		!r.ExitDetection.Enabled || r.ExitDetection.URL != "http://exit.test:"+fmt.Sprint(exit.Listener.Addr().(*net.TCPAddr).Port)+"/cdn-cgi/trace" ||
		r.ExitDetection.IntervalSeconds != 3600 || r.StartedAt.Location() != time.UTC {
		t.Errorf("top of /status: node=%q generated=%v exit=%+v", r.Node, r.GeneratedAt, r.ExitDetection)
	}
	u := upstreamState(r, "a")
	if u.Title != "VPN-02" || u.Hosting != "HostCo" || u.City != "Stockholm" || u.ExpectedCountry != "SE" {
		t.Errorf("description: %+v", u)
	}
	if u.Server == nil || u.Server.Host != "vpn-a.example" || u.Server.Port != 33355 || u.Server.Source != "config" ||
		u.Server.Address != "198.51.100.1:33355" {
		t.Errorf("server: %+v", u.Server)
	}
	if u.Exit.IP != "198.51.100.77" || u.Exit.Country != "SE" || u.Exit.Colo != "ARN" || u.Exit.CountryMismatch {
		t.Errorf("exit: %+v", u.Exit)
	}
	if got := b.Tunnel("a").StartEndpoint; got != netip.MustParseAddrPort("198.51.100.1:33355") {
		t.Errorf("the tunnel came up with %v", got)
	}
	_, raw := ta.get(t, "/status")
	if strings.Contains(raw, "SECRET") {
		t.Error("query parameters of the detection service URL in /status")
	}

	// The server changed its address in DNS.
	dns.set("vpn-a.example", "198.51.100.2")
	waitFor(t, "new address", func() bool { return b.Tunnel("a").Endpoint() == netip.MustParseAddrPort("198.51.100.2:33355") })
	if b.Starts("a") != 1 {
		t.Error("the tunnel was re-created")
	}
	waitFor(t, "notification ℹ️", func() bool {
		for _, m := range tg.list() {
			if strings.HasPrefix(m, "ℹ️ watari: server a (vpn-a.example) changed its address: 198.51.100.1:33355 → 198.51.100.2:33355 on egress-0") {
				return true
			}
		}
		return false
	})
	_, metrics := ta.get(t, "/metrics")
	for _, want := range []string{
		`watari_upstream_endpoint_changes_total{upstream="a"} 1`,
		`watari_upstream_endpoint_resolve_error{upstream="a"} 0`,
		`watari_upstream_exit_info{country="SE",exit_ip="198.51.100.77",upstream="a"} 1`,
		`watari_upstream_exit_country_mismatch{upstream="a"} 0`,
		`watari_instance_node_info{instance="egress-0",node="node-c"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %q in /metrics", want)
		}
	}

	// The override is removed from the configuration on the fly: the address comes from the key file.
	data, _ := os.ReadFile(cfg)
	writeFile(t, cfg, strings.Replace(string(data), `endpoint: "vpn-a.example:33355"`, "", 1))
	waitFor(t, "address from the key file", func() bool { return b.Tunnel("a").Endpoint() == netip.MustParseAddrPort("192.0.2.1:51820") })
	if s := upstreamState(ta.status(t), "a").Server; s.Source != "key_file" || b.Starts("a") != 1 {
		t.Errorf("after removing the override: %+v, %d starts", s, b.Starts("a"))
	}
}

// The real AmneziaWG backend: a key file of the previous form (an address in
// Endpoint) is accepted as before; a name in Endpoint too; the address
// resolved by the pool reaches the device.
func TestAWGBackendKeyFiles(t *testing.T) {
	src := func(ep string) []byte {
		return []byte("[Interface]\nAddress = 10.9.0.2/32\nPrivateKey = AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=\nDNS = 1.1.1.1\n" +
			"[Peer]\nPublicKey = AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=\nAllowedIPs = 0.0.0.0/0, ::/0\nEndpoint = " + ep + "\nPersistentKeepalive = 25\n")
	}
	var be awgBackend
	ki, err := be.Inspect(src("192.0.2.1:33355"))
	if err != nil || ki.Endpoint != "192.0.2.1:33355" || ki.Peers != 1 {
		t.Fatalf("previous form: %+v %v", ki, err)
	}
	ki, err = be.Inspect(src("amnezia-02.example:33355"))
	if err != nil || ki.Endpoint != "amnezia-02.example:33355" {
		t.Fatalf("name: %+v %v", ki, err)
	}
	tun, err := be.Start(t.Context(), src("amnezia-02.example:33355"), upstream.StartOptions{Name: "a", Endpoint: netip.MustParseAddrPort("192.0.2.7:33355")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tun.Close() }()
	at := tun.(awgTunnel)
	if got := at.Tunnel.Stats().Endpoint; got != netip.MustParseAddrPort("192.0.2.7:33355") {
		t.Fatalf("peer address on the device: %v", got)
	}
	if err := tun.SetEndpoint(netip.MustParseAddrPort("192.0.2.8:33355")); err != nil {
		t.Fatal(err)
	}
	if got := at.Tunnel.Stats().Endpoint; got != netip.MustParseAddrPort("192.0.2.8:33355") {
		t.Fatalf("after SetEndpoint: %v", got)
	}
	// The path through the pool: parsing by the real backend, bringing up by
	// the fake one (closing a real tunnel under netstack traffic hits a race
	// in the library, see docs/reference.md, "Limitations"). The previous file
	// form (an address in Endpoint) needs no DNS.
	fb := upstreamtest.NewBackend()
	p := upstream.NewPool(inspectReal{fb}, slogDiscard())
	t.Cleanup(p.Close)
	p.SetResolver(failingResolver{t})
	s := upstream.Settings{Interval: time.Hour, Timeout: 100 * time.Millisecond, Rise: 1, Fall: 1, ResolveInterval: 50 * time.Millisecond}
	if err := p.Apply(t.Context(), []upstream.Desired{{Name: "a", Path: "/k", Data: src("192.0.2.1:33355")}}, s); err != nil {
		t.Fatal(err)
	}
	st := p.Status()[0]
	if st.State == upstream.StateUnavailable || st.Server == nil || st.Server.Address != "192.0.2.1:33355" || st.Server.IsName ||
		fb.Tunnel("a").StartEndpoint != netip.MustParseAddrPort("192.0.2.1:33355") {
		t.Fatalf("previous file through the pool: %s %q %+v", st.State, st.Problem, st.Server)
	}
	time.Sleep(150 * time.Millisecond)
}

// inspectReal parses the file with the real AmneziaWG backend and brings it up with the fake one.
type inspectReal struct{ *upstreamtest.Backend }

func (inspectReal) Inspect(data []byte) (upstream.KeyInfo, error) { return awgBackend{}.Inspect(data) }

type failingResolver struct{ t *testing.T }

func (f failingResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	f.t.Error("no resolver is needed for an address in Endpoint")
	return nil, fmt.Errorf("none")
}

func slogDiscard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
