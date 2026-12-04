//go:build darwin || freebsd || netbsd

package treefile

import "syscall"

// sameChangeTime reports whether two stats of a file carry the same change time
// (st_ctimespec here; st_ctim on the other unix targets).
func sameChangeTime(a, b *syscall.Stat_t) bool { return a.Ctimespec == b.Ctimespec }
