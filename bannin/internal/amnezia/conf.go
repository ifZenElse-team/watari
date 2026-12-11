// Package amnezia handles the AmneziaWG file formats on an Amnezia server: the
// interface config (awg0.conf), the clients table (clientsTable) and the
// output of `awg show dump`.
//
// The main requirement is to never lose foreign data: parsing the config keeps
// every line byte for byte, and writing changes only the [Peer] sections that
// are explicitly replaced or removed. Parse(x).Bytes() == x for any input
// (fuzzed).
package amnezia

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strings"
)

// Section is a config section: a "[Name]" header and the lines up to the next
// header. The first section may be unnamed (lines before the first header).
type Section struct {
	Name  string   // "Interface", "Peer" or "" (preamble); as in the file, without brackets
	Lines []string // lines as in the file, each with "\n" (except possibly the last line of the file)
}

// Conf is a parsed interface config.
type Conf struct {
	Sections []Section
}

// ParseConf parses a config. There are no format errors: any content is split
// into sections; semantic checks are done by Info.
func ParseConf(b []byte) *Conf {
	c := &Conf{}
	if len(b) == 0 {
		return c
	}
	cur := Section{}
	started := false
	for _, line := range splitLines(string(b)) {
		if name, ok := header(line); ok {
			if started || len(cur.Lines) > 0 {
				c.Sections = append(c.Sections, cur)
			}
			cur = Section{Name: name, Lines: []string{line}}
			started = true
			continue
		}
		cur.Lines = append(cur.Lines, line)
	}
	if started || len(cur.Lines) > 0 {
		c.Sections = append(c.Sections, cur)
	}
	return c
}

func splitLines(s string) []string {
	return strings.SplitAfter(s, "\n")[0:countLines(s)]
}

func countLines(s string) int {
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func header(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if len(t) >= 2 && t[0] == '[' && t[len(t)-1] == ']' {
		return strings.TrimSpace(t[1 : len(t)-1]), true
	}
	return "", false
}

// Bytes returns the config as bytes (exactly what was read, plus edits).
func (c *Conf) Bytes() []byte {
	var buf bytes.Buffer
	for _, s := range c.Sections {
		for _, l := range s.Lines {
			buf.WriteString(l)
		}
	}
	return buf.Bytes()
}

// IsPeer reports whether this is a [Peer] section.
func (s *Section) IsPeer() bool { return strings.EqualFold(s.Name, "Peer") }

// IsInterface reports whether this is an [Interface] section.
func (s *Section) IsInterface() bool { return strings.EqualFold(s.Name, "Interface") }

// Values returns the key = value pairs of the section (keys as in the file;
// case-insensitive lookup is Get). Comment lines are skipped; a trailing
// "# …" after a value is cut off, as wg does.
func (s *Section) Values() []KV {
	var out []KV
	for _, l := range s.Lines {
		if kv, ok := parseKV(l); ok {
			out = append(out, kv)
		}
	}
	return out
}

// KV is the key and value of a config line.
type KV struct{ Key, Value string }

func parseKV(line string) (KV, bool) {
	t := strings.TrimSpace(line)
	if t == "" || t[0] == '#' || t[0] == ';' || t[0] == '[' {
		return KV{}, false
	}
	k, v, ok := strings.Cut(t, "=")
	if !ok {
		return KV{}, false
	}
	if i := strings.IndexByte(v, '#'); i >= 0 {
		v = v[:i]
	}
	return KV{Key: strings.TrimSpace(k), Value: strings.TrimSpace(v)}, true
}

// Get returns the first value of a key (case-insensitive).
func (s *Section) Get(key string) (string, bool) {
	for _, kv := range s.Values() {
		if strings.EqualFold(kv.Key, key) {
			return kv.Value, true
		}
	}
	return "", false
}

// PublicKey returns the public key of a [Peer] section ("" if none).
func (s *Section) PublicKey() string {
	v, _ := s.Get("PublicKey")
	return v
}

// AllowedIPs returns the AllowedIPs prefixes of the section (all AllowedIPs
// lines, as wg does). Unparsable items are returned separately.
func (s *Section) AllowedIPs() (prefixes []netip.Prefix, bad []string) {
	for _, kv := range s.Values() {
		if !strings.EqualFold(kv.Key, "AllowedIPs") {
			continue
		}
		for _, part := range strings.Split(kv.Value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			p, err := ParsePrefixLoose(part)
			if err != nil {
				bad = append(bad, part)
				continue
			}
			prefixes = append(prefixes, p)
		}
	}
	return prefixes, bad
}

// ParsePrefixLoose parses a prefix "a.b.c.d/n" or an address without a mask (as /32 or /128).
func ParsePrefixLoose(v string) (netip.Prefix, error) {
	if strings.Contains(v, "/") {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return netip.Prefix{}, err
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(v)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// Interface returns the first [Interface] section (nil if none).
func (c *Conf) Interface() *Section {
	for i := range c.Sections {
		if c.Sections[i].IsInterface() {
			return &c.Sections[i]
		}
	}
	return nil
}

// InterfaceInfo is what the agent needs from the [Interface] section.
type InterfaceInfo struct {
	Address    netip.Prefix // interface address with the subnet mask (Amnezia: 10.8.1.0/24)
	Subnet     netip.Prefix // subnet (Address.Masked())
	ListenPort int
	MTU        int
	PublicKey  string // server public key, derived from PrivateKey
	// Params are obfuscation and other parameters carried over to the client
	// config, including commented-out "# I1 = …" (that is how Amnezia stores
	// them on the server).
	Params map[string]string
}

// ClientParams are the server parameters the Amnezia app carries over to the
// client config (client/server_scripts/awg/template.conf in the Amnezia app
// sources).
var ClientParams = []string{"Jc", "Jmin", "Jmax", "S1", "S2", "S3", "S4", "H1", "H2", "H3", "H4",
	"I1", "I2", "I3", "I4", "I5", "HeaderProtectionKey", "ContentPaddingAddition", "RekeyAfterTime",
	"RekeyTimeout", "RejectAfterTime", "KeepaliveTimeout", "MaxHandshakeAttempts", "RandomTrailers", "DisableCookies"}

// ErrNoInterface: the config has no [Interface] section or it is incomplete.
var ErrNoInterface = errors.New("interface config: no [Interface] section with Address, ListenPort and PrivateKey")

// Info parses the [Interface] section. The server private key is used only to
// derive the public key and is not passed on.
func (c *Conf) Info() (*InterfaceInfo, error) {
	s := c.Interface()
	if s == nil {
		return nil, ErrNoInterface
	}
	addr, ok := s.Get("Address")
	if !ok {
		return nil, ErrNoInterface
	}
	var pfx netip.Prefix
	for _, part := range strings.Split(addr, ",") {
		p, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err == nil && p.Addr().Is4() {
			pfx = p
			break
		}
	}
	if !pfx.IsValid() || pfx.Bits() > 30 || pfx.Bits() < 16 {
		return nil, fmt.Errorf("interface config: Address %q: want an IPv4 subnet from /16 to /30", addr)
	}
	info := &InterfaceInfo{Address: pfx, Subnet: pfx.Masked(), Params: map[string]string{}}
	if v, ok := s.Get("ListenPort"); ok {
		if _, err := fmt.Sscanf(v, "%d", &info.ListenPort); err != nil || info.ListenPort <= 0 || info.ListenPort > 65535 {
			return nil, fmt.Errorf("interface config: invalid ListenPort %q", v)
		}
	} else {
		return nil, ErrNoInterface
	}
	if v, ok := s.Get("MTU"); ok {
		_, _ = fmt.Sscanf(v, "%d", &info.MTU)
	}
	priv, ok := s.Get("PrivateKey")
	if !ok {
		return nil, ErrNoInterface
	}
	pub, err := PublicFromPrivate(priv)
	if err != nil {
		return nil, fmt.Errorf("interface config: PrivateKey: %w", err)
	}
	info.PublicKey = pub
	for _, kv := range s.Values() {
		for _, p := range ClientParams {
			if strings.EqualFold(kv.Key, p) {
				info.Params[p] = kv.Value
			}
		}
	}
	// Amnezia stores I1–I5 on the server commented out: "# I1 = <b 0x…>".
	for _, l := range s.Lines {
		t := strings.TrimSpace(l)
		if !strings.HasPrefix(t, "#") {
			continue
		}
		kv, ok := parseKV(strings.TrimSpace(t[1:]))
		if !ok {
			continue
		}
		for _, p := range []string{"I1", "I2", "I3", "I4", "I5"} {
			if strings.EqualFold(kv.Key, p) {
				if _, set := info.Params[p]; !set {
					// the whole value after "=": "#" does not occur in I-parameters, but do not cut anyway
					_, v, _ := strings.Cut(strings.TrimSpace(t[1:]), "=")
					info.Params[p] = strings.TrimSpace(v)
				}
			}
		}
	}
	for k, v := range info.Params {
		if v == "" || ((k == "RandomTrailers" || k == "DisableCookies") && strings.EqualFold(v, "off")) {
			delete(info.Params, k)
		}
	}
	return info, nil
}

// PublicFromPrivate derives the X25519 public key from a private key (base64).
func PublicFromPrivate(priv string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(priv)
	if err != nil || len(b) != 32 {
		return "", errors.New("invalid key")
	}
	k, err := ecdh.X25519().NewPrivateKey(b)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

// Peers returns the indices of [Peer] sections.
func (c *Conf) Peers() []int {
	var out []int
	for i := range c.Sections {
		if c.Sections[i].IsPeer() {
			out = append(out, i)
		}
	}
	return out
}

// PeerSection returns a [Peer] section in the form the Amnezia app writes it.
func PeerSection(pub, psk string, addr netip.Addr) Section {
	lines := []string{"[Peer]\n", "PublicKey = " + pub + "\n"}
	if psk != "" {
		lines = append(lines, "PresharedKey = "+psk+"\n")
	}
	lines = append(lines, "AllowedIPs = "+netip.PrefixFrom(addr, 32).String()+"\n", "\n")
	return Section{Name: "Peer", Lines: lines}
}

// SamePeer reports whether the section semantically matches the desired one (key, PSK, a single /32 address).
func SamePeer(s *Section, pub, psk string, addr netip.Addr) bool {
	if s.PublicKey() != pub {
		return false
	}
	got, _ := s.Get("PresharedKey")
	if got != psk {
		return false
	}
	pfx, bad := s.AllowedIPs()
	if len(bad) > 0 || len(pfx) != 1 || pfx[0] != netip.PrefixFrom(addr, 32) {
		return false
	}
	// Extra keys in an own section (Endpoint, PersistentKeepalive…) are drift too.
	for _, kv := range s.Values() {
		switch strings.ToLower(kv.Key) {
		case "publickey", "presharedkey", "allowedips":
		default:
			return false
		}
	}
	return true
}

// Edit is a config edit: which [Peer] sections to replace, remove and add.
// Sections are addressed by their index in Conf.Sections of the source config.
type Edit struct {
	Replace map[int]Section
	Remove  map[int]bool
	Append  []Section // added according to InsertPeer
}

// Apply applies the edit to a copy of the config. Foreign sections are
// untouched. A replaced section keeps what a person wrote after its last
// key (trailingNotes): in the file that is a comment above the next section.
func (c *Conf) Apply(e Edit) *Conf {
	out := &Conf{}
	for i, s := range c.Sections {
		if e.Remove[i] {
			continue
		}
		if r, ok := e.Replace[i]; ok {
			r = cloneSection(r)
			r.Lines = append(r.Lines, trailingNotes(&s)...)
			out.Sections = append(out.Sections, r)
			continue
		}
		out.Sections = append(out.Sections, cloneSection(s))
	}
	for _, s := range e.Append {
		out.InsertPeer(s)
	}
	return out
}

// trailingNotes returns the lines of a section after its last key = value
// line, from the first one that is not blank. A section runs up to the next
// header, so a comment a person put above the next section is, for the
// parser, the tail of this one; it must survive a rewrite of this section.
func trailingNotes(s *Section) []string {
	last := 0 // the header
	for i := 1; i < len(s.Lines); i++ {
		if _, ok := parseKV(s.Lines[i]); ok {
			last = i
		}
	}
	if last+1 >= len(s.Lines) {
		return nil
	}
	tail := s.Lines[last+1:]
	for i, l := range tail {
		if strings.TrimSpace(l) != "" {
			return append([]string(nil), tail[i:]...)
		}
	}
	return nil
}

func cloneSection(s Section) Section {
	return Section{Name: s.Name, Lines: append([]string(nil), s.Lines...)}
}

// InsertPeer adds a [Peer] section so that the section with the highest
// address stays last in the file. The Amnezia app assigns a new client the
// address "last AllowedIPs in the file + 1": if a section with a lower address
// were appended at the end, the app would give the next person an address
// already in use. So a section with an address higher than all others goes to
// the end; otherwise it goes before the last [Peer] section.
func (c *Conf) InsertPeer(s Section) {
	c.ensureTrailingBlank()
	peers := c.Peers()
	newAddr := firstAddr(&s)
	if len(peers) == 0 || !newAddr.IsValid() {
		c.Sections = append(c.Sections, s)
		return
	}
	maxAddr := netip.Addr{}
	for _, i := range peers {
		if a := firstAddr(&c.Sections[i]); a.IsValid() && (!maxAddr.IsValid() || maxAddr.Less(a)) {
			maxAddr = a
		}
	}
	if !maxAddr.IsValid() || maxAddr.Less(newAddr) {
		c.Sections = append(c.Sections, s)
		return
	}
	last := peers[len(peers)-1]
	c.Sections = append(c.Sections[:last], append([]Section{s}, c.Sections[last:]...)...)
}

// ensureTrailingBlank makes the file end with a newline and a blank line
// before a new section. Only the tail of the last section (whitespace lines)
// is touched: the section does not change semantically — see SameContent.
func (c *Conf) ensureTrailingBlank() {
	if len(c.Sections) == 0 {
		return
	}
	s := &c.Sections[len(c.Sections)-1]
	if len(s.Lines) == 0 {
		return
	}
	lastLine := s.Lines[len(s.Lines)-1]
	if !strings.HasSuffix(lastLine, "\n") {
		s.Lines[len(s.Lines)-1] = lastLine + "\n"
		lastLine += "\n"
	}
	if strings.TrimSpace(lastLine) != "" {
		s.Lines = append(s.Lines, "\n")
	}
}

func firstAddr(s *Section) netip.Addr {
	pfx, _ := s.AllowedIPs()
	for _, p := range pfx {
		if p.Addr().Is4() {
			return p.Addr()
		}
	}
	return netip.Addr{}
}
