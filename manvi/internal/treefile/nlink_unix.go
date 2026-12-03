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

// unchangedAcross reports whether the file's status did not change between the
// handle's stat taken before the name was looked up (before), the lookup's own
// stat (named) and the handle's stat taken after the count (after). Every link
// and every unlink of any of the file's names sets its change time, so equal
// change times mean its link count did not move from before the lookup found
// the name to after its count was read, and the lookup's identity and count are
// one observation even where the lookup and the read of its attributes are two
// moments (see confirmNamed). A stat that carries no change time counts as
// changed, so the caller looks again rather than trusting it.
func unchangedAcross(before, named, after fs.FileInfo) bool {
	b, okBefore := before.Sys().(*syscall.Stat_t)
	n, okNamed := named.Sys().(*syscall.Stat_t)
	a, okAfter := after.Sys().(*syscall.Stat_t)
	return okBefore && okNamed && okAfter && sameChangeTime(b, n) && sameChangeTime(n, a)
}
