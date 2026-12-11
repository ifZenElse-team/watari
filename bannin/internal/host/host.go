// Package host puts everything the agent does to an Amnezia server behind a
// narrow interface: read a file, atomically replace a file provided it has
// not changed, read `awg show dump`, add/update a peer, remove a peer.
//
// The Docker implementation runs only `docker exec` (and `docker inspect` /
// `docker ps` for checks) with an argument array — no host shell. Inside the
// container a shell is used only for two constant scripts (reading a file and
// a conditional atomic file write); inputs are never interpolated into the
// script text but passed as positional parameters — and those are only paths
// from the agent config and checksums computed by the agent. Keys and
// addresses are validated before every call.
package host

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Host is the set of agent operations on the server.
type Host interface {
	// Check: the container exists and is running.
	Check(ctx context.Context) error
	// ReadFile reads a file in the container. A missing file is ErrNotExist.
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// WriteFile atomically replaces a file (temporary file + fsync + rename) only
	// if the current content has sha256 expect (AbsentSHA: the file must not
	// exist). Otherwise it returns ErrChanged and leaves the file untouched.
	// The content is verified inside the container before the replace: a
	// stream cut on the way never becomes the file (ErrIncomplete).
	WriteFile(ctx context.Context, path string, data []byte, expect string) error
	// Dump returns the output of `awg show <if> dump`.
	Dump(ctx context.Context) ([]byte, error)
	// SetPeer adds a peer to the live interface or changes its PSK and AllowedIPs
	// (`awg set <if> peer <pub> preshared-key … allowed-ips <addr>/32`).
	SetPeer(ctx context.Context, pub, psk string, addr netip.Addr) error
	// RemovePeer removes a peer from the live interface (`awg set <if> peer <pub> remove`).
	RemovePeer(ctx context.Context, pub string) error
	// Describe describes the server (container, interface) for logs and `bannin check`.
	Describe() string
}

// AbsentSHA is the WriteFile expectation "the file does not exist".
const AbsentSHA = "absent"

var (
	// ErrNotExist: the file does not exist.
	ErrNotExist = errors.New("file does not exist")
	// ErrChanged: the file changed between read and write (a person or the Amnezia app).
	ErrChanged = errors.New("file changed by another process")
	// ErrIncomplete: the new content did not reach the container whole (the
	// stream was cut); the file is untouched.
	ErrIncomplete = errors.New("new content arrived incomplete, file left untouched")
	// ErrUnavailable: the container or Docker is unavailable.
	ErrUnavailable = errors.New("amnezia container unavailable")
)

// Executor runs a program with an argument array (no shell).
type Executor interface {
	Run(ctx context.Context, argv []string, stdin []byte) ([]byte, error)
}

// ExitError: the program exited with a non-zero code.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("exit code %d: %s", e.Code, e.Stderr)
}

// OSExecutor runs programs for real via os/exec.
type OSExecutor struct {
	Env       []string // process environment; empty means minimal (PATH)
	MaxOutput int      // stdout limit, bytes
}

// Run runs argv[0] with arguments argv[1:].
func (x OSExecutor) Run(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) // #nosec G204 -- argv is built from validated values (see the package doc)
	cmd.Env = x.Env
	if len(cmd.Env) == 0 {
		cmd.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	}
	cmd.WaitDelay = 2 * time.Second
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	max := x.MaxOutput
	if max <= 0 {
		max = 8 << 20
	}
	stdout := &limitedBuffer{max: max}
	stderr := &limitedBuffer{max: 4096}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if stdout.over {
		return nil, fmt.Errorf("command output larger than %d bytes", max)
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() >= 0 {
			return stdout.Bytes(), &ExitError{Code: ee.ExitCode(), Stderr: sanitize(stderr.String())}
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: command timed out", ErrUnavailable)
		}
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return stdout.Bytes(), nil
}

type limitedBuffer struct {
	bytes.Buffer
	max  int
	over bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		b.over = true
		room := b.max - b.Len()
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// sanitize turns stderr into one line without control characters, at most 300 bytes.
func sanitize(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// Validation of values that end up in command arguments.
var (
	containerRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	ifaceRe     = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,14}$`)
	pathRe      = regexp.MustCompile(`^/[A-Za-z0-9_./-]{1,255}$`)
	cmdRe       = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,255}$`)
	hexRe       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidContainer reports whether s is a valid Docker container name.
func ValidContainer(s string) bool { return containerRe.MatchString(s) }

// ValidInterface reports whether s is a valid interface name.
func ValidInterface(s string) bool { return ifaceRe.MatchString(s) }

// ValidPath reports whether s is a valid absolute path (no ".." or unusual characters).
func ValidPath(s string) bool {
	return pathRe.MatchString(s) && !strings.Contains(s, "/../") && !strings.HasSuffix(s, "/..") &&
		!strings.Contains(s, "//") && !strings.HasSuffix(s, "/")
}

// ValidCommand reports whether s is a valid program name or path.
func ValidCommand(s string) bool {
	return cmdRe.MatchString(s) && !strings.Contains(s, "..") && !strings.HasPrefix(s, "-")
}
