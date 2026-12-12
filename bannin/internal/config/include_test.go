package config

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/i18n"
)

// tree writes files (name → content) under a new directory and returns the
// path of config.yaml in it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "config.yaml")
}

const withInclude = minimal + "include: [\"clients.d/*.yaml\"]\n"

func names(c *Config) string {
	var out []string
	for _, cl := range c.Clients {
		out = append(out, cl.Identity()+"@"+cl.File())
	}
	return strings.Join(out, " ")
}

func TestIncludeMerge(t *testing.T) {
	path := tree(t, map[string]string{
		"config.yaml":          withInclude,
		"clients.d/west.yaml":  "clients: [{uri: \"spiffe://x/west\", clusters: [west]}]\nallowed_sources: [198.51.100.0/24]\n",
		"clients.d/east.yaml":  "# the controller of cluster east\nclients:\n  - {uri: \"spiffe://x/east\", clusters: [east], max_slots: 3}\n  - {uri: \"spiffe://x/east2\", clusters: [east2]}\n",
		"clients.d/empty.yaml": "# nothing yet\n",
		"clients.d/notes.txt":  "not a config\n",
	})
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	// the main file first, then the files in lexical order
	if got, want := names(c), "spiffe://x/y@ spiffe://x/east@clients.d/east.yaml spiffe://x/east2@clients.d/east.yaml spiffe://x/west@clients.d/west.yaml"; got != want {
		t.Fatalf("clients:\n got %s\nwant %s", got, want)
	}
	if got := strings.Join(c.Sources, " "); got != "10.0.0.0/8 198.51.100.0/24" {
		t.Fatalf("allowed_sources: %s", got)
	}
	if got := strings.Join(c.Files(), " "); got != "clients.d/east.yaml clients.d/empty.yaml clients.d/west.yaml" {
		t.Fatalf("files: %s", got)
	}
	if c.Clients[1].MaxSlots != 3 || c.Path() != path {
		t.Fatalf("%+v", c.Clients[1])
	}
	if cl, ok := c.ClientByIdentity([]string{"spiffe://x/west"}, ""); !ok || cl.Clusters[0] != "west" {
		t.Fatal("a client of an included file is not found")
	}
	if !c.Includes("clients.d/new.yaml") || !c.Includes(filepath.Join(filepath.Dir(path), "clients.d", "new.yaml")) ||
		c.Includes("clients.d/new.yml") || c.Includes("other/new.yaml") || c.Includes("clients.d/sub/new.yaml") {
		t.Fatal("Includes")
	}
}

func TestIncludePatterns(t *testing.T) {
	// no matches (no directory at all), no include key: fine
	for _, body := range []string{withInclude, minimal} {
		c, err := Load(tree(t, map[string]string{"config.yaml": body}))
		if err != nil || len(c.Clients) != 1 || len(c.Files()) != 0 {
			t.Fatalf("no matches: %v", err)
		}
	}
	// an absolute pattern, a pattern without wildcards, a file matched twice
	other := t.TempDir()
	abs := filepath.Join(other, "extra.yaml")
	if err := os.WriteFile(abs, []byte("clients: [{uri: \"spiffe://x/abs\", clusters: [abs]}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := tree(t, map[string]string{
		"config.yaml": minimal + "include: [\"" + abs + "\", \"" + other + "/*.yaml\", one.yaml, missing.yaml]\n",
		"one.yaml":    "clients: [{uri: \"spiffe://x/one\", clusters: [one]}]\n",
	})
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(c); !strings.Contains(got, "spiffe://x/abs@"+abs) || !strings.Contains(got, "spiffe://x/one@one.yaml") || len(c.Clients) != 3 {
		t.Fatalf("clients: %s", got)
	}
	// a malformed pattern
	for _, p := range []string{`"clients.d/[.yaml"`, `""`} {
		_, err := Load(tree(t, map[string]string{"config.yaml": minimal + "include: [" + p + "]\n"}))
		if err == nil || !strings.Contains(err.Error(), "include: ") || !strings.Contains(err.Error(), "is not a file pattern") {
			t.Errorf("pattern %s: %v", p, err)
		}
		// Parse (no file) checks the syntax too
		if _, err := Parse([]byte(minimal + "include: [" + p + "]\n")); err == nil {
			t.Errorf("Parse, pattern %s: accepted", p)
		}
	}
	// Parse does not follow include
	if c, err := Parse([]byte(withInclude)); err != nil || len(c.Clients) != 1 {
		t.Fatalf("Parse with include: %v", err)
	}
}

func TestIncludeStrict(t *testing.T) {
	ok := "clients: [{uri: \"spiffe://x/east\", clusters: [east]}]\n"
	cases := map[string]struct{ body, want string }{
		"another section": {ok + "peers: {max_slots: 5}\n", "field peers not found"},
		"nested include":  {ok + "include: [more/*.yaml]\n", "field include not found"},
		"unknown key":     {"clients: [{uri: \"spiffe://x/east\", clusters: [east], limit: 3}]\n", "field limit not found"},
		"broken yaml":     {"clients: [\n", "yaml:"},
		"two documents":   {ok + "---\nclients: []\n", "only one YAML document"},
	}
	for name, tc := range cases {
		_, err := Load(tree(t, map[string]string{"config.yaml": withInclude, "clients.d/east.yaml": tc.body}))
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := err.Error(); !strings.Contains(got, "clients.d/east.yaml: ") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s", name, got)
		}
	}
	// a matched path that cannot be read as a file
	_, err := Load(tree(t, map[string]string{"config.yaml": withInclude, "clients.d/dir.yaml/x": ""}))
	if err == nil || !strings.Contains(err.Error(), "clients.d/dir.yaml: ") {
		t.Fatalf("a directory matched by the pattern: %v", err)
	}
}

// Problems of an entry in an included file name the file and the index in
// that file; problems of the main file read as before.
func TestIncludeErrorAttribution(t *testing.T) {
	load := func(files map[string]string) string {
		t.Helper()
		_, err := Load(tree(t, files))
		if err == nil {
			t.Fatal("accepted")
		}
		return err.Error()
	}
	east := "clients:\n  - {uri: \"spiffe://x/east\", clusters: [east]}\n"
	// a cluster taken in the main file
	got := load(map[string]string{"config.yaml": withInclude, "clients.d/east.yaml": east + "  - {uri: \"spiffe://x/e2\", clusters: [c1]}\n"})
	if !strings.Contains(got, "clients.d/east.yaml: clients[1].clusters: c1 is already in clients[0] of config.yaml") {
		t.Errorf("taken in the main file: %s", got)
	}
	// a cluster taken in another included file
	got = load(map[string]string{"config.yaml": withInclude, "clients.d/east.yaml": east,
		"clients.d/west.yaml": "clients: [{uri: \"spiffe://x/west\", clusters: [west, east]}]\n"})
	if !strings.Contains(got, "clients.d/west.yaml: clients[0].clusters: east is already in clients[0] of clients.d/east.yaml") {
		t.Errorf("taken in another file: %s", got)
	}
	// within one included file: no file in the reference
	got = load(map[string]string{"config.yaml": withInclude, "clients.d/east.yaml": east + "  - {uri: \"spiffe://x/e2\", clusters: [east]}\n"})
	if !strings.Contains(got, "clients.d/east.yaml: clients[1].clusters: east is already in clients[0] —") {
		t.Errorf("within one file: %s", got)
	}
	// duplicate identity, limits, sources
	got = load(map[string]string{"config.yaml": withInclude,
		"clients.d/east.yaml": "clients: [{uri: \"spiffe://x/y\", clusters: [east], max_slots: 999}]\nallowed_sources: [nope]\n"})
	for _, want := range []string{
		"clients.d/east.yaml: clients[0]: duplicate spiffe://x/y",
		"clients.d/east.yaml: clients[0].max_slots: 0…250",
		`clients.d/east.yaml: allowed_sources: "nope" is not a CIDR`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in: %s", want, got)
		}
	}
	// a pinned key shared with a client of the main file
	pin := "sha256:" + strings.Repeat("A", 43) + "="
	main := "server: {name: vpn1}\ntls: {mode: pinned, cert_file: /a, key_file: /b}\nallowed_sources: [10.0.0.0/8]\ninclude: [\"clients.d/*.yaml\"]\n" +
		"clients: [{name: one, public_key_sha256: [\"" + pin + "\"], clusters: [c1]}]\n"
	got = load(map[string]string{"config.yaml": main, "clients.d/two.yaml": "clients: [{name: two, public_key_sha256: [\"" + pin + "\"], clusters: [c2]}]\n"})
	if !strings.Contains(got, "clients.d/two.yaml: clients[0].public_key_sha256: ") || !strings.Contains(got, "is already in clients[0] of config.yaml") {
		t.Errorf("shared key: %s", got)
	}
	// the main file alone: messages unchanged, and localized as a whole
	_, err := Load(tree(t, map[string]string{"config.yaml": strings.Replace(minimal, `clients: [{uri: "spiffe://x/y", clusters: [c1]}]`,
		`clients: [{uri: "spiffe://x/y", clusters: [c1]}, {uri: "spiffe://x/z", clusters: [c1]}]`, 1)}))
	if err == nil || !strings.Contains(err.Error(), "config: clients[1].clusters: c1 is already in clients[0] — one cluster") {
		t.Errorf("main file: %v", err)
	}
	_, err = Load(tree(t, map[string]string{"config.yaml": withInclude, "clients.d/east.yaml": "clients: [{uri: \"spiffe://x/e\", clusters: [c1]}]\n"}))
	var ce *Error
	if !errorAs(err, &ce) {
		t.Fatalf("%v", err)
	}
	if ru := ce.Localize(i18n.RU); !strings.Contains(ru, "clients.d/east.yaml: clients[0].clusters: c1 ") || ru == ce.Error() {
		t.Errorf("Russian: %s", ru)
	}
}

func TestLoadOverlay(t *testing.T) {
	path := tree(t, map[string]string{"config.yaml": withInclude,
		"clients.d/east.yaml": "clients: [{uri: \"spiffe://x/east\", clusters: [east]}]\n"})
	dir := filepath.Dir(path)
	west := filepath.Join(dir, "clients.d", "west.yaml")
	east := filepath.Join(dir, "clients.d", "east.yaml")
	// a file that is not on disk yet
	c, err := LoadOverlay(path, Overlay{west: []byte("clients: [{uri: \"spiffe://x/west\", clusters: [west]}]\n")})
	if err != nil || len(c.Clients) != 3 || c.Clients[2].File() != "clients.d/west.yaml" {
		t.Fatalf("added: %v", err)
	}
	if _, err := LoadOverlay(path, Overlay{west: []byte("clients: [{uri: \"spiffe://x/west\", clusters: [east]}]\n")}); err == nil {
		t.Fatal("a taken cluster in the overlay must be rejected")
	}
	// replaced and absent
	c, err = LoadOverlay(path, Overlay{east: []byte("clients: [{uri: \"spiffe://x/east\", clusters: [other]}]\n")})
	if err != nil || len(c.Clients) != 2 || c.Clients[1].Clusters[0] != "other" {
		t.Fatalf("replaced: %v", err)
	}
	c, err = LoadOverlay(path, Overlay{east: nil})
	if err != nil || len(c.Clients) != 1 {
		t.Fatalf("absent: %v", err)
	}
	// outside the patterns: not read
	c, err = LoadOverlay(path, Overlay{filepath.Join(dir, "elsewhere.yaml"): []byte("clients: [{uri: \"spiffe://x/w\", clusters: [w]}]\n")})
	if err != nil || len(c.Clients) != 2 {
		t.Fatalf("outside the patterns: %v", err)
	}
	if _, err := os.Stat(west); err == nil {
		t.Fatal("the overlay must not touch the disk")
	}
}

func TestStamp(t *testing.T) {
	path := tree(t, map[string]string{"config.yaml": withInclude, "clients.d/east.yaml": "clients: []\n"})
	dir := filepath.Dir(path)
	last := Stamp(path)
	changed := func(what string) {
		t.Helper()
		now := Stamp(path)
		if now == last {
			t.Fatalf("%s: the stamp did not change", what)
		}
		if again := Stamp(path); again != now {
			t.Fatalf("%s: the stamp is not stable", what)
		}
		last = now
	}
	write := func(name, body string, age time.Duration) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		// an explicit mtime: the test does not depend on the clock resolution
		mt := time.Now().Add(age)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	write("clients.d/west.yaml", "clients: []\n", time.Second)
	changed("a file added")
	write("clients.d/west.yaml", "clients: []\n", 2*time.Second)
	changed("a file rewritten with the same size")
	write("clients.d/west.yaml", "clients: [ ]\n", 2*time.Second)
	changed("a file of another size")
	// the same size and the same modification time, another content (the
	// file system clock did not move): noticed by the content
	west := filepath.Join(dir, "clients.d", "west.yaml")
	fi, err := os.Stat(west)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(west, []byte("clients:  []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(west, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	changed("a file rewritten in place, same size and modification time")
	if err := os.Remove(filepath.Join(dir, "clients.d", "east.yaml")); err != nil {
		t.Fatal(err)
	}
	changed("a file removed")
	write("clients.d/notes.txt", "x", time.Second)
	if Stamp(path) != last {
		t.Fatal("a file outside the patterns changed the stamp")
	}
	write("config.yaml", minimal, time.Second)
	changed("the main file (include removed)")
	write("clients.d/west.yaml", "clients: [  ]\n", 3*time.Second)
	if Stamp(path) != last {
		t.Fatal("a file that is no longer included changed the stamp")
	}
	// a broken or missing main file still has a stamp
	write("config.yaml", "include: [\n", 2*time.Second)
	changed("a broken main file")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	changed("a missing main file")
}

func TestClientFile(t *testing.T) {
	pin := "sha256:" + strings.Repeat("A", 43) + "="
	b, err := ClientFile(Client{Name: "east", PublicKeySHA256: []string{pin}, Clusters: []string{"east"}, MaxSlots: 12}, []string{"203.0.113.7/32"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "uri") || strings.Contains(s, "cn:") || !strings.Contains(s, "max_slots: 12") {
		t.Fatalf("file:\n%s", s)
	}
	main := "server: {name: vpn1}\ntls: {mode: pinned, cert_file: /a, key_file: /b}\ninclude: [\"clients.d/*.yaml\"]\n"
	path := tree(t, map[string]string{"config.yaml": main, "clients.d/east.yaml": string(b)})
	c, err := Load(path)
	if err != nil {
		t.Fatalf("the written file does not load: %v", err)
	}
	if cl := c.Clients[0]; cl.Name != "east" || cl.MaxSlots != 12 || len(cl.Pins()) != 1 || len(c.Sources) != 0 ||
		len(cl.Sources) != 1 || cl.Sources[0] != "203.0.113.7/32" {
		t.Fatalf("%+v", cl)
	}
	// The sources are the client's own: its key is accepted from them only.
	if in, out := netip.MustParseAddr("203.0.113.7"), netip.MustParseAddr("203.0.113.8"); !c.SourceAllowed(in) ||
		!c.ClientSourceAllowed(c.Clients[0], in) || c.SourceAllowed(out) || c.ClientSourceAllowed(c.Clients[0], out) {
		t.Fatal("the sources of the written file are not the client's own")
	}
	// without a limit and without sources the keys are absent
	b, _ = ClientFile(Client{URI: "spiffe://x/east", Name: "east", Clusters: []string{"east"}}, nil)
	if s := string(b); strings.Contains(s, "max_slots") || strings.Contains(s, "allowed_sources") || strings.Contains(s, "public_key_sha256") {
		t.Fatalf("file:\n%s", s)
	}
}

// clients[].allowed_sources: the connection filter admits the addresses of
// every client, a request is accepted only from the addresses of its client.
func TestClientSources(t *testing.T) {
	main := "server: {name: vpn1}\ntls: {mode: ca, cert_file: /a, key_file: /b, client_ca_file: /c}\n" +
		"clients:\n" +
		"  - {uri: \"spiffe://x/a\", clusters: [a], allowed_sources: [198.51.100.0/24, \"2001:db8::/32\"]}\n" +
		"  - {uri: \"spiffe://x/b\", clusters: [b], allowed_sources: [192.0.2.7/32]}\n" +
		"  - {uri: \"spiffe://x/c\", clusters: [c]}\n" +
		"allowed_sources: [203.0.113.0/24]\n"
	c, err := Parse([]byte(main))
	if err != nil {
		t.Fatal(err)
	}
	a, b, common := c.Clients[0], c.Clients[1], c.Clients[2]
	for _, tc := range []struct {
		addr             string
		listener         bool
		forA, forB, forC bool
	}{
		{"198.51.100.9", true, true, false, false},
		{"::ffff:198.51.100.9", true, true, false, false},
		{"2001:db8::1", true, true, false, false},
		{"192.0.2.7", true, false, true, false},
		{"203.0.113.5", true, false, false, true},
		{"192.0.2.8", false, false, false, false},
	} {
		ad := netip.MustParseAddr(tc.addr)
		if c.SourceAllowed(ad) != tc.listener || c.ClientSourceAllowed(a, ad) != tc.forA ||
			c.ClientSourceAllowed(b, ad) != tc.forB || c.ClientSourceAllowed(common, ad) != tc.forC {
			t.Errorf("%s: listener %v, a %v, b %v, common %v", tc.addr, c.SourceAllowed(ad),
				c.ClientSourceAllowed(a, ad), c.ClientSourceAllowed(b, ad), c.ClientSourceAllowed(common, ad))
		}
	}
	// A bad CIDR names the client; the common list may be empty only when
	// every client has its own.
	_, err = Parse([]byte(strings.Replace(main, "192.0.2.7/32", "nope", 1)))
	if err == nil || !strings.Contains(err.Error(), `clients[1].allowed_sources: "nope" is not a CIDR`) {
		t.Fatalf("bad CIDR: %v", err)
	}
	if _, err := Parse([]byte(strings.Replace(main, "allowed_sources: [203.0.113.0/24]\n", "", 1))); err == nil ||
		!strings.Contains(err.Error(), "allowed_sources: at least one CIDR") {
		t.Fatalf("no common list with a client that needs it: %v", err)
	}
	own := strings.Replace(strings.Replace(main, "allowed_sources: [203.0.113.0/24]\n", "", 1), "clusters: [c]}", "clusters: [c], allowed_sources: [203.0.113.1/32]}", 1)
	if _, err := Parse([]byte(own)); err != nil {
		t.Fatalf("every client has its own list: %v", err)
	}
	// Unlimited: several clients, some without max_slots.
	if got := strings.Join(c.Unlimited(), ","); got != "spiffe://x/a,spiffe://x/b,spiffe://x/c" {
		t.Fatalf("unlimited: %s", got)
	}
	limited, err := Parse([]byte(strings.ReplaceAll(main, "clusters: [", "max_slots: 3, clusters: [")))
	if err != nil || len(limited.Unlimited()) != 0 {
		t.Fatalf("every client limited: %v %v", limited.Unlimited(), err)
	}
	single := "server: {name: vpn1}\ntls: {mode: ca, cert_file: /a, key_file: /b, client_ca_file: /c}\nclients: [{uri: \"spiffe://x/a\", clusters: [a]}]\nallowed_sources: [203.0.113.0/24]\n"
	if one, err := Parse([]byte(single)); err != nil || len(one.Unlimited()) != 0 {
		t.Fatalf("one client: %v", err)
	}
}
