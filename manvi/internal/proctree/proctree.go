// Package proctree starts a child so that whatever the child starts can be ended
// with it, on Windows as well as on unix.
//
// On unix that is the process group proc.ConfigureGroup makes. Windows has none:
// there proc.ConfigureGroup kills the direct child alone and proc.KillGroup does
// nothing, so a shell's children outlive the limit the shell was given. Start
// puts the child in a job object instead, which its children cannot leave.
package proctree

import "os/exec"

// Start starts cmd, on which proc.ConfigureGroup was called: when the command's
// context ends, everything the child started ends with it. A child that cannot be
// held this way does not run.
//
// The caller waits with cmd.Wait and then calls Close.
func Start(cmd *exec.Cmd) (*Tree, error) { return start(cmd) }

// Run is cmd.Run for a child started by Start. What the child leaves behind ends
// when it does.
func Run(cmd *exec.Cmd) error {
	tree, err := Start(cmd)
	if err != nil {
		return err
	}
	defer tree.Close()
	defer tree.Kill()
	return cmd.Wait()
}
