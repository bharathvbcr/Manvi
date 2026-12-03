//go:build !unix && !windows

package treefile

import (
	"io/fs"
	"os"
)

// countNameLinks reports nothing here: no count can be tied to the lookup, so a
// single-link read fails closed (see errNoNameLinkCount).
func countNameLinks(*os.Root, *os.File, fs.FileInfo, string) (uint64, bool, error) {
	return 0, false, nil
}
