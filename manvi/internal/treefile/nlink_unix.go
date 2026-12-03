//go:build unix

package treefile

import (
	"io/fs"
	"os"
	"syscall"
)

// countNameLinks is the hard-link count the file system reported for the name in
// the same call that gave its identity (named, the lookup's lstat), so identity and
// count cannot come from two moments. known is false only if the lookup carries no
// stat, which does not happen on unix.
func countNameLinks(_ *os.Root, _ *os.File, named fs.FileInfo, _ string) (n uint64, known bool, err error) {
	st, isStat := named.Sys().(*syscall.Stat_t)
	if !isStat {
		return 0, false, nil
	}
	// Nlink is uint16 on darwin, uint32 on linux/arm64 and uint64 on linux/amd64,
	// so the conversion is needed on some unix targets and redundant on others.
	return uint64(st.Nlink), true, nil //nolint:unconvert,gosec // Stat_t field widths differ per GOOS; a link count is not negative
}
