//go:build !unix && !windows

package treefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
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
	return false, fmt.Errorf("treefile: this platform has no change time to confirm a name's lookup with: %w", errors.ErrUnsupported)
}

// singleLinkFileSystem refuses here: no count can be tied to a lookup, so a file
// published to be read single-link could never be read back.
func singleLinkFileSystem(*os.Root, *os.File, string) error { return errNoNameLinkCount }

// probeDirectory refuses here for the same reason: no file system on this
// platform can have a single-link read confirmed.
func probeDirectory(root *os.Root) (string, error) {
	return "", &UnsupportedFileSystemError{Path: root.Name(), Platform: runtime.GOOS}
}
