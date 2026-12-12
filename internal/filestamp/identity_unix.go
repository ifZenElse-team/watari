//go:build unix

package filestamp

import (
	"fmt"
	"os"
	"syscall"
)

// identity is the device and inode of the file.
func identity(st os.FileInfo) string {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d.%d", s.Dev, s.Ino)
	}
	return ""
}
