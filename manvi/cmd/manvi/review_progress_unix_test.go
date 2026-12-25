//go:build !windows

package main

import (
	"path/filepath"
	"syscall"
	"testing"
)

// Opening a FIFO to write waits for a reader, which would hang the review.
func TestReviewProgressFileRefusesAFIFOWithoutWaiting(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "progress")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if file, err := openReviewProgressFile(t.TempDir(), fifo); err == nil {
		_ = file.Close()
		t.Fatal("a FIFO was accepted as the progress file")
	}
}
