package managed

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/internal/awg"
	"github.com/ifZenElse-team/watari/internal/i18n"
)

func genPub(t *testing.T) string {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
}

// RFC 7748 vector (section 6.1): Alice's private key → public key.
func TestKeyRFC7748Vector(t *testing.T) {
	raw, _ := hex.DecodeString("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	var a [32]byte
	copy(a[:], raw)
	k, err := keyFromPrivate(a)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := hex.DecodeString("8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a")
	if k.Public() != base64.StdEncoding.EncodeToString(want) {
		t.Fatalf("public key %s", k.Public())
	}
}

// A key from NewKey: the public key is the one the AmneziaWG device derives
// from the private key in the built config; keys differ on every call.
func TestNewKeyMatchesDevice(t *testing.T) {
	k1, err := NewKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := NewKey(nil)
	if k1.Public() == k2.Public() {
		t.Fatal("two keys are the same")
	}
	data, err := buildConfig(k1, testParams(t, k1.Public(), genPub(t)), "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := awg.Parse(data)
	if err != nil {
		t.Fatalf("the built config does not parse: %v\n", err)
	}
	if c.PublicKey() != k1.Public() {
		t.Fatalf("the device derives %s, the instance publishes %s", c.PublicKey(), k1.Public())
	}
	if _, err := ParsePublicKey(k1.Public()); err != nil {
		t.Fatal(err)
	}
}

// The private key is not printed under any formatting.
func TestKeyNeverFormatted(t *testing.T) {
	k, _ := NewKey(nil)
	priv := k.privateBase64()
	raw, _ := base64.StdEncoding.DecodeString(priv)
	forms := []string{priv, hex.EncodeToString(raw), base64.RawStdEncoding.EncodeToString(raw), base64.RawURLEncoding.EncodeToString(raw),
		strings.Trim(fmt.Sprint([]int{int(raw[0]), int(raw[1]), int(raw[2]), int(raw[3])}), "[]"), fmt.Sprintf("%x", raw[:6])}
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))
	log.Info("key", "key", k, "ptr", &k)
	js, _ := json.Marshal(struct{ K *Key }{k})
	outs := []string{fmt.Sprintf("%v %+v %#v %s %q", k, k, k, k, k), fmt.Sprint(*k), fmt.Sprintf("%v %+v", *k, *k), logBuf.String(), string(js)}
	for _, out := range outs {
		for _, f := range forms {
			if strings.Contains(out, f) {
				t.Fatalf("private key in the output: %s", out)
			}
		}
	}
}

func testParams(t *testing.T, pub, serverPub string) Params {
	t.Helper()
	return Params{PublicKey: pub, Slot: "cluster-a/egress-0", Address: "10.8.1.5/32", Server: Server{
		Name: "vpn-1", Endpoint: "vpn-1.example.net", PublicKey: serverPub, ListenPort: 40001,
		Obfuscation: map[string]string{"Jc": "4", "Jmin": "10", "Jmax": "50", "S1": "15", "H1": "1-100", "I1": "<b 0x01ff>"},
		DNS:         []string{"1.1.1.1"}, AllowedIPs: "0.0.0.0/0, ::/0", PersistentKeepalive: "25-35", Fingerprint: "sha256:abc",
	}}
}

func offerErr(t *testing.T, err error) *OfferError {
	t.Helper()
	var oe *OfferError
	if !errors.As(err, &oe) {
		t.Fatalf("expected an OfferError, got %v", err)
	}
	return oe
}

func TestStoreOfferAndDesired(t *testing.T) {
	s := New(Options{})
	pin := genPub(t)
	data, waiting := s.Desired("vpn-1", pin, "")
	if data != nil || waiting.Key != WaitingReason.Key {
		t.Fatalf("without parameters: %q / %q", data, waiting)
	}
	pub := s.PublicKey("vpn-1")
	st := s.Status("vpn-1", i18n.EN)
	if st.State != StateWaiting || st.WaitingSince == nil || st.PublicKey != pub {
		t.Fatalf("status before parameters: %+v", st)
	}
	p := testParams(t, pub, pin)
	res, err := s.Offer("vpn-1", p, pin, "", "ctl@10.0.0.1", nil)
	if err != nil || res != ResultApplied {
		t.Fatalf("Offer: %s %v", res, err)
	}
	data, waiting = s.Desired("vpn-1", pin, "")
	if !waiting.IsZero() || !bytes.Contains(data, []byte("Endpoint = vpn-1.example.net:40001")) ||
		!bytes.Contains(data, []byte("Address = 10.8.1.5/32")) || !bytes.Contains(data, []byte("PersistentKeepalive = 25-35")) {
		t.Fatalf("config:\n%s", data)
	}
	if res, _ := s.Offer("vpn-1", p, pin, "", "ctl", nil); res != ResultUnchanged {
		t.Fatalf("the same parameters: %s", res)
	}
	data2, _ := s.Desired("vpn-1", pin, "")
	if !bytes.Equal(data, data2) {
		t.Fatal("the same parameters must give the same config (otherwise the tunnel restarts)")
	}
	p.Server.Fingerprint = "sha256:def"
	p.Server.Obfuscation = map[string]string{"Jc": "7"}
	if res, _ := s.Offer("vpn-1", p, pin, "", "ctl", nil); res != ResultApplied {
		t.Fatalf("new fingerprint: %s", res)
	}
	st = s.Status("vpn-1", i18n.EN)
	if st.State != StateReady || st.ServerFingerprint != "sha256:def" || st.ParamsFrom != "ctl" || st.WaitingSince != nil {
		t.Fatalf("status: %+v", st)
	}
	// The applied far-side DNS is in the status: a delivery that differs only
	// in DNS (same key, slot, address and fingerprint) is visible to the
	// controller. Never null while ready, so "no DNS" differs from an
	// instance that does not report the field.
	if !slices.Equal(st.ServerDNS, p.Server.DNS) || st.ServerDNS == nil {
		t.Fatalf("status server_dns: %v, want %v", st.ServerDNS, p.Server.DNS)
	}
	spoofed := p
	spoofed.Server.DNS = []string{"198.51.100.53"}
	if res, _ := s.Offer("vpn-1", spoofed, pin, "", "other", nil); res != ResultApplied {
		t.Fatalf("other DNS: %s", res)
	}
	if st = s.Status("vpn-1", i18n.EN); !slices.Equal(st.ServerDNS, []string{"198.51.100.53"}) {
		t.Fatalf("status server_dns after another delivery: %v", st.ServerDNS)
	}
	spoofed.Server.DNS = nil
	if res, _ := s.Offer("vpn-1", spoofed, pin, "", "other", nil); res != ResultApplied {
		t.Fatalf("no DNS: %s", res)
	}
	if b, _ := json.Marshal(s.Status("vpn-1", i18n.EN)); !bytes.Contains(b, []byte(`"server_dns":[]`)) {
		t.Fatalf("status without DNS must carry an empty list: %s", b)
	}
	// Stale ones (another instance key): key_mismatch, the state is not "rejected".
	stale := testParams(t, genPub(t), pin)
	oe := offerErr(t, second(s.Offer("vpn-1", stale, pin, "", "", nil)))
	if oe.Code != CodeKeyMismatch || oe.Status != http.StatusConflict || s.Status("vpn-1", i18n.EN).LastRejectedError != "" {
		t.Fatalf("stale: %+v", oe)
	}
}

func second(_ string, err error) error { return err }

// Substituted parameters: a foreign server key, lines injected into the
// config, invalid fields — refused; the working parameters do not change.
func TestStoreOfferRejectsSubstitution(t *testing.T) {
	s := New(Options{})
	pin := genPub(t)
	pub := s.PublicKey("vpn-1")
	if pub == "" {
		_ = s.Ensure("vpn-1")
		pub = s.PublicKey("vpn-1")
	}
	good := testParams(t, pub, pin)
	if _, err := s.Offer("vpn-1", good, pin, "", "", nil); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Desired("vpn-1", pin, "")
	cases := map[string]func(p *Params){
		"foreign server key":         func(p *Params) { p.Server.PublicKey = genPub(t) },
		"line injected into Jc":      func(p *Params) { p.Server.Obfuscation = map[string]string{"Jc": "4\n[Peer]\nPublicKey = x"} },
		"unknown parameter":          func(p *Params) { p.Server.Obfuscation = map[string]string{"PostUp": "rm -rf /"} },
		"comment in a value":         func(p *Params) { p.Server.Obfuscation = map[string]string{"I1": "<b 0x01>#x"} },
		"network instead of address": func(p *Params) { p.Address = "10.8.1.0/24" },
		"newline in the address":     func(p *Params) { p.Address = "10.8.1.5/32\nDNS = 6.6.6.6" },
		"DNS not an address":         func(p *Params) { p.Server.DNS = []string{"evil.example"} },
		"allowed_ips with injection": func(p *Params) { p.Server.AllowedIPs = "0.0.0.0/0\nEndpoint = 6.6.6.6:1" },
		"keepalive with injection":   func(p *Params) { p.Server.PersistentKeepalive = "25\nX" },
		"endpoint garbage":           func(p *Params) { p.Server.Endpoint = "a b:1" },
		"port out of range":          func(p *Params) { p.Server.ListenPort = 70000 },
		"no fingerprint":             func(p *Params) { p.Server.Fingerprint = "" },
		"non-canonical server key":   func(p *Params) { p.Server.PublicKey = strings.TrimSuffix(pin, "=") + "x" },
	}
	for name, mut := range cases {
		p := testParams(t, pub, pin)
		p.Server.Fingerprint = "sha256:other"
		mut(&p)
		_, err := s.Offer("vpn-1", p, pin, "", "", nil)
		if err == nil {
			t.Errorf("%s: parameters accepted", name)
			continue
		}
		oe := offerErr(t, err)
		if oe.Status != http.StatusBadRequest && oe.Code != CodeServerKeyMismatch {
			t.Errorf("%s: code %s/%d", name, oe.Code, oe.Status)
		}
	}
	after, _ := s.Desired("vpn-1", pin, "")
	if !bytes.Equal(before, after) {
		t.Fatal("rejected parameters changed the config")
	}
	st := s.Status("vpn-1", i18n.EN)
	if st.State != StateReady || st.LastRejectedError == "" || st.LastRejectedAt == nil {
		t.Fatalf("after refusals: %+v", st)
	}
	// A refusal by the pool parser (inspect) is a refusal too.
	p := testParams(t, pub, pin)
	p.Server.Fingerprint = "sha256:x"
	oe := offerErr(t, second(s.Offer("vpn-1", p, pin, "", "", func([]byte) error { return errors.New("parse") })))
	if oe.Code != CodeBadParams {
		t.Fatalf("inspect: %+v", oe)
	}
	// Without a pinned key, accept nothing.
	fresh := New(Options{})
	_ = fresh.Ensure("vpn-1")
	oe = offerErr(t, second(fresh.Offer("vpn-1", testParams(t, fresh.PublicKey("vpn-1"), pin), "", "", "", nil)))
	if oe.Code != CodeServerKeyMismatch || fresh.Status("vpn-1", i18n.EN).State != StateRejected {
		t.Fatalf("without a pinned key: %+v / %+v", oe, fresh.Status("vpn-1", i18n.EN))
	}
}

// The server address: from the agent parameters (without a port —
// listen_port), otherwise the name from upstreams[].endpoint; nowhere —
// refused.
func TestServerEndpoint(t *testing.T) {
	s := Server{ListenPort: 40001}
	if _, err := serverEndpoint(s, ""); err == nil {
		t.Fatal("no address anywhere must be an error")
	}
	if ep, _ := serverEndpoint(s, "vpn.example:5555"); ep != "vpn.example:5555" {
		t.Fatal(ep)
	}
	if ep, _ := serverEndpoint(s, "vpn.example"); ep != "vpn.example:40001" {
		t.Fatal(ep)
	}
	s.Endpoint = "agent.example:123"
	if ep, _ := serverEndpoint(s, "vpn.example"); ep != "agent.example:123" {
		t.Fatal(ep)
	}
}

// State directory: the key and parameters survive a "container restart" (a
// new store on the same directory); the file is 0600; a corrupt file means a
// new key.
func TestStorePersistRestore(t *testing.T) {
	dir := t.TempDir()
	s1 := New(Options{Dir: dir})
	pin := genPub(t)
	_ = s1.Ensure("vpn-1")
	pub := s1.PublicKey("vpn-1")
	fi, err := os.Stat(filepath.Join(dir, "vpn-1.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", err, fi)
	}
	if _, err := s1.Offer("vpn-1", testParams(t, pub, pin), pin, "", "ctl", nil); err != nil {
		t.Fatal(err)
	}
	want, _ := s1.Desired("vpn-1", pin, "")

	s2 := New(Options{Dir: dir})
	got, waiting := s2.Desired("vpn-1", pin, "")
	if !waiting.IsZero() || !bytes.Equal(got, want) {
		t.Fatalf("after restart: %q", waiting)
	}
	st := s2.Status("vpn-1", i18n.EN)
	if !st.KeyRestored || st.PublicKey != pub || st.State != StateReady || !st.Persisted || st.ParamsFrom != "ctl" {
		t.Fatalf("status after restart: %+v", st)
	}
	// No temporary files are left.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("extra files in the state directory: %v", entries)
	}
	// A corrupt file means a new key (and it is written).
	if err := os.WriteFile(filepath.Join(dir, "vpn-1.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	s3 := New(Options{Dir: dir})
	_ = s3.Ensure("vpn-1")
	if s3.PublicKey("vpn-1") == pub || s3.Status("vpn-1", i18n.EN).State != StateWaiting {
		t.Fatal("a corrupt file must give a new key without parameters")
	}
	// Parameters for another key in the file are not applied.
	s4 := New(Options{Dir: t.TempDir()})
	_ = s4.Ensure("vpn-1")
	other := testParams(t, genPub(t), pin)
	st4 := stateFile{Version: 1, PrivateKey: s4.accs["vpn-1"].key.privateBase64(), Params: &other}
	b, _ := json.Marshal(st4)
	_ = os.WriteFile(filepath.Join(s4.opt.Dir, "vpn-1.json"), b, 0o600)
	s5 := New(Options{Dir: s4.opt.Dir})
	if _, w := s5.Desired("vpn-1", pin, ""); w.IsZero() {
		t.Fatal("parameters of a foreign key from the file applied")
	}
}

func TestStorePersistError(t *testing.T) {
	s := New(Options{Dir: filepath.Join(t.TempDir(), "no-such-dir")})
	_ = s.Ensure("vpn-1")
	st := s.Status("vpn-1", i18n.EN)
	if st.Persisted || st.PersistError == "" || !st.StateDir || st.PublicKey == "" {
		t.Fatalf("directory unavailable: must work in memory with the error in the status: %+v", st)
	}
}

func TestDueAlerts(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	s := New(Options{Now: func() time.Time { return now }})
	_ = s.Ensure("vpn-1")
	if a := s.DueAlerts([]string{"vpn-1"}, 10*time.Minute); len(a) != 0 {
		t.Fatal("too early")
	}
	now = now.Add(11 * time.Minute)
	if a := s.DueAlerts([]string{"vpn-1"}, 10*time.Minute); len(a) != 1 || a[0].Upstream != "vpn-1" {
		t.Fatalf("notification: %+v", a)
	}
	if a := s.DueAlerts([]string{"vpn-1"}, 10*time.Minute); len(a) != 0 {
		t.Fatal("one notification per waiting episode")
	}
	if a := s.DueAlerts([]string{"vpn-1"}, 0); a != nil {
		t.Fatal("alert_after 0 means no notifications")
	}
}
