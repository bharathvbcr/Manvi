//go:build unix

package main

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
)

func TestHarnessHostReadWorkspaceFileRefusesFIFO(t *testing.T) {
	ws := t.TempDir()
	fifoPath := filepath.Join(ws, "pipe.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	h := &harnessHost{workspaceRootOverride: ws}
	if _, err := h.ReadWorkspaceFile("pipe.fifo", 4096); !errors.Is(err, treefile.ErrRefused) {
		t.Fatalf("ReadWorkspaceFile(FIFO) err = %v, want treefile.ErrRefused", err)
	}
}
