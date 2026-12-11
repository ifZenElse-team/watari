package netpolicy

import (
	"net/netip"
	"testing"
)

func TestDestinations(t *testing.T) {
	d := NewDestinations([]netip.Prefix{netip.MustParsePrefix("10.8.1.1/32")})
	cases := map[string]bool{
		"1.1.1.1":          true,
		"8.8.4.4":          true,
		"2606:4700::1111":  true,
		"10.8.1.1":         true, // exception
		"10.8.1.2":         false,
		"192.168.1.1":      false,
		"172.20.0.1":       false,
		"127.0.0.1":        false,
		"169.254.169.254":  false, // cloud metadata
		"100.64.0.1":       false,
		"0.0.0.0":          false,
		"::1":              false,
		"::":               false,
		"fe80::1":          false,
		"fd00::1":          false,
		"::ffff:127.0.0.1": false, // mapped IPv4 does not bypass the ban
		"::ffff:8.8.8.8":   true,
		"224.0.0.1":        false,
	}
	for s, want := range cases {
		if got := d.Allowed(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: %v, want %v", s, got, want)
		}
	}
	if d.Allowed(netip.Addr{}) {
		t.Error("an empty address must be forbidden")
	}
}

func TestClients(t *testing.T) {
	c := NewClients([]netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")})
	for s, want := range map[string]bool{
		"10.42.1.5": true, "127.0.0.1": true, "::ffff:10.1.1.1": true,
		"192.168.0.1": false, "8.8.8.8": false, "127.0.0.2": false,
	} {
		if got := c.Allowed(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: %v, want %v", s, got, want)
		}
	}
}

// An IPv6 zone does not bypass the ban: netip.Prefix.Contains is always false
// for an address with a zone, so the address is normalized before the check.
func TestDestinationsZone(t *testing.T) {
	d := NewDestinations(nil)
	for _, s := range []string{"::1%eth0", "fc00::1%x", "fe80::1%1", "fd00:ec2::254%z", "ff02::1%lo", "::ffff:10.0.0.1%eth0"} {
		if d.Allowed(netip.MustParseAddr(s)) {
			t.Errorf("%s: allowed, although it is forbidden without the zone", s)
		}
	}
	// A public address with a zone is decided by the address itself (the proxy
	// rejects such a host earlier anyway, as a bad request).
	if !d.Allowed(netip.MustParseAddr("2606:4700::1111%x")) {
		t.Error("a public address with a zone must be decided by the address")
	}
	// An exception also applies to an address with a zone.
	ex := NewDestinations([]netip.Prefix{netip.MustParsePrefix("fd00::/64")})
	if !ex.Allowed(netip.MustParseAddr("fd00::5%x")) {
		t.Error("the exception did not apply to an address with a zone")
	}
}

// NAT64, 6to4 and IPv4-compatible addresses are decided by the embedded IPv4.
func TestDestinationsEmbeddedV4(t *testing.T) {
	d := NewDestinations([]netip.Prefix{netip.MustParsePrefix("10.8.1.1/32")})
	cases := map[string]bool{
		"64:ff9b::a9fe:a9fe":  false, // 169.254.169.254: cloud metadata
		"64:ff9b::a00:1":      false, // 10.0.0.1
		"64:ff9b::7f00:1":     false, // 127.0.0.1
		"64:ff9b::808:808":    true,  // 8.8.8.8
		"64:ff9b::a08:101":    true,  // 10.8.1.1: the exception applies when embedded too
		"2002:a00:1::1":       false, // 6to4 10.0.0.1
		"2002:c0a8:101::":     false, // 6to4 192.168.1.1
		"2002:808:808::1":     true,  // 6to4 8.8.8.8
		"::a00:1":             false, // IPv4-compatible 10.0.0.1
		"::808:808":           true,
		"64:ff9b::a00:1%eth0": false, // zone + NAT64
		"64:ff9b:1::a00:1":    false, // local-use NAT64: forbidden entirely
		"2001:db8:64::a00:1":  true,  // not NAT64: the last bytes mean nothing
	}
	for s, want := range cases {
		if got := d.Allowed(netip.MustParseAddr(s)); got != want {
			t.Errorf("%s: %v, want %v", s, got, want)
		}
	}
}

func TestClientsZone(t *testing.T) {
	c := NewClients([]netip.Prefix{netip.MustParsePrefix("fd00::/8")})
	if !c.Allowed(netip.MustParseAddr("fd00::1%eth0")) {
		t.Error("a client with a zone from an allowed network was not admitted")
	}
}
