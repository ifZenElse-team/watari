// Package managed implements the managed connections of an egress
// instance: the tunnel key is born in the instance process and never leaves
// it; the server parameters (the address in the server network, the server
// public key, AmneziaWG obfuscation) are sent by the controller after it
// registers a slot with the bannin agent.
//
// The private key lives only in memory and, if a state directory is set, in
// a file in that directory (in production an in-memory emptyDir, mode 0600).
// Only the public key ever leaves: not in /status, not in the log, not in
// metrics, not in errors. The Key type prints as "[private key redacted]"
// under any formatting.
package managed

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"log/slog"
	"strings"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Key is the X25519 key pair of an AmneziaWG (WireGuard) tunnel.
type Key struct {
	priv [32]byte
	pub  [32]byte
}

// redacted is how a Key looks when printed.
const redacted = "[private key redacted]"

// NewKey creates a key pair. r is the source of randomness (nil — crypto/rand).
func NewKey(r io.Reader) (*Key, error) {
	if r == nil {
		r = rand.Reader
	}
	var raw [32]byte
	if _, err := io.ReadFull(r, raw[:]); err != nil {
		return nil, i18n.Wrap(err, "managed.key.no_random")
	}
	return keyFromPrivate(raw)
}

// keyFromPrivate derives the pair from a private key (clamped as in WireGuard).
func keyFromPrivate(raw [32]byte) (*Key, error) {
	raw[0] &= 248
	raw[31] = (raw[31] & 127) | 64
	pk, err := ecdh.X25519().NewPrivateKey(raw[:])
	if err != nil {
		return nil, i18n.Errorf("managed.key.bad_private")
	}
	k := &Key{priv: raw}
	copy(k.pub[:], pk.PublicKey().Bytes())
	return k, nil
}

// parsePrivate parses a base64 private key (state file). The value never
// gets into the error.
func parsePrivate(s string) (*Key, error) {
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != 32 {
		return nil, i18n.Errorf("managed.key.private_base64")
	}
	var raw [32]byte
	copy(raw[:], b)
	return keyFromPrivate(raw)
}

// Public is the public key (base64): the instance publishes it in /status.
func (k *Key) Public() string { return base64.StdEncoding.EncodeToString(k.pub[:]) }

// privateBase64 is the private key for the tunnel config and the state file.
// Package-internal only; never handed out.
func (k *Key) privateBase64() string { return base64.StdEncoding.EncodeToString(k.priv[:]) }

// String, GoString, LogValue, MarshalText: the private key is not printed
// under any formatting (fmt, slog, encoding/json). The receiver is a value,
// so it is hidden even when the struct itself (*k) is printed.
func (Key) String() string               { return redacted }
func (Key) GoString() string             { return redacted }
func (Key) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (Key) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// ParsePublicKey checks a public key: canonical base64 of exactly 32 bytes,
// not all zeros.
func ParsePublicKey(s string) (string, error) {
	if len(s) != 44 || !strings.HasSuffix(s, "=") {
		return "", i18n.Errorf("managed.key.public_base64")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil || len(b) != 32 {
		return "", i18n.Errorf("managed.key.public_base64")
	}
	if base64.StdEncoding.EncodeToString(b) != s {
		return "", i18n.Errorf("managed.key.non_canonical")
	}
	zero := true
	for _, c := range b {
		zero = zero && c == 0
	}
	if zero {
		return "", i18n.Errorf("managed.key.zero")
	}
	return s, nil
}
