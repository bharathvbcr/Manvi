//go:build !unix

package hosttelemetry

import (
	"fmt"
	"os"
)

func openTrustedFile(path string) (*os.File, error) {
	return nil, fmt.Errorf("%w: %q: trusted local file reads are not supported on this platform", ErrUntrustedFile, path)
}

// ValidateTrustedFileInfo fails closed on platforms without Unix UID/mode checks.
func ValidateTrustedFileInfo(fi os.FileInfo, _ int) error {
	return fmt.Errorf("%w: %q: trusted local file validation is not supported on this platform", ErrUntrustedFile, fi.Name())
}
