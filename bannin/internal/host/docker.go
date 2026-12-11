package host

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"github.com/ifZenElse-team/watari/bannin/client"
)

// ReadScript is the constant file-read script: $1 is the path. Exit code 44: no file.
const ReadScript = `if [ -e "$1" ]; then exec cat -- "$1"; fi; exit 44`

// WriteScript is the constant script for a conditional atomic file replace.
// $1 is the path, $2 the expected sha256 of the current content (or
// "absent"), $3 the sha256 of the new content, stdin the new content. The
// temporary file is next to the target (same directory and filesystem, so
// rename is atomic); the previous file mode is kept; sync before and after
// rename. The checksum check and rename run back to back in one process —
// the race window with another writer is narrowed to microseconds. Exit code
// 45: the file changed, nothing written. Exit code 46: what arrived on stdin
// is not the new content (the stream was cut: when the docker client dies,
// cat sees an ordinary end of input), nothing written.
const WriteScript = `set -eu
f="$1"; want="$2"; new="$3"; tmp="$f.bannin-tmp"
umask 077
cat > "$tmp"
if [ "$(sha256sum "$tmp" | cut -d' ' -f1)" != "$new" ]; then rm -f "$tmp"; exit 46; fi
if [ -e "$f" ]; then
  got=$(sha256sum "$f" | cut -d' ' -f1)
  mode=$(stat -c %a "$f")
else
  got=absent
  mode=600
fi
if [ "$got" != "$want" ]; then rm -f "$tmp"; exit 45; fi
chmod "$mode" "$tmp"
sync
mv -f "$tmp" "$f"
sync`

// Docker is an Amnezia server in a Docker container.
type Docker struct {
	Exec      Executor
	DockerCmd string // path to docker
	Container string
	Interface string
	AWGCmd    string // awg command inside the container
}

// Describe describes the target for logs and `bannin check`.
func (d *Docker) Describe() string {
	return fmt.Sprintf("container %s, interface %s", d.Container, d.Interface)
}

func (d *Docker) validate() error {
	if !ValidCommand(d.DockerCmd) || !ValidContainer(d.Container) || !ValidInterface(d.Interface) || !ValidCommand(d.AWGCmd) {
		return errors.New("invalid server parameters (docker, container, interface, awg)")
	}
	return nil
}

func (d *Docker) exec(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	argv := []string{d.DockerCmd, "exec"}
	if stdin != nil {
		argv = append(argv, "-i")
	}
	argv = append(argv, d.Container)
	argv = append(argv, args...)
	out, err := d.Exec.Run(ctx, argv, stdin)
	return out, classify(err)
}

// classify maps Docker errors "no such container", "not running", "no access to the socket" to ErrUnavailable.
func classify(err error) error {
	var ee *ExitError
	if errors.As(err, &ee) {
		s := strings.ToLower(ee.Stderr)
		if ee.Code == 125 || ee.Code == 126 || ee.Code == 127 ||
			strings.Contains(s, "no such container") || strings.Contains(s, "is not running") ||
			strings.Contains(s, "cannot connect to the docker daemon") || strings.Contains(s, "permission denied while trying to connect") {
			return fmt.Errorf("%w: %s", ErrUnavailable, ee.Stderr)
		}
	}
	return err
}

// Check verifies that the container exists and is running.
func (d *Docker) Check(ctx context.Context) error {
	if err := d.validate(); err != nil {
		return err
	}
	out, err := d.Exec.Run(ctx, []string{d.DockerCmd, "inspect", "--type", "container", "--format", "{{.State.Running}}", d.Container}, nil)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return fmt.Errorf("%w: container %s is not running", ErrUnavailable, d.Container)
	}
	return nil
}

// ReadFile runs `docker exec <c> sh -c ReadScript sh <path>`.
func (d *Docker) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if !ValidPath(path) {
		return nil, fmt.Errorf("invalid path %q", path)
	}
	out, err := d.exec(ctx, nil, "sh", "-c", ReadScript, "sh", path)
	var ee *ExitError
	if errors.As(err, &ee) && ee.Code == 44 {
		return nil, ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return out, nil
}

// WriteFile runs `docker exec -i <c> sh -c WriteScript sh <path> <sha256 of
// the current content> <sha256 of data>`.
func (d *Docker) WriteFile(ctx context.Context, path string, data []byte, expect string) error {
	if !ValidPath(path) {
		return fmt.Errorf("invalid path %q", path)
	}
	if expect != AbsentSHA && !hexRe.MatchString(expect) {
		return errors.New("invalid checksum")
	}
	if data == nil {
		data = []byte{}
	}
	sum := sha256.Sum256(data)
	_, err := d.exec(ctx, data, "sh", "-c", WriteScript, "sh", path, expect, hex.EncodeToString(sum[:]))
	var ee *ExitError
	if errors.As(err, &ee) && ee.Code == 45 {
		return ErrChanged
	}
	if errors.As(err, &ee) && ee.Code == 46 {
		return fmt.Errorf("writing %s: %w", path, ErrIncomplete)
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// Dump runs `docker exec <c> awg show <if> dump`.
func (d *Docker) Dump(ctx context.Context) ([]byte, error) {
	out, err := d.exec(ctx, nil, d.AWGCmd, "show", d.Interface, "dump")
	if err != nil {
		return nil, fmt.Errorf("awg show dump: %w", err)
	}
	return out, nil
}

// SetPeer runs `docker exec [-i] <c> awg set <if> peer <pub> preshared-key /dev/stdin|/dev/null allowed-ips <addr>/32`.
// The PSK is passed via stdin, not as an argument (not visible in the process list).
func (d *Docker) SetPeer(ctx context.Context, pub, psk string, addr netip.Addr) error {
	if k, err := client.ParseKey(pub); err != nil || k != pub {
		return errors.New("invalid public key")
	}
	if !addr.Is4() {
		return errors.New("invalid address")
	}
	var stdin []byte
	pskSrc := "/dev/null" // empty file: the PSK is removed
	if psk != "" {
		if k, err := client.ParseKey(psk); err != nil || k != psk {
			return errors.New("invalid preshared key")
		}
		stdin = []byte(psk + "\n")
		pskSrc = "/dev/stdin"
	}
	_, err := d.exec(ctx, stdin, d.AWGCmd, "set", d.Interface, "peer", pub,
		"preshared-key", pskSrc, "allowed-ips", netip.PrefixFrom(addr, 32).String())
	if err != nil {
		return fmt.Errorf("awg set peer: %w", err)
	}
	return nil
}

// RemovePeer runs `docker exec <c> awg set <if> peer <pub> remove`.
func (d *Docker) RemovePeer(ctx context.Context, pub string) error {
	if k, err := client.ParseKey(pub); err != nil || k != pub {
		return errors.New("invalid public key")
	}
	_, err := d.exec(ctx, nil, d.AWGCmd, "set", d.Interface, "peer", pub, "remove")
	if err != nil {
		return fmt.Errorf("awg set peer remove: %w", err)
	}
	return nil
}

// DetectContainer returns the only running container whose name matches pattern.
func DetectContainer(ctx context.Context, x Executor, dockerCmd string, pattern *regexp.Regexp) (string, error) {
	if !ValidCommand(dockerCmd) {
		return "", errors.New("invalid docker path")
	}
	out, err := x.Run(ctx, []string{dockerCmd, "ps", "--format", "{{.Names}}"}, nil)
	if err != nil {
		return "", fmt.Errorf("%w: docker ps: %w", ErrUnavailable, err)
	}
	var found []string
	for _, n := range strings.Fields(string(out)) {
		if pattern.MatchString(n) && ValidContainer(n) {
			found = append(found, n)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("%w: no running container matches %s", ErrUnavailable, pattern)
	default:
		return "", fmt.Errorf("several containers match (%s), set amnezia.container", strings.Join(found, ", "))
	}
}

// DetectInterface returns the only interface from `awg show interfaces` in the container.
func DetectInterface(ctx context.Context, x Executor, dockerCmd, container, awgCmd string) (string, error) {
	if !ValidCommand(dockerCmd) || !ValidContainer(container) || !ValidCommand(awgCmd) {
		return "", errors.New("invalid parameters")
	}
	out, err := x.Run(ctx, []string{dockerCmd, "exec", container, awgCmd, "show", "interfaces"}, nil)
	if err != nil {
		return "", fmt.Errorf("awg show interfaces: %w", classify(err))
	}
	f := strings.Fields(string(out))
	switch len(f) {
	case 1:
		if !ValidInterface(f[0]) {
			return "", fmt.Errorf("unexpected interface name %q", f[0])
		}
		return f[0], nil
	case 0:
		return "", errors.New("no AmneziaWG interface is up in the container, set amnezia.interface")
	default:
		return "", fmt.Errorf("several interfaces (%s), set amnezia.interface", strings.Join(f, ", "))
	}
}
