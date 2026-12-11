package notify

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/ifZenElse-team/watari/internal/config"
)

// tlsRedis starts a Redis with TLS; its certificate is issued for
// redis.example.com and 127.0.0.1 by a CA whose PEM file is returned.
func tlsRedis(t *testing.T) (addr, caFile string) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "redis.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"redis.example.com"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caTmpl, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	mr, err := miniredis.RunTLS(&tls.Config{MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mr.Close)
	caFile = filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return mr.Addr(), caFile
}

// notify.queue.redis.tls: the queue talks TLS to Redis and checks the server
// certificate against the CA file and the expected name; an unknown CA, a
// wrong name and a plain connection to a TLS server all fail; the check is
// only skipped when insecure_skip_verify says so.
func TestRedisTLS(t *testing.T) {
	addr, caFile := tlsRedis(t)
	_, otherCA := tlsRedis(t) // another server, another CA

	cases := []struct {
		name string
		tls  config.RedisTLS
		ok   bool
	}{
		{"CA file, name from the address", config.RedisTLS{Enabled: true, CAFile: caFile}, true},
		{"CA file and server name", config.RedisTLS{Enabled: true, CAFile: caFile, ServerName: "redis.example.com"}, true},
		{"wrong server name", config.RedisTLS{Enabled: true, CAFile: caFile, ServerName: "other.example.com"}, false},
		{"another CA", config.RedisTLS{Enabled: true, CAFile: otherCA}, false},
		{"system roots do not know the CA", config.RedisTLS{Enabled: true}, false},
		{"no verification, explicitly", config.RedisTLS{Enabled: true, InsecureSkipVerify: true}, true},
		{"plain connection to a TLS server", config.RedisTLS{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := redisQueue(addr)
			q.Redis.TLS = tc.tls
			rs, err := newRedisStore(q, "egress-0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rs.rdb.Close() }()
			err = rs.ping(t.Context())
			if tc.ok && err != nil {
				t.Fatalf("ping: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("the connection was accepted")
			}
			if tc.ok {
				// The queue works over TLS.
				if err := rs.Push(t.Context(), Event{Kind: KindUpstreamDown, Instance: "egress-0", Upstream: "vpn-1", Emitted: time.Now()}); err != nil {
					t.Fatalf("Push over TLS: %v", err)
				}
			}
		})
	}

	// A CA file that cannot be used is an error at set-up, not a silent
	// fallback to no verification.
	bad := filepath.Join(t.TempDir(), "empty.crt")
	_ = os.WriteFile(bad, []byte("not a certificate\n"), 0o600)
	for name, file := range map[string]string{"no certificates": bad, "missing": filepath.Join(t.TempDir(), "nope.crt")} {
		q := redisQueue(addr)
		q.Redis.TLS = config.RedisTLS{Enabled: true, CAFile: file}
		if _, err := newRedisStore(q, "egress-0"); err == nil || !strings.Contains(err.Error(), "CA file of Redis") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TLS settings without enabled: true are a configuration error (they would
// otherwise be ignored and the connection left in the clear).
func TestRedisTLSConfigValidation(t *testing.T) {
	base := "upstreams: [{name: a}]\nnotify:\n  telegram: {enabled: true, token_file: /t, chat_id: \"1\"}\n  queue:\n    store: redis\n    redis:\n      addr: redis.example.com:6379\n"
	for name, tc := range map[string]struct {
		tls string
		ok  bool
	}{
		"off":               {"", true},
		"on":                {"      tls: {enabled: true, ca_file: /ca.crt, server_name: redis.example.com}\n", true},
		"on, skip verify":   {"      tls: {enabled: true, insecure_skip_verify: true}\n", true},
		"ca without tls":    {"      tls: {ca_file: /ca.crt}\n", false},
		"skip without tls":  {"      tls: {insecure_skip_verify: true}\n", false},
		"name without tls":  {"      tls: {server_name: redis.example.com}\n", false},
		"unknown tls field": {"      tls: {enabled: true, verify: none}\n", false},
	} {
		_, err := config.Parse([]byte(base + tc.tls))
		if tc.ok != (err == nil) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
