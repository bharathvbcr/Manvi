//go:build !linux

package treefile

import "os"

// handleStillNamed has nothing to add here. The same window exists on macOS, a
// lookup that found a name and a count read after that name's unlink, and there
// the change-time bracket in confirmNamed closes it; on Windows the count is the
// file's own list of its names, read in one query.
func handleStillNamed(*os.Root, *os.File, string) (bool, error) { return true, nil }
