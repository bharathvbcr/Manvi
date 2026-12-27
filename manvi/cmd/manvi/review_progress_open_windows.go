//go:build windows

package main

// reviewProgressOpenFlags is empty: Windows has neither flag, and the checks
// around the open refuse anything but a regular file.
const reviewProgressOpenFlags = 0
