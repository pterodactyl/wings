//go:build unix

package filesystem

import (
	"os"
	"syscall"
)

// isUnlinked reports whether the file described by st has been deleted.
func isUnlinked(st os.FileInfo) bool {
	if s, ok := st.Sys().(*syscall.Stat_t); ok {
		return s.Nlink == 0
	}
	return false
}
