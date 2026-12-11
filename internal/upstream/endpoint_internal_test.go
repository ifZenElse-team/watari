package upstream

import (
	"net/netip"
	"slices"
	"testing"
)

func addrs(ss ...string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParseAddr(s))
	}
	return out
}

func TestOrderAddrs(t *testing.T) {
	got := orderAddrs(addrs("2001:db8::2", "10.0.0.2", "::ffff:10.0.0.1", "10.0.0.2", "0.0.0.0", "2001:db8::1"))
	want := addrs("10.0.0.1", "10.0.0.2", "2001:db8::1", "2001:db8::2")
	if !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

func TestChooseAddr(t *testing.T) {
	a := addrs("10.0.0.1", "10.0.0.2", "10.0.0.3")
	cases := []struct {
		cur    string
		rotate bool
		want   string
	}{
		{"10.0.0.2", false, "10.0.0.2"}, // the current one is there: it stays
		{"10.0.0.9", false, "10.0.0.1"}, // it disappeared: the first one
		{"10.0.0.2", true, "10.0.0.3"},  // rotation: the next one
		{"10.0.0.3", true, "10.0.0.1"},  // wraps around
		{"10.0.0.9", true, "10.0.0.1"},
	}
	for _, c := range cases {
		var cur netip.Addr
		if c.cur != "" {
			cur = netip.MustParseAddr(c.cur)
		}
		if got := chooseAddr(a, cur, c.rotate); got.String() != c.want {
			t.Errorf("cur=%s rotate=%v: %s, want %s", c.cur, c.rotate, got, c.want)
		}
	}
	if got := chooseAddr(addrs("10.0.0.1"), netip.Addr{}, true); got.String() != "10.0.0.1" {
		t.Errorf("single address: %s", got)
	}
}

func TestEffectiveEndpoint(t *testing.T) {
	cases := []struct {
		override, key string
		want          endpointSpec
		bad           bool
	}{
		{"", "198.51.100.1:51820", endpointSpec{"198.51.100.1", 51820, EndpointFromKey}, false},
		{"", "amnezia-02.example:33355", endpointSpec{"amnezia-02.example", 33355, EndpointFromKey}, false},
		{"srv.example:7000", "198.51.100.1:51820", endpointSpec{"srv.example", 7000, EndpointFromConfig}, false},
		{"srv.example", "198.51.100.1:51820", endpointSpec{"srv.example", 51820, EndpointFromConfig}, false},
		{"[2001:db8::1]:9", "198.51.100.1:51820", endpointSpec{"2001:db8::1", 9, EndpointFromConfig}, false},
		{"2001:db8::1", "198.51.100.1:51820", endpointSpec{"2001:db8::1", 51820, EndpointFromConfig}, false},
		{"srv.example", "", endpointSpec{}, true},
		{"", "", endpointSpec{}, true},
		{"bad_name:1", "198.51.100.1:51820", endpointSpec{}, true},
	}
	for _, c := range cases {
		got, err := effectiveEndpoint(c.override, c.key)
		if (err != nil) != c.bad || !c.bad && got != c.want {
			t.Errorf("(%q, %q) = %+v, %v", c.override, c.key, got, err)
		}
	}
}
