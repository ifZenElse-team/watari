package client

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{cert: c, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// server issues a server certificate from the CA (DNS name and/or IP).
func (ca *testCA) server(t *testing.T, dns string, ip string) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "agent"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if dns != "" {
		tpl.DNSNames = []string{dns}
	}
	if ip != "" {
		tpl.IPAddresses = []net.IP{net.ParseIP(ip)}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// agentStub is a TLS server posing as the agent: the certificate can be
// swapped live, a client certificate is required (any), it answers /v1/server.
type agentStub struct {
	addr string
	cert atomic.Pointer[tls.Certificate]
	seen atomic.Pointer[Pin] // fingerprint of the last client
}

func newAgentStub(t *testing.T, cert tls.Certificate) *agentStub {
	t.Helper()
	a := &agentStub{}
	a.cert.Store(&cert)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	a.addr = ln.Addr().String()
	hs := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := PinOf(r.TLS.PeerCertificates[0])
		a.seen.Store(&p)
		_ = json.NewEncoder(w).Encode(ServerInfo{Name: "stub", LeaseTTLSeconds: 86400})
	}), ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		_ = hs.Serve(tls.NewListener(ln, &tls.Config{
			MinVersion: tls.VersionTLS13,
			ClientAuth: tls.RequireAnyClientCert,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return a.cert.Load(), nil
			},
		}))
	}()
	t.Cleanup(func() { _ = hs.Close() })
	return a
}

func (a *agentStub) url() string { return "https://" + a.addr }

func selfSigned(t *testing.T, usage string) (tls.Certificate, Pin) {
	t.Helper()
	c, k, pin, err := GenerateKeyPair(KeygenOptions{Name: "x", Usage: usage})
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(c, k)
	if err != nil {
		t.Fatal(err)
	}
	return pair, pin
}

func call(t *testing.T, base string, cfg *tls.Config) error {
	t.Helper()
	c, err := New(base, cfg)
	if err != nil {
		t.Fatal(err)
	}
	si, err := c.Server(t.Context())
	if err == nil && si.LeaseTTLSeconds != 86400 {
		t.Fatalf("%+v", si)
	}
	return err
}

func clientPair(t *testing.T, dir string) (string, string, Pin) {
	t.Helper()
	cf, kf := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	pin, err := WriteKeyPair(cf, kf, KeygenOptions{Name: "egress-controller"}, false)
	if err != nil {
		t.Fatal(err)
	}
	return cf, kf, pin
}

func TestPinnedClient(t *testing.T) {
	dir := t.TempDir()
	cf, kf, cpin := clientPair(t, dir)
	srvCert, srvPin := selfSigned(t, UsageServer)
	a := newAgentStub(t, srvCert)

	cfg, err := PinnedTLSConfig(cf, kf, srvPin.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("pinned agent key: %v", err)
	}
	if *a.seen.Load() != cpin {
		t.Fatal("the agent sees the wrong client key")
	}
	_, other := selfSigned(t, UsageServer)
	cfg2, _ := PinnedTLSConfig(cf, kf, other.String())
	if err := call(t, a.url(), cfg2); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Fatalf("an unknown agent key must be rejected: %v", err)
	}
	if _, err := PinnedTLSConfig(cf, kf); err == nil {
		t.Fatal("no pins and no CA must be an error")
	}
	if _, err := PinnedTLSConfig(cf, kf, "sha256:x"); err == nil {
		t.Fatal("an invalid pin must be an error")
	}
}

// Agent key rotation without downtime on the client side: the pins file is
// re-read live.
func TestPinsFileReload(t *testing.T) {
	dir := t.TempDir()
	cf, kf, _ := clientPair(t, dir)
	oldCert, oldPin := selfSigned(t, UsageServer)
	newCert, newPin := selfSigned(t, UsageServer)
	a := newAgentStub(t, oldCert)
	pins := filepath.Join(dir, "agent.pins")
	_ = os.WriteFile(pins, []byte(oldPin.String()+"\n"), 0o644)
	var errs []error
	cfg, err := NewTLSConfig(TLSOptions{CertFile: cf, KeyFile: kf, ServerPinsFile: pins, CheckEvery: testCheckEvery,
		OnError: func(e error) { errs = append(errs, e) }})
	if err != nil {
		t.Fatal(err)
	}
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatal(err)
	}
	// 1. the operator adds the new pin
	_ = os.WriteFile(pins, []byte("# vpn1\n"+oldPin.String()+"\n"+newPin.String()+" # new\n"), 0o644)
	time.Sleep(3 * testCheckEvery)
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatal(err)
	}
	// 2. the agent switches its key — the client keeps working
	a.cert.Store(&newCert)
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("after the agent key rotation: %v", err)
	}
	// 3. the old pin is removed; a broken file is not applied
	_ = os.WriteFile(pins, []byte("garbage\n"), 0o644)
	time.Sleep(3 * testCheckEvery)
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("a broken pins file must not break the client: %v", err)
	}
	if len(errs) == 0 {
		t.Fatal("the broken file error was not passed to OnError")
	}
	_ = os.WriteFile(pins, []byte(newPin.String()+"\n"), 0o644)
	time.Sleep(3 * testCheckEvery)
	a.cert.Store(&oldCert)
	if err := call(t, a.url(), cfg); err == nil {
		t.Fatal("the old agent key must be rejected once its pin is removed")
	}
}

// The CA is re-read from the file (previously — once at creation).
func TestCAFileReload(t *testing.T) {
	dir := t.TempDir()
	cf, kf, _ := clientPair(t, dir)
	ca1, ca2 := newTestCA(t), newTestCA(t)
	a := newAgentStub(t, ca1.server(t, "vpn1.example.com", "127.0.0.1"))
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, ca1.pem, 0o644)
	cfg, err := NewTLSConfig(TLSOptions{CertFile: cf, KeyFile: kf, CAFile: caFile, ServerName: "vpn1.example.com", CheckEvery: testCheckEvery})
	if err != nil {
		t.Fatal(err)
	}
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatal(err)
	}
	c2 := ca2.server(t, "vpn1.example.com", "127.0.0.1")
	a.cert.Store(&c2)
	if err := call(t, a.url(), cfg); err == nil {
		t.Fatal("a certificate from an unknown CA must be rejected")
	}
	_ = os.WriteFile(caFile, append(append([]byte{}, ca1.pem...), ca2.pem...), 0o644)
	time.Sleep(3 * testCheckEvery)
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("the new CA from the file was not picked up: %v", err)
	}
	// the name is checked
	c3 := ca2.server(t, "other.example.com", "")
	a.cert.Store(&c3)
	if err := call(t, a.url(), cfg); err == nil {
		t.Fatal("a wrong name in the agent certificate must be rejected")
	}
}

// The agent address is an IP and serverName is empty: the IP in the certificate is checked (as in v0.1.0).
func TestCAByIPAddress(t *testing.T) {
	dir := t.TempDir()
	cf, kf, _ := clientPair(t, dir)
	ca := newTestCA(t)
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, ca.pem, 0o644)
	a := newAgentStub(t, ca.server(t, "", "127.0.0.1"))
	cfg, err := TLSConfigFromFiles(cf, kf, caFile, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("IP in the certificate: %v", err)
	}
	wrong := ca.server(t, "", "192.0.2.99")
	a.cert.Store(&wrong)
	if err := call(t, a.url(), cfg); err == nil {
		t.Fatal("a certificate for another IP must be rejected")
	}
}

// CA and pins together — either is accepted (ca → pinned migration).
func TestMixedTrust(t *testing.T) {
	dir := t.TempDir()
	cf, kf, _ := clientPair(t, dir)
	ca := newTestCA(t)
	caFile := filepath.Join(dir, "ca.crt")
	_ = os.WriteFile(caFile, ca.pem, 0o644)
	pinnedCert, pin := selfSigned(t, UsageServer)
	a := newAgentStub(t, ca.server(t, "vpn1.example.com", ""))
	cfg, err := NewTLSConfig(TLSOptions{CertFile: cf, KeyFile: kf, CAFile: caFile, ServerName: "vpn1.example.com", ServerPins: []string{pin.String()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("by CA: %v", err)
	}
	a.cert.Store(&pinnedCert)
	if err := call(t, a.url(), cfg); err != nil {
		t.Fatalf("by pin: %v", err)
	}
	other, _ := selfSigned(t, UsageServer)
	a.cert.Store(&other)
	if err := call(t, a.url(), cfg); err == nil {
		t.Fatal("neither CA nor pin — must be rejected")
	}
}

func TestListOptions(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.URL.RequestURI())
		_, _ = w.Write([]byte(`{"peers":[]}`))
	}))
	defer srv.Close()
	c, _ := NewWithHTTPClient(srv.URL, srv.Client())
	if _, err := c.List(t.Context()); err != nil || got.Load() != "/v1/peers" {
		t.Fatal(got.Load(), err)
	}
	if _, err := c.List(t.Context(), WithoutLive()); err != nil || got.Load() != "/v1/peers?live=0" {
		t.Fatal(got.Load(), err)
	}
	s, _ := ParseSlot("a/b")
	_, _ = c.Get(t.Context(), s, WithoutLive())
	if got.Load() != "/v1/peers/a/b?live=0" {
		t.Fatal(got.Load())
	}
}

// testCheckEvery is the file check period of the reload tests: the default
// of 2 s would make every step of a test wait for seconds.
const testCheckEvery = 50 * time.Millisecond

func TestCheckEveryDefault(t *testing.T) {
	if got := (TLSOptions{}).checkEvery(); got != 2*time.Second {
		t.Fatalf("default: %s", got)
	}
	if got := (TLSOptions{CheckEvery: time.Second}).checkEvery(); got != time.Second {
		t.Fatalf("set: %s", got)
	}
}
