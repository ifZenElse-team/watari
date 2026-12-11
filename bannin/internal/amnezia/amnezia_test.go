package amnezia

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"
)

func key(t testing.TB) string {
	t.Helper()
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(k.PublicKey().Bytes())
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestConfRoundTripSample(t *testing.T) {
	raw := readFile(t, "awg0.conf")
	c := ParseConf(raw)
	if !bytes.Equal(c.Bytes(), raw) {
		t.Fatal("parsing and writing the sample did not round-trip byte for byte")
	}
	if got := len(c.Peers()); got != 4 {
		t.Fatalf("[Peer] sections: %d, want 4", got)
	}
	info, err := c.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Subnet.String() != "10.8.1.0/24" || info.ListenPort != 33355 {
		t.Fatalf("subnet/port: %v %d", info.Subnet, info.ListenPort)
	}
	if info.Params["Jc"] != "4" || info.Params["H1"] != "1234567-1234600" || info.Params["I1"] != "<b 0xc0ffee><r 16>" {
		t.Fatalf("params: %v", info.Params)
	}
	if _, ok := info.Params["I2"]; ok {
		t.Fatal("an empty I2 must not get into params")
	}
	if _, ok := info.Params["PrivateKey"]; ok {
		t.Fatal("the private key got into params")
	}
	if info.PublicKey == "" {
		t.Fatal("no server public key")
	}
	// the handwritten note and PersistentKeepalive inside a foreign section stay in place
	if !strings.Contains(string(c.Bytes()), "# a handwritten note by a person inside the section\n") {
		t.Fatal("comment lost")
	}
}

func TestConfEdgeCases(t *testing.T) {
	for _, in := range []string{"", "\n", "no newline", "[Interface]", "[Peer]\nPublicKey = x", "  [ Peer ]  \r\nA=B\r\n", "x\n[Peer]\n\n\n[Peer]\n"} {
		if got := string(ParseConf([]byte(in)).Bytes()); got != in {
			t.Errorf("%q → %q", in, got)
		}
	}
	if _, err := ParseConf([]byte("[Peer]\nPublicKey = x\n")).Info(); err == nil {
		t.Error("a config without [Interface] must be an error")
	}
}

func TestInsertPeerKeepsMaxLast(t *testing.T) {
	c := ParseConf(readFile(t, "awg0.conf")) // addresses in order: .2 .3 .7 .4 — the last is .4, the highest .7
	before := ParseConf(c.Bytes())
	own := func(string) bool { return false }

	// an address below the highest — before the last section
	k1 := key(t)
	c2 := c.Apply(Edit{Append: []Section{PeerSection(k1, "", netip.MustParseAddr("10.8.1.5"))}})
	peers := c2.Peers()
	if c2.Sections[peers[len(peers)-2]].PublicKey() != k1 {
		t.Fatal("a section with a lower address must go before the last one")
	}
	// an address above all — at the end
	k2 := key(t)
	c3 := c2.Apply(Edit{Append: []Section{PeerSection(k2, "psk", netip.MustParseAddr("10.8.1.8"))}})
	peers = c3.Peers()
	if c3.Sections[peers[len(peers)-1]].PublicKey() != k2 {
		t.Fatal("the section with the highest address must be last")
	}
	isNew := func(p string) bool { return p == k1 || p == k2 }
	if !SameForeign(before, c3, isNew) {
		t.Fatal("foreign sections changed")
	}
	_ = own
	// parsing the result gives the same sections
	if !bytes.Equal(ParseConf(c3.Bytes()).Bytes(), c3.Bytes()) {
		t.Fatal("the result does not parse back")
	}
}

func TestInsertIntoFileWithoutTrailingNewline(t *testing.T) {
	c := ParseConf([]byte("[Interface]\nPrivateKey = " + base64.StdEncoding.EncodeToString(make([]byte, 32)) + "\nAddress = 10.8.1.0/24\nListenPort = 1"))
	k := key(t)
	c2 := c.Apply(Edit{Append: []Section{PeerSection(k, "", netip.MustParseAddr("10.8.1.2"))}})
	want := "ListenPort = 1\n\n[Peer]\nPublicKey = " + k + "\nAllowedIPs = 10.8.1.2/32\n\n"
	if !strings.HasSuffix(string(c2.Bytes()), want) {
		t.Fatalf("got:\n%s", c2.Bytes())
	}
	if !SameForeign(c, c2, func(p string) bool { return p == k }) {
		t.Fatal("SameForeign must tolerate an appended newline")
	}
}

func TestSamePeer(t *testing.T) {
	k := key(t)
	a := netip.MustParseAddr("10.8.1.9")
	s := PeerSection(k, "", a)
	if !SamePeer(&s, k, "", a) {
		t.Fatal("an own section does not match itself")
	}
	s2 := ParseConf([]byte("[Peer]\nPublicKey = " + k + "\nAllowedIPs = 10.8.1.9/32\nPersistentKeepalive = 25\n")).Sections[0]
	if SamePeer(&s2, k, "", a) {
		t.Fatal("an extra key in an own section is drift")
	}
}

func TestTablePreservesForeignFieldsAndOrder(t *testing.T) {
	raw := readFile(t, "clientsTable")
	tb, err := ParseTable(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(tb.Entries) != 4 {
		t.Fatalf("entries: %d", len(tb.Entries))
	}
	k := key(t)
	tb2 := &Table{Entries: append(append([]json.RawMessage{}, tb.Entries...), NewEntry(k, "watari · demo · egress-1", "Thu Dec 10 10:00:00 2026"))}
	out, err := tb2.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	// The app format: 4-space indentation.
	if !strings.HasPrefix(string(out), "[\n    {\n        \"clientId\"") {
		t.Fatalf("format:\n%s", out)
	}
	if !strings.Contains(string(out), `"clientName": "watari · demo · egress-1"`) {
		t.Fatal("the name was not written as is (UTF-8, no \\u escaping)")
	}
	if !strings.Contains(string(out), `"key order differs <&>"`) {
		t.Fatal("a foreign name with <&> changed")
	}
	back, err := ParseTable(out)
	if err != nil {
		t.Fatal(err)
	}
	if !SameForeignEntries(tb, back, func(p string) bool { return p == k }) {
		t.Fatal("foreign entries changed")
	}
	// the key order of a foreign entry (userData before clientId) is preserved
	if !strings.Contains(string(out), "    {\n        \"userData\": {\n            \"creationDate\": \"Wed Dec 3") {
		t.Fatalf("the key order of a foreign entry changed:\n%s", out)
	}
	// the original app file (indent 4) is written back exactly as it was
	same, _ := tb.Bytes()
	if !bytes.Equal(same, raw) {
		t.Fatalf("rewriting without changes altered the file:\n%s\n---\n%s", same, raw)
	}
}

func TestTableInvalid(t *testing.T) {
	for _, in := range []string{"{}", "[1]", "[{}] [", "not json", `[{"clientId": "x"}] x`} {
		if _, err := ParseTable([]byte(in)); err == nil {
			t.Errorf("%q: expected an error", in)
		}
	}
	if tb, err := ParseTable([]byte("  \n")); err != nil || len(tb.Entries) != 0 {
		t.Error("an empty file is an empty table")
	}
	if b, _ := (&Table{}).Bytes(); string(b) != "[\n]\n" {
		t.Errorf("empty table: %q", b)
	}
}

func TestParseDump(t *testing.T) {
	priv := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	p1, p2 := key(t), key(t)
	psk := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	out := priv + "\tSERVERPUB=\t33355\t4\t10\t50\t72\t56\t0\t0\t1\t2\t3\t4\t(null)\t(null)\t(null)\t(null)\t(null)\t(none)\t0\t0\t0\t0\t0\t0\toff\toff\toff\n" +
		p1 + "\t" + psk + "\t198.51.100.4:5555\t10.8.1.2/32\t1765000000\t100\t200\toff\n" +
		p2 + "\t(none)\t(none)\t(none)\t0\t0\t0\toff\n"
	d, err := ParseDump([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if d.PublicKey != "SERVERPUB=" || d.ListenPort != 33355 || len(d.Peers) != 2 {
		t.Fatalf("%+v", d)
	}
	a := d.Peers[p1]
	if a.PSKHash != HashSecret(psk) || a.Endpoint != "198.51.100.4:5555" || a.Rx != 100 || a.Tx != 200 || a.Handshake.IsZero() || a.AllowedIPs[0].String() != "10.8.1.2/32" {
		t.Fatalf("%+v", a)
	}
	b := d.Peers[p2]
	if b.PSKHash != "" || len(b.AllowedIPs) != 0 || !b.Handshake.IsZero() {
		t.Fatalf("%+v", b)
	}
	if _, err := ParseDump(nil); err == nil {
		t.Fatal("empty output must be an error")
	}
}

// FuzzParseConf: parsing never panics, writing matches the input byte for
// byte, and adding and removing own sections does not change foreign ones.
func FuzzParseConf(f *testing.F) {
	if b, err := os.ReadFile("testdata/awg0.conf"); err == nil {
		f.Add(b)
	}
	f.Add([]byte("[Interface]\nAddress = 10.8.1.0/24\n[Peer]\nPublicKey = a\nAllowedIPs = 10.8.1.2/32, 10.8.1.3\n"))
	f.Add([]byte("x = y # z\n\r\n[\n]\n[Peer"))
	ownKey := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	f.Fuzz(func(t *testing.T, in []byte) {
		c := ParseConf(in)
		if !bytes.Equal(c.Bytes(), in) {
			t.Fatalf("output does not match input")
		}
		_, _ = c.Info()
		for _, i := range c.Peers() {
			_, _ = c.Sections[i].AllowedIPs()
			_ = c.Sections[i].PublicKey()
		}
		own := func(p string) bool { return p == ownKey }
		added := c.Apply(Edit{Append: []Section{PeerSection(ownKey, "", netip.MustParseAddr("10.8.1.250"))}})
		if !SameForeign(c, added, own) {
			t.Fatalf("adding an own section changed foreign content")
		}
		rm := map[int]bool{}
		for _, i := range added.Peers() {
			if added.Sections[i].PublicKey() == ownKey {
				rm[i] = true
			}
		}
		back := added.Apply(Edit{Remove: rm})
		if !SameForeign(c, back, own) {
			t.Fatalf("removing an own section changed foreign content")
		}
		re := ParseConf(added.Bytes())
		if !bytes.Equal(re.Bytes(), added.Bytes()) {
			t.Fatalf("the result does not parse back")
		}
	})
}

func FuzzParseTable(f *testing.F) {
	f.Add([]byte(`[{"clientId":"a","userData":{"clientName":"b"}}]`))
	f.Add([]byte("[\n]\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		tb, err := ParseTable(in)
		if err != nil {
			return
		}
		out, err := tb.Bytes()
		if err != nil {
			t.Fatalf("Bytes: %v", err)
		}
		back, err := ParseTable(out)
		if err != nil {
			t.Fatalf("the written table does not parse: %v", err)
		}
		if !SameForeignEntries(tb, back, func(string) bool { return false }) {
			t.Fatal("entries changed")
		}
	})
}

// Replacing a section keeps a comment a person wrote above the next one
// (for the parser it is the tail of the replaced section).
func TestApplyReplaceKeepsTrailingComment(t *testing.T) {
	addr := netip.MustParseAddr("10.8.1.9")
	for name, tc := range map[string]struct{ in, want string }{
		"comment above the next section": {
			in:   "[Interface]\nA = 1\n\n[Peer]\nPublicKey = old\nAllowedIPs = 10.8.1.2/32\n\n# Bob's phone\n; second line\n[Peer]\nPublicKey = bob\nAllowedIPs = 10.8.1.3/32\n",
			want: "[Interface]\nA = 1\n\n[Peer]\nPublicKey = new\nAllowedIPs = 10.8.1.9/32\n\n# Bob's phone\n; second line\n[Peer]\nPublicKey = bob\nAllowedIPs = 10.8.1.3/32\n",
		},
		"comment right after the keys, blank line after it": {
			in:   "[Peer]\nPublicKey = old\nAllowedIPs = 10.8.1.2/32\n# note\n\n[Peer]\nPublicKey = bob\n",
			want: "[Peer]\nPublicKey = new\nAllowedIPs = 10.8.1.9/32\n\n# note\n\n[Peer]\nPublicKey = bob\n",
		},
		"comments between the keys belong to the section and go": {
			in:   "[Peer]\n# mine\nPublicKey = old\nAllowedIPs = 10.8.1.2/32\n\n[Peer]\nPublicKey = bob\n",
			want: "[Peer]\nPublicKey = new\nAllowedIPs = 10.8.1.9/32\n\n[Peer]\nPublicKey = bob\n",
		},
		"last section of the file": {
			in:   "[Peer]\nPublicKey = old\nAllowedIPs = 10.8.1.2/32\n\n# the end",
			want: "[Peer]\nPublicKey = new\nAllowedIPs = 10.8.1.9/32\n\n# the end",
		},
	} {
		c := ParseConf([]byte(tc.in))
		idx := -1
		for _, i := range c.Peers() {
			if c.Sections[i].PublicKey() == "old" {
				idx = i
			}
		}
		repl := PeerSection("new", "", addr)
		out := c.Apply(Edit{Replace: map[int]Section{idx: repl}})
		if got := string(out.Bytes()); got != tc.want {
			t.Errorf("%s:\n%q\nwant\n%q", name, got, tc.want)
		}
		if len(repl.Lines) != 4 {
			t.Errorf("%s: the replacement passed in was modified", name)
		}
		own := func(pub string) bool { return pub == "old" || pub == "new" }
		if !SameForeign(c, ParseConf(out.Bytes()), own) {
			t.Errorf("%s: foreign sections changed", name)
		}
	}
}
