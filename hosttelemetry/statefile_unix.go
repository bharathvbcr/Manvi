//go:build unix

package hosttelemetry

import (
	"fmt"
	"os"
	"syscall"
)

func ensureSafeDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("hosttelemetry: refusing symlink state directory %q", dir)
		}
		if !fi.IsDir() {
			return fmt.Errorf("hosttelemetry: state directory %q is not a directory", dir)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			euid := os.Geteuid()
			if euid != 0 && int(st.Uid) != euid {
				return fmt.Errorf("hosttelemetry: state directory %q is owned by uid %d, want %d", dir, st.Uid, euid)
			}
		}
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("hosttelemetry: lstat state directory %q: %w", dir, err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("hosttelemetry: mkdir state directory %q: %w", dir, err)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("hosttelemetry: lstat created state directory %q: %w", dir, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("hosttelemetry: state directory %q is not a safe directory", dir)
	}
	return nil
}
