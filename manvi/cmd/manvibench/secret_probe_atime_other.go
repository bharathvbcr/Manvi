//go:build !linux && !darwin

package main

import "time"

func fileAccessTime(string) (time.Time, bool) {
	return time.Time{}, false
}
