package host_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ifZenElse-team/watari/bannin/internal/host"
	"github.com/ifZenElse-team/watari/bannin/internal/host/fake"
)

type recorder struct {
	calls  [][]string
	stdins [][]byte
	out    []byte
	err    error
}

func (r *recorder) Run(_ context.Context, argv []string, stdin []byte) ([]byte, error) {
	r.calls = append(r.calls, slices.Clone(argv))
	r.stdins = append(r.stdins, stdin)
	return r.out, r.err
}

func TestDockerArgv(t *testing.T) {
	r := &recorder{}
	d := &host.Docker{Exec: r, DockerCmd: "/usr/bin/docker", Container: "amnezia-awg2", Interface: "awg0", AWGCmd: "awg"}
	ctx := context.Background()
	_, pub := fake.GenKey()
	psk := fake.GenPSK()
	a := netip.MustParseAddr("10.8.1.5")
	_ = d.SetPeer(ctx, pub, psk, a)
	_ = d.SetPeer(ctx, pub, "", a)
	_ = d.RemovePeer(ctx, pub)
	_, _ = d.ReadFile(ctx, "/opt/amnezia/awg/awg0.conf")
	_ = d.WriteFile(ctx, "/opt/amnezia/awg/awg0.conf", []byte("x"), host.AbsentSHA)
	_, _ = d.Dump(ctx)
	want := [][]string{
		{"/usr/bin/docker", "exec", "-i", "amnezia-awg2", "awg", "set", "awg0", "peer", pub, "preshared-key", "/dev/stdin", "allowed-ips", "10.8.1.5/32"},
		{"/usr/bin/docker", "exec", "amnezia-awg2", "awg", "set", "awg0", "peer", pub, "preshared-key", "/dev/null", "allowed-ips", "10.8.1.5/32"},
		{"/usr/bin/docker", "exec", "amnezia-awg2", "awg", "set", "awg0", "peer", pub, "remove"},
		{"/usr/bin/docker", "exec", "amnezia-awg2", "sh", "-c", host.ReadScript, "sh", "/opt/amnezia/awg/awg0.conf"},
		{"/usr/bin/docker", "exec", "-i", "amnezia-awg2", "sh", "-c", host.WriteScript, "sh", "/opt/amnezia/awg/awg0.conf", "absent",
			"2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881"}, // sha256("x")
		{"/usr/bin/docker", "exec", "amnezia-awg2", "awg", "show", "awg0", "dump"},
	}
	if len(r.calls) != len(want) {
		t.Fatalf("calls: %d", len(r.calls))
	}
	for i := range want {
		if !slices.Equal(r.calls[i], want[i]) {
			t.Errorf("call %d:\n%q\nwant\n%q", i, r.calls[i], want[i])
		}
	}
	// PSK only via stdin, never in arguments
	if string(r.stdins[0]) != psk+"\n" {
		t.Fatal("PSK was not passed via stdin")
	}
	for _, c := range r.calls {
		for _, arg := range c {
			if arg == psk {
				t.Fatal("PSK in command arguments")
			}
		}
	}
}

func TestDockerRejectsBadInput(t *testing.T) {
	r := &recorder{}
	d := &host.Docker{Exec: r, DockerCmd: "docker", Container: "amnezia-awg2", Interface: "awg0", AWGCmd: "awg"}
	ctx := context.Background()
	_, pub := fake.GenKey()
	a := netip.MustParseAddr("10.8.1.5")
	for _, bad := range []string{"", "-h", "$(reboot)", pub + " ", pub[:43], "x\n" + pub} {
		if err := d.SetPeer(ctx, bad, "", a); err == nil {
			t.Errorf("key %q accepted", bad)
		}
		if err := d.RemovePeer(ctx, bad); err == nil {
			t.Errorf("key %q accepted (remove)", bad)
		}
		if bad != "" {
			if err := d.SetPeer(ctx, pub, bad, a); err == nil {
				t.Errorf("PSK %q accepted", bad)
			}
		}
	}
	if err := d.SetPeer(ctx, pub, "", netip.MustParseAddr("::1")); err == nil {
		t.Error("IPv6 address accepted")
	}
	for _, p := range []string{"relative", "/a/../etc/shadow", "/a b", "/a;b", "/a/", "//a", "/a\n"} {
		if _, err := d.ReadFile(ctx, p); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
	if err := d.WriteFile(ctx, "/a", nil, "; rm -rf /"); err == nil {
		t.Error("invalid checksum accepted")
	}
	bad := &host.Docker{Exec: r, DockerCmd: "docker", Container: "-it", Interface: "awg0", AWGCmd: "awg"}
	if _, err := bad.Dump(ctx); err == nil {
		t.Error("a flag-like container name accepted")
	}
	if len(r.calls) != 0 {
		t.Fatalf("invalid inputs reached command execution: %q", r.calls)
	}
}

func TestClassifyAndDetect(t *testing.T) {
	ctx := context.Background()
	r := &recorder{err: &host.ExitError{Code: 1, Stderr: "Error response from daemon: No such container: amnezia-awg2"}}
	d := &host.Docker{Exec: r, DockerCmd: "docker", Container: "amnezia-awg2", Interface: "awg0", AWGCmd: "awg"}
	if _, err := d.Dump(ctx); !errors.Is(err, host.ErrUnavailable) {
		t.Fatalf("no container → ErrUnavailable: %v", err)
	}
	r.err = &host.ExitError{Code: 44}
	if _, err := d.ReadFile(ctx, "/x"); !errors.Is(err, host.ErrNotExist) {
		t.Fatalf("exit code 44 → ErrNotExist: %v", err)
	}
	r.err = &host.ExitError{Code: 45}
	if err := d.WriteFile(ctx, "/x", []byte("a"), host.AbsentSHA); !errors.Is(err, host.ErrChanged) {
		t.Fatalf("exit code 45 → ErrChanged: %v", err)
	}
	r.err = &host.ExitError{Code: 46}
	if err := d.WriteFile(ctx, "/x", []byte("a"), host.AbsentSHA); !errors.Is(err, host.ErrIncomplete) || errors.Is(err, host.ErrChanged) {
		t.Fatalf("exit code 46 → ErrIncomplete: %v", err)
	}

	fk := fake.New()
	res := &host.DockerResolver{Exec: fk, DockerCmd: "docker", Pattern: mustRe("^amnezia-awg"), AWGCmd: "awg",
		ConfPath: func(i string) string { return "/opt/amnezia/awg/" + i + ".conf" }, TablePath: "/opt/amnezia/awg/clientsTable"}
	tg, err := res.Resolve(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tg.ConfPath != fake.ConfPath || !strings.Contains(tg.Host.Describe(), "amnezia-awg2") {
		t.Fatalf("%+v", tg)
	}
	fk.SetRunning(false)
	res.Invalidate()
	if _, err := res.Resolve(ctx); !errors.Is(err, host.ErrUnavailable) {
		t.Fatalf("container not running: %v", err)
	}
}

func hexSHA(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// A stream cut on the way into the container (the docker client killed by a
// timeout: cat sees an ordinary end of input) must not replace the file.
func TestWriteFileCutStream(t *testing.T) {
	fk := fake.New("alice")
	d := &host.Docker{Exec: fk, DockerCmd: "docker", Container: fake.Name, Interface: fake.Iface, AWGCmd: "awg"}
	ctx := context.Background()
	old, err := d.ReadFile(ctx, fake.ConfPath)
	if err != nil {
		t.Fatal(err)
	}
	next := append(bytes.Clone(old), []byte("# more\n")...)
	fk.CutStdin = func(_ string, b []byte) []byte { return b[:len(b)/2] }
	if err := d.WriteFile(ctx, fake.ConfPath, next, hexSHA(old)); !errors.Is(err, host.ErrIncomplete) {
		t.Fatalf("a cut stream: %v", err)
	}
	if got, _ := d.ReadFile(ctx, fake.ConfPath); !bytes.Equal(got, old) {
		t.Fatal("the file changed after a cut stream")
	}
	fk.CutStdin = nil
	if err := d.WriteFile(ctx, fake.ConfPath, next, hexSHA(old)); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.ReadFile(ctx, fake.ConfPath); !bytes.Equal(got, next) {
		t.Fatal("the file was not written")
	}
}

// The script itself, run by a real sh: whole content replaces the file, cut
// content and a changed file leave it alone and leave no temporary file.
func TestWriteScriptInShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The container has GNU/busybox sha256sum and stat -c; stand-ins where
	// the machine running the test has others.
	if _, err := exec.LookPath("sha256sum"); err != nil {
		if _, err := exec.LookPath("shasum"); err != nil {
			t.Skip("no sha256sum or shasum")
		}
		if err := os.WriteFile(filepath.Join(bin, "sha256sum"), []byte("#!/bin/sh\nexec shasum -a 256 \"$@\"\n"), 0o755); err != nil { // #nosec G306 -- an executable stand-in
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("stat", "-c", "%a", dir).Output(); err != nil || len(out) == 0 { // #nosec G204 -- fixed arguments
		if err := os.WriteFile(filepath.Join(bin, "stat"), []byte("#!/bin/sh\necho 600\n"), 0o755); err != nil { // #nosec G306 -- an executable stand-in
			t.Fatal(err)
		}
	}
	f := filepath.Join(dir, "awg0.conf")
	run := func(stdin []byte, want, sum string) int {
		t.Helper()
		cmd := exec.Command(sh, "-c", host.WriteScript, "sh", f, want, sum) // #nosec G204 -- the constant script under test
		cmd.Env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
		cmd.Stdin = bytes.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			return ee.ExitCode()
		case err != nil:
			t.Fatalf("%v: %s", err, out)
		}
		return 0
	}
	check := func(want string) {
		t.Helper()
		got, err := os.ReadFile(f) // #nosec G304 -- a file of the test
		if want == "" && os.IsNotExist(err) {
			got = nil
		} else if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Fatalf("file: %q, want %q", got, want)
		}
		if _, err := os.Stat(f + ".bannin-tmp"); !os.IsNotExist(err) {
			t.Fatalf("temporary file left behind: %v", err)
		}
	}
	v1, v2 := []byte("[Interface]\nA = 1\n"), []byte("[Interface]\nA = 1\n\n[Peer]\nB = 2\n")
	if code := run(v1[:5], host.AbsentSHA, hexSHA(v1)); code != 46 {
		t.Fatalf("cut content for a new file: exit %d", code)
	}
	check("")
	if code := run(v1, host.AbsentSHA, hexSHA(v1)); code != 0 {
		t.Fatalf("new file: exit %d", code)
	}
	check(string(v1))
	if code := run(v2[:len(v2)-1], hexSHA(v1), hexSHA(v2)); code != 46 {
		t.Fatalf("cut content: exit %d", code)
	}
	check(string(v1))
	if code := run(nil, hexSHA(v1), hexSHA(v2)); code != 46 {
		t.Fatalf("empty stream: exit %d", code)
	}
	check(string(v1))
	if code := run(v2, hexSHA(v2), hexSHA(v2)); code != 45 {
		t.Fatalf("changed file: exit %d", code)
	}
	check(string(v1))
	if code := run(v2, hexSHA(v1), hexSHA(v2)); code != 0 {
		t.Fatalf("replace: exit %d", code)
	}
	check(string(v2))
}
