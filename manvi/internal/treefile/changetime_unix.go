//go:build unix && !darwin && !freebsd && !netbsd

package treefile

import "syscall"

// sameChangeTime reports whether two stats of a file carry the same change time
// (st_ctim here; st_ctimespec on darwin, freebsd and netbsd).
func sameChangeTime(a, b *syscall.Stat_t) bool { return a.Ctim == b.Ctim }
