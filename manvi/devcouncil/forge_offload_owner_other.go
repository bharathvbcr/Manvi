//go:build !unix

package devcouncil

import "os"

// ownedByCurrentUser is false off Unix: ownership of an agent socket cannot be
// verified there, so it is never forwarded.
func ownedByCurrentUser(os.FileInfo) bool { return false }
