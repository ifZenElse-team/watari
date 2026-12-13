package api_test

// TLS modes (ca, pinned, mixed), live config reload, ?live=0 and
// lease_ttl_seconds.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/client"
	"github.com/ifZenElse-team/watari/bannin/internal/agent"
	"github.com/ifZenElse-team/watari/bannin/internal/api"
	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/metrics"
	"github.com/ifZenElse-team/watari/bannin/internal/state"
	"github.com/ifZenElse-team/watari/internal/testwait"
)

// modeEnv is an agent with its config in a file (for reloading) and TLS files in dir:
//
//	server.crt/key   — agent pair from serverCA (ca mode)
//	pinned.crt/key   — self-signed agent pair (bannin keygen)
//	client-ca.crt    — client CA
type modeEnv struct {
	t         *testing.T
	dir       string
	fk        *fake.Container
	addr      string
	serverCA  *ca
	clientCA  *ca
	agentPin  client.Pin
	logs      *syncBuf
	m         *metrics.Metrics
	ag        *agent.Agent
	srv       *api.Server
	reloader  *api.Reloader
	cfgPath   string
	baseYAML  string
	ctlPinned [2]string // certificate and key of the pinned client
	ctlPin    client.Pin
}

func (e *modeEnv) path(n string) string { return filepath.Join(e.dir, n) }

// newModeEnv substitutes tlsYAML and clientsYAML into the config; %[1]s in them is the directory.
func newModeEnv(t *testing.T, tlsYAML, clientsYAML string) *modeEnv {
	t.Helper()
	return newModeEnvSources(t, "allowed_sources: [127.0.0.0/8]\n", tlsYAML, clientsYAML)
}

// newModeEnvSources is newModeEnv with the common allowed_sources line given
// (empty: none).
func newModeEnvSources(t *testing.T, sourcesYAML, tlsYAML, clientsYAML string) *modeEnv {
	t.Helper()
	e := &modeEnv{t: t, dir: t.TempDir(), fk: fake.New("alice", "bob"), serverCA: newCA(t, "server-ca"), clientCA: newCA(t, "client-ca"), logs: &syncBuf{}}
	srv := e.serverCA.issue(t, "vpn1.example.com", nil, true, time.Now().Add(time.Hour))
	e.write("server.crt", srv.certPEM)
	e.write("server.key", srv.keyPEM)
	e.write("client-ca.crt", e.clientCA.pem)
	var err error
	if e.agentPin, err = client.WriteKeyPair(e.path("pinned.crt"), e.path("pinned.key"), client.KeygenOptions{Name: "vpn-test", Usage: client.UsageServer}, false); err != nil {
		t.Fatal(err)
	}
	e.ctlPinned = [2]string{e.path("ctl.crt"), e.path("ctl.key")}
	if e.ctlPin, err = client.WriteKeyPair(e.ctlPinned[0], e.ctlPinned[1], client.KeygenOptions{Name: "watari-controller"}, false); err != nil {
		t.Fatal(err)
	}
	e.baseYAML = fmt.Sprintf(`
server: {name: vpn-test}
amnezia: {docker: docker, container: amnezia-awg2, interface: awg0}
state: {dir: %[1]s}
listen: {api: "127.0.0.1:0"}
`, e.dir) + sourcesYAML
	e.cfgPath = e.path("config.yaml")
	e.writeConfig(tlsYAML, clientsYAML, "")
	cfg, err := config.Load(e.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	store := &state.Store{Dir: e.dir}
	_ = store.EnsureDir()
	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.m = metrics.New()
	d := &host.Docker{Exec: e.fk, DockerCmd: "docker", Container: fake.Name, Interface: fake.Iface, AWGCmd: "awg"}
	e.ag = agent.New(agent.Options{Config: cfg, Resolver: host.Static{T: &host.Target{Host: d, ConfPath: fake.ConfPath, TablePath: fake.TablePath}},
		Store: store, Log: log, Metrics: e.m, Version: "test"})
	s, err := api.New(cfg, e.ag, log, e.m)
	if err != nil {
		t.Fatal(err)
	}
	e.srv = s
	e.reloader = &api.Reloader{Path: e.cfgPath, Srv: s, Agent: e.ag, Log: log, M: e.m}
	e.reloader.Init()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = ln.Addr().String()
	hs := s.HTTPServer()
	go func() { _ = hs.Serve(s.Wrap(ln)) }()
	t.Cleanup(func() {
		_ = hs.Close()
		if u := e.fk.UnknownCalls(); len(u) > 0 {
			t.Errorf("commands outside the container interface: %q", u)
		}
	})
	return e
}

// mtimeOf is the modification time of a file (zero if it is missing).
func mtimeOf(t *testing.T, p string) time.Time {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// sameMtime gives each new file the modification time of the file it will
// replace: the worst case for noticing a replacement (the file system clock
// did not move, and a new key pair has the size of the old one). The agent
// and the client must notice it anyway (identity and content in the stamp).
func sameMtime(t *testing.T, pairs ...[2]string) {
	t.Helper()
	for _, p := range pairs {
		at := mtimeOf(t, p[0])
		if err := os.Chtimes(p[1], at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func (e *modeEnv) write(name string, b []byte) {
	if err := os.WriteFile(e.path(name), b, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *modeEnv) writeConfig(tlsYAML, clientsYAML, extra string) {
	e.t.Helper()
	body := e.baseYAML + fmt.Sprintf(tlsYAML, e.dir) + "\n" + clientsYAML + "\n" + extra
	if err := os.WriteFile(e.cfgPath, []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// reload writes a new config and reloads it (like SIGHUP).
func (e *modeEnv) reload(tlsYAML, clientsYAML, extra string) error {
	e.t.Helper()
	e.writeConfig(tlsYAML, clientsYAML, extra)
	return e.reloader.Reload("test")
}

const (
	tlsCA     = `tls: {mode: ca, cert_file: %[1]s/server.crt, key_file: %[1]s/server.key, client_ca_file: %[1]s/client-ca.crt}`
	tlsPinned = `tls: {mode: pinned, cert_file: %[1]s/pinned.crt, key_file: %[1]s/pinned.key}`
	// mixed with the agent certificate from the CA (first step of the ca → pinned migration)
	tlsMixedCA = `tls: {mode: mixed, cert_file: %[1]s/server.crt, key_file: %[1]s/server.key, client_ca_file: %[1]s/client-ca.crt}`
	// mixed with a self-signed agent certificate
	tlsMixedPinned = `tls: {mode: mixed, cert_file: %[1]s/pinned.crt, key_file: %[1]s/pinned.key, client_ca_file: %[1]s/client-ca.crt}`
)

func clientsPinned(pins ...client.Pin) string {
	q := make([]string, len(pins))
	for i, p := range pins {
		q[i] = `"` + p.String() + `"`
	}
	return "clients:\n  - name: demo-ctl\n    public_key_sha256: [" + strings.Join(q, ", ") + "]\n    clusters: [demo]\n" +
		"  - {name: other-ctl, public_key_sha256: [\"sha256:" + strings.Repeat("ab", 32) + "\"], clusters: [other]}\n"
}

const clientsCA = "clients:\n  - {uri: \"" + ctlURI + "\", clusters: [demo]}\n"

// clientsMixed is the rule of a migration between modes: one client known
// both by its CA certificate and by the fingerprint of its new key (a
// cluster belongs to one rule).
func clientsMixed(pin client.Pin) string {
	return "clients:\n  - {name: demo-ctl, uri: \"" + ctlURI + "\", public_key_sha256: [\"" + pin.String() + "\"], clusters: [demo]}\n"
}

// pinnedClient is a controller client in pinned mode (package client).
func (e *modeEnv) pinnedClient(certFile, keyFile string, agentPins ...client.Pin) *client.Client {
	e.t.Helper()
	ps := make([]string, len(agentPins))
	for i, p := range agentPins {
		ps[i] = p.String()
	}
	cfg, err := client.PinnedTLSConfig(certFile, keyFile, ps...)
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := client.New("https://"+e.addr, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// caClient is a controller client in ca mode (certificate from clientCA, agent CA is serverCA).
func (e *modeEnv) caClient() *client.Client {
	e.t.Helper()
	l := e.clientCA.issue(e.t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	e.write("ca-ctl.crt", l.certPEM)
	e.write("ca-ctl.key", l.keyPEM)
	e.write("server-ca.crt", e.serverCA.pem)
	cfg, err := client.TLSConfigFromFiles(e.path("ca-ctl.crt"), e.path("ca-ctl.key"), e.path("server-ca.crt"), "vpn1.example.com")
	if err != nil {
		e.t.Fatal(err)
	}
	c, err := client.New("https://"+e.addr, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// rawTLS opens a connection with an arbitrary client certificate (no agent verification).
func (e *modeEnv) handshakeFails(cert *tls.Certificate) {
	e.t.Helper()
	cfg := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13} // #nosec G402 -- test of the agent rejecting
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	conn, err := tls.Dial("tcp", e.addr, cfg)
	if err == nil {
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("GET /v1/peers HTTP/1.1\r\nHost: x\r\n\r\n"))
		buf := make([]byte, 64)
		_, err = conn.Read(buf)
		conn.Close()
	}
	if err == nil {
		e.t.Fatal("the connection must be rejected")
	}
}

func selfSignedPair(t *testing.T, name string, hosts ...string) (tls.Certificate, client.Pin) {
	t.Helper()
	usage := client.UsageClient
	if len(hosts) > 0 {
		usage = client.UsageServer
	}
	c, k, p, err := client.GenerateKeyPair(client.KeygenOptions{Name: name, Usage: usage, Hosts: hosts})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(c, k)
	if err != nil {
		t.Fatal(err)
	}
	return pair, p
}

// ---------------------------------------------------------------------------

func TestPinnedHappyPath(t *testing.T) {
	e := newPinnedEnv(t)
	c := e.pinnedClient(e.ctlPinned[0], e.ctlPinned[1], e.agentPin)
	ctx := context.Background()
	si, err := c.Server(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if si.LeaseTTLSeconds != 86400 || si.PublicKey != e.fk.PubOf() {
		t.Fatalf("%+v", si)
	}
	// the list tells how the client is identified: by its pinned key
	if l, err := c.List(ctx); err != nil || l.Limits == nil || l.Limits.URI != "" || l.Limits.CN != "" ||
		strings.Join(l.Limits.Keys, ",") != e.ctlPin.String() {
		t.Fatalf("limits identification: %+v %v", l, err)
	}
	_, k := fake.GenKey()
	r, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: k})
	if err != nil || r.Result != client.ResultCreated || !r.Applied || r.Server.LeaseTTLSeconds != 86400 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := c.Put(ctx, slot("other/egress-1"), client.PutRequest{PublicKey: k}); !client.IsCode(err, client.CodeForbiddenCluster) {
		t.Fatalf("foreign cluster: %v", err)
	}
	rn, err := c.Renew(ctx, slot("demo/egress-1"), slot("other/x"))
	if err != nil || rn.Results[0].Result != client.ResultRenewed || rn.Results[1].Result != client.ResultForbidden {
		t.Fatalf("%+v %v", rn, err)
	}
	if d, err := c.Delete(ctx, slot("demo/egress-1")); err != nil || d.Result != client.ResultDeleted {
		t.Fatalf("%+v %v", d, err)
	}
	// log: client name = label + short fingerprint
	want := `"actor":"demo-ctl@` + e.ctlPin.Short() + `"`
	if logs := e.logs.String(); !strings.Contains(logs, want) || !strings.Contains(logs, `"op":"put"`) {
		t.Fatalf("%s missing from the log: %s", want, logs)
	}
}

// newPinnedEnv sets up pinned mode: the agent knows the pin e.ctlPin.
func newPinnedEnv(t *testing.T) *modeEnv {
	t.Helper()
	// The client pair is created in newModeEnv; the config with its pin comes right after
	// (the first config is ca, then a reload into pinned: this also tests the switch).
	e := newModeEnv(t, tlsCA, clientsCA)
	if err := e.reload(tlsPinned, clientsPinned(e.ctlPin), ""); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestPinnedRejections(t *testing.T) {
	e := newPinnedEnv(t)
	t.Run("no certificate", func(t *testing.T) { e.handshakeFails(nil) })
	t.Run("client key not pinned", func(t *testing.T) {
		pair, p := selfSignedPair(t, "watari-controller")
		e.handshakeFails(&pair)
		if logs := e.logs.String(); !strings.Contains(logs, p.String()) || !strings.Contains(logs, "rejected: client not allowed") {
			t.Fatal("no fingerprint of the rejected key in the log")
		}
	})
	t.Run("the same key refused again", func(t *testing.T) {
		// A controller awaiting its registration asks every few seconds:
		// one record a minute, every refusal in the metric.
		pair, p := selfSignedPair(t, "watari-controller")
		var before strings.Builder
		_, _ = e.m.WriteTo(&before)
		for range 5 {
			e.handshakeFails(&pair)
		}
		if n := strings.Count(e.logs.String(), p.String()); n != 1 {
			t.Fatalf("%d log records for 5 refusals of one key within a minute", n)
		}
		var after strings.Builder
		_, _ = e.m.WriteTo(&after)
		if metricValue(t, after.String(), `bannin_rejected_total{reason="identity"}`)-metricValue(t, before.String(), `bannin_rejected_total{reason="identity"}`) != 5 {
			t.Fatalf("the metric does not count every refusal:\n%s", after.String())
		}
	})
	t.Run("CA certificate in pinned mode", func(t *testing.T) {
		c := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t)
		e.handshakeFails(&c)
	})
	t.Run("client with the same name and URI but another key", func(t *testing.T) {
		pair, _ := selfSignedPair(t, "watari-controller")
		e.handshakeFails(&pair)
	})
	t.Run("wrong agent pin at the client", func(t *testing.T) {
		_, wrong := selfSignedPair(t, "vpn", "vpn1.example.com")
		c := e.pinnedClient(e.ctlPinned[0], e.ctlPinned[1], wrong)
		if _, err := c.Server(context.Background()); err == nil || !strings.Contains(err.Error(), "not pinned") {
			t.Fatalf("the client must reject the agent: %v", err)
		}
	})
	t.Run("ca-mode client against a pinned agent", func(t *testing.T) {
		if _, err := e.caClient().Server(context.Background()); err == nil {
			t.Fatal("a self-signed agent certificate must fail CA verification")
		}
	})
	t.Run("expired certificate of a pinned key is accepted (validity not checked)", func(t *testing.T) {
		c, k, pin := expiredPair(t)
		if err := e.reload(tlsPinned, clientsPinned(e.ctlPin, pin), ""); err != nil {
			t.Fatal(err)
		}
		e.write("exp.crt", c)
		e.write("exp.key", k)
		cl := e.pinnedClient(e.path("exp.crt"), e.path("exp.key"), e.agentPin)
		if _, err := cl.List(context.Background()); err != nil {
			t.Fatalf("pinned key with an expired certificate: %v", err)
		}
	})
}

// expiredPair returns a pair with an expired certificate (in pinned mode chain
// and validity are not checked, only the key matters).
func expiredPair(t *testing.T) (certPEM, keyPEM []byte, p client.Pin) {
	t.Helper()
	l := newCA(t, "expired").issue(t, "watari-controller", nil, false, time.Now().Add(-24*time.Hour))
	pair := l.tls(t)
	leaf, _ := x509.ParseCertificate(pair.Certificate[0])
	return l.certPEM, l.keyPEM, client.PinOf(leaf)
}

// Mixed mode: both kinds of clients; a self-signed certificate with the
// "right" URI SAN but without a pinned key is rejected.
func TestMixedMode(t *testing.T) {
	e := newModeEnv(t, tlsCA, clientsCA)
	if err := e.reload(tlsMixedCA, clientsMixed(e.ctlPin), ""); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := e.caClient().List(ctx); err != nil {
		t.Fatalf("CA client in mixed: %v", err)
	}
	// the agent still has the CA certificate: the pinned client trusts both the CA
	// and the pin (TLSOptions with CAFile and ServerPins) — first migration step
	e.write("server-ca.crt", e.serverCA.pem)
	tc, err := client.NewTLSConfig(client.TLSOptions{CertFile: e.ctlPinned[0], KeyFile: e.ctlPinned[1],
		CAFile: e.path("server-ca.crt"), ServerName: "vpn1.example.com", ServerPins: []string{e.agentPin.String()}})
	if err != nil {
		t.Fatal(err)
	}
	pc, _ := client.New("https://"+e.addr, tc)
	if _, err := pc.List(ctx); err != nil {
		t.Fatalf("pinned client in mixed: %v", err)
	}
	// forgery: self-signed with the controller URI SAN
	fakeCert := forgedURI(t)
	e.handshakeFails(&fakeCert)
	// an expired CA certificate in mixed is rejected (as in ca)
	exp := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(-time.Minute)).tls(t)
	e.handshakeFails(&exp)

	// second step: the agent switches to a self-signed certificate — both clients
	// with the pin work, the CA-only client does not
	if err := e.reload(tlsMixedPinned, clientsMixed(e.ctlPin), ""); err != nil {
		t.Fatal(err)
	}
	pc2, _ := client.New("https://"+e.addr, tc)
	if _, err := pc2.List(ctx); err != nil {
		t.Fatalf("after the agent certificate change: %v", err)
	}
	if _, err := e.caClient().List(ctx); err == nil {
		t.Fatal("a CA-only client must not trust a self-signed agent")
	}
}

// forgedURI is a self-signed certificate with the URI SAN of an allowed client.
func forgedURI(t *testing.T) tls.Certificate {
	t.Helper()
	self := newCA(t, "forger")
	l := self.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	return l.tls(t)
}

// Key rotation without downtime: of the client (controller) and of the agent.
// Requests run continuously; none may fail.
func TestKeyRotationNoDowntime(t *testing.T) {
	// Both sides look at their files at most once per period; the periods
	// are shortened so that a step of the procedure is not seconds long.
	const period = 100 * time.Millisecond
	t.Cleanup(api.SetCertCheckEvery(period))
	e := newPinnedEnv(t)
	oldCtl, err := tls.LoadX509KeyPair(e.ctlPinned[0], e.ctlPinned[1])
	if err != nil {
		t.Fatal(err)
	}
	pinsFile := e.path("agent.pins")
	// writePins rewrites the client's pins file in place (as an editor
	// would; a half-written file is not applied by the client) and puts its
	// previous modification time back.
	writePins := func(pins ...client.Pin) {
		t.Helper()
		var b strings.Builder
		for _, p := range pins {
			b.WriteString(p.String() + "\n")
		}
		at := mtimeOf(t, pinsFile)
		if err := os.WriteFile(pinsFile, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		if !at.IsZero() {
			if err := os.Chtimes(pinsFile, at, at); err != nil {
				t.Fatal(err)
			}
		}
	}
	writePins(e.agentPin)
	tc, err := client.NewTLSConfig(client.TLSOptions{CertFile: e.ctlPinned[0], KeyFile: e.ctlPinned[1], ServerPinsFile: pinsFile, CheckEvery: period})
	if err != nil {
		t.Fatal(err)
	}
	const fast = "limits: {requests_per_minute: 100000, burst: 10000}\n"
	if err := e.reload(tlsPinned, clientsPinned(e.ctlPin), fast); err != nil {
		t.Fatal(err)
	}
	var failures atomic.Int64
	var lastErr atomic.Value
	// okStart is when the last successful request started (Unix ns).
	var okStart atomic.Int64
	// A new connection per request — every handshake sees the current keys —
	// and it is closed after the request (a client per request used to leave
	// hundreds of idle connections open for a minute).
	c, err := client.NewWithHTTPClient("https://"+e.addr, &http.Client{
		Transport: &http.Transport{TLSClientConfig: tc, DisableKeepAlives: true, Proxy: nil},
		Timeout:   testwait.Budget(testwait.Default),
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	stopLoop := sync.OnceFunc(func() { close(stop); wg.Wait() })
	t.Cleanup(stopLoop) // also when a step fails the test
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			start := time.Now()
			if _, err := c.List(context.Background(), client.WithoutLive()); err != nil {
				failures.Add(1)
				lastErr.Store(err.Error())
			} else {
				okStart.Store(start.UnixNano())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	// Each side looks at its files on a handshake, at most once per period:
	// a handshake that starts a period after a change has seen it on both
	// sides. A step ends when such a request has succeeded (a fixed sleep
	// was not enough on a loaded machine, and the next step then cut off a
	// side that had not switched yet).
	step := func() {
		t.Helper()
		changed := time.Now()
		testwait.For(t, "a request after the change succeeded", func() bool {
			return okStart.Load() >= changed.Add(period).UnixNano()
		})
	}

	// --- client key ---
	// 1. a new pair next to the old one; its pin is added at the agent
	newCtlPin, err := client.WriteKeyPair(e.path("ctl-new.crt"), e.path("ctl-new.key"), client.KeygenOptions{Name: "watari-controller"}, false)
	if err != nil {
		t.Fatal(err)
	}
	sameMtime(t, [2]string{e.ctlPinned[0], e.path("ctl-new.crt")}, [2]string{e.ctlPinned[1], e.path("ctl-new.key")})
	if err := e.reload(tlsPinned, clientsPinned(e.ctlPin, newCtlPin), fast); err != nil {
		t.Fatal(err)
	}
	// 2. the client switches to the new pair (files replaced in place)
	for _, f := range [][2]string{{"ctl-new.key", e.ctlPinned[1]}, {"ctl-new.crt", e.ctlPinned[0]}} {
		if err := os.Rename(e.path(f[0]), f[1]); err != nil {
			t.Fatal(err)
		}
	}
	step()
	// 3. the old pin is removed at the agent
	if err := e.reload(tlsPinned, clientsPinned(newCtlPin), fast); err != nil {
		t.Fatal(err)
	}
	step()

	// --- agent key ---
	// 1. a new agent pair next to the old one; its pin is added at the client
	newAgentPin, err := client.WriteKeyPair(e.path("pinned-new.crt"), e.path("pinned-new.key"), client.KeygenOptions{Name: "vpn-test", Usage: client.UsageServer}, false)
	if err != nil {
		t.Fatal(err)
	}
	sameMtime(t, [2]string{e.path("pinned.crt"), e.path("pinned-new.crt")}, [2]string{e.path("pinned.key"), e.path("pinned-new.key")})
	writePins(e.agentPin, newAgentPin)
	step()
	// 2. the agent switches to the new pair (files are re-read automatically)
	for _, f := range [][2]string{{"pinned-new.key", "pinned.key"}, {"pinned-new.crt", "pinned.crt"}} {
		if err := os.Rename(e.path(f[0]), e.path(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	step() // the agent checks its files at most once per period
	// 3. the old agent pin is removed at the client
	writePins(newAgentPin)
	step()
	stopLoop()
	if n := failures.Load(); n != 0 {
		t.Fatalf("failed requests during key rotation: %d (%v)", n, lastErr.Load())
	}
	// the new client pair works with the new agent key; the old client key is rejected
	cur := e.pinnedClient(e.ctlPinned[0], e.ctlPinned[1], newAgentPin)
	if _, err := cur.List(context.Background()); err != nil {
		t.Fatalf("new keys: %v", err)
	}
	e.handshakeFails(&oldCtl)
	// the agent presents the new key
	conn, err := tls.Dial("tcp", e.addr, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13, // #nosec G402 -- test
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			p, _ := tls.LoadX509KeyPair(e.path("ctl.crt"), e.path("ctl.key"))
			return &p, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if got := client.PinOf(conn.ConnectionState().PeerCertificates[0]); got != newAgentPin {
		t.Fatal("the agent does not present the new key")
	}
	conn.Close()
}

// A handshake in flight while the clients change is judged by the config at
// the moment its client certificate arrives, not by the one at ClientHello.
// The rotation of the controller key ("add the new fingerprint → switch the
// key") used to fail exactly one request: its ClientHello reached the agent
// before the new fingerprint was applied, the controller switched to the new
// pair before it sent its certificate, and the agent judged that certificate
// by the clients of the ClientHello moment (remote error: tls: bad
// certificate). The test holds the handshake at that point and makes the
// change there; the client is the real one (package client) and re-reads its
// files on that handshake.
func TestHandshakeJudgedByCurrentConfig(t *testing.T) {
	e := newPinnedEnv(t) // the agent knows the old controller key only
	newCtlPin, err := client.WriteKeyPair(e.path("ctl-new.crt"), e.path("ctl-new.key"), client.KeygenOptions{Name: "watari-controller"}, false)
	if err != nil {
		t.Fatal(err)
	}
	sameMtime(t, [2]string{e.ctlPinned[0], e.path("ctl-new.crt")}, [2]string{e.ctlPinned[1], e.path("ctl-new.key")})
	// dial makes one request; during its handshake — after the agent has
	// read the ClientHello, before the client sends its certificate — it
	// calls between. sent is the key the client presented.
	var sent client.Pin
	dial := func(between func()) error {
		t.Helper()
		tc, err := client.NewTLSConfig(client.TLSOptions{CertFile: e.ctlPinned[0], KeyFile: e.ctlPinned[1],
			ServerPins: []string{e.agentPin.String()}, CheckEvery: time.Nanosecond})
		if err != nil {
			t.Fatal(err)
		}
		get := tc.GetClientCertificate
		tc.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			between()
			c, err := get(cri)
			if err == nil {
				if leaf, perr := x509.ParseCertificate(c.Certificate[0]); perr == nil {
					sent = client.PinOf(leaf)
				}
			}
			return c, err
		}
		c, err := client.NewWithHTTPClient("https://"+e.addr, &http.Client{
			Transport: &http.Transport{TLSClientConfig: tc, DisableKeepAlives: true, Proxy: nil},
			Timeout:   testwait.Budget(testwait.Default),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.List(context.Background(), client.WithoutLive())
		return err
	}

	// Steps 2 and 3 of the procedure inside one handshake: the agent learns
	// the new fingerprint, then the controller switches to the new pair.
	if err := dial(func() {
		if err := e.reload(tlsPinned, clientsPinned(e.ctlPin, newCtlPin), ""); err != nil {
			t.Error(err)
		}
		for _, f := range [][2]string{{"ctl-new.key", e.ctlPinned[1]}, {"ctl-new.crt", e.ctlPinned[0]}} {
			if err := os.Rename(e.path(f[0]), f[1]); err != nil {
				t.Error(err)
			}
		}
	}); err != nil {
		t.Fatalf("the new key, added before the client sent it: %v", err)
	}
	if sent != newCtlPin {
		t.Fatal("the client did not present the new key")
	}

	// And the other way: a fingerprint removed during the handshake no
	// longer opens it ("from that moment the old key does not work").
	if err := dial(func() {
		if err := e.reload(tlsPinned, clientsPinned(e.ctlPin), ""); err != nil {
			t.Error(err)
		}
	}); err == nil {
		t.Fatal("a key removed before the client sent it was accepted")
	}
}

// Config reload: clients, allowed_sources, read_only, limits, lease TTL; a
// broken file; fields that require a restart.
func TestConfigReload(t *testing.T) {
	e := newModeEnv(t, tlsCA, clientsCA)
	ctx := context.Background()
	c := e.caClient()
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatal(err)
	}

	// read_only and lease_ttl — live
	if err := e.reload(tlsCA, clientsCA, "read_only: true\npeers: {lease_ttl: 2h}\n"); err != nil {
		t.Fatal(err)
	}
	_, k2 := fake.GenKey()
	if _, err := c.Put(ctx, slot("demo/egress-2"), client.PutRequest{PublicKey: k2}); !client.IsCode(err, client.CodeReadOnly) {
		t.Fatalf("read_only after reload: %v", err)
	}
	if si, err := c.Server(ctx); err != nil || si.LeaseTTLSeconds != 7200 {
		t.Fatalf("lease_ttl_seconds: %+v %v", si, err)
	}
	if l, _ := c.List(ctx); !l.ReadOnly {
		t.Fatal("read_only in the list")
	}

	// limits
	if err := e.reload(tlsCA, clientsCA, "limits: {max_renew_slots: 1}\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Renew(ctx, slot("demo/egress-1"), slot("demo/egress-2")); !client.IsCode(err, client.CodeBadRequest) {
		t.Fatalf("max_renew_slots: %v", err)
	}

	// a broken file — the previous config keeps working
	e.writeConfig(tlsCA, clientsCA, "limits: {max_renew_slots: 0}\n")
	if err := e.reloader.Reload("test"); err == nil {
		t.Fatal("a broken config must be rejected")
	}
	if _, err := c.Renew(ctx, slot("demo/egress-1")); err != nil {
		t.Fatalf("after a broken file: %v", err)
	}
	if !strings.Contains(e.logs.String(), "new config not applied") {
		t.Fatal("no log record about the rejected config")
	}
	// tls with a missing file is rejected as a whole (and clients from the same file are not applied)
	e.writeConfig(strings.Replace(tlsCA, "client-ca.crt", "nope.crt", 1), "clients:\n  - {uri: \"spiffe://x/other\", clusters: [demo]}\n", "")
	if err := e.reloader.Reload("test"); err == nil {
		t.Fatal("a config with a missing CA file must be rejected")
	}
	if _, err := c.List(ctx); err != nil {
		t.Fatalf("the client must stay allowed: %v", err)
	}

	// restart-only fields — a warning, the rest is applied
	base := e.baseYAML
	e.baseYAML = strings.NewReplacer("container: amnezia-awg2", "container: other-name", `api: "127.0.0.1:0"`, `api: "127.0.0.1:1"`).Replace(base)
	if err := e.reload(tlsCA, clientsCA, ""); err != nil {
		t.Fatal(err)
	}
	e.baseYAML = base
	if logs := e.logs.String(); !strings.Contains(logs, "require a service restart") || !strings.Contains(logs, "amnezia") {
		t.Fatal("no warning about restart-only fields")
	}
	if _, err := c.List(ctx); err != nil {
		t.Fatalf("after changing restart-only fields: %v", err)
	}

	// a client removed from clients is rejected on an already open connection too
	if err := e.reload(tlsCA, "clients:\n  - {uri: \"spiffe://x/other\", clusters: [demo]}\n", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(ctx); !client.IsCode(err, client.CodeUnauthenticated) {
		t.Fatalf("removed client on an open connection: %v", err)
	}
	if _, err := e.caClient().List(ctx); err == nil {
		t.Fatal("removed client: a new connection must be rejected")
	}

	// allowed_sources: 127.0.0.0/8 removed — rejected
	if err := e.reload(tlsCA, clientsCA, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.caClient().List(ctx); err != nil {
		t.Fatal(err)
	}
	e.baseYAML = strings.Replace(e.baseYAML, "[127.0.0.0/8]", "[10.0.0.0/8]", 1)
	if err := e.reload(tlsCA, clientsCA, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.caClient().List(ctx); err == nil {
		t.Fatal("the source address must be rejected after reload")
	}
	var b strings.Builder
	_, _ = e.m.WriteTo(&b)
	if !strings.Contains(b.String(), `bannin_config_reloads_total{result="ok"}`) || !strings.Contains(b.String(), `bannin_config_reloads_total{result="error"} 2`) {
		t.Fatalf("reload metrics: %s", b.String())
	}
}

// File polling: a change is picked up without a signal.
func TestConfigReloadPolling(t *testing.T) {
	e := newModeEnv(t, tlsCA, clientsCA)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.reloader.Run(ctx, 50*time.Millisecond, nil)
	time.Sleep(20 * time.Millisecond)
	e.writeConfig(tlsCA, clientsCA, "read_only: true\n")
	deadline := testwait.Deadline(t, testwait.Default)
	for !e.ag.ReadOnly() {
		if time.Now().After(deadline) {
			t.Fatal("the file change was not picked up by polling")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ?live=0 — no awg show; an invalid value — 400.
func TestListWithoutLive(t *testing.T) {
	e := newModeEnv(t, tlsCA, clientsCA)
	c := e.caClient()
	ctx := context.Background()
	_, k := fake.GenKey()
	if _, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: k}); err != nil {
		t.Fatal(err)
	}
	before := e.fk.CallCount("show", "dump")
	l, err := c.List(ctx, client.WithoutLive())
	if err != nil || len(l.Peers) != 1 || l.Peers[0].Live != nil || l.LiveError != "" || l.Peers[0].Address == "" {
		t.Fatalf("%+v %v", l, err)
	}
	p, err := c.Get(ctx, slot("demo/egress-1"), client.WithoutLive())
	if err != nil || p.Live != nil || p.PublicKey != k {
		t.Fatalf("%+v %v", p, err)
	}
	if n := e.fk.CallCount("show", "dump"); n != before {
		t.Fatalf("live=0 called awg show (%d)", n-before)
	}
	l, err = c.List(ctx)
	if err != nil || l.Peers[0].Live == nil {
		t.Fatalf("by default — with the live interface: %+v %v", l, err)
	}
	if e.fk.CallCount("show", "dump") == before {
		t.Fatal("by default awg show must be called")
	}
	// invalid value
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: e.rawCAConfig()}}
	resp, err := hc.Get("https://" + e.addr + "/v1/peers?live=maybe")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 400 || !strings.Contains(string(b), client.CodeBadRequest) {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

func (e *modeEnv) rawCAConfig() *tls.Config {
	l := e.clientCA.issue(e.t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	c := l.tls(e.t)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(e.serverCA.pem)
	return &tls.Config{RootCAs: pool, ServerName: "vpn1.example.com", MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{c}}
}

// A config that could not be applied for a reason outside the config files
// (here: a certificate file that is not there yet) is tried again by the
// poll, without the config files changing, and reported once.
func TestReloadRetriesAfterFailure(t *testing.T) {
	e := newModeEnv(t, tlsCA, clientsCA)
	later := `tls: {mode: ca, cert_file: %[1]s/later.crt, key_file: %[1]s/later.key, client_ca_file: %[1]s/client-ca.crt}`
	if err := e.reload(later, clientsCA, ""); err == nil {
		t.Fatal("a config with missing certificate files was applied")
	}
	if !e.reloader.Changed() {
		t.Fatal("a failed reload is not tried again")
	}
	for range 3 {
		e.reloader.Poll()
	}
	if n := strings.Count(e.logs.String(), "new config not applied"); n != 1 {
		t.Fatalf("the same failure was reported %d times", n)
	}
	srv := e.serverCA.issue(t, "vpn1.example.com", nil, true, time.Now().Add(time.Hour))
	e.write("later.crt", srv.certPEM)
	e.write("later.key", srv.keyPEM)
	e.reloader.Poll()
	if e.reloader.Changed() {
		t.Fatal("still due after a successful reload")
	}
	if !strings.Contains(e.logs.String(), "config reloaded and applied") {
		t.Fatal("the config was not applied once the cause was gone")
	}
}

// clients[].allowed_sources is enforced per request: the listener admits the
// addresses of every client, but a key works only from the addresses of its
// own client — not from another client's, and not from the common list when
// it has a list of its own.
func TestClientSourcesPerRequest(t *testing.T) {
	e := newModeEnv(t, tlsPinned, clientsPinned(client.Pin{9}))
	otherCert, otherKey := e.path("other.crt"), e.path("other.key")
	otherPin, err := client.WriteKeyPair(otherCert, otherKey, client.KeygenOptions{Name: "other"}, false)
	if err != nil {
		t.Fatal(err)
	}
	// The tests connect from 127.0.0.1.
	base := e.baseYAML
	conf := func(common, demo, other string) {
		t.Helper()
		e.baseYAML = strings.Replace(base, "allowed_sources: [127.0.0.0/8]", "allowed_sources: ["+common+"]", 1)
		clients := "clients:\n" +
			"  - {name: demo-ctl, public_key_sha256: [\"" + e.ctlPin.String() + "\"], clusters: [demo]" + demo + "}\n" +
			"  - {name: other-ctl, public_key_sha256: [\"" + otherPin.String() + "\"], clusters: [other]" + other + "}\n"
		if err := e.reload(tlsPinned, clients, ""); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	demo := func() error {
		_, err := e.pinnedClient(e.ctlPinned[0], e.ctlPinned[1], e.agentPin).List(ctx, client.WithoutLive())
		return err
	}
	other := func() error {
		_, err := e.pinnedClient(otherCert, otherKey, e.agentPin).List(ctx, client.WithoutLive())
		return err
	}
	forbidden := func(err error) bool { return client.IsCode(err, client.CodeForbiddenSource) }

	// No lists of their own: the common list decides, as before.
	conf("127.0.0.0/8", "", "")
	if err := demo(); err != nil {
		t.Fatalf("common list: %v", err)
	}
	// demo has its own list without this address; the common list no longer
	// helps it, the other client still uses the common list.
	conf("127.0.0.0/8", ", allowed_sources: [192.0.2.0/24]", "")
	if err := demo(); !forbidden(err) {
		t.Fatalf("a client outside its own allowed_sources: %v", err)
	}
	if err := other(); err != nil {
		t.Fatalf("a client of the common list: %v", err)
	}
	var metricsText strings.Builder
	_, _ = e.m.WriteTo(&metricsText)
	if !strings.Contains(e.logs.String(), "rejected: source address not allowed for this client") ||
		!strings.Contains(metricsText.String(), `bannin_rejected_total{reason="client_source"}`) {
		t.Fatal("the rejection is not in the log or the metrics")
	}
	// The address is listed for demo only: the listener lets the connection
	// in, demo works, the key of the other client is not accepted from there.
	conf("192.0.2.0/24", ", allowed_sources: [127.0.0.1/32]", "")
	if err := demo(); err != nil {
		t.Fatalf("a client from its own allowed_sources: %v", err)
	}
	if err := other(); !forbidden(err) {
		t.Fatalf("a key used from the address of another client: %v", err)
	}
}

// metricValue is the value of the sample line that starts with name in the
// text exposition (0 when absent).
func metricValue(t *testing.T, text, name string) float64 {
	t.Helper()
	for line := range strings.SplitSeq(text, "\n") {
		if rest, ok := strings.CutPrefix(line, name+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			return v
		}
	}
	return 0
}
