package amnezia

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// LivePeer is a peer of the live interface (from `awg show <if> dump`).
type LivePeer struct {
	PublicKey string
	// PSKHash is the sha256 of the preshared key (the key itself is not kept); "" means no PSK.
	PSKHash    string
	Endpoint   string
	AllowedIPs []netip.Prefix
	Handshake  time.Time // zero: no handshake yet
	Rx, Tx     uint64
}

// Dump is a parsed `awg show <if> dump`.
type Dump struct {
	PublicKey  string // interface public key
	ListenPort int
	Peers      map[string]*LivePeer
	Order      []string // peer order in the output
}

// ParseDump parses `awg show <if> dump`. The first line is the interface
// (private key, public key, port, …; amneziawg adds obfuscation parameters);
// the private key is dropped immediately. The remaining lines are peers:
// public key, PSK, endpoint, AllowedIPs, latest handshake, rx, tx, keepalive.
func ParseDump(out []byte) (*Dump, error) {
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 0 || lines[0] == "" {
		return nil, errors.New("awg show dump: empty output")
	}
	head := strings.Split(lines[0], "\t")
	if len(head) < 3 {
		return nil, errors.New("awg show dump: unexpected interface line")
	}
	head[0] = "" // the server private key is not kept
	d := &Dump{PublicKey: head[1], Peers: map[string]*LivePeer{}}
	d.ListenPort, _ = strconv.Atoi(head[2])
	for _, l := range lines[1:] {
		if l == "" {
			continue
		}
		f := strings.Split(l, "\t")
		if len(f) < 8 {
			return nil, errors.New("awg show dump: unexpected peer line")
		}
		p := &LivePeer{PublicKey: f[0]}
		if f[1] != "(none)" && f[1] != "" {
			p.PSKHash = HashSecret(f[1])
		}
		f[1] = ""
		if f[2] != "(none)" {
			p.Endpoint = f[2]
		}
		if f[3] != "(none)" {
			for _, part := range strings.Split(f[3], ",") {
				if pfx, err := ParsePrefixLoose(strings.TrimSpace(part)); err == nil {
					p.AllowedIPs = append(p.AllowedIPs, pfx)
				}
			}
		}
		if ts, err := strconv.ParseInt(f[4], 10, 64); err == nil && ts > 0 {
			p.Handshake = time.Unix(ts, 0).UTC()
		}
		p.Rx, _ = strconv.ParseUint(f[5], 10, 64)
		p.Tx, _ = strconv.ParseUint(f[6], 10, 64)
		if _, dup := d.Peers[p.PublicKey]; !dup {
			d.Order = append(d.Order, p.PublicKey)
		}
		d.Peers[p.PublicKey] = p
	}
	return d, nil
}

// HashSecret returns the sha256 (hex) of a secret, to compare without keeping the secret.
func HashSecret(s string) string {
	if s == "" {
		return ""
	}
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
