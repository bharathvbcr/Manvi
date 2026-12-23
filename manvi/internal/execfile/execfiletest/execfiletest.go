// Package execfiletest writes the executable stand-ins tests run in place of
// real programs.
package execfiletest

import "os"

// WriteFile writes data to path as a file its owner can run, creating it or
// replacing what is there. It is the one place a test gives a file an execute
// bit, so the reason that bit is needed is stated once.
func WriteFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o700) // #nosec G302 -- the test runs this file, which 0600 would refuse; no one but the owner gets a bit
}
