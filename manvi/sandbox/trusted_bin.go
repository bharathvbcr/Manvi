package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// defaultTrustedBinDirs lists fixed, system-owned directories searched in order
// when resolving Linux containment binaries (`bwrap`, `pasta`) without reading
// mutable user PATH entries. Includes `/run/current-system/sw/bin` and
// `/run/wrappers/bin` for NixOS and non-FHS Linux distributions.
var defaultTrustedBinDirs = []string{
	"/usr/bin",
	"/bin",
	"/usr/local/bin",
	"/run/current-system/sw/bin",
	"/run/wrappers/bin",
}

// findTrustedBinary locates an executable named `name` inside
// defaultTrustedBinDirs, refusing directories or binaries that are group- or
// world-writable so an untrusted user cannot shadow containment launchers.
func findTrustedBinary(name string) (string, error) {
	return findTrustedBinaryInDirs(name, defaultTrustedBinDirs)
}

func findTrustedBinaryInDirs(name string, dirs []string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("sandbox: invalid trusted binary name %q", name)
	}
	var lastErr error
	for _, dir := range dirs {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		dirInfo, err := os.Stat(dir)
		if err != nil {
			continue
		}
		if !dirInfo.IsDir() {
			continue
		}
		if dirInfo.Mode().Perm()&0o022 != 0 {
			lastErr = fmt.Errorf("sandbox: refusing writable binary directory %s (mode %04o)", dir, dirInfo.Mode().Perm())
			continue
		}
		candidate := filepath.Join(dir, name)
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
			lastErr = fmt.Errorf("sandbox: %s is not an executable file", candidate)
			continue
		}
		if info.Mode().Perm()&0o022 != 0 {
			lastErr = fmt.Errorf("sandbox: refusing group/world-writable binary %s (mode %04o)", candidate, info.Mode().Perm())
			continue
		}
		return candidate, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("sandbox: %s not found in trusted directories (%s)", name, strings.Join(dirs, ", "))
}
