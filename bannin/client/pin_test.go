package client

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePin(t *testing.T) {
	sum := sha256.Sum256([]byte("x"))
	b64 := base64.StdEncoding.EncodeToString(sum[:])
	want := Pin(sum)
	for _, in := range []string{"sha256:" + b64, "sha256//" + b64, "sha256:" + hex.EncodeToString(sum[:]), "sha256:" + strings.ToUpper(hex.EncodeToString(sum[:]))} {
		p, err := ParsePin(in)
		if err != nil || p != want {
			t.Errorf("%q: %v", in, err)
		}
	}
	if want.String() != "sha256:"+b64 || want.Short() != "sha256:"+b64[:12] {
		t.Fatal(want.String(), want.Short())
	}
	for _, bad := range []string{"", b64, "sha1:" + b64, "sha256:" + b64[:43], "sha256:" + b64 + "=", "sha256:" + strings.Repeat("g", 64),
		"sha256:" + base64.URLEncoding.EncodeToString(sum[:]) + "x", "sha256: " + b64} {
		if _, err := ParsePin(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
	if _, err := ParsePins([]string{"sha256:" + b64, "sha256//" + b64}); err == nil {
		t.Fatal("a duplicate (in a different notation) must be an error")
	}
}

func TestMatchPin(t *testing.T) {
	a, b, c := Pin{1}, Pin{2}, Pin{3}
	if !MatchPin(a, []Pin{b, a}) || !MatchPin(a, []Pin{a, b}) || MatchPin(c, []Pin{a, b}) || MatchPin(a, nil) {
		t.Fatal("MatchPin")
	}
}

func TestGenerateKeyPair(t *testing.T) {
	for _, alg := range []string{"", AlgEd25519, AlgECDSAP256} {
		for _, usage := range []string{UsageClient, UsageServer} {
			o := KeygenOptions{Name: "watari-controller", Algorithm: alg, Usage: usage}
			if usage == UsageServer {
				o.Hosts = []string{"vpn1.example.com", "192.0.2.10"}
			}
			certPEM, keyPEM, pin, err := GenerateKeyPair(o)
			if err != nil {
				t.Fatalf("%s/%s: %v", alg, usage, err)
			}
			pair, err := tls.X509KeyPair(certPEM, keyPEM)
			if err != nil {
				t.Fatal(err)
			}
			c, _ := x509.ParseCertificate(pair.Certificate[0])
			if PinOf(c) != pin || !c.NotAfter.Equal(NoExpiry) || c.IsCA || c.Subject.CommonName != "watari-controller" {
				t.Fatalf("%+v", c)
			}
			if err := c.CheckSignature(c.SignatureAlgorithm, c.RawTBSCertificate, c.Signature); err != nil {
				t.Fatal("not self-signed:", err)
			}
			wantEKU := x509.ExtKeyUsageClientAuth
			if usage == UsageServer {
				wantEKU = x509.ExtKeyUsageServerAuth
				if len(c.DNSNames) != 1 || len(c.IPAddresses) != 1 {
					t.Fatalf("SAN: %v %v", c.DNSNames, c.IPAddresses)
				}
			}
			if len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != wantEKU {
				t.Fatalf("EKU %v", c.ExtKeyUsage)
			}
			// the fingerprint is the same for the certificate, the private and the public key
			kp, err := FingerprintPEM(keyPEM)
			if err != nil || kp != pin {
				t.Fatalf("from the private key: %v", err)
			}
			der, _ := x509.MarshalPKIXPublicKey(c.PublicKey)
			pp, err := FingerprintPEM(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
			if err != nil || pp != pin {
				t.Fatalf("from the public key: %v", err)
			}
			if p, _ := FingerprintPEM(certPEM); p != pin {
				t.Fatal("from the certificate")
			}
			if alg == AlgECDSAP256 && c.PublicKeyAlgorithm != x509.ECDSA || alg != AlgECDSAP256 && c.PublicKeyAlgorithm != x509.Ed25519 {
				t.Fatalf("algorithm %v", c.PublicKeyAlgorithm)
			}
		}
	}
	for _, bad := range []KeygenOptions{{Name: ""}, {Name: "a b"}, {Name: "x", Algorithm: "rsa"}, {Name: "x", Usage: "both"},
		{Name: "x", Usage: UsageClient, Hosts: []string{"h"}}, {Name: "x", Usage: UsageServer, Hosts: []string{"a b"}}} {
		if _, _, _, err := GenerateKeyPair(bad); err == nil {
			t.Errorf("%+v: expected an error", bad)
		}
	}
	if _, err := FingerprintPEM([]byte("garbage")); err == nil {
		t.Fatal("not PEM must be an error")
	}
	// two pairs — different keys
	_, _, p1, _ := GenerateKeyPair(KeygenOptions{Name: "a"})
	_, _, p2, _ := GenerateKeyPair(KeygenOptions{Name: "a"})
	if p1 == p2 {
		t.Fatal("identical keys")
	}
}

func TestWriteKeyPair(t *testing.T) {
	dir := t.TempDir()
	cf, kf := filepath.Join(dir, "c.crt"), filepath.Join(dir, "c.key")
	pin, err := WriteKeyPair(cf, kf, KeygenOptions{Name: "watari-controller"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(kf); st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(cf); st.Mode().Perm() != 0o644 {
		t.Fatalf("certificate mode %v", st.Mode().Perm())
	}
	if p, err := FingerprintFile(cf); err != nil || p != pin {
		t.Fatal("file fingerprint", err)
	}
	if _, err := WriteKeyPair(cf, kf, KeygenOptions{Name: "watari-controller"}, false); err == nil {
		t.Fatal("existing files must not be overwritten without overwrite")
	}
	pin2, err := WriteKeyPair(cf, kf, KeygenOptions{Name: "watari-controller"}, true)
	if err != nil || pin2 == pin {
		t.Fatal("overwrite: new key", err)
	}
	if _, err := WriteKeyPair(cf, cf, KeygenOptions{Name: "x"}, true); err == nil {
		t.Fatal("one file for both certificate and key must be an error")
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("extra files: %v", ents)
	}
}

func TestReadPinsFile(t *testing.T) {
	_, _, p1, _ := GenerateKeyPair(KeygenOptions{Name: "a"})
	_, _, p2, _ := GenerateKeyPair(KeygenOptions{Name: "b"})
	f := filepath.Join(t.TempDir(), "pins")
	_ = os.WriteFile(f, []byte("# agent vpn1\n"+p1.String()+"   # previous\n\n  "+p2.String()+"\n"), 0o644)
	pins, err := ReadPinsFile(f)
	if err != nil || len(pins) != 2 || pins[0] != p1 || pins[1] != p2 {
		t.Fatalf("%v %v", pins, err)
	}
	_ = os.WriteFile(f, []byte("sha256:bad\n"), 0o644)
	if _, err := ReadPinsFile(f); err == nil {
		t.Fatal("expected a parse error")
	}
}
