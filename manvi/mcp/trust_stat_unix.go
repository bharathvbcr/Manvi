//go:build unix

package mcp

import (
	"io/fs"
	"syscall"
)

func trustFileStamp(info fs.FileInfo) (trustStatKey, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return trustStatKey{}, false
	}
	//nolint:unconvert,gosec // field widths differ between platforms; values are only compared for equality.
	return trustStatKey{
		mtimeUnixNano: info.ModTime().UnixNano(),
		size:          info.Size(),
		ino:           uint64(st.Ino),
		dev:           uint64(st.Dev),
	}, true
}
