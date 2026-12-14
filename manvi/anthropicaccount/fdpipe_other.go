//go:build !unix

package anthropicaccount

import "errors"

// InheritablePipe has no portable form off unix, where syscall.Exec does not
// replace the process either.
func InheritablePipe([]byte) (int, error) {
	return 0, errors.New("not supported on this platform")
}

func execProcess(string, []string, []string) error {
	return errors.New("exec is not supported on this platform")
}

// ReleaseInheritablePipe has nothing to close where InheritablePipe makes nothing.
func ReleaseInheritablePipe(int) {}

// SealInheritedCredentialFD has no descriptor to seal where credential fd v1
// is not supported.
func SealInheritedCredentialFD(string) {}
