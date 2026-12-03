//go:build !linux

package treefile

import "os"

// handleStillNamed has nothing to add here: the window it closes on Linux, a
// lookup that finds a name whose unlink has already dropped the file's link
// count, is a property of the Linux dentry cache. The checks confirmNamed makes
// before it calls this are the whole answer on other platforms.
func handleStillNamed(*os.Root, *os.File, string) (bool, error) { return true, nil }
