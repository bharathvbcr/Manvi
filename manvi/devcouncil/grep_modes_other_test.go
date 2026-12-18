//go:build !unix

package devcouncil

import "testing"

// grepGateSuitesUnix is empty where the unix-only link tests do not build.
var grepGateSuitesUnix []struct {
	name string
	fn   func(*testing.T)
}
