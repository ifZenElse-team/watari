package netstack_test

// Two real AmneziaWG devices with netstack in one process, UDP over
// loopback: handshake, data through the tunnel, a peer address change on a
// live device and close under load. Keys are random and created right here.

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"
	"github.com/amnezia-vpn/amneziawg-go/v3/tun"

	"github.com/ifZenElse-team/watari/internal/netstack"
)

// createNetTUN is the implementation under test (to compare with the
// original, it is temporarily replaced by the library package; see UPSTREAM.md).
var createNetTUN = netstack.CreateNetTUN

type node struct {
	dev  *device.Device
	tnet *netstack.Net
	addr netip.Addr // address inside the tunnel
	pub  string     // public key, hex
	port uint16     // UDP port of the device on loopback
}

func newKey(t testing.TB) (priv, pub string) {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(k.Bytes()), hex.EncodeToString(k.PublicKey().Bytes())
}

func quietLogger() *device.Logger {
	if os.Getenv("WATARI_TEST_LOG") != "" {
		return device.NewLogger(device.LogLevelVerbose, "awg: ")
	}
	return device.NewLogger(device.LogLevelSilent, "")
}

// newNode brings up a device without a peer; connect adds the peer.
func newNode(t testing.TB, addr string) (*node, string) {
	t.Helper()
	priv, pub := newKey(t)
	n := &node{addr: netip.MustParseAddr(addr), pub: pub}
	tdev, tnet, err := createNetTUN([]netip.Addr{n.addr}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	n.tnet = tnet
	n.dev = device.NewDevice(tdev, conn.NewDefaultBind(), quietLogger())
	// AmneziaWG parameters (junk packets before the handshake) are the same on both.
	if err := n.dev.IpcSet("private_key=" + priv + "\nlisten_port=0\njc=3\njmin=10\njmax=50\n"); err != nil {
		t.Fatal(err)
	}
	if err := n.dev.Up(); err != nil {
		t.Fatal(err)
	}
	n.port = uint16(ipcInt(t, n.dev, "listen_port")) //nolint:gosec // a port
	return n, priv
}

// connect makes b a peer of a with address ep. No PersistentKeepalive:
// otherwise a would start a handshake while b does not know a yet, and the
// next attempt would come only 5 s later (REKEY_TIMEOUT); the first data
// packet starts the handshake.
func connect(t testing.TB, a, b *node, ep string) {
	t.Helper()
	cfg := fmt.Sprintf("public_key=%s\nendpoint=%s\nallowed_ip=%s/32\n", b.pub, ep, b.addr)
	if err := a.dev.IpcSet(cfg); err != nil {
		t.Fatal(err)
	}
}

func ipcGet(t testing.TB, d *device.Device) string {
	t.Helper()
	s, err := d.IpcGet()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func ipcValue(t testing.TB, d *device.Device, key string) string {
	for _, l := range strings.Split(ipcGet(t, d), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func ipcInt(t testing.TB, d *device.Device, key string) int64 {
	n, _ := strconv.ParseInt(ipcValue(t, d, key), 10, 64)
	return n
}

func newPair(t testing.TB) (a, b *node) {
	t.Helper()
	a, _ = newNode(t, "10.9.0.1")
	b, _ = newNode(t, "10.9.0.2")
	connect(t, a, b, "127.0.0.1:"+strconv.Itoa(int(b.port)))
	connect(t, b, a, "127.0.0.1:"+strconv.Itoa(int(a.port)))
	// Handshake in advance and from one side: simultaneous first attempts
	// from both sides sometimes cross under load, and the retry is 5 s later.
	u, err := a.tnet.DialUDPAddrPort(netip.AddrPort{}, netip.AddrPortFrom(b.addr, 9))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u.Close() }()
	start := time.Now()
	// The bound is the protocol's, not a guess: a lost handshake packet is
	// retried every 5 s (REKEY_TIMEOUT) until REKEY_ATTEMPT_TIME (90 s), and
	// on a host loaded by a fully parallel go test ./... loopback UDP does
	// lose packets (#111: three initiations in a row were lost, and the old
	// 15 s budget allowed only three).
	waitTrue(t, "handshake", device.RekeyAttemptTime, func() bool {
		_, _ = u.Write([]byte("hi"))
		return ipcInt(t, a.dev, "last_handshake_time_sec") != 0 && ipcInt(t, b.dev, "last_handshake_time_sec") != 0
	})
	if d := time.Since(start); d > time.Second {
		t.Logf("handshake took %s", d)
	}
	return a, b
}

func waitTrue(t testing.TB, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", what)
}

// echoOn is a TCP echo server inside the node's tunnel.
func echoOn(t testing.TB, n *node, port uint16) net.Listener {
	t.Helper()
	l, err := n.tnet.ListenTCPAddrPort(netip.AddrPortFrom(n.addr, port))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
		}
	}()
	return l
}

func roundTrip(t testing.TB, c net.Conn, size int) {
	t.Helper()
	data := make([]byte, size)
	_, _ = rand.Read(data)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	errc := make(chan error, 1)
	go func() { _, err := c.Write(data); errc <- err }()
	got := make([]byte, size)
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("reading the echo: %v", err)
	}
	if err := <-errc; err != nil {
		t.Fatalf("write: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("echo does not match")
	}
}

// udpRelay forwards UDP between a client and a server: "a new server address".
type udpRelay struct {
	front, back *net.UDPConn
	client      atomic.Pointer[net.UDPAddr]
	fwd, rev    atomic.Int64
}

func newRelay(t testing.TB, server netip.AddrPort) *udpRelay {
	t.Helper()
	front, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	back, err := net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(server))
	if err != nil {
		t.Fatal(err)
	}
	r := &udpRelay{front: front, back: back}
	t.Cleanup(func() { _ = front.Close(); _ = back.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := front.ReadFromUDP(buf)
			if err != nil {
				return
			}
			r.client.Store(from)
			r.fwd.Add(1)
			_, _ = back.Write(buf[:n])
		}
	}()
	go func() {
		buf := make([]byte, 65535)
		for {
			n, err := back.Read(buf)
			if err != nil {
				return
			}
			if c := r.client.Load(); c != nil {
				r.rev.Add(1)
				_, _ = front.WriteToUDP(buf[:n], c)
			}
		}
	}()
	return r
}

func (r *udpRelay) addr() string { return r.front.LocalAddr().String() }

// Handshake, data through the tunnel and a real peer address change: a
// switches to the server through a UDP relay (another address:port), the
// same TCP connection keeps working, traffic goes through the new address,
// and b sees the new address of a.
func TestPairHandshakeDataEndpointChange(t *testing.T) {
	a, b := newPair(t)
	defer a.dev.Close()
	defer b.dev.Close()
	l := echoOn(t, b, 7000)
	defer func() { _ = l.Close() }()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := a.tnet.DialContextTCPAddrPort(ctx, netip.AddrPortFrom(b.addr, 7000))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if ipcInt(t, a.dev, "last_handshake_time_sec") == 0 || ipcInt(t, b.dev, "last_handshake_time_sec") == 0 {
		t.Fatal("connection established but there is no handshake")
	}
	roundTrip(t, c, 256*1024)

	relay := newRelay(t, netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), b.port))
	if err := a.dev.IpcSet("public_key=" + b.pub + "\nupdate_only=true\nendpoint=" + relay.addr() + "\n"); err != nil {
		t.Fatal(err)
	}
	if got := ipcValue(t, a.dev, "endpoint"); got != relay.addr() {
		t.Fatalf("peer address on a: %s, want %s", got, relay.addr())
	}
	roundTrip(t, c, 256*1024) // the same connection, now through the new address
	if relay.fwd.Load() == 0 || relay.rev.Load() == 0 {
		t.Fatalf("traffic does not go through the new address: forward %d, back %d", relay.fwd.Load(), relay.rev.Load())
	}
	// b learns the new address of a from packets (WireGuard roaming): it is the relay's address.
	backAddr := relay.back.LocalAddr().String()
	waitTrue(t, "b sees the new address of a", 3*time.Second, func() bool { return ipcValue(t, b.dev, "endpoint") == backAddr })
}

// Close under load, many times (run with -race): TCP streams in both
// directions and a UDP stream without a receiver, Close in the middle of the
// transfer. With the library package this crashes the process with "panic:
// send on closed channel" from a gVisor goroutine; with the fixed copy it
// passes.
func TestPairCloseUnderLoad(t *testing.T) {
	rounds := 10
	if testing.Short() {
		rounds = 3
	}
	if v, err := strconv.Atoi(os.Getenv("WATARI_NETSTACK_ROUNDS")); err == nil && v > 0 {
		rounds = v
	}
	for i := range rounds {
		closeUnderLoad(t, i)
	}
}

func closeUnderLoad(t *testing.T, round int) {
	a, b := newPair(t)
	la := echoOn(t, a, 7001)
	lb := echoOn(t, b, 7000)
	defer func() { _ = la.Close(); _ = lb.Close() }()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// No time budget of its own: only the deadline of go test -timeout
	// (a little before it, to fail with a message instead of a panic).
	bound, unbound := ctx, func() {}
	if d, ok := t.Deadline(); ok {
		bound, unbound = context.WithDeadline(ctx, d.Add(-5*time.Second))
	}
	defer unbound()
	const streams = 8
	var wg sync.WaitGroup
	// The test waits on events, not on time (#111): every connection is
	// established (dialed) and data has flowed (flowing) before the devices
	// are closed. Closing while a dial is still in flight aborts it
	// ("operation aborted"): under a fully parallel go test ./... a pump
	// goroutine could still be dialing when the others had already moved
	// enough data, and that was reported as a failure.
	var dialed sync.WaitGroup
	dialed.Add(streams)
	var moved atomic.Int64
	flowing := make(chan struct{})
	var flowOnce sync.Once
	pump := func(from *node, to netip.AddrPort) {
		defer wg.Done()
		c, err := from.tnet.DialContextTCPAddrPort(bound, to)
		dialed.Done()
		if err != nil {
			t.Errorf("round %d: connection %v through the tunnel: %v", round, to, err)
			return
		}
		defer func() { _ = c.Close() }()
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := c.Read(buf)
				if moved.Add(int64(n)) > 64*1024 {
					flowOnce.Do(func() { close(flowing) })
				}
				if err != nil {
					return
				}
			}
		}()
		buf := make([]byte, 16*1024)
		for ctx.Err() == nil {
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	}
	for range streams / 2 {
		wg.Add(2)
		go pump(a, netip.AddrPortFrom(b.addr, 7000))
		go pump(b, netip.AddrPortFrom(a.addr, 7001))
	}
	wg.Add(1)
	go func() { // UDP "into the void": the stack of a sends packets while it is alive
		defer wg.Done()
		u, err := a.tnet.DialUDPAddrPort(netip.AddrPort{}, netip.AddrPortFrom(b.addr, 9))
		if err != nil {
			return
		}
		defer func() { _ = u.Close() }()
		p := make([]byte, 1000)
		for ctx.Err() == nil {
			if _, err := u.Write(p); err != nil && ctx.Err() == nil {
				time.Sleep(time.Millisecond)
			}
		}
	}()
	dialed.Wait()
	if t.Failed() {
		cancel()
		wg.Wait()
		t.FailNow()
	}
	select {
	case <-flowing:
	case <-bound.Done():
		t.Fatalf("round %d: no data through the tunnel", round)
	}

	// Close in the middle of the transfer: both devices at once.
	var cw sync.WaitGroup
	cw.Go(a.dev.Close)
	cw.Go(b.dev.Close)
	cw.Wait()
	cancel()
	wg.Wait()
}

var _ tun.Device // the netstack device implements tun.Device
