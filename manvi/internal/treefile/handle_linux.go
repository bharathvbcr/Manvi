//go:build linux

package treefile

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// handleStillNamed reports whether the directory entry f was opened through is
// still name below root, once any unlink, link or rename in flight in name's
// directory has finished.
//
// Linux drops a file's link count inside the unlink before it drops the name
// from the dentry cache, so a lookup in between finds the name still pointing
// at the file and reports one link. A reader that counts the handle and then
// looks the name up can therefore see "one link, still this name" for a file
// whose other name is outside the tree, while the attacker unlinks and relinks
// the in-tree name. Both observations are transient; this one is not. An
// entry, once unlinked, is never hashed again (a relink makes a new one), and
// /proc/self/fd/N then no longer reads as a path ending in name.
//
// The unlink holds its directory's inode lock exclusively from before it drops
// the count until after it drops the name, and getdents takes that lock shared,
// so reading one entry of the directory first waits out an unlink that was in
// flight when the count was read.
func handleStillNamed(root *os.Root, f *os.File, name string) (bool, error) {
	local := filepath.FromSlash(name)
	d, err := root.Open(filepath.Dir(local))
	if err != nil {
		return false, err
	}
	_, readErr := d.ReadDir(1)
	closeErr := d.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, errors.Join(readErr, closeErr)
	}
	if closeErr != nil {
		return false, closeErr
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return false, err
	}
	var path string
	var linkErr error
	if err := raw.Control(func(fd uintptr) {
		path, linkErr = os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10))
	}); err != nil {
		return false, err
	}
	if linkErr != nil {
		return false, linkErr
	}
	// An unlinked entry reads as "<path> (deleted)"; a renamed one reads as its
	// new path. Either way it no longer ends in the name that was opened, which
	// covers a name that itself ends in " (deleted)".
	return strings.HasSuffix(path, string(filepath.Separator)+filepath.Base(local)), nil
}
