package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// ---- a small CA for tests ----

type ca struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

var serial int64 = 100

func newCA(t *testing.T, name string) *ca {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial++
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &ca{cert: c, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

type leaf struct{ certPEM, keyPEM []byte }

func (c *ca) issue(t *testing.T, cn string, uris []string, server bool, notAfter time.Time) leaf {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial++
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, KeyUsage: x509.KeyUsageDigitalSignature}
	for _, u := range uris {
		pu, _ := url.Parse(u)
		tpl.URIs = append(tpl.URIs, pu)
	}
	if server {
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tpl.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		tpl.DNSNames = []string{"vpn1.example.com"}
	} else {
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(key)
	return leaf{certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})}
}

func (l leaf) tls(t *testing.T) tls.Certificate {
	t.Helper()
	c, err := tls.X509KeyPair(l.certPEM, l.keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ---- environment ----

type apiEnv struct {
	t        *testing.T
	fk       *fake.Container
	addr     string
	serverCA *ca
	clientCA *ca
	dir      string
	logs     *syncBuf
	humans   []string
	ag       *agent.Agent
	m        *metrics.Metrics
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

const ctlURI = "spiffe://example/demo/watari-controller"

func newAPIEnv(t *testing.T, extra string) *apiEnv {
	t.Helper()
	return newAPIEnvSources(t, extra, "[127.0.0.0/8]")
}

func newAPIEnvSources(t *testing.T, extra, sources string) *apiEnv {
	t.Helper()
	e := &apiEnv{t: t, fk: fake.New("alice", "bob"), serverCA: newCA(t, "server-ca"), clientCA: newCA(t, "client-ca"), dir: t.TempDir(), logs: &syncBuf{}}
	e.humans = append(e.humans, e.fk.LiveOrder...)
	srv := e.serverCA.issue(t, "vpn1.example.com", nil, true, time.Now().Add(time.Hour))
	e.write("server.crt", srv.certPEM)
	e.write("server.key", srv.keyPEM)
	e.write("client-ca.crt", e.clientCA.pem)
	yaml := fmt.Sprintf(`
server: {name: vpn-test}
amnezia: {docker: docker, container: amnezia-awg2, interface: awg0}
state: {dir: %s}
listen: {api: "127.0.0.1:0"}
tls: {mode: ca, cert_file: %s, key_file: %s, client_ca_file: %s}
clients:
  - {uri: %q, clusters: [demo]}
  - {cn: "legacy-controller", clusters: [other]}
allowed_sources: %s
%s`, e.dir, filepath.Join(e.dir, "server.crt"), filepath.Join(e.dir, "server.key"), filepath.Join(e.dir, "client-ca.crt"), ctlURI, sources, extra)
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	store := &state.Store{Dir: e.dir}
	_ = store.EnsureDir()
	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	m := metrics.New()
	d := &host.Docker{Exec: e.fk, DockerCmd: "docker", Container: fake.Name, Interface: fake.Iface, AWGCmd: "awg"}
	ag := agent.New(agent.Options{Config: cfg, Resolver: host.Static{T: &host.Target{Host: d, ConfPath: fake.ConfPath, TablePath: fake.TablePath}},
		Store: store, Log: log, Metrics: m, Version: "test"})
	e.ag, e.m = ag, m
	s, err := api.New(cfg, ag, log, m)
	if err != nil {
		t.Fatal(err)
	}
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

func (e *apiEnv) write(name string, b []byte) {
	if err := os.WriteFile(filepath.Join(e.dir, name), b, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *apiEnv) tlsConfig(cert *tls.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(e.serverCA.pem)
	c := &tls.Config{RootCAs: pool, ServerName: "vpn1.example.com", MinVersion: tls.VersionTLS12}
	if cert != nil {
		c.Certificates = []tls.Certificate{*cert}
	}
	return c
}

func (e *apiEnv) client(cert *tls.Certificate) *client.Client {
	c, err := client.New("https://"+e.addr, e.tlsConfig(cert))
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *apiEnv) ctl() *client.Client {
	l := e.clientCA.issue(e.t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	c := l.tls(e.t)
	return e.client(&c)
}

func (e *apiEnv) raw(method, path string, body string) (*http.Response, []byte) {
	e.t.Helper()
	l := e.clientCA.issue(e.t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour))
	c := l.tls(e.t)
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: e.tlsConfig(&c)}, Timeout: 30 * time.Second}
	req, _ := http.NewRequest(method, "https://"+e.addr+path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func slot(s string) client.Slot { v, _ := client.ParseSlot(s); return v }

// ---------------------------------------------------------------------------

func TestHappyPath(t *testing.T) {
	e := newAPIEnv(t, "")
	c := e.ctl()
	ctx := context.Background()
	si, err := c.Server(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if si.PublicKey != e.fk.PubOf() || si.ListenPort != 33355 || si.Obfuscation["S1"] != "72" || si.AgentVersion != "test" {
		t.Fatalf("%+v", si)
	}
	_, k := fake.GenKey()
	psk := fake.GenPSK()
	r, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: k, PresharedKey: psk, Label: "trial ✓"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Result != client.ResultCreated || !r.Applied || r.Peer.Address != "10.8.1.4/32" || r.Server.PublicKey != si.PublicKey {
		t.Fatalf("%+v", r)
	}
	r2, err := c.Put(ctx, slot("demo/egress-1"), client.PutRequest{PublicKey: k, PresharedKey: psk, Label: "trial ✓"})
	if err != nil || r2.Result != client.ResultUnchanged {
		t.Fatalf("%+v %v", r2, err)
	}
	e.fk.SetTraffic(k, time.Now().Unix(), 10, 20)
	l, err := c.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Peers) != 1 || l.Peers[0].Live == nil || l.Peers[0].Live.ReceiveBytes != 10 || l.Peers[0].Live.LatestHandshake == nil {
		t.Fatalf("%+v", l)
	}
	p, err := c.Get(ctx, slot("demo/egress-1"))
	if err != nil || p.PublicKey != k {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := c.Get(ctx, slot("demo/nope")); !client.IsCode(err, client.CodeNotFound) {
		t.Fatalf("no slot: %v", err)
	}
	rn, err := c.Renew(ctx, slot("demo/egress-1"), slot("demo/nope"), slot("other/x"))
	if err != nil || rn.Results[0].Result != client.ResultRenewed || rn.Results[1].Result != client.ResultNotFound || rn.Results[2].Result != client.ResultForbidden {
		t.Fatalf("%+v %v", rn, err)
	}
	resp, _ := e.raw("POST", "/v1/peers/demo/egress-1/renew", "")
	if resp.StatusCode != 200 {
		t.Fatalf("POST renew: %d", resp.StatusCode)
	}
	d, err := c.Delete(ctx, slot("demo/egress-1"))
	if err != nil || d.Result != client.ResultDeleted || !d.Applied {
		t.Fatalf("%+v %v", d, err)
	}
	d, err = c.Delete(ctx, slot("demo/egress-1"))
	if err != nil || d.Result != client.ResultAbsent {
		t.Fatalf("%+v %v", d, err)
	}
	// no response contains secrets
	for _, path := range []string{"/v1/server", "/v1/peers"} {
		_, b := e.raw("GET", path, "")
		for _, s := range []string{psk, e.fk.Priv, strings.TrimSpace(e.fk.File(fake.Dir + "/wireguard_psk.key"))} {
			if strings.Contains(string(b), s) {
				t.Fatalf("a secret in the response %s", path)
			}
		}
	}
	logs := e.logs.String()
	if strings.Contains(logs, psk) || strings.Contains(logs, k) || strings.Contains(logs, e.fk.Priv) {
		t.Fatal("a secret or key in the log")
	}
	if !strings.Contains(logs, `"actor":"`+ctlURI+`"`) || !strings.Contains(logs, `"op":"put"`) || !strings.Contains(logs, `"remote":"127.0.0.1"`) {
		t.Fatalf("no audit record in the log: %s", logs)
	}
}

func handshakeFails(t *testing.T, e *apiEnv, cfg *tls.Config) {
	t.Helper()
	conn, err := tls.Dial("tcp", e.addr, cfg)
	if err == nil {
		// In TLS 1.3 the server's rejection of the client certificate arrives
		// after the client's side of the handshake — on the first read.
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, _ = conn.Write([]byte("GET /v1/peers HTTP/1.1\r\nHost: x\r\n\r\n"))
		buf := make([]byte, 64)
		_, err = conn.Read(buf)
		conn.Close()
	}
	if err == nil {
		t.Fatal("the connection must be rejected")
	}
}

func TestMTLSRejections(t *testing.T) {
	e := newAPIEnv(t, "")
	t.Run("no certificate", func(t *testing.T) { handshakeFails(t, e, e.tlsConfig(nil)) })
	t.Run("unknown CA", func(t *testing.T) {
		other := newCA(t, "evil-ca")
		c := other.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t)
		handshakeFails(t, e, e.tlsConfig(&c))
	})
	t.Run("name not allowed", func(t *testing.T) {
		c := e.clientCA.issue(t, "someone", []string{"spiffe://example/demo/someone"}, false, time.Now().Add(time.Hour)).tls(t)
		handshakeFails(t, e, e.tlsConfig(&c))
	})
	t.Run("expired certificate", func(t *testing.T) {
		c := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(-time.Minute)).tls(t)
		handshakeFails(t, e, e.tlsConfig(&c))
	})
	t.Run("server certificate instead of a client one", func(t *testing.T) {
		c := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, true, time.Now().Add(time.Hour)).tls(t)
		handshakeFails(t, e, e.tlsConfig(&c))
	})
	t.Run("TLS 1.2", func(t *testing.T) {
		c := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t)
		cfg := e.tlsConfig(&c)
		cfg.MaxVersion = tls.VersionTLS12
		handshakeFails(t, e, cfg)
	})
	t.Run("foreign cluster", func(t *testing.T) {
		_, k := fake.GenKey()
		_, err := e.ctl().Put(context.Background(), slot("other/egress-1"), client.PutRequest{PublicKey: k})
		if !client.IsCode(err, client.CodeForbiddenCluster) {
			t.Fatalf("expected forbidden_cluster: %v", err)
		}
		// a CN client manages only its own cluster
		c := e.clientCA.issue(t, "legacy-controller", nil, false, time.Now().Add(time.Hour)).tls(t)
		cl := e.client(&c)
		if _, err := cl.Put(context.Background(), slot("demo/egress-1"), client.PutRequest{PublicKey: k}); !client.IsCode(err, client.CodeForbiddenCluster) {
			t.Fatalf("CN client on a foreign cluster: %v", err)
		}
		if _, err := cl.Put(context.Background(), slot("other/egress-1"), client.PutRequest{PublicKey: k}); err != nil {
			t.Fatalf("CN client on its own cluster: %v", err)
		}
		l, err := e.ctl().List(context.Background())
		if err != nil || len(l.Peers) != 0 {
			t.Fatalf("the demo controller must not see slots of other: %+v %v", l, err)
		}
	})
}

func TestSourceNotAllowed(t *testing.T) {
	// only 10.0.0.0/8 is allowed: a connection from localhost is closed before TLS
	e := newAPIEnvSources(t, "", "[10.0.0.0/8]")
	c := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t)
	handshakeFails(t, e, e.tlsConfig(&c))
	if !strings.Contains(e.logs.String(), "rejected: source address not allowed") {
		t.Fatal("no log record about the source rejection")
	}
}

func TestCertificateReload(t *testing.T) {
	t.Cleanup(api.SetCertCheckEvery(20 * time.Millisecond))
	e := newAPIEnv(t, "")
	get := func() *x509.Certificate {
		c := e.clientCA.issue(t, "watari-controller", []string{ctlURI}, false, time.Now().Add(time.Hour)).tls(t)
		conn, err := tls.Dial("tcp", e.addr, e.tlsConfig(&c))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return conn.ConnectionState().PeerCertificates[0]
	}
	first := get()
	// The new pair is written in place with the size of the old one, and the
	// files keep their modification times (the file system clock did not
	// move): the agent notices it by the content.
	crt, key := filepath.Join(e.dir, "server.crt"), filepath.Join(e.dir, "server.key")
	n := e.serverCA.issue(t, "vpn1.example.com", nil, true, time.Now().Add(2*time.Hour))
	for _, f := range []struct {
		path string
		body []byte
	}{{crt, n.certPEM}, {key, n.keyPEM}} {
		st, err := os.Stat(f.path)
		if err != nil {
			t.Fatal(err)
		}
		e.write(filepath.Base(f.path), f.body)
		if err := os.Chtimes(f.path, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	var second *x509.Certificate
	testwait.For(t, "the new server certificate picked up", func() bool {
		second = get()
		return second.SerialNumber.Cmp(first.SerialNumber) != 0
	})
	// Unchanged files are not loaded again: handshakes over several check
	// periods add no reload. (Up to that point there may be two: a check
	// between the two writes may see the new certificate file with the old
	// key file's stamp.)
	reloads := strings.Count(e.logs.String(), "certificates reloaded")
	for range 5 {
		time.Sleep(25 * time.Millisecond)
		get()
	}
	if n := strings.Count(e.logs.String(), "certificates reloaded"); n != reloads {
		t.Fatalf("unchanged certificate files reloaded %d more times", n-reloads)
	}
	// a broken file does not break the service: the previous certificate
	// keeps being served (get fails the test when the handshake fails)
	// (a check between the two writes above may already have logged one)
	broken := strings.Count(e.logs.String(), "new certificate files not applied")
	e.write("server.crt", []byte("garbage"))
	testwait.For(t, "a log record about the broken certificate file", func() bool {
		get()
		return strings.Count(e.logs.String(), "new certificate files not applied") > broken
	})
	if got := get(); got.SerialNumber.Cmp(second.SerialNumber) != 0 {
		t.Fatalf("after a broken file the service serves certificate %v, want the previous one, %v", got.SerialNumber, second.SerialNumber)
	}
}

func TestInputValidationHTTP(t *testing.T) {
	e := newAPIEnv(t, "limits: {max_body_bytes: 512}\n")
	_, k := fake.GenKey()
	cases := []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"PUT", "/v1/peers/Fusion/egress-1", `{"public_key":"` + k + `"}`, 400, client.CodeInvalidSlot},
		{"PUT", "/v1/peers/demo/egress_1", `{"public_key":"` + k + `"}`, 400, client.CodeInvalidSlot},
		{"PUT", "/v1/peers/demo/" + strings.Repeat("a", 64), `{"public_key":"` + k + `"}`, 400, client.CodeInvalidSlot},
		{"PUT", "/v1/peers/demo/egress%2F1", `{"public_key":"` + k + `"}`, 404, client.CodeNotFound},
		{"PUT", "/v1/peers/demo/..%2F..%2Fetc", `{"public_key":"` + k + `"}`, 404, client.CodeNotFound},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"$(id)"}`, 400, client.CodeInvalidPublicKey},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"` + k + `; reboot"}`, 400, client.CodeInvalidPublicKey},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"` + k + `","preshared_key":"--help"}`, 400, client.CodeInvalidPSK},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"` + k + `","label":"a\nb"}`, 400, client.CodeInvalidLabel},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"` + k + `","extra":1}`, 400, client.CodeBadRequest},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"` + k + `"} {}`, 400, client.CodeBadRequest},
		{"PUT", "/v1/peers/demo/egress-1", `[1]`, 400, client.CodeBadRequest},
		{"PUT", "/v1/peers/demo/egress-1", `{"public_key":"` + k + `","label":"` + strings.Repeat("x", 600) + `"}`, 413, client.CodeBodyTooLarge},
		{"POST", "/v1/peers/demo/egress-1", ``, 405, client.CodeMethodNotAllowed},
		{"GET", "/v1/renew", ``, 405, client.CodeMethodNotAllowed},
		{"POST", "/v1/renew", `{"slots":[]}`, 400, client.CodeBadRequest},
		{"POST", "/v1/renew", `{"slots":["bad slot"]}`, 400, client.CodeInvalidSlot},
		{"GET", "/v2/peers", ``, 404, client.CodeNotFound},
		{"GET", "/healthz", ``, 404, client.CodeNotFound},
		{"GET", "/metrics", ``, 404, client.CodeNotFound},
	}
	for _, c := range cases {
		resp, b := e.raw(c.method, c.path, c.body)
		var eb client.ErrorBody
		_ = json.Unmarshal(b, &eb)
		if resp.StatusCode != c.status || eb.Error.Code != c.code {
			t.Errorf("%s %s %q: %d %s, want %d %s", c.method, c.path, c.body, resp.StatusCode, eb.Error.Code, c.status, c.code)
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
			t.Errorf("%s %s: the response is not JSON", c.method, c.path)
		}
	}
	if n := e.fk.CallCount("sh", host.WriteScript); n != 0 {
		t.Fatalf("invalid requests wrote something (%d)", n)
	}
	for _, call := range e.fk.Calls {
		for _, a := range call {
			if strings.Contains(a, "reboot") || strings.Contains(a, "$(") || strings.Contains(a, "--help") {
				t.Fatalf("input reached a command: %q", call)
			}
		}
	}
}

func TestRateLimit(t *testing.T) {
	e := newAPIEnv(t, "limits: {requests_per_minute: 1, burst: 3}\n")
	codes := []int{}
	for i := 0; i < 5; i++ {
		resp, _ := e.raw("GET", "/v1/peers", "")
		codes = append(codes, resp.StatusCode)
	}
	if codes[0] != 200 || codes[4] != 429 {
		t.Fatalf("codes: %v", codes)
	}
}

func TestLocalHandler(t *testing.T) {
	e := newAPIEnv(t, "")
	h := api.LocalHandler(e.ag, e.m, nil)
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	if _, err := e.ag.Reconcile(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + ln.Addr().String() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), `"ok"`) {
		t.Fatalf("healthz: %d %s", resp.StatusCode, b)
	}
	resp, err = http.Get("http://" + ln.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, m := range []string{"bannin_slots 0", "bannin_reconcile_total{result=\"ok\"} 1", "bannin_build_info{version=\"test\"} 1", "bannin_tls_certificate_not_after_timestamp_seconds"} {
		if !strings.Contains(string(b), m) {
			t.Errorf("%q missing from metrics", m)
		}
	}
}
