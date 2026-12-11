package host_test

import (
	"context"
	"errors"
	"net/netip"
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
		{"/usr/bin/docker", "exec", "-i", "amnezia-awg2", "sh", "-c", host.WriteScript, "sh", "/opt/amnezia/awg/awg0.conf", "absent"},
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
