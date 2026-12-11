package clientv020

// Pinned-key mode: trust is based on public key fingerprints (pins)
// exchanged in advance, without a certificate authority (like SSH host keys
// or WireGuard peers). A pin is SHA-256 of the certificate's
// SubjectPublicKeyInfo (DER), like pin-sha256 in HPKP (RFC 7469) and
// `curl --pinnedpubkey sha256//…`. The canonical form is "sha256:<base64>"
// (44 base64 characters with "="); "sha256//<base64>" (as in curl) and
// "sha256:<64 hex>" are also accepted on input.

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// PinPrefix is the prefix of the canonical pin form.
const PinPrefix = "sha256:"

// Pin is a public key fingerprint: SHA-256 of the SubjectPublicKeyInfo.
type Pin [sha256.Size]byte

// String returns the canonical form "sha256:<base64>".
func (p Pin) String() string { return PinPrefix + base64.StdEncoding.EncodeToString(p[:]) }

// Short returns a short form for logs: "sha256:" and the first 12 base64
// characters (72 bits: enough to tell keys apart in logs, not for trust).
func (p Pin) Short() string { return p.String()[:len(PinPrefix)+12] }

// ParsePin parses a pin: "sha256:<base64>", "sha256//<base64>" or
// "sha256:<hex>" (64 hexadecimal characters, case-insensitive).
func ParsePin(v string) (Pin, error) {
	var p Pin
	var body string
	switch {
	case strings.HasPrefix(v, "sha256//"):
		body = strings.TrimPrefix(v, "sha256//")
	case strings.HasPrefix(v, PinPrefix):
		body = strings.TrimPrefix(v, PinPrefix)
	default:
		return p, errors.New("pin: want sha256:<base64> (as printed by peers fingerprint)")
	}
	var b []byte
	var err error
	switch len(body) {
	case 44:
		b, err = base64.StdEncoding.Strict().DecodeString(body)
	case 64:
		b, err = hex.DecodeString(body)
	default:
		err = errors.New("length")
	}
	if err != nil || len(b) != sha256.Size {
		return p, errors.New("pin: want SHA-256 as 44 base64 or 64 hex characters after \"sha256:\"")
	}
	copy(p[:], b)
	return p, nil
}

// ParsePins parses a list of pins; a duplicate is an error.
func ParsePins(vs []string) ([]Pin, error) {
	out := make([]Pin, 0, len(vs))
	seen := map[Pin]bool{}
	for _, v := range vs {
		p, err := ParsePin(strings.TrimSpace(v))
		if err != nil {
			return nil, err
		}
		if seen[p] {
			return nil, fmt.Errorf("pin %s is duplicated", p.Short())
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, nil
}

// PinOf returns the pin of a certificate's public key.
func PinOf(c *x509.Certificate) Pin { return sha256.Sum256(c.RawSubjectPublicKeyInfo) }

// PinOfPublicKey returns the pin of a public key (crypto.PublicKey).
func PinOfPublicKey(pub crypto.PublicKey) (Pin, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return Pin{}, err
	}
	return sha256.Sum256(der), nil
}

// MatchPin reports whether got is among pins. The comparison is constant-time
// with respect to the contents: every pin in the list is examined.
func MatchPin(got Pin, pins []Pin) bool {
	match := 0
	for i := range pins {
		match |= subtle.ConstantTimeCompare(got[:], pins[i][:])
	}
	return match == 1
}

// FingerprintPEM returns the public key pin from PEM: a certificate
// (CERTIFICATE), a public key (PUBLIC KEY) or a private key (PRIVATE KEY,
// EC PRIVATE KEY) — the public key is derived from the private one, and the
// private key itself is never output. The first suitable block is used.
func FingerprintPEM(data []byte) (Pin, error) {
	for rest := data; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return Pin{}, errors.New("no PEM block with a certificate or key")
		}
		switch b.Type {
		case "CERTIFICATE":
			c, err := x509.ParseCertificate(b.Bytes)
			if err != nil {
				return Pin{}, fmt.Errorf("certificate: %w", err)
			}
			return PinOf(c), nil
		case "PUBLIC KEY":
			pub, err := x509.ParsePKIXPublicKey(b.Bytes)
			if err != nil {
				return Pin{}, fmt.Errorf("public key: %w", err)
			}
			return PinOfPublicKey(pub)
		case "PRIVATE KEY":
			k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
			if err != nil {
				return Pin{}, fmt.Errorf("private key: %w", err)
			}
			s, ok := k.(crypto.Signer)
			if !ok {
				return Pin{}, errors.New("private key: unsupported type")
			}
			return PinOfPublicKey(s.Public())
		case "EC PRIVATE KEY":
			k, err := x509.ParseECPrivateKey(b.Bytes)
			if err != nil {
				return Pin{}, fmt.Errorf("private key: %w", err)
			}
			return PinOfPublicKey(k.Public())
		}
	}
}

// FingerprintFile returns the pin from a PEM file (see FingerprintPEM).
func FingerprintFile(path string) (Pin, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- the path is set by the operator
	if err != nil {
		return Pin{}, err
	}
	p, err := FingerprintPEM(b)
	if err != nil {
		return Pin{}, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}

// Key algorithms for KeygenOptions.Algorithm.
const (
	AlgEd25519   = "ed25519"
	AlgECDSAP256 = "ecdsa-p256"
)

// Key pair usage for KeygenOptions.Usage.
const (
	UsageClient = "client" // client (controller): extKeyUsage clientAuth
	UsageServer = "server" // agent: extKeyUsage serverAuth
)

// KeygenOptions are the parameters of a new "key + self-signed certificate" pair.
type KeygenOptions struct {
	// Name is the certificate CN (for people and logs; trust does not depend on it).
	Name string
	// Usage is UsageClient (default) or UsageServer.
	Usage string
	// Algorithm is AlgEd25519 (default) or AlgECDSAP256.
	Algorithm string
	// Hosts are DNS names and addresses for the server certificate SAN
	// (optional: the name is not checked in pinned mode; useful for curl and
	// openssl).
	Hosts []string
}

// NoExpiry is the "no well-defined expiration date" value (RFC 5280,
// 4.1.2.5: 99991231235959Z). Validity is not checked in pinned mode: trust is
// defined by the key pin, revocation is removing the pin on the other side.
var NoExpiry = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

var keygenNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)

// GenerateKeyPair creates a private key and a self-signed certificate for
// pinned mode. It returns the certificate PEM, the private key PEM (PKCS#8,
// "PRIVATE KEY" — a secret) and the public key pin.
func GenerateKeyPair(o KeygenOptions) (certPEM, keyPEM []byte, pin Pin, err error) {
	if !keygenNameRe.MatchString(o.Name) {
		return nil, nil, pin, errors.New("name: [a-zA-Z0-9._-], up to 63 characters")
	}
	var priv crypto.Signer
	switch o.Algorithm {
	case "", AlgEd25519:
		_, k, gerr := ed25519.GenerateKey(rand.Reader)
		if gerr != nil {
			return nil, nil, pin, gerr
		}
		priv = k
	case AlgECDSAP256:
		k, gerr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if gerr != nil {
			return nil, nil, pin, gerr
		}
		priv = k
	default:
		return nil, nil, pin, fmt.Errorf("algorithm %q: want %s or %s", o.Algorithm, AlgEd25519, AlgECDSAP256)
	}
	sn, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, pin, err
	}
	tpl := &x509.Certificate{
		SerialNumber:          sn.Add(sn, big.NewInt(1)),
		Subject:               pkix.Name{CommonName: o.Name, OrganizationalUnit: []string{"peers pinned"}},
		NotBefore:             time.Now().Add(-time.Hour).UTC().Truncate(time.Second),
		NotAfter:              NoExpiry,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	switch o.Usage {
	case "", UsageClient:
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		if len(o.Hosts) > 0 {
			return nil, nil, pin, errors.New("host names are only for a server certificate")
		}
	case UsageServer:
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		for _, h := range o.Hosts {
			if ip := net.ParseIP(h); ip != nil {
				tpl.IPAddresses = append(tpl.IPAddresses, ip)
			} else if regexp.MustCompile(`^[a-zA-Z0-9.-]{1,253}$`).MatchString(h) {
				tpl.DNSNames = append(tpl.DNSNames, h)
			} else {
				return nil, nil, pin, fmt.Errorf("invalid host name %q", h)
			}
		}
	default:
		return nil, nil, pin, fmt.Errorf("usage %q: want %s or %s", o.Usage, UsageClient, UsageServer)
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, priv.Public(), priv)
	if err != nil {
		return nil, nil, pin, err
	}
	kder, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, nil, pin, err
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, pin, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), PinOf(c), nil
}

// WriteKeyPair creates a pair (GenerateKeyPair) and writes it to files: the
// private key with mode 0600, the certificate with 0644; writes are atomic
// (a temporary file next to the target, then rename). Existing files are not
// overwritten unless overwrite is set. It returns the pin, which must be
// handed to the other side. The egress controller's `egress controller
// keygen` calls this function.
func WriteKeyPair(certFile, keyFile string, o KeygenOptions, overwrite bool) (Pin, error) {
	if certFile == "" || keyFile == "" || filepath.Clean(certFile) == filepath.Clean(keyFile) {
		return Pin{}, errors.New("two different files are required: certificate and key")
	}
	if !overwrite {
		for _, f := range []string{certFile, keyFile} {
			if _, err := os.Lstat(f); err == nil {
				return Pin{}, fmt.Errorf("%s already exists, not overwriting (for key rotation see the README)", f)
			}
		}
	}
	certPEM, keyPEM, pin, err := GenerateKeyPair(o)
	if err != nil {
		return Pin{}, err
	}
	// Key first, then certificate: a reader that sees the new certificate will
	// also find the new key (reloading checks that the pair matches and waits
	// otherwise).
	if err := writeAtomic(keyFile, keyPEM, 0o600); err != nil {
		return Pin{}, err
	}
	if err := writeAtomic(certFile, certPEM, 0o644); err != nil {
		return Pin{}, err
	}
	return pin, nil
}

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
