package host

import (
	"context"
	"errors"
	"regexp"
	"sync"
)

// Target is a resolved server: operations and file paths.
type Target struct {
	Host      Host
	ConfPath  string
	TablePath string
}

// Resolver finds the server (the container and interface may be detected automatically).
type Resolver interface {
	Resolve(ctx context.Context) (*Target, error)
	// Invalidate forgets the resolved server (after ErrUnavailable: the container may have been recreated).
	Invalidate()
}

// Static is a server known in advance (tests).
type Static struct{ T *Target }

// Resolve returns the given server.
func (s Static) Resolve(context.Context) (*Target, error) { return s.T, nil }

// Invalidate does nothing.
func (Static) Invalidate() {}

// DockerResolver is an Amnezia server in Docker: the container name and the
// interface are configured or detected automatically (the only matching
// container, the only interface in `awg show interfaces`).
type DockerResolver struct {
	Exec      Executor
	DockerCmd string
	Container string         // "": detect by Pattern
	Pattern   *regexp.Regexp // for container auto-detection
	Interface string         // "": auto-detect
	AWGCmd    string
	// ConfPath and TablePath build file paths from the interface name.
	ConfPath  func(iface string) string
	TablePath string

	mu  sync.Mutex
	cur *Target
}

// Resolve finds the server (cached until Invalidate).
func (r *DockerResolver) Resolve(ctx context.Context) (*Target, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		return r.cur, nil
	}
	container := r.Container
	if container == "" {
		if r.Pattern == nil {
			return nil, errors.New("neither a container nor a name pattern is set")
		}
		c, err := DetectContainer(ctx, r.Exec, r.DockerCmd, r.Pattern)
		if err != nil {
			return nil, err
		}
		container = c
	}
	iface := r.Interface
	if iface == "" {
		i, err := DetectInterface(ctx, r.Exec, r.DockerCmd, container, r.AWGCmd)
		if err != nil {
			return nil, err
		}
		iface = i
	}
	d := &Docker{Exec: r.Exec, DockerCmd: r.DockerCmd, Container: container, Interface: iface, AWGCmd: r.AWGCmd}
	if err := d.validate(); err != nil {
		return nil, err
	}
	r.cur = &Target{Host: d, ConfPath: r.ConfPath(iface), TablePath: r.TablePath}
	return r.cur, nil
}

// Invalidate forgets the resolved server.
func (r *DockerResolver) Invalidate() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cur = nil
}
