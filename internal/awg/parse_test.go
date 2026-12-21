package awg

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/i18n"
)

// Made-up keys: 32 bytes of the same value.
func fakeKey(b byte) (b64, hx string) {
	k := bytes.Repeat([]byte{b}, 32)
	return base64.StdEncoding.EncodeToString(k), hex.EncodeToString(k)
}

func sample() (string, map[string]string) {
	priv, privHex := fakeKey(1)
	pub, pubHex := fakeKey(2)
	psk, pskHex := fakeKey(3)
	hpk, hpkHex := fakeKey(4)
	src := fmt.Sprintf(`# AmneziaVPN export
[Interface]
Address = 10.8.1.15/32
DNS = 1.1.1.1, 1.0.0.1, corp.example
PrivateKey = %s
Jc = 4
Jmin = 10
Jmax = 50
S1 = 0
H1 = 100-120
I1 = <b 0x0102>
I2 =
HeaderProtectionKey = %s
RekeyAfterTime = 100-120
KeepaliveTimeout = 5-15
MaxHandshakeAttempts = 3
RandomTrailers = on
DisableCookies = off
MTU = 1376
Table = off
PostUp = iptables -A FORWARD

[Peer]
PublicKey = %s
PresharedKey = %s
AllowedIPs = 0.0.0.0/0, ::/0
Endpoint = vpn.example.net:33355
PersistentKeepalive = 25-35
`, priv, hpk, pub, psk)
	return src, map[string]string{"priv": privHex, "pub": pubHex, "psk": pskHex, "hpk": hpkHex, "privB64": priv}
}

func TestParseUAPI(t *testing.T) {
	src, k := sample()
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Addresses) != 1 || c.Addresses[0] != netip.MustParseAddr("10.8.1.15") {
		t.Errorf("addresses: %v", c.Addresses)
	}
	if len(c.DNS) != 2 {
		t.Errorf("DNS (the search domain must be dropped): %v", c.DNS)
	}
	if c.MTU != 1376 {
		t.Errorf("MTU = %d", c.MTU)
	}
	resolved := ""
	u, err := c.UAPI(func(_ int, hp string) (netip.AddrPort, error) {
		resolved = hp
		return netip.MustParseAddrPort("192.0.2.7:33355"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != "vpn.example.net:33355" {
		t.Errorf("resolved %q", resolved)
	}
	want := strings.Join([]string{
		"private_key=" + k["priv"],
		"jc=4", "jmin=10", "jmax=50", "s1=0", "h1=100-120", "i1=<b 0x0102>",
		"header_protection_key=" + k["hpk"],
		"rekey_after_time=100-120", "keepalive_timeout=5-15", "max_handshake_attempts=3",
		"random_trailers=true", "disable_cookies=false",
		"public_key=" + k["pub"],
		"endpoint=192.0.2.7:33355",
		"preshared_key=" + k["psk"],
		"allowed_ip=0.0.0.0/0", "allowed_ip=::/0",
		"persistent_keepalive_interval=25-35",
	}, "\n") + "\n"
	if u != want {
		t.Errorf("UAPI:\n%s\nwant:\n%s", u, want)
	}
}

func TestConfigStringHidesKeys(t *testing.T) {
	src, k := sample()
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{c.String(), fmt.Sprintf("%v", c), fmt.Sprintf("%+v", c), fmt.Sprintf("%#v", c)} {
		for name, v := range k {
			if strings.Contains(s, v) {
				t.Errorf("key %s leaked into the output: %s", name, s)
			}
		}
	}
}

func TestParseErrorsHideKeys(t *testing.T) {
	_, k := sample()
	bad := "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + k["privB64"][:20] + "!!\n[Peer]\n"
	_, err := Parse([]byte(bad))
	if err == nil {
		t.Fatal("an error is required")
	}
	if strings.Contains(err.Error(), k["privB64"][:20]) {
		t.Errorf("key value in the error: %v", err)
	}
	short := "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + base64.StdEncoding.EncodeToString([]byte("short")) + "\n"
	if _, err := Parse([]byte(short)); err == nil || !strings.Contains(err.Error(), "32") {
		t.Errorf("short key: %v", err)
	}
}

func TestParseRejects(t *testing.T) {
	priv, _ := fakeKey(1)
	pub, _ := fakeKey(2)
	cases := map[string]string{
		"no key":             "[Interface]\nAddress = 10.0.0.2/32\n[Peer]\nPublicKey = " + pub + "\nEndpoint = 1.2.3.4:1\n",
		"no address":         "[Interface]\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub + "\nEndpoint = 1.2.3.4:1\n",
		"no peer":            "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n",
		"no PublicKey":       "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nEndpoint = 1.2.3.4:1\n",
		"no Endpoint":        "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub + "\n",
		"bad Endpoint":       "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub + "\nEndpoint = 1.2.3.4\n",
		"unknown section":    "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n[Wat]\n",
		"outside a section":  "Address = 10.0.0.2/32\n",
		"no = sign":          "[Interface]\nAddress\n",
		"bad MTU":            "[Interface]\nMTU = 10\n",
		"bad bool":           "[Interface]\nRandomTrailers = maybe\n",
		"unknown peer param": "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub + "\nFoo = 1\n",
		// #121: an unknown [Interface] key is refused as in [Peer], a peer
		// key there as well (it would start a peer in the UAPI stream).
		"unknown interface param": "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\nFoo = 1\n[Peer]\nPublicKey = " + pub + "\nEndpoint = 192.0.2.1:51820\n",
		"peer key in interface":   "[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\nPublicKey = " + pub + "\n[Peer]\nPublicKey = " + pub + "\nEndpoint = 192.0.2.1:51820\n",
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(src)); err == nil {
				t.Fatal("an error is required")
			}
		})
	}
}

// Parse errors are configuration errors shown by -check-config in the command
// language: they are localizable and render in Russian from the catalog.
func TestParseErrorsLocalizable(t *testing.T) {
	_, err := Parse([]byte("[Interface]\nMTU = 10\n"))
	var le *i18n.Error
	if !errors.As(err, &le) {
		t.Fatalf("error is not localizable: %T %v", err, err)
	}
	if got, want := err.Error(), `line 2 (MTU): MTU "10" is outside 576…9000`; got != want {
		t.Errorf("en: %q, want %q", got, want)
	}
	want := i18n.T(i18n.RU, "awg.parse.line", "line", 2, "key", "MTU") + ": " + i18n.T(i18n.RU, "awg.parse.bad_mtu", "value", `"10"`)
	if got := i18n.Text(i18n.RU, err); got != want || got == err.Error() {
		t.Errorf("ru: %q, want %q", got, want)
	}
}

func TestUAPIResolveError(t *testing.T) {
	src, _ := sample()
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.UAPI(func(int, string) (netip.AddrPort, error) { return netip.AddrPort{}, errors.New("no name") })
	if err == nil || !strings.Contains(err.Error(), "vpn.example.net") {
		t.Errorf("error = %v", err)
	}
}

func TestSnake(t *testing.T) {
	for in, want := range map[string]string{
		"RekeyAfterTime": "rekey_after_time", "Jmin": "jmin", "S1": "s1", "H4": "h4",
		"ContentPaddingAddition": "content_padding_addition", "Jc": "jc",
	} {
		if got := snake(in); got != want {
			t.Errorf("snake(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseStats(t *testing.T) {
	src := "private_key=00\nlisten_port=1\npublic_key=aa\nlast_handshake_time_sec=1700000000\nlast_handshake_time_nsec=5\nrx_bytes=10\ntx_bytes=20\n" +
		"public_key=bb\nlast_handshake_time_sec=1700000100\nlast_handshake_time_nsec=0\nrx_bytes=1\ntx_bytes=2\n" +
		"public_key=cc\nlast_handshake_time_sec=0\nlast_handshake_time_nsec=0\n"
	s := parseStats(src)
	if s.RxBytes != 11 || s.TxBytes != 22 {
		t.Errorf("bytes: %+v", s)
	}
	if !s.LastHandshake.Equal(time.Unix(1700000100, 0)) {
		t.Errorf("handshake: %v", s.LastHandshake)
	}
	if !parseStats("public_key=aa\nlast_handshake_time_sec=0\n").LastHandshake.IsZero() {
		t.Error("without a handshake the time must be zero")
	}
}

func TestSystemResolveLiteral(t *testing.T) {
	ap, err := systemResolve(t.Context(), "192.0.2.1:51820")
	if err != nil || ap != netip.MustParseAddrPort("192.0.2.1:51820") {
		t.Errorf("%v %v", ap, err)
	}
	if _, err := systemResolve(t.Context(), "192.0.2.1:x"); err == nil {
		t.Error("bad port")
	}
}

// The device comes up without privileges and without a network: server
// 192.0.2.1 is unreachable, but configuration and start must succeed.
func TestStartWithoutPrivileges(t *testing.T) {
	priv, _ := fakeKey(5)
	pub, _ := fakeKey(6)
	src := "[Interface]\nAddress = 10.9.0.2/32\nPrivateKey = " + priv + "\nJc = 3\nJmin = 10\nJmax = 50\n[Peer]\nPublicKey = " + pub +
		"\nAllowedIPs = 0.0.0.0/0\nEndpoint = 192.0.2.1:33355\n"
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tun, err := Start(t.Context(), c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tun.Close() }()
	if !tun.Stats().LastHandshake.IsZero() {
		t.Error("a handshake with an unreachable server is impossible")
	}
	ctx, cancel := contextWithTimeout(t, 300*time.Millisecond)
	defer cancel()
	if _, err := tun.DialContext(ctx, netip.MustParseAddrPort("192.0.2.10:443")); err == nil {
		t.Error("a connection through a dead tunnel must not be established")
	}
}

func contextWithTimeout(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(t.Context(), d)
}

// A server name in Endpoint is parsed and stays a name: the caller resolves it
// (the library accepts only address:port).
func TestParseEndpointName(t *testing.T) {
	priv, _ := fakeKey(7)
	pub, _ := fakeKey(8)
	for ep, ok := range map[string]bool{
		"amnezia-02.example:33355": true,
		"192.0.2.1:33355":          true,
		"[2001:db8::1]:33355":      true,
		"amnezia-02.example":       false, // no port
		"2001:db8::1":              false,
	} {
		src := "[Interface]\nAddress = 10.9.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub +
			"\nAllowedIPs = 0.0.0.0/0\nEndpoint = " + ep + "\n"
		c, err := Parse([]byte(src))
		if (err == nil) != ok {
			t.Errorf("%s: error %v, want success=%v", ep, err, ok)
			continue
		}
		if ok && c.Peers[0].Endpoint != ep {
			t.Errorf("%s: Endpoint = %q", ep, c.Peers[0].Endpoint)
		}
	}
}

// The address passed in Options.Endpoint is used for the first peer instead of
// the name from the file (server.invalid does not resolve: the start would fail
// if the resolver were called); SetEndpoint changes the peer address on a live
// device without recreating it: the same Tunnel, keys and counters stay.
func TestStartWithEndpointAndSetEndpoint(t *testing.T) {
	priv, _ := fakeKey(9)
	pub, _ := fakeKey(10)
	src := "[Interface]\nAddress = 10.9.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub +
		"\nAllowedIPs = 0.0.0.0/0\nEndpoint = server.invalid:33355\nPersistentKeepalive = 1\n"
	c, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tun, err := Start(t.Context(), c, Options{Endpoint: netip.MustParseAddrPort("192.0.2.1:33355")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tun.Close() }()
	if got := tun.Stats().Endpoint; got != netip.MustParseAddrPort("192.0.2.1:33355") {
		t.Fatalf("peer address after start: %v", got)
	}
	// Wait until the device sends something (keepalive / handshake).
	deadline := time.Now().Add(3 * time.Second)
	for tun.Stats().TxBytes == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	txBefore := tun.Stats().TxBytes
	for _, next := range []string{"192.0.2.2:33356", "[2001:db8::5]:33355", "192.0.2.1:33355"} {
		if err := tun.SetEndpoint(netip.MustParseAddrPort(next)); err != nil {
			t.Fatalf("SetEndpoint(%s): %v", next, err)
		}
		if got := tun.Stats().Endpoint; got != netip.MustParseAddrPort(next) {
			t.Fatalf("peer address after SetEndpoint(%s): %v", next, got)
		}
	}
	if tun.Stats().TxBytes < txBefore {
		t.Error("counters were reset: was the device recreated?")
	}
	if err := tun.SetEndpoint(netip.AddrPort{}); err == nil {
		t.Error("an empty address must be rejected")
	}
}

func TestParseStatsEndpoint(t *testing.T) {
	s := parseStats("private_key=00\npublic_key=aa\nendpoint=192.0.2.7:51820\npublic_key=bb\nendpoint=192.0.2.8:1\n")
	if s.Endpoint != netip.MustParseAddrPort("192.0.2.7:51820") {
		t.Errorf("first peer address: %v", s.Endpoint)
	}
}

// Check catches what parsing lets through but the device rejects (AmneziaWG
// parameters), without bringing the device up and without binding the port.
func TestCheckWithoutUp(t *testing.T) {
	priv, _ := fakeKey(5)
	pub, _ := fakeKey(6)
	for extra, ok := range map[string]bool{
		"":                               true,
		"Jc = 3\nJmin = 10\nJmax = 50\n": true,
		"H1 = 5\nH2 = 5\n":               false, // headers overlap
		"S1 = 100000\n":                  false, // out of range
	} {
		src := "[Interface]\nAddress = 10.9.0.2/32\nPrivateKey = " + priv + "\nListenPort = 51999\n" + extra +
			"[Peer]\nPublicKey = " + pub + "\nAllowedIPs = 0.0.0.0/0\nEndpoint = unresolvable.invalid:33355\n"
		c, err := Parse([]byte(src))
		if err != nil {
			t.Fatalf("%q: parse: %v", extra, err)
		}
		if err := Check(c, Options{}); (err == nil) != ok {
			t.Errorf("%q: Check = %v, want success=%v", extra, err, ok)
		}
	}
	// The port from the file is not taken by the check: it can be bound.
	l, err := net.ListenPacket("udp", "0.0.0.0:51999")
	if err != nil {
		t.Fatalf("the check bound the port: %v", err)
	}
	_ = l.Close()
}
