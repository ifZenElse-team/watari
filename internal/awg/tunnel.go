package awg

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
	"github.com/amnezia-vpn/amneziawg-go/v3/device"

	"github.com/ifZenElse-team/watari/internal/i18n"
	"github.com/ifZenElse-team/watari/internal/netstack"
)

// DefaultMTU is the MTU of the embedded stack when neither the service nor the
// file sets one. 1280, as in the current vpn-egress: it passes through any
// encapsulation and needs no PMTU discovery.
const DefaultMTU = 1280

// DefaultDNS are the name servers on the far side when neither the service nor
// the file has any.
var DefaultDNS = []netip.Addr{netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("1.0.0.1")}

// Options are tunnel start parameters on top of the AmneziaWG file.
type Options struct {
	DNS    []netip.Addr // empty: from the file, then DefaultDNS
	MTU    int          // 0: from the file, then DefaultMTU
	Logger *slog.Logger
	// Endpoint is the server address (of the first peer) already resolved by
	// the caller: the service (upstream) resolves the server name and watches
	// it for changes. The zero value means the Endpoint from the file: an
	// address as is, a name resolved once by the system resolver
	// (systemResolve; the addresses of other peers, if the file has several,
	// are resolved the same way).
	Endpoint netip.AddrPort
}

// Stats are the tunnel counters read from the device.
type Stats struct {
	LastHandshake time.Time // zero: no handshake yet
	// RxBytes: packets that passed authentication (handshake answers, data,
	// keepalives); others that arrive are not counted.
	RxBytes uint64
	// TxBytes: UDP payload, counted after the socket accepted it — data,
	// keepalives, handshake initiations with their junk packets.
	TxBytes uint64
	// SendErrors: sends the socket refused (not in TxBytes); counted here,
	// the device only logs them.
	SendErrors uint64
	// Endpoint is the server address of the first peer as the device sees it
	// now (the new one after SetEndpoint). Zero: not set. The pool does not
	// need it (it knows what it applied); it is kept to check that an address
	// change reached the device (awg and app tests).
	Endpoint netip.AddrPort
}

// Tunnel is a running AmneziaWG device with its own network stack. All
// connections through it originate in the process, without tun or system
// routes.
type Tunnel struct {
	dev  *device.Device
	tnet *netstack.Net
	peer string // the "public_key=…" UAPI line of the first peer, for SetEndpoint
	send *sendErrors
}

// Start brings the tunnel up. The handshake happens on the first packet (or on
// PersistentKeepalive); Start does not wait for it.
func Start(ctx context.Context, cfg *Config, opt Options) (*Tunnel, error) {
	log := opt.Logger
	if log == nil {
		log = slog.Default()
	}
	dns := opt.DNS
	if len(dns) == 0 {
		dns = cfg.DNS
	}
	if len(dns) == 0 {
		dns = DefaultDNS
	}
	mtu := opt.MTU
	if mtu == 0 {
		mtu = cfg.MTU
	}
	if mtu == 0 {
		mtu = DefaultMTU
	}
	uapi, err := cfg.UAPI(func(i int, hp string) (netip.AddrPort, error) {
		if i == 0 && opt.Endpoint.IsValid() {
			return opt.Endpoint, nil
		}
		return systemResolve(ctx, hp)
	})
	if err != nil {
		return nil, err
	}

	tdev, tnet, err := netstack.CreateNetTUN(cfg.Addresses, dns, mtu)
	if err != nil {
		return nil, i18n.Wrap(err, "awg.err.netstack")
	}
	send := &sendErrors{log: log}
	dlog := &device.Logger{
		Verbosef: func(format string, args ...any) {
			if log.Enabled(ctx, slog.LevelDebug-4) {
				log.Log(ctx, slog.LevelDebug-4, "awg: "+fmt.Sprintf(format, args...))
			}
		},
		Errorf: func(format string, args ...any) {
			log.Debug("awg: " + fmt.Sprintf(format, args...))
			if err := sendError(format, args); err != nil {
				send.note(err, time.Now())
			}
		},
	}
	dev := device.NewDevice(tdev, conn.NewDefaultBind(), dlog)
	if err := dev.IpcSet(uapi); err != nil {
		dev.Close()
		// The UAPI error names the parameter, never the key value.
		return nil, i18n.Wrap(err, "awg.err.device_rejected")
	}
	if err := dev.Up(); err != nil {
		dev.Close()
		return nil, i18n.Wrap(err, "awg.err.device_up")
	}
	return &Tunnel{dev: dev, tnet: tnet, peer: cfg.peerSelector(0), send: send}, nil
}

// checkEndpoint is a placeholder address for checking a key without bringing
// the device up: the device is never up and sends nothing, so there is no
// point in resolving the server name.
var checkEndpoint = netip.MustParseAddrPort("192.0.2.1:51820")

// Check validates a key file on a real device without bringing it up: the
// device is created, the configuration is passed through UAPI (IpcSet), which
// catches errors only the library sees (AmneziaWG parameters, keys), and the
// device is closed. No packets are sent and no UDP port is bound, so the check
// is safe while a tunnel with the previous key is running.
func Check(cfg *Config, opt Options) error {
	mtu := cmp.Or(opt.MTU, cfg.MTU, DefaultMTU)
	uapi, err := cfg.UAPI(func(int, string) (netip.AddrPort, error) { return checkEndpoint, nil })
	if err != nil {
		return err
	}
	tdev, _, err := netstack.CreateNetTUN(cfg.Addresses, DefaultDNS, mtu)
	if err != nil {
		return i18n.Wrap(err, "awg.err.netstack")
	}
	dev := device.NewDevice(tdev, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	defer dev.Close()
	if err := dev.IpcSet(uapi); err != nil {
		return i18n.Wrap(err, "awg.err.device_rejected")
	}
	return nil
}

// SetEndpoint changes the server address of the first peer on the fly: the
// device, keys, session and connections stay (UAPI update_only + endpoint for
// an existing peer). The next packets, the handshake included, go to the new
// address.
func (t *Tunnel) SetEndpoint(addr netip.AddrPort) error {
	if !addr.IsValid() {
		return i18n.Errorf("awg.err.no_server_address")
	}
	if err := t.dev.IpcSet(t.peer + "\nupdate_only=true\nendpoint=" + addr.String() + "\n"); err != nil {
		return i18n.Wrap(err, "awg.err.set_endpoint_rejected")
	}
	return nil
}

func systemResolve(ctx context.Context, hostport string) (netip.AddrPort, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return netip.AddrPort{}, err
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return netip.AddrPort{}, i18n.Errorf("awg.parse.bad_port", "value", strconv.Quote(port))
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return netip.AddrPortFrom(ip.Unmap(), uint16(p)), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, network := range []string{"ip4", "ip6"} {
		ips, err := net.DefaultResolver.LookupNetIP(ctx, network, host)
		if err == nil && len(ips) > 0 {
			return netip.AddrPortFrom(ips[0].Unmap(), uint16(p)), nil
		}
	}
	return netip.AddrPort{}, i18n.Errorf("awg.err.unresolved", "host", host)
}

// DialContext opens a TCP connection through the tunnel to ip:port.
func (t *Tunnel) DialContext(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
	c, err := t.tnet.DialContextTCPAddrPort(ctx, addr)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// LookupHost resolves a name with the DNS servers on the far side of the tunnel.
func (t *Tunnel) LookupHost(ctx context.Context, host string) ([]netip.Addr, error) {
	ss, err := t.tnet.LookupContextHost(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(ss))
	for _, s := range ss {
		if a, err := netip.ParseAddr(s); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out, nil
}

// Stats reads the device counters. The UAPI answer contains keys as well: only
// numbers are taken from it.
func (t *Tunnel) Stats() Stats {
	s, err := t.dev.IpcGet()
	if err != nil {
		return Stats{}
	}
	st := parseStats(s)
	st.SendErrors = t.send.n.Load()
	return st
}

func parseStats(s string) Stats {
	var st Stats
	var sec, nsec int64
	peers := 0
	flush := func() {
		if sec > 0 {
			hs := time.Unix(sec, nsec)
			if hs.After(st.LastHandshake) {
				st.LastHandshake = hs
			}
		}
		sec, nsec = 0, 0
	}
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
		switch k {
		case "public_key":
			flush()
			peers++
		case "endpoint":
			if peers == 1 {
				if ap, err := netip.ParseAddrPort(v); err == nil {
					st.Endpoint = ap
				}
			}
		case "last_handshake_time_sec":
			sec, _ = strconv.ParseInt(v, 10, 64)
		case "last_handshake_time_nsec":
			nsec, _ = strconv.ParseInt(v, 10, 64)
		case "rx_bytes":
			n, _ := strconv.ParseUint(v, 10, 64)
			st.RxBytes += n
		case "tx_bytes":
			n, _ := strconv.ParseUint(v, 10, 64)
			st.TxBytes += n
		}
	}
	flush()
	return st
}

// Close closes the device; every connection through the tunnel is cut.
func (t *Tunnel) Close() error {
	t.dev.Close()
	return nil
}
