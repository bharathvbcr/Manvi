//go:build unix

package treefile

import (
	"io/fs"
	"syscall"
)

// nameLinks is the hard-link count the file system reported for the name in the
// same call that gave its identity, so identity and count cannot come from two
// moments. ok is false where the platform does not report it.
func nameLinks(info fs.FileInfo) (n uint64, ok bool) {
	st, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, false
	}
	// Nlink is uint16 on darwin, uint32 on linux/arm64 and uint64 on linux/amd64,
	// so the conversion is needed on some unix targets and redundant on others.
	return uint64(st.Nlink), true //nolint:unconvert,gosec // Stat_t field widths differ per GOOS; a link count is not negative
}
