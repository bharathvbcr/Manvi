//go:build !unix

package mcp

import "io/fs"

// trustFileStamp returns false on non-Unix platforms where FileInfo.Sys() does
// not carry a POSIX inode, falling back to uncached reads so revocations are
// never missed.
func trustFileStamp(fs.FileInfo) (trustStatKey, bool) {
	return trustStatKey{}, false
}
