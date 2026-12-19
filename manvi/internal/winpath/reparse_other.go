//go:build !windows

package winpath

import "fmt"

func resolveReparsePointOS(path string) (string, error) {
	return "", fmt.Errorf("%w: %q is an irregular file", ErrUnresolvableReparsePoint, path)
}
