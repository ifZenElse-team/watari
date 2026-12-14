package main

import (
	"bytes"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ifZenElse-team/watari/bannin/internal/config"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
	"github.com/ifZenElse-team/watari/bannin/internal/seen"
)

// testPin is a fingerprint in hex form made of one letter (A…F).
func testPin(c string) string { return "sha256:" + strings.Repeat(strings.ToLower(c), 64) }

// pinnedConfig writes a pinned-mode config with one client in the main file
// and returns its path; include — with the line that reads clients.d.
func pinnedConfig(t *testing.T, include bool) string {
	t.Helper()
	dir := t.TempDir()
	body := `
server: {name: vpn-test}
state: {dir: ` + filepath.Join(dir, "state") + `}
tls: {mode: pinned, cert_file: /x, key_file: /x}
clients:
  - {name: demo-controller, public_key_sha256: ["` + testPin("A") + `"], clusters: [demo]}
allowed_sources: [203.0.113.0/24]
`
	if include {
		body += includeLine + "\n"
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// bannin runs the command with -lang en and returns the exit code and both streams.
func bannin(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(append([]string{"-lang", "en"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

// dirFiles lists a directory (nil when it does not exist).
func dirFiles(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func TestClientAdd(t *testing.T) {
	cfg := pinnedConfig(t, true)
	dir := filepath.Join(filepath.Dir(cfg), "clients.d")
	east := filepath.Join(dir, "east.yaml")

	code, out, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"),
		"-cluster", "east-egress-egress", "-max-slots", "12", "-source", "198.51.100.7/32")
	if code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	if !strings.Contains(out, east) || !strings.Contains(out, "applies the change by itself") || !strings.Contains(out, "max_slots: 12") {
		t.Fatalf("output:\n%s", out)
	}
	if st, err := os.Stat(east); err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("file mode: %v %v", st, err)
	}
	if st, err := os.Stat(dir); err != nil || st.Mode().Perm() != 0o750 {
		t.Fatalf("directory mode: %v %v", st, err)
	}
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatalf("the config with the new file: %v", err)
	}
	cl := c.Clients[1]
	if cl.Name != "east" || cl.File() != "clients.d/east.yaml" || cl.MaxSlots != 12 || cl.Clusters[0] != "east-egress-egress" ||
		cl.PublicKeySHA256[0] != testPin("B") || len(c.Sources) != 1 || len(cl.Sources) != 1 || cl.Sources[0] != "198.51.100.7/32" {
		t.Fatalf("%+v %v", cl, c.Sources)
	}
	before, _ := os.ReadFile(east)

	// refusals: the normal validation messages, nothing written
	refused := map[string]struct {
		args []string
		want string
	}{
		"taken cluster":        {[]string{"-name", "west", "-key", testPin("C"), "-cluster", "east-egress-egress"}, "clients.d/west.yaml: clients[0].clusters: east-egress-egress is already in clients[0] of clients.d/east.yaml"},
		"cluster of the main":  {[]string{"-name", "west", "-key", testPin("C"), "-cluster", "demo"}, "is already in clients[0] of config.yaml"},
		"duplicate key":        {[]string{"-name", "west", "-key", testPin("A"), "-cluster", "west"}, "clients.d/west.yaml: clients[0].public_key_sha256"},
		"bad fingerprint":      {[]string{"-name", "west", "-key", "sha256:zz", "-cluster", "west"}, "clients.d/west.yaml: clients[0].public_key_sha256"},
		"bad CIDR":             {[]string{"-name", "west", "-key", testPin("C"), "-cluster", "west", "-source", "nope"}, `clients.d/west.yaml: clients[0].allowed_sources: "nope" is not a CIDR`},
		"bad cluster":          {[]string{"-name", "west", "-key", testPin("C"), "-cluster", "West_1"}, "clients.d/west.yaml: clients[0].clusters"},
		"uri in pinned mode":   {[]string{"-name", "west", "-uri", "spiffe://example/west", "-cluster", "west"}, "uri and cn are not used in pinned mode"},
		"name of another file": {[]string{"-name", "demo-controller", "-key", testPin("C"), "-cluster", "west"}, "duplicate name demo-controller"},
		"exists":               {[]string{"-name", "east", "-key", testPin("B"), "-cluster", "other"}, "already exists; add -update"},
	}
	for name, tc := range refused {
		code, out, errs := bannin(t, append([]string{"client", "add", "-config", cfg}, tc.args...)...)
		if code != 1 || !strings.Contains(errs, tc.want) || out != "" {
			t.Errorf("%s: code %d, stdout %q, stderr %q", name, code, out, errs)
		}
		if got := dirFiles(t, dir); len(got) != 1 || got[0] != "east.yaml" {
			t.Fatalf("%s: files %v", name, got)
		}
		if now, _ := os.ReadFile(east); !bytes.Equal(now, before) {
			t.Fatalf("%s: the existing file was changed", name)
		}
	}

	// usage errors
	for name, args := range map[string][]string{
		"upper case":       {"-name", "East", "-key", testPin("C"), "-cluster", "x"},
		"path":             {"-name", "../east", "-key", testPin("C"), "-cluster", "x"},
		"dot":              {"-name", "east.yaml", "-key", testPin("C"), "-cluster", "x"},
		"too long":         {"-name", strings.Repeat("a", 41), "-key", testPin("C"), "-cluster", "x"},
		"no name":          {"-key", testPin("C"), "-cluster", "x"},
		"no cluster":       {"-name", "west", "-key", testPin("C")},
		"no identity":      {"-name", "west", "-cluster", "x"},
		"positional":       {"-name", "west", "-key", testPin("C"), "-cluster", "x", "extra"},
		"unknown flag":     {"-name", "west", "-key", testPin("C"), "-cluster", "x", "-nope"},
		"no subcommand":    nil,
		"bad max-slots":    {"-name", "west", "-key", testPin("C"), "-cluster", "x", "-max-slots", "many"},
		"wrong subcommand": {"-name", "west"},
	} {
		full := append([]string{"client", "add", "-config", cfg}, args...)
		switch name {
		case "no subcommand":
			full = []string{"client"}
		case "wrong subcommand":
			full = []string{"client", "register", "-name", "west"}
		}
		if code, _, errs := bannin(t, full...); code != 2 || errs == "" {
			t.Errorf("%s: code %d, stderr %q", name, code, errs)
		}
	}
	if got := dirFiles(t, dir); len(got) != 1 {
		t.Fatalf("files after the refusals: %v", got)
	}

	// -update replaces the file (its own cluster and key are not a conflict);
	// two keys while one is rotated
	code, out, errs = bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-key", testPin("D"),
		"-cluster", "east-egress-egress", "-cluster", "east-2", "-update")
	if code != 0 || !strings.Contains(out, "replaced "+east) {
		t.Fatalf("-update: %d %s %s", code, out, errs)
	}
	c, err = config.Load(cfg)
	if err != nil || len(c.Clients) != 2 || len(c.Clients[1].Pins()) != 2 || len(c.Clients[1].Clusters) != 2 || c.Clients[1].MaxSlots != 0 || len(c.Sources) != 1 {
		t.Fatalf("after -update: %v %+v", err, c)
	}
	// -update of a client that does not exist yet simply writes it
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "west", "-key", testPin("C"), "-cluster", "west", "-update"); code != 0 {
		t.Fatalf("-update of a new client: %d %s", code, errs)
	}
	if got := dirFiles(t, dir); len(got) != 2 {
		t.Fatalf("files (no temporary ones): %v", got)
	}
}

func TestClientAddWithoutInclude(t *testing.T) {
	cfg := pinnedConfig(t, false)
	code, out, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east")
	if code != 1 || out != "" || !strings.Contains(errs, "include: [clients.d/*.yaml]") || !strings.Contains(errs, cfg) {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errs)
	}
	if got := dirFiles(t, filepath.Dir(cfg)); len(got) != 1 {
		t.Fatalf("something was written: %v", got)
	}
	before, _ := os.ReadFile(cfg)
	// the line from the message makes it work; the config itself is never edited
	if err := os.WriteFile(cfg, append(before, []byte(includeLine+"\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east"); code != 0 {
		t.Fatalf("with the line: %d %s", code, errs)
	}
	// a broken main config: its own errors, nothing written
	if err := os.WriteFile(cfg, append(before, []byte(includeLine+"\nread_only: maybe\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "west", "-key", testPin("C"), "-cluster", "west"); code != 1 || !strings.Contains(errs, "nothing was changed") {
		t.Fatalf("broken main config: %d %s", code, errs)
	}
	if code, _, _ := bannin(t, "client", "add", "-config", filepath.Join(filepath.Dir(cfg), "missing.yaml"), "-name", "west", "-key", testPin("C"), "-cluster", "west"); code != 1 {
		t.Fatalf("missing main config: %d", code)
	}
	if got := dirFiles(t, filepath.Join(filepath.Dir(cfg), "clients.d")); len(got) != 1 {
		t.Fatalf("files: %v", got)
	}
}

func TestClientAddPermission(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may write anywhere")
	}
	cfg := pinnedConfig(t, true)
	dir := filepath.Join(filepath.Dir(cfg), "clients.d")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) // #nosec G302 -- a test directory, so that it can be removed
	code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east")
	if code != 1 || !strings.Contains(errs, "permission denied") || !strings.Contains(errs, "root") {
		t.Fatalf("code %d, stderr %q", code, errs)
	}
}

// clientEnv is cliEnv (ca mode, a fake server, slots) with a named client
// in the main file and the include line.
func clientEnv(t *testing.T, slots ...string) (cfg string, fk *fake.Container) {
	t.Helper()
	cfg, fk = cliEnv(t, slots...)
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(string(b), `{uri: "spiffe://example/one"`, `{name: one, uri: "spiffe://example/one"`, 1) + includeLine + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfg, fk
}

func TestClientList(t *testing.T) {
	cfg, _ := clientEnv(t, "one/egress-0", "three/egress-0", "three/egress-1", "three-b/egress-0")
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "three", "-uri", "spiffe://example/three",
		"-cluster", "three", "-cluster", "three-b", "-max-slots", "5"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	code, out, errs := bannin(t, "client", "list", "-config", cfg)
	if code != 0 || errs != "" {
		t.Fatalf("list: %d %s", code, errs)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 5 || !strings.HasPrefix(lines[0], "NAME") || !strings.Contains(lines[4], "not written the list yet") {
		t.Fatalf("table:\n%s", out)
	}
	for i, want := range [][]string{
		{"one", "one", "1", "-", "-", "config.yaml", "spiffe://example/one"},
		{"-", "two", "0", "-", "-", "config.yaml", "spiffe://example/two"},
		{"three", "three,three-b", "3", "5", "-", "clients.d/three.yaml", "spiffe://example/three"},
	} {
		if got := strings.Fields(lines[i+1]); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("row %d: %q, want %q", i, got, want)
		}
	}
	code, out, _ = bannin(t, "client", "list", "-config", cfg, "-json")
	var doc struct {
		Config  string `json:"config"`
		Clients []struct {
			Name     string   `json:"name"`
			URI      string   `json:"uri"`
			Clusters []string `json:"clusters"`
			MaxSlots int      `json:"max_slots"`
			Slots    *int     `json:"slots"`
			File     string   `json:"file"`
			Managed  bool     `json:"managed"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(out), &doc); code != 0 || err != nil {
		t.Fatalf("-json: %d %v\n%s", code, err, out)
	}
	if len(doc.Clients) != 3 || doc.Config != cfg {
		t.Fatalf("%+v", doc)
	}
	if c := doc.Clients[2]; c.Name != "three" || c.URI != "spiffe://example/three" || len(c.Clusters) != 2 || c.MaxSlots != 5 ||
		c.Slots == nil || *c.Slots != 3 || c.File != "clients.d/three.yaml" || !c.Managed {
		t.Fatalf("%+v", c)
	}
	if c := doc.Clients[0]; c.Managed || c.File != "config.yaml" || c.Slots == nil || *c.Slots != 1 {
		t.Fatalf("%+v", c)
	}
	// a hand-written file in clients.d with another name inside is listed, not managed by name
	hand := filepath.Join(filepath.Dir(cfg), "clients.d", "Hand_Written.yaml")
	if err := os.WriteFile(hand, []byte("clients: [{name: four, uri: \"spiffe://example/four\", clusters: [four]}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := bannin(t, "client", "list", "-config", cfg); code != 0 || !strings.Contains(out, "clients.d/Hand_Written.yaml") {
		t.Fatalf("hand-written file: %d\n%s", code, out)
	}
	// an unreadable state: the clients are still listed, the number is unknown
	if err := os.WriteFile(filepath.Join(filepath.Dir(cfg), "state", "state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs = bannin(t, "client", "list", "-config", cfg)
	if code != 0 || !strings.Contains(out, "three,three-b  ?") || !strings.Contains(errs, "the number of slots is unknown") {
		t.Fatalf("unreadable state: %d\n%s\n%s", code, out, errs)
	}
	if code, out, _ := bannin(t, "client", "list", "-config", cfg, "-json"); code != 0 || !strings.Contains(out, `"slots": null`) {
		t.Fatalf("unreadable state, -json: %d\n%s", code, out)
	}
	// a broken included file is reported by list and by check
	if err := os.WriteFile(hand, []byte("peers: {max_slots: 1}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := bannin(t, "client", "list", "-config", cfg); code != 1 || !strings.Contains(errs, "clients.d/Hand_Written.yaml") {
		t.Fatalf("broken included file: %d %s", code, errs)
	}
	if code, out, _ := bannin(t, "check", "-config", cfg); code != 1 || !strings.Contains(out, "FAIL") || !strings.Contains(out, "clients.d/Hand_Written.yaml") {
		t.Fatalf("check with a broken included file: %d %s", code, out)
	}
}

func TestClientRemove(t *testing.T) {
	cfg, fk := clientEnv(t, "one/egress-0", "three/egress-0", "three/egress-1")
	dir := filepath.Join(filepath.Dir(cfg), "clients.d")
	file := filepath.Join(dir, "three.yaml")
	add := func() {
		t.Helper()
		if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "three", "-uri", "spiffe://example/three", "-cluster", "three"); code != 0 {
			t.Fatalf("add: %d %s", code, errs)
		}
	}
	slots := func() string {
		t.Helper()
		code, out, errs := bannin(t, "list", "-config", cfg, "-no-live")
		if code != 0 {
			t.Fatalf("list: %d %s", code, errs)
		}
		return out
	}
	add()
	before := slots()

	// refusals: nothing removed, no slot touched
	hand := filepath.Join(dir, "by-hand.yaml")
	if err := os.WriteFile(hand, []byte("clients: [{name: four, uri: \"spiffe://example/four\", clusters: [four]}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		args []string
		code int
		want string
	}{
		"client of the main config":  {[]string{"one"}, 1, "client one is defined in " + cfg},
		"client of another file":     {[]string{"four"}, 1, "client four is defined in " + hand},
		"unknown":                    {[]string{"nope"}, 1, "no client nope"},
		"-delete-slots without -yes": {[]string{"three", "-delete-slots"}, 2, "add -yes"},
		"-delete-slots first":        {[]string{"-delete-slots", "three"}, 2, "add -yes"},
		"no name":                    {nil, 2, "bannin client remove"},
		"two names":                  {[]string{"three", "one"}, 2, "bannin client remove"},
		"bad name":                   {[]string{"../config"}, 2, "client name"},
	} {
		code, out, errs := bannin(t, append([]string{"client", "remove", "-config", cfg}, tc.args...)...)
		if code != tc.code || !strings.Contains(errs, tc.want) || out != "" {
			t.Errorf("%s: code %d, stdout %q, stderr %q", name, code, out, errs)
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("%s: the file is gone", name)
		}
		if got := slots(); got != before {
			t.Fatalf("%s changed the slots:\n%s", name, got)
		}
	}
	if err := os.Remove(hand); err != nil {
		t.Fatal(err)
	}

	// without -delete-slots: the file goes, the slots stay and the output says how to delete them
	code, out, errs := bannin(t, "client", "remove", "three", "-config", cfg)
	if code != 0 {
		t.Fatalf("remove: %d %s", code, errs)
	}
	if !strings.Contains(out, "removed "+file) || !strings.Contains(out, "cluster three: 2 slot(s) stay") ||
		!strings.Contains(out, "bannin delete -cluster three -yes") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the file is still there")
	}
	if got := slots(); got != before {
		t.Fatalf("the slots changed:\n%s", got)
	}
	if c, err := config.Load(cfg); err != nil || len(c.Clients) != 2 {
		t.Fatalf("the config after the removal: %v", err)
	}

	// with -delete-slots -yes: the file goes first, the service is waited
	// for, and only then the slots of the client's clusters are deleted — a
	// controller that is still running cannot register them again.
	add()
	prevReloads, prevEvery := serviceReloads, reloadPollEvery
	t.Cleanup(func() { serviceReloads, reloadPollEvery = prevReloads, prevEvery })
	reloadPollEvery = time.Millisecond
	asked := 0
	serviceReloads = func(string) (int, bool) {
		asked++
		if _, err := os.Stat(file); err != nil && asked > 3 {
			return 8, true // the service has reloaded without the file
		}
		return 7, true
	}
	var early []string
	fk.AfterRun = func(argv []string) {
		if _, err := os.Stat(file); err == nil || asked <= 3 {
			early = append(early, strings.Join(argv, " "))
		}
	}
	code, out, errs = bannin(t, "client", "remove", "-config", cfg, "-delete-slots", "-yes", "three")
	fk.AfterRun = nil
	if len(early) > 0 {
		t.Fatalf("the server was touched before the client was removed and the service reloaded: %q", early)
	}
	if asked <= 3 || !strings.Contains(out, "waiting for the service") || strings.Contains(errs, "did not apply") {
		t.Fatalf("no wait for the service: asked %d\n%s\n%s", asked, out, errs)
	}
	if code != 0 {
		t.Fatalf("remove -delete-slots: %d %s %s", code, out, errs)
	}
	if !strings.Contains(out, "three/egress-0: deleted") || !strings.Contains(out, "three/egress-1: deleted") ||
		strings.Contains(out, "one/") || strings.Contains(out, "stay") || !strings.Contains(out, "removed "+file) {
		t.Fatalf("output:\n%s", out)
	}
	if strings.Index(out, "three/egress-0: deleted") < strings.Index(out, "removed "+file) {
		t.Fatalf("the slots are deleted before the file is removed:\n%s", out)
	}
	if got := slots(); strings.Contains(got, "three/") || !strings.Contains(got, "one/egress-0") {
		t.Fatalf("slots after the removal:\n%s", got)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the file is still there")
	}
	// the server: the human client and the slot of the other cluster remain
	if n := strings.Count(fk.File(fake.ConfPath), "[Peer]"); n != 2 {
		t.Fatalf("[Peer] sections on the server: %d\n%s", n, fk.File(fake.ConfPath))
	}
	if u := fk.UnknownCalls(); len(u) > 0 {
		t.Fatalf("commands outside the container interface: %q", u)
	}
	// the service is not running (nothing answers on the local port): no wait
	add()
	serviceReloads = prevReloads // nothing answers: no wait
	if code, out, errs := bannin(t, "client", "remove", "-config", cfg, "-delete-slots", "-yes", "three"); code != 0 ||
		strings.Contains(out, "waiting") || strings.Contains(errs, "did not apply") {
		t.Fatalf("service not running: %d\n%s\n%s", code, out, errs)
	}
	// a client without slots: no warning
	add()
	if code, out, _ := bannin(t, "client", "remove", "-config", cfg, "three"); code != 0 || strings.Contains(out, "bannin delete") {
		t.Fatalf("no slots: %d\n%s", code, out)
	}
}

// A removal that would leave the configuration invalid is refused: here the
// file holds the only common allowed_sources that a client of the main file
// relies on. The last client itself may go: an agent without clients is valid.
func TestClientRemoveWouldBreak(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	body := "server: {name: vpn-test}\nstate: {dir: " + filepath.Join(dir, "state") + "}\ntls: {mode: pinned, cert_file: /x, key_file: /x}\n" + includeLine + "\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// without any source a client is refused; with its own one it is fine
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east"); code != 1 || !strings.Contains(errs, "allowed_sources") {
		t.Fatalf("add without sources: %d %s", code, errs)
	}
	if code, _, errs := bannin(t, "client", "add", "-config", cfg, "-name", "east", "-key", testPin("B"), "-cluster", "east", "-source", "203.0.113.0/24"); code != 0 {
		t.Fatalf("add: %d %s", code, errs)
	}
	if code, _, errs := bannin(t, "client", "remove", "-config", cfg, "east"); code != 0 {
		t.Fatalf("remove the last client: %d %s", code, errs)
	}
	// a client of the main file that relies on the common sources of an included file
	if err := os.WriteFile(cfg, []byte(body+"clients: [{name: main, public_key_sha256: [\""+testPin("C")+"\"], clusters: [main]}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(dir, "clients.d", "east.yaml")
	if err := os.WriteFile(common, []byte("clients: [{name: east, public_key_sha256: [\""+testPin("B")+"\"], clusters: [east]}]\nallowed_sources: [203.0.113.0/24]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := bannin(t, "client", "remove", "-config", cfg, "east")
	if code != 1 || out != "" || !strings.Contains(errs, "allowed_sources: at least one CIDR") || !strings.Contains(errs, "nothing was removed") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errs)
	}
	if _, err := os.Stat(common); err != nil {
		t.Fatal("the file is gone")
	}
	// a file the config does not read: left to the administrator
	if err := os.WriteFile(cfg, []byte(body[:len(body)-len(includeLine)-1]+"clients: [{name: main, public_key_sha256: [\""+testPin("C")+"\"], clusters: [main]}]\nallowed_sources: [203.0.113.0/24]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := bannin(t, "client", "remove", "-config", cfg, "east"); code != 1 || !strings.Contains(errs, "is not read by the config") {
		t.Fatalf("not included: %d %s", code, errs)
	}
	if code, out, _ := bannin(t, "check", "-config", cfg); code != 1 || !strings.Contains(out, "WARN") || !strings.Contains(out, includeLine) {
		t.Fatalf("check must warn about client files that are not read: %d\n%s", code, out)
	}
}

// -lang and -config are found after the subcommand.
func TestClientLanguage(t *testing.T) {
	cfg := pinnedConfig(t, true)
	var out, errb bytes.Buffer
	if code := run([]string{"client", "list", "-lang", "ru", "-config", cfg}, &out, &errb); code != 0 {
		t.Fatalf("%d %s", code, errb.String())
	}
	en := run([]string{"client", "list", "-lang", "en", "-config", cfg}, &errb, &errb)
	if en != 0 || strings.HasPrefix(out.String(), "NAME") || !strings.Contains(out.String(), "demo-controller") {
		t.Fatalf("Russian header expected:\n%s", out.String())
	}
	// the language of the config file
	b, _ := os.ReadFile(cfg)
	if err := os.WriteFile(cfg, append(b, []byte("language: ru\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	withEnv(t, nil)
	out.Reset()
	if code := run([]string{"client", "list", "-config", cfg}, &out, &errb); code != 0 || strings.HasPrefix(out.String(), "NAME") {
		t.Fatalf("the config language is not used: %d\n%s", code, out.String())
	}
}

// #52: the agent logs no successful read, so a person could not tell
// whether a cluster that only reads reaches the agent at all. `bannin
// client list` shows when each client last reached it and from where (the
// list the service writes); `bannin check` warns about a client holding
// slots that has not for longer than a quarter of peers.lease_ttl.
func TestClientLastSeen(t *testing.T) {
	cfg, _ := clientEnv(t, "one/egress-0", "two/egress-0")
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	rec := seen.NewRecorder(c.State.Dir, nil)
	f := seen.File{Since: now.Add(-7 * time.Hour), Clients: []seen.Client{
		{Identity: "spiffe://example/one", Name: "one", Source: netip.MustParseAddr("198.51.100.7"), LastSeen: now.Add(-time.Minute), FirstSeen: now.Add(-7 * time.Hour)},
	}}
	rec.Now = func() time.Time { return now }
	rec.Restore(f)
	if err := rec.Sync(); err != nil {
		t.Fatal(err)
	}
	code, out, errs := bannin(t, "client", "list", "-config", cfg)
	if code != 0 || !strings.Contains(out, fmtUTC(now.Add(-time.Minute))+" 198.51.100.7") || !strings.Contains(out, "kept since "+fmtUTC(now.Add(-7*time.Hour))) {
		t.Fatalf("list: %d\n%s%s", code, out, errs)
	}
	_, out, _ = bannin(t, "client", "list", "-config", cfg, "-json")
	var doc struct {
		SeenSince time.Time `json:"seen_since"`
		Clients   []struct {
			LastSeen   *time.Time `json:"last_seen"`
			LastSource string     `json:"last_source"`
		} `json:"clients"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || len(doc.Clients) != 2 || doc.Clients[0].LastSeen == nil ||
		!doc.Clients[0].LastSeen.Equal(now.Add(-time.Minute)) || doc.Clients[0].LastSource != "198.51.100.7" ||
		doc.Clients[1].LastSeen != nil || !doc.SeenSince.Equal(now.Add(-7*time.Hour)) {
		t.Fatalf("-json: %v\n%s", err, out)
	}

	// two holds a slot and has not come since the list is kept (7 h, more
	// than a quarter of the 24 h lease); one came a minute ago.
	_, out, _ = bannin(t, "check", "-config", cfg)
	if !strings.Contains(out, "WARN  client spiffe://example/two holds 1 slot(s) and has not reached the agent since "+fmtUTC(now.Add(-7*time.Hour))) ||
		strings.Contains(out, "client one holds") {
		t.Fatalf("check:\n%s", out)
	}
	f.Clients = append(f.Clients, seen.Client{Identity: "spiffe://example/two", Source: netip.MustParseAddr("192.0.2.9"), LastSeen: now.Add(-5 * time.Hour)})
	rec = seen.NewRecorder(c.State.Dir, nil)
	rec.Now = func() time.Time { return now }
	rec.Restore(f)
	if err := rec.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, out, _ = bannin(t, "check", "-config", cfg); !strings.Contains(out, "OK    clients holding slots: 2, each reached the agent within 6h0m0s") {
		t.Fatalf("check, all seen:\n%s", out)
	}
	f.Clients[1].LastSeen = now.Add(-7 * time.Hour)
	rec = seen.NewRecorder(c.State.Dir, nil)
	rec.Now = func() time.Time { return now }
	rec.Restore(f)
	if err := rec.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, out, _ = bannin(t, "check", "-config", cfg); !strings.Contains(out, "has not reached the agent since "+fmtUTC(now.Add(-7*time.Hour))+" (from 192.0.2.9), longer than 6h0m0s") {
		t.Fatalf("check, two late:\n%s", out)
	}
}
