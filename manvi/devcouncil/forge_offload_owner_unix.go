//go:build unix

package devcouncil

import (
	"os"
	"syscall"
)

// ownedByCurrentUser reports whether the file belongs to this process's uid.
// A socket that cannot be attributed is treated as not owned.
func ownedByCurrentUser(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
