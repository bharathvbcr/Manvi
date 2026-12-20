//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// shFakeSuffix names the script beside a fake's .exe.
const shFakeSuffix = ".fake.sh"

func installShFake(path, script string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	bin := path + ".exe"
	if err := copyFile(self, bin); err != nil { // the package's own copier, from tasks.go
		return "", err
	}
	if err := os.WriteFile(path+shFakeSuffix, []byte(script), 0o600); err != nil {
		return "", err
	}
	return bin, nil
}

// runShFakeIfAsked runs the script beside this executable when there is one,
// which is only when this is a copy writeShFake made. The copy first joins a
// job that kills every process in it when the copy's handle closes, so a
// driver that kills the fake on a timeout also kills the sh and whatever it
// started; otherwise "sleep 10" would outlive the kill holding the output
// pipe and the test's directory open.
func runShFakeIfAsked() (int, bool) {
	self, err := os.Executable()
	if err != nil {
		return 0, false
	}
	script := strings.TrimSuffix(self, filepath.Ext(self)) + shFakeSuffix
	if _, err := os.Stat(script); err != nil {
		return 0, false
	}
	if err := joinKillOnCloseJob(); err != nil {
		fmt.Fprintf(os.Stderr, "sh fake: %v\n", err)
		return 126, true
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		fmt.Fprintf(os.Stderr, "sh fake: Git for Windows' sh is not on PATH: %v\n", err)
		return 127, true
	}
	cmd := exec.Command(sh, append([]string{filepath.ToSlash(script)}, os.Args[1:]...)...) //nolint:gosec // the fake's own script, written by the test
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), true
		}
		fmt.Fprintf(os.Stderr, "sh fake: %v\n", err)
		return 127, true
	}
	return 0, true
}

func joinKillOnCloseJob() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("create job object: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return errors.Join(fmt.Errorf("set kill-on-close: %w", err), windows.CloseHandle(job))
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		return errors.Join(fmt.Errorf("join job: %w", err), windows.CloseHandle(job))
	}
	// The handle stays open for the life of this process: its closing, when
	// the process ends or is killed, is what ends the job.
	return nil
}
