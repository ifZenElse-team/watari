package awg

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amnezia-vpn/amneziawg-go/v3/conn"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func TestSendErrorsAreLoggedSparingly(t *testing.T) {
	var b lockedBuf
	s := &sendErrors{log: slog.New(slog.NewJSONHandler(&b, nil))}
	t0 := time.Now()
	for i := range 130 { // one failure a second for 130 s
		s.note(errors.New("no route"), t0.Add(time.Duration(i)*time.Second))
	}
	lines := strings.Split(strings.TrimSpace(b.String()), "\n")
	if len(lines) != 3 || s.n.Load() != 130 {
		t.Fatalf("%d records, counted %d:\n%s", len(lines), s.n.Load(), b.String())
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &m); err != nil {
		t.Fatal(err)
	}
	if m["level"] != "WARN" || m["msg"] != "tunnel packets not sent" || m["error"] != "no route" || m["repeated"] != 59.0 {
		t.Fatalf("record: %v", m)
	}
}

func TestSendErrorOfDeviceLog(t *testing.T) {
	e := errors.New("x")
	const data = "%v - Failed to send data packets: %v"
	for _, x := range []struct {
		format string
		args   []any
		want   error
	}{
		{data, []any{"peer", e}, e},
		{"%v - Failed to send handshake initiation: %v", []any{"peer", conn.ErrUDPGSODisabled{RetryErr: e}}, e},
		{"%v - Failed to send handshake initiation: %v", []any{"peer", conn.ErrUDPGSODisabled{}}, nil},
		{data, []any{"peer", &net.OpError{Op: "write", Err: net.ErrClosed}}, nil},
		{"%v - Failed to derive keypair: %v", []any{"peer", e}, nil},
		{"Failed to initialize header cipher", nil, nil},
	} {
		if got := sendError(x.format, x.args); !errors.Is(got, x.want) || (got == nil) != (x.want == nil) {
			t.Errorf("%s %v: %v, want %v", x.format, x.args, got, x.want)
		}
	}
}

// A real device whose every send is refused by the socket (destination port
// 0): the failures are counted, in the log at the default level, and not in
// TxBytes.
func TestDeviceSendErrorsReachTheLog(t *testing.T) {
	priv, _ := fakeKey(1)
	pub, _ := fakeKey(2)
	cfg, err := Parse([]byte("[Interface]\nAddress = 10.0.0.2/32\nPrivateKey = " + priv + "\n[Peer]\nPublicKey = " + pub +
		"\nEndpoint = 192.0.2.1:51820\nAllowedIPs = 0.0.0.0/0\n"))
	if err != nil {
		t.Fatal(err)
	}
	var b lockedBuf
	tun, err := Start(t.Context(), cfg, Options{Logger: slog.New(slog.NewJSONHandler(&b, nil)), Endpoint: netip.MustParseAddrPort("127.0.0.1:0")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tun.Close() }()
	go func() { _, _ = tun.LookupHost(t.Context(), "example.test") }()
	deadline := time.Now().Add(10 * time.Second)
	for tun.Stats().SendErrors == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no failed send counted; stats %+v, log:\n%s", tun.Stats(), b.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if tx := tun.Stats().TxBytes; tx != 0 {
		t.Errorf("tx_bytes %d after failed sends only", tx)
	}
	for !strings.Contains(b.String(), "tunnel packets not sent") {
		if time.Now().After(deadline) {
			t.Fatalf("not in the log:\n%s", b.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}
