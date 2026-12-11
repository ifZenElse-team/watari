// Package netpolicy holds the address admission rules: which clients may use
// the proxy and which destinations are forbidden.
package netpolicy

import (
	"net/netip"
	"slices"
)

// forbidden are the networks the proxy does not let through by default:
// private, loopback, link-local, CGNAT, special-purpose and multicast.
// Otherwise the proxy could be used to reach the VPN server's network or the
// server itself from inside the tunnel.
var forbidden = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

// Destinations decides whether a destination address may be connected to.
type Destinations struct {
	exceptions []netip.Prefix
}

// NewDestinations forbids the internal networks, with exceptions.
func NewDestinations(exceptions []netip.Prefix) *Destinations {
	return &Destinations{exceptions: slices.Clone(exceptions)}
}

// IPv6 networks with an embedded IPv4 address: a gateway (NAT64, a 6to4 relay)
// or the stack translates such an address to IPv4, so the embedded address
// decides, by the same rules. Otherwise 64:ff9b::a9fe:a9fe would reach
// 169.254.169.254.
var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96") // RFC 6052: the IPv4 address is the last 4 bytes
	sixToFour = netip.MustParsePrefix("2002::/16")    // RFC 3056: the IPv4 address is bytes 2…5
	v4compat  = netip.MustParsePrefix("::/96")        // RFC 4291 (deprecated "IPv4-compatible"): the last 4 bytes
)

// Normalize returns the address without IPv4-in-IPv6 mapping
// (::ffff:a.b.c.d → a.b.c.d) and without a zone (fe80::1%eth0 → fe80::1).
// netip.Prefix.Contains is always false for an address with a zone: without
// dropping the zone such an address would slip past the ban.
func Normalize(a netip.Addr) netip.Addr { return a.Unmap().WithZone("") }

// Allowed reports whether the address may be connected to. An IPv6 zone does
// not affect the decision: fc00::1%x is forbidden just like fc00::1 (and the
// proxy itself does not accept an address with a zone at all).
func (d *Destinations) Allowed(a netip.Addr) bool {
	a = Normalize(a)
	if !a.IsValid() {
		return false
	}
	for _, p := range d.exceptions {
		if p.Contains(a) {
			return true
		}
	}
	for _, p := range forbidden {
		if p.Contains(a) {
			return false
		}
	}
	if v4, ok := embeddedV4(a); ok {
		return d.Allowed(v4)
	}
	return true
}

// embeddedV4 returns the embedded IPv4 address of NAT64, 6to4 and IPv4-compatible addresses.
func embeddedV4(a netip.Addr) (netip.Addr, bool) {
	if !a.Is6() {
		return netip.Addr{}, false
	}
	b := a.As16()
	switch {
	case nat64.Contains(a), v4compat.Contains(a):
		return netip.AddrFrom4([4]byte(b[12:16])), true
	case sixToFour.Contains(a):
		return netip.AddrFrom4([4]byte(b[2:6])), true
	}
	return netip.Addr{}, false
}

// Clients is the list of allowed client networks.
type Clients struct {
	nets []netip.Prefix
}

// NewClients admits clients from the listed networks.
func NewClients(nets []netip.Prefix) *Clients { return &Clients{nets: slices.Clone(nets)} }

// Allowed reports whether a client with this address is admitted.
func (c *Clients) Allowed(a netip.Addr) bool {
	a = Normalize(a)
	for _, p := range c.nets {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
