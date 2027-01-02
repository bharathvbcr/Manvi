//go:build linux

package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	landlockCreateRulesetVersion = 1

	landlockAccessFSExecute    uint64 = 1 << 0
	landlockAccessFSWriteFile  uint64 = 1 << 1
	landlockAccessFSReadFile   uint64 = 1 << 2
	landlockAccessFSReadDir    uint64 = 1 << 3
	landlockAccessFSRemoveDir  uint64 = 1 << 4
	landlockAccessFSRemoveFile uint64 = 1 << 5
	landlockAccessFSMakeChar   uint64 = 1 << 6
	landlockAccessFSMakeDir    uint64 = 1 << 7
	landlockAccessFSMakeReg    uint64 = 1 << 8
	landlockAccessFSMakeSock   uint64 = 1 << 9
	landlockAccessFSMakeFIFO   uint64 = 1 << 10
	landlockAccessFSMakeBlock  uint64 = 1 << 11
	landlockAccessFSMakeSym    uint64 = 1 << 12
	landlockAccessFSRefer      uint64 = 1 << 13 // ABI v2
	landlockAccessFSTruncate   uint64 = 1 << 14 // ABI v3
	landlockAccessFSIoctlDev   uint64 = 1 << 15 // ABI v5

	landlockRulePathBeneath = 1

	seccompSetModeFilter   = 1
	seccompFilterFlagTSync = 1
	prSetSeccomp           = 22
	seccompModeFilter      = 2
)

type landlockRulesetAttr struct {
	handledAccessFS uint64
}

type landlockPathBeneathAttr struct {
	allowedAccess uint64
	parentFD      int32
	_pad          int32
}

type sockFprog struct {
	length uint16
	_pad   [6]byte
	filter uintptr
}

// landlockABIProbe allows tests to override kernel Landlock ABI detection.
var landlockABIProbe = probeKernelLandlockABI

// landlockVersionSyscall invokes SYS_LANDLOCK_CREATE_RULESET with
// LANDLOCK_CREATE_RULESET_VERSION. Replaced only in tests.
var landlockVersionSyscall = func() (int, syscall.Errno) {
	abi, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		0,
		0,
		landlockCreateRulesetVersion,
	)
	return int(abi), errno
}

// runsAsRoot reports whether a command this process starts would be root or
// could become it. Replaced only in tests.
var runsAsRoot = func() bool {
	real, effective, saved := unix.Getresuid()
	return real == 0 || effective == 0 || saved == 0
}

// ProbeLandlockABI reports the kernel's Landlock ABI version and whether
// Landlock LSM is active.
func ProbeLandlockABI() (int, bool) {
	return landlockABIProbe()
}

func probeKernelLandlockABI() (int, bool) {
	abi, errno := landlockVersionSyscall()
	if errno != 0 || abi < 1 {
		return 0, false
	}
	return abi, true
}

func landlockHandledFS(abi int) (readRights, writeRights, fileMask uint64) {
	readRights = landlockAccessFSExecute | landlockAccessFSReadFile | landlockAccessFSReadDir
	writeRights = landlockAccessFSWriteFile |
		landlockAccessFSRemoveDir |
		landlockAccessFSRemoveFile |
		landlockAccessFSMakeChar |
		landlockAccessFSMakeDir |
		landlockAccessFSMakeReg |
		landlockAccessFSMakeSock |
		landlockAccessFSMakeFIFO |
		landlockAccessFSMakeBlock |
		landlockAccessFSMakeSym
	fileMask = landlockAccessFSExecute | landlockAccessFSWriteFile | landlockAccessFSReadFile
	if abi >= 2 {
		writeRights |= landlockAccessFSRefer
	}
	if abi >= 3 {
		writeRights |= landlockAccessFSTruncate
		fileMask |= landlockAccessFSTruncate
	}
	if abi >= 5 {
		writeRights |= landlockAccessFSIoctlDev
		fileMask |= landlockAccessFSIoctlDev
	}
	return readRights, writeRights, fileMask
}

// ApplyLandlockAndSeccomp enforces the Landlock filesystem ruleset and (when
// policy.DenyAllSockets is true) the seccomp-bpf socket filter on the current
// process. Intended to be invoked on a locked OS thread immediately before
// unix.Exec. It refuses to run as root; see ErrLandlockAsRoot.
func ApplyLandlockAndSeccomp(policy LandlockPolicy) error {
	if runsAsRoot() {
		return ErrLandlockAsRoot
	}
	abi, ok := ProbeLandlockABI()
	if !ok || abi < max(policy.MinABI, 1) {
		return fmt.Errorf("%w (detected ABI %d, required >= %d)", ErrLandlockUnsupported, abi, max(policy.MinABI, 1))
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("sandbox: prctl(PR_SET_NO_NEW_PRIVS) failed: %w", err)
	}

	readRights, writeRights, fileMask := landlockHandledFS(abi)
	attr := landlockRulesetAttr{
		handledAccessFS: readRights | writeRights,
	}
	rulesetFD, _, errno := unix.Syscall(
		unix.SYS_LANDLOCK_CREATE_RULESET,
		uintptr(unsafe.Pointer(&attr)),
		unsafe.Sizeof(attr),
		0,
	)
	if errno != 0 {
		return fmt.Errorf("sandbox: landlock_create_ruleset failed: %w", errno)
	}
	defer func() { _ = unix.Close(int(rulesetFD)) }()

	addPath := func(path string, access uint64) error {
		fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			if errors.Is(err, unix.ENOENT) {
				return nil
			}
			return fmt.Errorf("sandbox: open %q for landlock failed: %w", path, err)
		}
		defer func() { _ = unix.Close(fd) }()

		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return fmt.Errorf("sandbox: fstat %q for landlock failed: %w", path, err)
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("sandbox: refusing symlink %q for landlock: %w", path, unix.ELOOP)
		}
		effectiveAccess := access
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			effectiveAccess &= fileMask
		}
		if effectiveAccess == 0 {
			return nil
		}
		rule := landlockPathBeneathAttr{
			allowedAccess: effectiveAccess,
			parentFD:      int32(fd),
		}
		_, _, rErrno := unix.Syscall6(
			unix.SYS_LANDLOCK_ADD_RULE,
			rulesetFD,
			landlockRulePathBeneath,
			uintptr(unsafe.Pointer(&rule)),
			0,
			0,
			0,
		)
		if rErrno != 0 {
			return fmt.Errorf("sandbox: landlock_add_rule(%q) failed: %w", path, rErrno)
		}
		return nil
	}

	for _, p := range policy.ReadOnlyPaths {
		canonical, err := filepath.EvalSymlinks(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("sandbox: resolving read-only path %q for landlock failed: %w", p, err)
		}
		if err := addPath(canonical, readRights); err != nil {
			return err
		}
	}
	for _, p := range policy.ReadWritePaths {
		if err := addPath(p, readRights|writeRights); err != nil {
			return err
		}
	}

	if _, _, rErrno := unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, rulesetFD, 0, 0); rErrno != 0 {
		return fmt.Errorf("sandbox: landlock_restrict_self failed: %w", rErrno)
	}
	if err := dropCapabilitiesForLandlock(); err != nil {
		return err
	}

	if policy.DenyAllSockets {
		if err := applyDenyAllSocketsSeccomp(runtime.GOARCH); err != nil {
			return err
		}
	}
	return nil
}

func applyDenyAllSocketsSeccomp(goarch string) error {
	bpf, err := BuildDenyAllSocketsBPF(goarch)
	if err != nil {
		return err
	}
	if len(bpf) == 0 || len(bpf)%sockFilterInstructionLen != 0 {
		return errors.New("sandbox: invalid seccomp BPF program length")
	}
	prog := sockFprog{
		length: uint16(len(bpf) / sockFilterInstructionLen),
		filter: uintptr(unsafe.Pointer(&bpf[0])),
	}
	_, _, errno := unix.Syscall(
		unix.SYS_SECCOMP,
		seccompSetModeFilter,
		seccompFilterFlagTSync,
		uintptr(unsafe.Pointer(&prog)),
	)
	if errno == unix.ENOSYS {
		_, _, errno = unix.Syscall(
			unix.SYS_PRCTL,
			prSetSeccomp,
			seccompModeFilter,
			uintptr(unsafe.Pointer(&prog)),
		)
	}
	runtime.KeepAlive(bpf)
	if errno != 0 {
		return fmt.Errorf("sandbox: installing seccomp socket filter failed: %w", errno)
	}
	return nil
}

// RunLandlockExec parses `--policy <json> -- <cmd> <args...>`, applies Landlock
// and seccomp-bpf containment, and replaces the current process with `<cmd>`.
func RunLandlockExec(args []string) error {
	if len(args) < 4 || args[0] != "--policy" || args[2] != "--" {
		return errors.New("sandbox: usage: __sandbox-exec --policy <json> -- <program> [args...]")
	}
	var policy LandlockPolicy
	if err := json.Unmarshal([]byte(args[1]), &policy); err != nil {
		return fmt.Errorf("sandbox: invalid landlock policy JSON: %w", err)
	}
	targetArgs := args[3:]
	if len(targetArgs) == 0 || strings.TrimSpace(targetArgs[0]) == "" {
		return errors.New("sandbox: target program is required")
	}
	targetPath, err := exec.LookPath(targetArgs[0])
	if err != nil {
		return fmt.Errorf("sandbox: resolving target %q: %w", targetArgs[0], err)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := ApplyLandlockAndSeccomp(policy); err != nil {
		return err
	}
	// This process becomes the target, so its environment is the one the parent
	// spawn site built with childenv. Filtering it again would drop a key that
	// site forwarded on purpose (manvibench --forward-provider-credentials).
	env := os.Environ()
	if tmpDir := strings.TrimSpace(policy.TmpDir); tmpDir != "" {
		env = setEnvVar(env, "TMPDIR", tmpDir)
	}
	return syscall.Exec(targetPath, targetArgs, env) //nolint:gosec // running the requested command is this launcher's purpose; it is confined first
}
