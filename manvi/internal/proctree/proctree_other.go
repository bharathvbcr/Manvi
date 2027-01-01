//go:build !windows

package proctree

import (
	"os/exec"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
)

// Tree is a child and everything in its process group.
type Tree struct{ pid int }

func start(cmd *exec.Cmd) (*Tree, error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &Tree{pid: cmd.Process.Pid}, nil
}

// Kill ends the child and what it started, as far as they are still there.
func (t *Tree) Kill() { proc.KillGroup(t.pid) }

// Close releases what Start holds and ends nothing.
func (t *Tree) Close() {}
