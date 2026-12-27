//go:build !windows

package main

import "syscall"

// reviewProgressOpenFlags refuse a symlink, and keep the open of a FIFO that no
// one reads from waiting for a reader.
const reviewProgressOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
