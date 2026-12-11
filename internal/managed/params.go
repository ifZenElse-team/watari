package managed

import (
	"maps"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ifZenElse-team/watari/internal/config"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Params is what the controller hands to an instance for one upstream
// (PUT /v1/tunnels/<upstream> on the service port). Only what the peers
// agent returned: the slot address in the server network and the server
// parameters. No secrets (no PSK is used, and the agent never hands out the
// server private key).
type Params struct {
	// PublicKey is the instance public key the slot is registered for. The
	// instance accepts the parameters only if this is its current key.
	PublicKey string `json:"public_key"`
	// Slot is the slot at the agent ("cluster/instance"), informational.
	Slot string `json:"slot"`
	// Address is the instance address in the server network, for example 10.8.1.12/32.
	Address string `json:"address"`
	Server  Server `json:"server"`
}

// Server holds the server parameters (the bannin agent's ServerInfo) as far
// as the tunnel config needs them.
type Server struct {
	Name       string `json:"name"`
	Endpoint   string `json:"endpoint"` // host[:port] from the agent config; empty — not set
	PublicKey  string `json:"public_key"`
	ListenPort int    `json:"listen_port"`
	// Obfuscation holds the AmneziaWG parameters (Jc, Jmin, Jmax, S1–S4, H1–H4, I1–I5…) as strings.
	Obfuscation         map[string]string `json:"obfuscation"`
	DNS                 []string          `json:"dns"`
	AllowedIPs          string            `json:"allowed_ips"`
	MTU                 int               `json:"mtu,omitempty"`
	PersistentKeepalive string            `json:"persistent_keepalive,omitempty"`
	// Fingerprint is the agent's fingerprint of the server parameters: when
	// it changes, the tunnel is rebuilt.
	Fingerprint string `json:"fingerprint"`
}

var (
	// Name of an AmneziaWG obfuscation or protocol parameter: the set depends on the
	// server version (Jc, Jmin, Jmax, S1…, H1…, I1…, HeaderProtectionKey, RandomTrailers,
	// RekeyAfterTime, KeepaliveTimeout, ContentPaddingAddition…), so the list is open: the
	// shape of the name is checked, and the device checks the values themselves before
	// the tunnel is brought up (KeyChecker).
	obfKeyRe    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)
	keepaliveRe = regexp.MustCompile(`^[0-9]{1,5}(-[0-9]{1,5})?$`)
	slotRe      = regexp.MustCompile(`^[a-z0-9-]{1,40}/[a-z0-9-]{1,63}$`)
)

// safeValue reports whether a value can be written into a config line
// "Key = value": printable ASCII without "#" (a comment) and line breaks, at
// most 2 KB.
func safeValue(v string) bool {
	if len(v) > 2048 {
		return false
	}
	for _, r := range v {
		if r < 0x20 || r > 0x7e || r == '#' {
			return false
		}
	}
	return true
}

// reservedObfKey lists the [Interface] names that the instance sets itself or
// that run commands: they cannot be injected through the server parameter map.
var reservedObfKey = map[string]bool{
	"privatekey": true, "address": true, "dns": true, "mtu": true, "listenport": true,
	"table": true, "preup": true, "postup": true, "predown": true, "postdown": true,
	"saveconfig": true, "fwmark": true,
	"publickey": true, "presharedkey": true, "endpoint": true, "allowedips": true, "persistentkeepalive": true,
}

// Validate checks the shape of the parameters (all errors at once, as
// config.Errors). The values are written into the AmneziaWG config text, so
// the check is strict: no field may add a line or a section.
func (p Params) Validate() error {
	var errs config.Errors
	add := func(err error) { errs = append(errs, err) }
	field := func(err error, name string) { add(i18n.Wrap(err, "config.field", "field", name)) }
	if _, err := ParsePublicKey(p.PublicKey); err != nil {
		field(err, "public_key")
	}
	if p.Slot != "" && !slotRe.MatchString(p.Slot) {
		add(i18n.Errorf("managed.params.slot"))
	}
	if pr, err := netip.ParsePrefix(p.Address); err != nil {
		add(i18n.Errorf("managed.params.address", "value", strconv.Quote(trunc(p.Address))))
	} else if pr.Bits() != pr.Addr().BitLen() {
		add(i18n.Errorf("managed.params.address_single", "value", pr.String()))
	}
	s := p.Server
	if _, err := ParsePublicKey(s.PublicKey); err != nil {
		field(err, "server.public_key")
	}
	if s.ListenPort < 1 || s.ListenPort > 65535 {
		add(i18n.Errorf("managed.params.listen_port", "value", s.ListenPort))
	}
	if s.Endpoint != "" {
		if _, _, err := config.ParseEndpoint(s.Endpoint); err != nil {
			field(err, "server.endpoint")
		}
	}
	if !safeValue(s.Name) || len(s.Name) > 128 {
		add(i18n.Errorf("managed.params.server_name"))
	}
	// Iterate by name: the error text is the same on every instance and every
	// time (the controller recognises the same situation by it, and people
	// compare the answers of different instances).
	for _, k := range slices.Sorted(maps.Keys(s.Obfuscation)) {
		v := s.Obfuscation[k]
		if !obfKeyRe.MatchString(k) {
			add(i18n.Errorf("managed.params.obf_name", "name", strconv.Quote(trunc(k))))
			continue
		}
		if reservedObfKey[strings.ToLower(k)] {
			add(i18n.Errorf("managed.params.obf_reserved", "name", strconv.Quote(trunc(k))))
			continue
		}
		if !safeValue(v) {
			add(i18n.Errorf("managed.params.obf_value", "name", k))
		}
	}
	for _, d := range s.DNS {
		if _, err := netip.ParseAddr(d); err != nil {
			add(i18n.Errorf("config.not_address", "field", "server.dns", "value", strconv.Quote(trunc(d))))
		}
	}
	if s.AllowedIPs != "" {
		for _, a := range strings.Split(s.AllowedIPs, ",") {
			if _, err := netip.ParsePrefix(strings.TrimSpace(a)); err != nil {
				add(i18n.Errorf("managed.params.allowed_ips", "value", strconv.Quote(trunc(a))))
			}
		}
	}
	if s.MTU != 0 && (s.MTU < 576 || s.MTU > 9000) {
		add(i18n.Errorf("config.mtu", "field", "server.mtu", "value", s.MTU))
	}
	if s.PersistentKeepalive != "" && !keepaliveRe.MatchString(s.PersistentKeepalive) {
		add(i18n.Errorf("managed.params.keepalive", "value", strconv.Quote(trunc(s.PersistentKeepalive))))
	}
	if s.Fingerprint == "" || len(s.Fingerprint) > 128 || !safeValue(s.Fingerprint) {
		add(i18n.Errorf("managed.params.fingerprint"))
	}
	if len(errs) == 0 {
		return nil
	}
	return errs
}

func trunc(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

// sameParams reports whether the parameters are the same (map order does not matter).
func sameParams(a, b Params) bool {
	if a.PublicKey != b.PublicKey || a.Slot != b.Slot || a.Address != b.Address {
		return false
	}
	x, y := a.Server, b.Server
	if x.Name != y.Name || x.Endpoint != y.Endpoint || x.PublicKey != y.PublicKey || x.ListenPort != y.ListenPort ||
		x.AllowedIPs != y.AllowedIPs || x.MTU != y.MTU || x.PersistentKeepalive != y.PersistentKeepalive ||
		x.Fingerprint != y.Fingerprint || !slices.Equal(x.DNS, y.DNS) || len(x.Obfuscation) != len(y.Obfuscation) {
		return false
	}
	for k, v := range x.Obfuscation {
		if w, ok := y.Obfuscation[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// serverEndpoint is the server address for [Peer] Endpoint: from the agent
// parameters (without a port — listen_port), otherwise the name from
// upstreams[].endpoint with port listen_port. The address itself does not
// affect trust: the tunnel comes up only if the far side holds the private
// key paired with the pinned public key (the handshake). upstreams[].endpoint
// still overrides the address (as with key files).
func serverEndpoint(s Server, override string) (string, error) {
	host, port := "", 0
	if s.Endpoint != "" {
		h, p, err := config.ParseEndpoint(s.Endpoint)
		if err != nil {
			return "", err
		}
		host, port = h, int(p)
	}
	if host == "" && override != "" {
		h, p, err := config.ParseEndpoint(override)
		if err != nil {
			return "", err
		}
		host, port = h, int(p)
	}
	if host == "" {
		return "", i18n.Errorf("managed.endpoint_unknown")
	}
	if port == 0 {
		port = s.ListenPort
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// buildConfig returns the AmneziaWG client config text (the AmneziaVPN export
// format): the instance private key plus the parameters from the agent. The
// result contains the private key: for the tunnel pool only, never print it.
func buildConfig(k *Key, p Params, endpointOverride string) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	ep, err := serverEndpoint(p.Server, endpointOverride)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("[Interface]\n")
	b.WriteString("PrivateKey = " + k.privateBase64() + "\n")
	b.WriteString("Address = " + p.Address + "\n")
	if len(p.Server.DNS) > 0 {
		b.WriteString("DNS = " + strings.Join(p.Server.DNS, ", ") + "\n")
	}
	if p.Server.MTU > 0 {
		b.WriteString("MTU = " + strconv.Itoa(p.Server.MTU) + "\n")
	}
	keys := make([]string, 0, len(p.Server.Obfuscation))
	for k, v := range p.Server.Obfuscation {
		if v != "" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		b.WriteString(key + " = " + p.Server.Obfuscation[key] + "\n")
	}
	b.WriteString("\n[Peer]\n")
	b.WriteString("PublicKey = " + p.Server.PublicKey + "\n")
	b.WriteString("Endpoint = " + ep + "\n")
	allowed := p.Server.AllowedIPs
	if allowed == "" {
		allowed = "0.0.0.0/0, ::/0"
	}
	b.WriteString("AllowedIPs = " + allowed + "\n")
	if ka := p.Server.PersistentKeepalive; ka != "" {
		b.WriteString("PersistentKeepalive = " + ka + "\n")
	}
	return []byte(b.String()), nil
}
