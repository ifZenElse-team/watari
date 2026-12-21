// Package awg runs an AmneziaWG tunnel entirely inside the process: it parses
// a client config (an AmneziaVPN export as is) and brings up an amneziawg-go
// device with the embedded gVisor network stack. No tun device and no network
// privileges are needed.
package awg

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"unicode"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Config is a parsed AmneziaWG client config. Keys are kept in unexported
// fields and never leave it (to the log, to /status): String and LogValue
// print only a summary.
type Config struct {
	Addresses []netip.Addr
	DNS       []netip.Addr
	MTU       int // 0: not set in the file
	Peers     []Peer

	device []string // device-level UAPI lines, private_key included
}

// Peer is the server side.
type Peer struct {
	// Endpoint is the server address as written in the file (host:port); a
	// name is resolved when the tunnel starts.
	Endpoint string

	params []string // UAPI lines of the peer except endpoint; public_key comes first
}

// String is a summary without secrets.
func (c *Config) String() string {
	eps := make([]string, 0, len(c.Peers))
	for _, p := range c.Peers {
		eps = append(eps, p.Endpoint)
	}
	return fmt.Sprintf("awg{addresses=%v peers=%v}", c.Addresses, eps)
}

// GoString is the same, so that %#v does not print keys.
func (c *Config) GoString() string { return c.String() }

// Parse parses an AmneziaWG client config (the wg-quick format with AmneziaWG
// parameters). Fields only wg-quick needs (Table, PostUp, SaveConfig…) are
// skipped; so are empty parameters (I2 = ), which is how the export writes
// them. Errors are localizable (*i18n.Error) and never contain key values.
func Parse(data []byte) (*Config, error) {
	c := &Config{}
	var (
		section  string
		peer     *Peer
		lineNo   int
		haveKey  bool
		privLine string
	)
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		lineNo++
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			switch strings.ToLower(line) {
			case "[interface]":
				section = "interface"
			case "[peer]":
				section = "peer"
				c.Peers = append(c.Peers, Peer{})
				peer = &c.Peers[len(c.Peers)-1]
			default:
				return nil, i18n.Errorf("awg.parse.unknown_section", "line", lineNo, "section", line)
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, i18n.Errorf("awg.parse.expected_kv", "line", lineNo)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if v == "" {
			continue
		}
		var err error
		switch section {
		case "interface":
			var l string
			l, err = c.interfaceLine(k, v)
			if l != "" {
				if strings.HasPrefix(l, "private_key=") {
					privLine, haveKey = l, true
				} else {
					c.device = append(c.device, l)
				}
			}
		case "peer":
			err = peer.line(k, v)
		default:
			err = i18n.Errorf("awg.parse.outside_section")
		}
		if err != nil {
			return nil, i18n.Wrap(err, "awg.parse.line", "line", lineNo, "key", k)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, i18n.Wrap(err, "awg.parse.read")
	}
	if !haveKey {
		return nil, i18n.Errorf("awg.parse.no_private_key")
	}
	// private_key is the first device line, as wg writes it.
	c.device = append([]string{privLine}, c.device...)
	if len(c.Addresses) == 0 {
		return nil, i18n.Errorf("awg.parse.no_address")
	}
	if len(c.Peers) == 0 {
		return nil, i18n.Errorf("awg.parse.no_peer")
	}
	for i, p := range c.Peers {
		if len(p.params) == 0 || !strings.HasPrefix(p.params[0], "public_key=") {
			return nil, i18n.Errorf("awg.parse.peer_no_public_key", "n", i+1)
		}
		if p.Endpoint == "" {
			return nil, i18n.Errorf("awg.parse.peer_no_endpoint", "n", i+1)
		}
	}
	return c, nil
}

// Skipped [Interface] fields: only wg-quick needs them, or they make no sense
// without a real interface.
var skipInterface = map[string]bool{
	"table": true, "preup": true, "postup": true, "predown": true, "postdown": true,
	"saveconfig": true, "fwmark": true,
}

func (c *Config) interfaceLine(k, v string) (string, error) {
	lk := strings.ToLower(k)
	switch lk {
	case "address":
		for _, a := range splitList(v) {
			p, err := netip.ParsePrefix(a)
			if err != nil {
				ip, err2 := netip.ParseAddr(a)
				if err2 != nil {
					return "", i18n.Wrap(err, "awg.parse.bad_address", "value", strconv.Quote(a))
				}
				p = netip.PrefixFrom(ip, ip.BitLen())
			}
			c.Addresses = append(c.Addresses, p.Addr())
		}
		return "", nil
	case "dns":
		// Non-addresses in DNS are search domains; we do not need them.
		for _, a := range splitList(v) {
			if ip, err := netip.ParseAddr(a); err == nil {
				c.DNS = append(c.DNS, ip)
			}
		}
		return "", nil
	case "mtu":
		n, err := strconv.Atoi(v)
		if err != nil || n < 576 || n > 9000 {
			return "", i18n.Errorf("awg.parse.bad_mtu", "value", strconv.Quote(v))
		}
		c.MTU = n
		return "", nil
	case "privatekey":
		h, err := keyHex(v, true)
		if err != nil {
			return "", err
		}
		return "private_key=" + h, nil
	case "headerprotectionkey":
		h, err := keyHex(v, false)
		if err != nil {
			return "", err
		}
		return "header_protection_key=" + h, nil
	case "randomtrailers", "disablecookies":
		b, err := boolValue(v)
		if err != nil {
			return "", err
		}
		return snake(k) + "=" + b, nil
	case "listenport":
		if _, err := strconv.ParseUint(v, 10, 16); err != nil {
			return "", i18n.Errorf("awg.parse.bad_port", "value", strconv.Quote(v))
		}
		return "listen_port=" + v, nil
	}
	if skipInterface[lk] {
		return "", nil
	}
	// Other AmneziaWG parameters (Jc, Jmin, S1…, H1…, I1…, RekeyAfterTime…)
	// are passed as is: the name in snake_case, the value unchanged (ranges
	// like "100-120" included). The device itself validates the values when
	// it is configured. An unknown name is refused here, as in [Peer] (#121):
	// passed on, it would fail only at the device, without the line, and a
	// name of a peer key (PublicKey, Endpoint…) would start or change a peer
	// in the UAPI stream.
	name := snake(k)
	if !deviceParams[name] {
		return "", i18n.Errorf("awg.parse.unknown_interface_param")
	}
	if strings.ContainsAny(v, "\n\r") {
		return "", i18n.Errorf("awg.parse.newline")
	}
	return name + "=" + v, nil
}

// deviceParams are the device keys of the AmneziaWG UAPI (amneziawg-go,
// device/uapi.go handleDeviceLine) an [Interface] field may set as is; the
// keys with a parser of their own (private_key, listen_port,
// header_protection_key, random_trailers, disable_cookies) are handled
// above, fwmark is skipped, replace_peers is not for a configuration file.
var deviceParams = map[string]bool{
	"jc": true, "jmin": true, "jmax": true,
	"s1": true, "s2": true, "s3": true, "s4": true,
	"h1": true, "h2": true, "h3": true, "h4": true,
	"i1": true, "i2": true, "i3": true, "i4": true, "i5": true,
	"content_padding_addition": true,
	"rekey_after_time":         true, "rekey_timeout": true, "reject_after_time": true,
	"keepalive_timeout": true, "max_handshake_attempts": true,
}

func (p *Peer) line(k, v string) error {
	switch strings.ToLower(k) {
	case "publickey":
		h, err := keyHex(v, true)
		if err != nil {
			return err
		}
		p.params = append([]string{"public_key=" + h}, p.params...)
	case "presharedkey":
		h, err := keyHex(v, true)
		if err != nil {
			return err
		}
		p.params = append(p.params, "preshared_key="+h)
	case "endpoint":
		if _, _, err := net.SplitHostPort(v); err != nil {
			return i18n.Errorf("awg.parse.bad_endpoint", "value", strconv.Quote(v))
		}
		p.Endpoint = v
	case "persistentkeepalive":
		if strings.EqualFold(v, "off") {
			v = "0"
		}
		if strings.ContainsAny(v, "\n\r") {
			return i18n.Errorf("awg.parse.newline")
		}
		p.params = append(p.params, "persistent_keepalive_interval="+v)
	case "allowedips":
		for _, a := range splitList(v) {
			pr, err := netip.ParsePrefix(a)
			if err != nil {
				return i18n.Wrap(err, "awg.parse.bad_network", "value", strconv.Quote(a))
			}
			p.params = append(p.params, "allowed_ip="+pr.String())
		}
	default:
		return i18n.Errorf("awg.parse.unknown_peer_param")
	}
	return nil
}

// UAPI builds the device configuration in the UAPI protocol. resolve returns
// the server address of the i-th peer (the caller resolves names: the library
// accepts only address:port). The result contains keys: never print it.
func (c *Config) UAPI(resolve func(i int, hostport string) (netip.AddrPort, error)) (string, error) {
	var b strings.Builder
	for _, l := range c.device {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	for i, p := range c.Peers {
		ep, err := resolve(i, p.Endpoint)
		if err != nil {
			return "", i18n.Wrap(err, "awg.uapi.server_address", "endpoint", p.Endpoint)
		}
		b.WriteString(p.params[0])
		b.WriteByte('\n')
		b.WriteString("endpoint=" + ep.String() + "\n")
		for _, l := range p.params[1:] {
			b.WriteString(l)
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

// PublicKey is the public key of this side (base64), derived from the
// [Interface] private key. The public key is not a secret (the instance
// publishes it and the controller registers it with the agent); the private
// key never leaves.
func (c *Config) PublicKey() string {
	h, ok := strings.CutPrefix(c.device[0], "private_key=")
	if !ok {
		return ""
	}
	raw, err := hex.DecodeString(h)
	if err != nil || len(raw) != 32 {
		return ""
	}
	raw[0] &= 248
	raw[31] = (raw[31] & 127) | 64
	pk, err := ecdh.X25519().NewPrivateKey(raw)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(pk.PublicKey().Bytes())
}

// peerSelector is the UAPI line that selects the i-th peer for an update (the
// server's public key; not a secret, but not printed either).
func (c *Config) peerSelector(i int) string { return c.Peers[i].params[0] }

func splitList(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// keyHex converts a key from base64 to hex. The key value never gets into the error.
func keyHex(v string, exact32 bool) (string, error) {
	b, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return "", i18n.Errorf("awg.key.not_base64")
	}
	if exact32 && len(b) != 32 {
		return "", i18n.Errorf("awg.key.bad_length", "n", len(b))
	}
	if len(b) == 0 {
		return "", i18n.Errorf("awg.key.empty")
	}
	return hex.EncodeToString(b), nil
}

func boolValue(v string) (string, error) {
	switch strings.ToLower(v) {
	case "on", "true", "yes", "1":
		return "true", nil
	case "off", "false", "no", "0":
		return "false", nil
	}
	return "", i18n.Errorf("awg.parse.bad_bool", "value", strconv.Quote(v))
}

// snake: RekeyAfterTime → rekey_after_time, Jmin → jmin, S1 → s1.
func snake(k string) string {
	var b strings.Builder
	rs := []rune(k)
	for i, r := range rs {
		if unicode.IsUpper(r) && i > 0 && unicode.IsLower(rs[i-1]) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
