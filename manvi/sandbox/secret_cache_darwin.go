//go:build darwin

package sandbox

import "syscall"

// lstatDirStamp reads the directory metadata stamp for name via a single lstat.
// isDir reports whether the lstat target is a directory; ok is false if lstat
// fails.
func lstatDirStamp(name string) (st dirStamp, isDir bool, ok bool) {
	var raw syscall.Stat_t
	if err := syscall.Lstat(name, &raw); err != nil {
		return dirStamp{}, false, false
	}
	//nolint:unconvert,gosec // field widths differ between platforms; dev/ino/mode are compared for equality only.
	return dirStamp{
		dev:   uint64(raw.Dev),
		ino:   uint64(raw.Ino),
		mode:  uint32(raw.Mode),
		mtime: raw.Mtimespec.Nano(),
		ctime: raw.Ctimespec.Nano(),
	}, raw.Mode&syscall.S_IFMT == syscall.S_IFDIR, true
}
