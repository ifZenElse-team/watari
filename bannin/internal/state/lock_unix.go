//go:build unix

package state

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// Lock takes an exclusive inter-process lock on the state (the service and
// the `bannin reconcile`, `bannin delete` commands). Waits until ctx is done.
func (st *Store) Lock(ctx context.Context) (unlock func(), err error) {
	return LockFile(ctx, filepath.Join(st.Dir, "lock"))
}

// LockFile takes an exclusive inter-process lock (flock) on the file at path,
// creating it when missing. Waits until ctx is done. A lock file created by
// root gets the owner of its directory, so that the service, which runs as
// its own user, can open it later.
func LockFile(ctx context.Context, path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- a fixed name in the state directory
	if err != nil {
		return nil, err
	}
	keepOwner(path, filepath.Dir(path), filepath.Dir(path))
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, errors.New("state is locked by another bannin process")
		case <-time.After(50 * time.Millisecond):
		}
	}
}
