//go:build !unix

package hosttelemetry

import (
	"fmt"
	"os"
)

func ensureSafeDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("hosttelemetry: refusing symlink state directory %q", dir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("hosttelemetry: state directory %q is not a directory", dir)
		}
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("hosttelemetry: lstat state directory %q: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("hosttelemetry: mkdir state directory %q: %w", dir, err)
	}
	return nil
}
