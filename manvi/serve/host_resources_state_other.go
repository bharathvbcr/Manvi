//go:build !linux && !darwin

package serve

import (
	"fmt"
	"os"
)

// openHostStateFile refuses: this platform has no host sensors, and the
// steward cannot check a state file's owner here, so it never trusts one.
func openHostStateFile(path string) (*os.File, error) {
	return nil, fmt.Errorf("%w: %q: state files are not read on this platform", errHostStateUntrusted, path)
}

// hostStateFileTrusted refuses every file on this platform.
func hostStateFileTrusted(fi os.FileInfo, _ int) error {
	return fmt.Errorf("%w: %q: state files are not read on this platform", errHostStateUntrusted, fi.Name())
}

// hostDiskFreeGiB has no implementation on this platform.
func hostDiskFreeGiB(string) (float64, bool) { return 0, false }
