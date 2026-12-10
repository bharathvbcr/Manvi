//go:build !unix

package mcp

import "os"

func fileStatIdentity(_ os.FileInfo) (dev, ino uint64, ok bool) {
	return 0, 0, false
}
