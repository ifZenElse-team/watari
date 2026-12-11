//go:build unix

package state

import (
	"os"
	"syscall"
)

// keepOwner gives the temporary file the owner and group of the file it is
// about to replace or, for a new file, of the directory. It matters when a
// command is run by root (`bannin client remove -delete-slots`): without it
// the state would become root's and the service, which runs as its own
// user, could no longer read it. Only root can change the owner; for anyone
// else nothing happens.
func keepOwner(tmp, path, dir string) {
	if os.Geteuid() != 0 {
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		if st, err = os.Stat(dir); err != nil {
			return
		}
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		_ = os.Chown(tmp, int(sys.Uid), int(sys.Gid))
	}
}
