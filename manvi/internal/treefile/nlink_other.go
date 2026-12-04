//go:build !unix && !windows

package treefile

import (
	"fmt"
	"io/fs"
	"os"
)

// countNameLinks reports nothing here: no count can be tied to the lookup, so a
// single-link read fails closed (see errNoNameLinkCount).
func countNameLinks(*os.Root, *os.File, fs.FileInfo, string) (uint64, bool, error) {
	return 0, false, nil
}

// unchangedAcross has nothing to compare here, and answers changed and
// unsupported: without a count from the lookup a single-link read has already
// failed closed before it is asked, and if it ever were asked, it must not pass.
func unchangedAcross(_, _, _ fs.FileInfo) (bool, error) {
	return false, fmt.Errorf("treefile: this platform has no change time to confirm a name's lookup with: %w", ErrCannotConfirmSingleLink)
}

// singleLinkFileSystem refuses here: no count can be tied to a lookup, so a file
// published to be read single-link could never be read back.
func singleLinkFileSystem(*os.Root, *os.File, string) error { return errNoNameLinkCount }

// probeDirectory answers what a read or a publish here answers
// (errNoNameLinkCount): a single link cannot be confirmed on this platform,
// which is could not be determined, not a file system to move the store off.
func probeDirectory(*os.Root) (string, error) { return "", errNoNameLinkCount }
