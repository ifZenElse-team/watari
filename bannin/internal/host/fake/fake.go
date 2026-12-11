// Package fake is a fake Amnezia container for tests: it behaves like
// `docker` + an amnezia-awg2 container (awg0.conf and clientsTable files, the
// live interface, `awg show dump`, `awg set`). It plugs in at the command
// executor level, so tests also check how command arguments are built.
//
// It can simulate people and the Amnezia app: add/remove a client the way the
// app does (append a section and run syncconf), recreate the container,
// reboot the server, interfere between a file read and write, and fail any
// command.
package fake

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/ifZenElse-team/watari/bannin/internal/amnezia"
	"github.com/ifZenElse-team/watari/bannin/internal/host"
)

// Paths and names of the fake server (as on Amnezia servers).
const (
	Name      = "amnezia-awg2"
	Iface     = "awg0"
	Dir       = "/opt/amnezia/awg"
	ConfPath  = Dir + "/awg0.conf"
	TablePath = Dir + "/clientsTable"
	Docker    = "docker"
)

// Peer is a peer of the live interface.
type Peer struct {
	PSK        string
	AllowedIPs []string
	Handshake  int64
	Rx, Tx     uint64
}

// Container is the fake container.
type Container struct {
	mu        sync.Mutex
	Running   bool
	IfaceUp   bool
	Files     map[string][]byte
	Live      map[string]*Peer
	LiveOrder []string
	Priv      string // server private key
	Calls     [][]string
	Unknown   [][]string // commands the fake container does not know (tests must check there are none)
	// BeforeWrite is called between the agent's read and the checksum check in
	// WriteScript — the point where a person or the Amnezia app may change the file.
	BeforeWrite func(c *Container, path string)
	// CutStdin, when set, replaces what WriteScript receives on stdin (a
	// stream cut on the way into the container).
	CutStdin func(path string, data []byte) []byte
	// Fail makes a command fail: return an error instead of running it.
	Fail func(argv []string) error
	// AfterRun is called after a successful command (e.g. to "crash" the process between steps).
	AfterRun func(argv []string)
	// FailAfter runs the command but returns an error to the caller (a lost
	// Docker connection or a timeout after the change has already happened).
	FailAfter func(argv []string) error
}

// GenKey returns an X25519 key pair (private, public) in base64.
func GenKey() (priv, pub string) {
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(k.Bytes()), base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
}

// GenPSK returns a random preshared key.
func GenPSK() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// PubOf returns the server public key.
func (c *Container) PubOf() string {
	p, _ := amnezia.PublicFromPrivate(c.Priv)
	return p
}

// New returns an Amnezia server with human clients (names → addresses .2, .3,
// …), as left by the Amnezia app 5.x: a shared PSK for all clients, I1
// commented out.
func New(humans ...string) *Container {
	priv, _ := GenKey()
	c := &Container{Running: true, IfaceUp: true, Files: map[string][]byte{}, Live: map[string]*Peer{}, Priv: priv}
	c.Files[ConfPath] = []byte(InterfaceSection(priv))
	c.Files[Dir+"/wireguard_psk.key"] = []byte(GenPSK() + "\n")
	c.Files[TablePath] = []byte("[\n]\n")
	for _, h := range humans {
		c.HumanAdd(h)
	}
	return c
}

// InterfaceSection is an [Interface] section as on Amnezia servers (AWG 2).
func InterfaceSection(priv string) string {
	return "[Interface]\n" +
		"PrivateKey = " + priv + "\n" +
		"Address = 10.8.1.0/24\n" +
		"ListenPort = 33355\n" +
		"Jc = 4\nJmin = 10\nJmax = 50\nS1 = 72\nS2 = 56\nS3 = 0\nS4 = 0\n" +
		"H1 = 1234567-1234600\nH2 = 2345678-2345700\nH3 = 3456789-3456800\nH4 = 4567890-4567900\n" +
		"# I1 = <b 0xc0ffee><r 16>\n" +
		"\n"
}

// Run is the command executor: it simulates `docker` and the container.
func (c *Container) Run(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
	c.mu.Lock()
	c.Calls = append(c.Calls, slices.Clone(argv))
	fail := c.Fail
	c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fail != nil {
		if err := fail(argv); err != nil {
			return nil, err
		}
	}
	out, err := c.run(argv, stdin)
	if err == nil {
		c.mu.Lock()
		after, failAfter := c.AfterRun, c.FailAfter
		c.mu.Unlock()
		if after != nil {
			after(argv)
		}
		if failAfter != nil {
			if ferr := failAfter(argv); ferr != nil {
				return nil, ferr
			}
		}
	}
	return out, err
}

func exitErr(code int, msg string) error { return &host.ExitError{Code: code, Stderr: msg} }

func (c *Container) unknown(argv []string) ([]byte, error) {
	c.mu.Lock()
	c.Unknown = append(c.Unknown, slices.Clone(argv))
	c.mu.Unlock()
	return nil, exitErr(127, "fake: unknown command")
}

func (c *Container) run(argv []string, stdin []byte) ([]byte, error) {
	if len(argv) < 2 || argv[0] != Docker {
		return c.unknown(argv)
	}
	switch argv[1] {
	case "inspect":
		if len(argv) != 7 || argv[2] != "--type" || argv[3] != "container" || argv[4] != "--format" || argv[5] != "{{.State.Running}}" {
			return c.unknown(argv)
		}
		if argv[6] != Name {
			return nil, exitErr(1, "Error: No such container: "+argv[6])
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		return []byte(fmt.Sprintf("%v\n", c.Running)), nil
	case "ps":
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.Running {
			return []byte("other-container\n" + Name + "\n"), nil
		}
		return []byte("other-container\n"), nil
	case "exec":
	default:
		return c.unknown(argv)
	}
	args := argv[2:]
	interactive := false
	if len(args) > 0 && args[0] == "-i" {
		interactive = true
		args = args[1:]
	}
	if (stdin != nil) != interactive {
		return c.unknown(argv) // stdin without -i would not reach the process, -i without stdin is a command-building bug
	}
	if len(args) < 2 {
		return c.unknown(argv)
	}
	if args[0] != Name {
		return nil, exitErr(1, "Error response from daemon: No such container: "+args[0])
	}
	c.mu.Lock()
	running := c.Running
	c.mu.Unlock()
	if !running {
		return nil, exitErr(1, "Error response from daemon: container "+Name+" is not running")
	}
	cmd := args[1:]
	switch {
	case len(cmd) == 5 && cmd[0] == "sh" && cmd[1] == "-c" && cmd[2] == host.ReadScript && cmd[3] == "sh":
		c.mu.Lock()
		defer c.mu.Unlock()
		b, ok := c.Files[cmd[4]]
		if !ok {
			return nil, exitErr(44, "")
		}
		return slices.Clone(b), nil
	case len(cmd) == 7 && cmd[0] == "sh" && cmd[1] == "-c" && cmd[2] == host.WriteScript && cmd[3] == "sh":
		path, want, sum := cmd[4], cmd[5], cmd[6]
		if cut := c.CutStdin; cut != nil {
			stdin = cut(path, stdin)
		}
		if sha(stdin) != sum {
			return nil, exitErr(46, "")
		}
		if hook := c.BeforeWrite; hook != nil {
			hook(c, path)
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		got := host.AbsentSHA
		if b, ok := c.Files[path]; ok {
			got = sha(b)
		}
		if got != want {
			return nil, exitErr(45, "")
		}
		c.Files[path] = slices.Clone(stdin)
		return nil, nil
	case len(cmd) >= 2 && cmd[0] == "awg":
		return c.awg(argv, cmd[1:], stdin)
	}
	return c.unknown(argv)
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (c *Container) awg(argv, a []string, stdin []byte) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(a) == 2 && a[0] == "show" && a[1] == "interfaces" {
		if c.IfaceUp {
			return []byte(Iface + "\n"), nil
		}
		return []byte("\n"), nil
	}
	if len(a) >= 2 && a[1] != Iface {
		return nil, exitErr(1, "Unable to access interface: No such device")
	}
	if !c.IfaceUp {
		return nil, exitErr(1, "Unable to access interface: No such device")
	}
	switch {
	case len(a) == 3 && a[0] == "show" && a[2] == "dump":
		var b strings.Builder
		fmt.Fprintf(&b, "%s\t%s\t33355\t4\t10\t50\t72\t56\t0\t0\t1234567-1234600\t2345678-2345700\t3456789-3456800\t4567890-4567900\t(null)\t(null)\t(null)\t(null)\t(null)\t(none)\t0\t0\t0\t0\t0\t0\toff\toff\toff\n", c.Priv, c.PubOf())
		for _, pub := range c.LiveOrder {
			p := c.Live[pub]
			psk := "(none)"
			if p.PSK != "" {
				psk = p.PSK
			}
			ips := "(none)"
			if len(p.AllowedIPs) > 0 {
				ips = strings.Join(p.AllowedIPs, ",")
			}
			fmt.Fprintf(&b, "%s\t%s\t(none)\t%s\t%d\t%d\t%d\toff\n", pub, psk, ips, p.Handshake, p.Rx, p.Tx)
		}
		return []byte(b.String()), nil
	case len(a) >= 5 && a[0] == "set" && a[2] == "peer":
		pub := a[3]
		if _, err := base64.StdEncoding.Strict().DecodeString(pub); err != nil || len(pub) != 44 {
			return nil, exitErr(1, "Key is not the correct length or format")
		}
		opts := a[4:]
		if len(opts) == 1 && opts[0] == "remove" {
			c.removeLive(pub)
			return nil, nil
		}
		p := c.Live[pub]
		isNew := p == nil
		if isNew {
			p = &Peer{}
		}
		for len(opts) > 0 {
			if len(opts) < 2 {
				return nil, exitErr(1, "fake: incomplete argument")
			}
			switch opts[0] {
			case "preshared-key":
				switch opts[1] {
				case "/dev/null":
					p.PSK = ""
				case "/dev/stdin":
					k := strings.TrimSpace(string(stdin))
					if b, err := base64.StdEncoding.DecodeString(k); err != nil || len(b) != 32 {
						return nil, exitErr(1, "Key is not the correct length or format")
					}
					p.PSK = k
				default:
					c.Unknown = append(c.Unknown, slices.Clone(argv))
					return nil, exitErr(1, "fake: PSK not from /dev/stdin or /dev/null")
				}
			case "allowed-ips":
				p.AllowedIPs = nil
				for _, x := range strings.Split(opts[1], ",") {
					if _, err := netip.ParsePrefix(x); err != nil {
						return nil, exitErr(1, "Unable to parse IP address")
					}
					p.AllowedIPs = append(p.AllowedIPs, x)
				}
			default:
				c.Unknown = append(c.Unknown, slices.Clone(argv))
				return nil, exitErr(1, "fake: unknown parameter")
			}
			opts = opts[2:]
		}
		// As in WireGuard: an AllowedIPs address belongs to one peer only — a new
		// peer takes it over from the previous one.
		for _, ip := range p.AllowedIPs {
			for other, op := range c.Live {
				if other == pub {
					continue
				}
				op.AllowedIPs = slices.DeleteFunc(op.AllowedIPs, func(x string) bool { return x == ip })
			}
		}
		if isNew {
			c.Live[pub] = p
			c.LiveOrder = append(c.LiveOrder, pub)
		}
		return nil, nil
	}
	c.Unknown = append(c.Unknown, slices.Clone(argv))
	return nil, exitErr(1, "fake: unknown awg command")
}

func (c *Container) removeLive(pub string) {
	delete(c.Live, pub)
	c.LiveOrder = slices.DeleteFunc(c.LiveOrder, func(x string) bool { return x == pub })
}

// ---- Actions of "people" and the Amnezia app ----

// HumanAdd adds a client the way the Amnezia app does: address = last
// AllowedIPs in the file + 1, the section is appended at the end, shared PSK,
// an entry in the clients table, then syncconf. Returns the public key.
func (c *Container) HumanAdd(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, pub := GenKey()
	conf := string(c.Files[ConfPath])
	last := 1
	for _, l := range strings.Split(conf, "\n") {
		if strings.HasPrefix(l, "AllowedIPs = ") {
			v := strings.TrimSuffix(strings.TrimPrefix(l, "AllowedIPs = "), "/32")
			a, err := netip.ParseAddr(v)
			if err == nil {
				last = int(a.As4()[3])
			}
		}
	}
	psk := strings.TrimSpace(string(c.Files[Dir+"/wireguard_psk.key"]))
	if !strings.HasSuffix(conf, "\n") {
		conf += "\n"
	}
	conf += fmt.Sprintf("[Peer]\nPublicKey = %s\nPresharedKey = %s\nAllowedIPs = 10.8.1.%d/32\n\n", pub, psk, last+1)
	c.Files[ConfPath] = []byte(conf)
	c.syncconfLocked()
	t, _ := amnezia.ParseTable(c.Files[TablePath])
	t.Entries = append(t.Entries, amnezia.NewEntry(pub, name, "Mon Dec 7 10:00:00 2026"))
	b, _ := t.Bytes()
	c.Files[TablePath] = b
	return pub
}

// HumanRemove removes a client the way the app does: the config section, the
// table entry, then syncconf.
func (c *Container) HumanRemove(pub string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conf := amnezia.ParseConf(c.Files[ConfPath])
	rm := map[int]bool{}
	for _, i := range conf.Peers() {
		if conf.Sections[i].PublicKey() == pub {
			rm[i] = true
		}
	}
	c.Files[ConfPath] = conf.Apply(amnezia.Edit{Remove: rm}).Bytes()
	t, _ := amnezia.ParseTable(c.Files[TablePath])
	t.Entries = slices.DeleteFunc(t.Entries, func(e json.RawMessage) bool { id, _, _ := amnezia.EntryInfo(e); return id == pub })
	b, _ := t.Bytes()
	c.Files[TablePath] = b
	c.syncconfLocked()
}

// SyncConf simulates `awg syncconf awg0 <(awg-quick strip awg0.conf)`: the live
// interface becomes exactly what the file says (the app does this after edits).
func (c *Container) SyncConf() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncconfLocked()
}

func (c *Container) syncconfLocked() {
	conf := amnezia.ParseConf(c.Files[ConfPath])
	old := c.Live
	c.Live, c.LiveOrder = map[string]*Peer{}, nil
	for _, i := range conf.Peers() {
		s := &conf.Sections[i]
		pub := s.PublicKey()
		if pub == "" {
			continue
		}
		psk, _ := s.Get("PresharedKey")
		pfx, _ := s.AllowedIPs()
		p := &Peer{PSK: psk}
		if o := old[pub]; o != nil {
			p.Handshake, p.Rx, p.Tx = o.Handshake, o.Rx, o.Tx
		}
		for _, x := range pfx {
			p.AllowedIPs = append(p.AllowedIPs, x.String())
		}
		if _, dup := c.Live[pub]; !dup {
			c.LiveOrder = append(c.LiveOrder, pub)
		}
		c.Live[pub] = p
	}
}

// Reboot simulates a server reboot: the container restarts and the interface comes up from the file.
func (c *Container) Reboot() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Running, c.IfaceUp = true, true
	c.syncconfLocked()
	for _, p := range c.Live {
		p.Handshake, p.Rx, p.Tx = 0, 0, 0
	}
}

// Recreate simulates the Amnezia app reinstalling the container: new server
// keys, an empty config (people are gone too) and an empty table.
func (c *Container) Recreate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Priv, _ = GenKey()
	c.Files = map[string][]byte{
		ConfPath:                   []byte(InterfaceSection(c.Priv)),
		Dir + "/wireguard_psk.key": []byte(GenPSK() + "\n"),
		TablePath:                  []byte("[\n]\n"),
	}
	c.Running, c.IfaceUp = true, true
	c.syncconfLocked()
}

// Edit applies an arbitrary file edit (a person in an editor).
func (c *Container) Edit(path string, f func(string) string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Files[path] = []byte(f(string(c.Files[path])))
}

// SetRunning starts/stops the container.
func (c *Container) SetRunning(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Running = v
}

// SetIfaceUp brings the interface up/down.
func (c *Container) SetIfaceUp(v bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.IfaceUp = v
	if !v {
		c.Live, c.LiveOrder = map[string]*Peer{}, nil
	}
}

// File returns the file content.
func (c *Container) File(path string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.Files[path])
}

// LivePeer returns a copy of a live interface peer (nil if none).
func (c *Container) LivePeer(pub string) *Peer {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.Live[pub]
	if p == nil {
		return nil
	}
	cp := *p
	cp.AllowedIPs = slices.Clone(p.AllowedIPs)
	return &cp
}

// SetTraffic simulates a handshake and traffic for a peer.
func (c *Container) SetTraffic(pub string, hs int64, rx, tx uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.Live[pub]; p != nil {
		p.Handshake, p.Rx, p.Tx = hs, rx, tx
	}
}

// CallCount returns how many times a command containing all the words was run.
func (c *Container) CallCount(words ...string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, call := range c.Calls {
		all := true
		for _, w := range words {
			if !slices.Contains(call, w) {
				all = false
				break
			}
		}
		if all {
			n++
		}
	}
	return n
}

// UnknownCalls returns commands outside the container's "interface".
func (c *Container) UnknownCalls() [][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.Unknown)
}

// Foreign is a snapshot of foreign data: config sections, table entries and
// interface peers whose keys are not in own. Used to check that nothing
// foreign was touched.
type Foreign struct {
	Conf  []string
	Table []string
	Live  []string
}

// Foreign takes a snapshot of foreign data.
func (c *Container) Foreign(own func(string) bool) Foreign {
	c.mu.Lock()
	defer c.mu.Unlock()
	var f Foreign
	conf := amnezia.ParseConf(c.Files[ConfPath])
	for _, s := range conf.ForeignSections(own) {
		var b strings.Builder
		lines := slices.Clone(s.Lines)
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
		for _, l := range lines {
			b.WriteString(strings.TrimSuffix(l, "\n") + "\n")
		}
		f.Conf = append(f.Conf, b.String())
	}
	if t, err := amnezia.ParseTable(c.Files[TablePath]); err == nil {
		for _, e := range t.Entries {
			id, _, _ := amnezia.EntryInfo(e)
			if own(id) {
				continue
			}
			var cb bytes.Buffer
			_ = json.Compact(&cb, e)
			f.Table = append(f.Table, cb.String())
		}
	}
	for _, pub := range c.LiveOrder {
		if own(pub) {
			continue
		}
		p := c.Live[pub]
		f.Live = append(f.Live, fmt.Sprintf("%s %s %v", pub, p.PSK, p.AllowedIPs))
	}
	slices.Sort(f.Live)
	return f
}
