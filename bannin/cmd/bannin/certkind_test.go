package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testCA is a throw-away CA for the tests of this package.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	return &testCA{cert: c, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue writes a certificate issued by the CA and its key; server: serverAuth.
func (c *testCA) issue(t *testing.T, certFile, keyFile string, server bool, uris ...string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "leaf"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	if server {
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		tpl.DNSNames = []string{"vpn1.example.com"}
	}
	for _, u := range uris {
		pu, _ := url.Parse(u)
		tpl.URIs = append(tpl.URIs, pu)
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalPKCS8PrivateKey(key)
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil { // #nosec G306 -- a test certificate
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
}

// setTLS replaces the tls line of a config written by egressConfig.
func setTLS(t *testing.T, cfg, tlsLine string) {
	t.Helper()
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "tls:") {
			lines[i] = tlsLine
		}
	}
	if err := os.WriteFile(cfg, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

// How a controller verifies the agent follows the agent certificate, not
// tls.mode (#30): a self-signed certificate (bannin keygen) is pinned in
// every mode — the recommended setup is tls.mode ca for the clients with the
// agent's own key — and one issued by a CA is not pinned (outside pinned
// mode) and gets the caSecretRef hint.
func TestEgressPinsFollowTheCertificate(t *testing.T) {
	asUser(t, 4242, -1)
	ca := newTestCA(t)
	for _, tc := range []struct {
		name, mode string
		caIssued   bool
		pins       bool
		hint       string
	}{
		{"ca-self-signed", "ca", false, true, ""},
		{"mixed-self-signed", "mixed", false, true, ""},
		{"ca-ca-issued", "ca", true, false, "issued by a CA"},
		{"mixed-ca-issued", "mixed", true, false, "issued by a CA"},
		{"pinned-ca-issued", "pinned", true, true, "pinned here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _, pin := egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
			dir := filepath.Dir(cfg)
			crt, key, clientCA := filepath.Join(dir, "agent.crt"), filepath.Join(dir, "agent.key"), filepath.Join(dir, "client-ca.crt")
			if err := os.WriteFile(clientCA, ca.pem, 0o644); err != nil { // #nosec G306 -- a test certificate
				t.Fatal(err)
			}
			if tc.caIssued {
				ca.issue(t, crt, key, true)
			}
			line := "tls: {mode: " + tc.mode + ", cert_file: " + crt + ", key_file: " + key
			if tc.mode != "pinned" {
				line += ", client_ca_file: " + clientCA
			}
			setTLS(t, cfg, line+"}")
			code, out, errs := bannin(t, "egress", "-config", cfg, "-json")
			var got egressServer
			if code != 0 || json.Unmarshal([]byte(out), &got) != nil {
				t.Fatalf("%d %s %s", code, out, errs)
			}
			if tc.pins != (len(got.Agent.Pins) == 1) {
				t.Fatalf("pins %v, want %v: %s", got.Agent.Pins, tc.pins, out)
			}
			if !tc.caIssued && got.Agent.Pins[0] != pin {
				t.Fatalf("pin %v, want %s", got.Agent.Pins, pin)
			}
			_, _, errs = bannin(t, "egress", "-config", cfg)
			if tc.hint == "" && strings.Contains(errs, "caSecretRef") || tc.hint != "" && !strings.Contains(errs, tc.hint) {
				t.Fatalf("hint: %q", errs)
			}
		})
	}
}

func TestSelfSigned(t *testing.T) {
	ca := newTestCA(t)
	if !selfSigned(ca.cert) {
		t.Fatal("a self-signed CA certificate")
	}
	dir := t.TempDir()
	ca.issue(t, filepath.Join(dir, "c.crt"), filepath.Join(dir, "c.key"), false, "spiffe://example.com/watari")
	c, err := readCert(filepath.Join(dir, "c.crt"))
	if err != nil || selfSigned(c) {
		t.Fatalf("an issued certificate: %v", err)
	}
	if _, err := readCert(filepath.Join(dir, "c.key")); err == nil {
		t.Fatal("a key file is not a certificate")
	}
}

// bannin check in ca and mixed modes says whether the agent certificate is
// self-signed and how a controller verifies it (#30): not just "valid until
// 9999-12-31".
func TestCheckSaysHowTheAgentIsVerified(t *testing.T) {
	asUser(t, 4242, -1)
	ca := newTestCA(t)
	for _, caIssued := range []bool{false, true} {
		cfg, _, pin := egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
		dir := filepath.Dir(cfg)
		crt, key, clientCA := filepath.Join(dir, "agent.crt"), filepath.Join(dir, "agent.key"), filepath.Join(dir, "client-ca.crt")
		if err := os.WriteFile(clientCA, ca.pem, 0o644); err != nil { // #nosec G306 -- a test certificate
			t.Fatal(err)
		}
		if caIssued {
			ca.issue(t, crt, key, true)
		}
		setTLS(t, cfg, "tls: {mode: ca, cert_file: "+crt+", key_file: "+key+", client_ca_file: "+clientCA+"}")
		_, out, _ := bannin(t, "check", "-config", cfg)
		switch {
		case !caIssued && (!strings.Contains(out, "self-signed") || !strings.Contains(out, "servers[].agent.pins") || !strings.Contains(out, pin)):
			t.Fatalf("self-signed:\n%s", out)
		case caIssued && (!strings.Contains(out, "issued by a CA") || !strings.Contains(out, "caSecretRef")):
			t.Fatalf("issued by a CA:\n%s", out)
		}
	}
}

// bannin check reports an agent key readable by others in every TLS mode
// (#114: in ca mode it passed silently), once.
func TestCheckKeyWorldReadableInEveryMode(t *testing.T) {
	asUser(t, 4242, -1)
	ca := newTestCA(t)
	const msg = "is accessible to everyone"
	for _, mode := range []string{"pinned", "ca", "mixed"} {
		cfg, _, _ := egressConfig(t, "{name: vpn1, endpoint: vpn1.example.com}", "")
		dir := filepath.Dir(cfg)
		crt, key, clientCA := filepath.Join(dir, "agent.crt"), filepath.Join(dir, "agent.key"), filepath.Join(dir, "client-ca.crt")
		if mode != "pinned" {
			if err := os.WriteFile(clientCA, ca.pem, 0o644); err != nil { // #nosec G306 -- a test certificate
				t.Fatal(err)
			}
			setTLS(t, cfg, "tls: {mode: "+mode+", cert_file: "+crt+", key_file: "+key+", client_ca_file: "+clientCA+"}")
		}
		if err := os.Chmod(key, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, out, _ := bannin(t, "check", "-config", cfg); strings.Contains(out, msg) {
			t.Fatalf("%s, key 0600: reported as accessible to everyone:\n%s", mode, out)
		}
		if err := os.Chmod(key, 0o644); err != nil { // #nosec G302 -- the case under test
			t.Fatal(err)
		}
		code, out, _ := bannin(t, "check", "-config", cfg)
		if n := strings.Count(out, msg); n != 1 || code == 0 {
			t.Fatalf("%s, key 0644: reported %d times, exit code %d, want once and a failure:\n%s", mode, n, code, out)
		}
	}
}
