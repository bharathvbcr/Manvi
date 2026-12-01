//go:build !unix

package main

import "errors"

// inheritablePipe has no portable form off unix, where syscall.Exec does not
// replace the process either.
func inheritablePipe([]byte) (int, error) {
	return 0, errors.New("not supported on this platform")
}
