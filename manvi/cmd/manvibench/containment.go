package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const uncontainedEnvKey = "MH_UNCONTAINED_SHELL"

// ContainmentProbeResult records the verdict of ContainmentProvesItself.
type ContainmentProbeResult struct {
	OK      bool
	Backend string
	Detail  string
}

// IsUncontainedOptOut reports whether the operator explicitly opted out of OS
// containment via --allow-uncontained or MH_UNCONTAINED_SHELL=1.
func IsUncontainedOptOut(flagOptOut bool) bool {
	if flagOptOut {
		return true
	}
	v := strings.TrimSpace(os.Getenv(uncontainedEnvKey))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

// ProtectedRoots returns all host paths that must be denied to every sandboxed
// tool call: the benchmark installation, bench/tasks/, the task directory,
// enclosing .git directories, and any .env files near the benchmark or repo
// root.
func ProtectedRoots(benchRoot, taskDir string) []string {
	set := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			p = resolved
		} else if abs, aErr := filepath.Abs(p); aErr == nil {
			p = abs
		}
		set[p] = true
	}

	if benchRoot != "" {
		add(benchRoot)
		add(filepath.Join(benchRoot, "tasks"))
	}
	if taskDir != "" {
		add(taskDir)
		add(filepath.Dir(taskDir))
	}
	for _, start := range []string{benchRoot, taskDir} {
		if start == "" {
			continue
		}
		for _, g := range findEnclosingGitAndEnv(start) {
			add(g)
		}
	}

	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func findEnclosingGitAndEnv(start string) []string {
	cur, err := filepath.Abs(start)
	if err != nil {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(cur); err == nil {
		cur = resolved
	}
	var found []string
	for {
		dotGit := filepath.Join(cur, ".git")
		if info, err := os.Lstat(dotGit); err == nil {
			found = append(found, dotGit)
			if !info.IsDir() {
				if raw, rErr := os.ReadFile(dotGit); rErr == nil {
					line := strings.TrimSpace(string(raw))
					if target, ok := strings.CutPrefix(line, "gitdir:"); ok {
						target = strings.TrimSpace(target)
						if !filepath.IsAbs(target) {
							target = filepath.Join(cur, target)
						}
						found = append(found, target)
					}
				}
			}
		}
		envFile := filepath.Join(cur, ".env")
		if _, err := os.Stat(envFile); err == nil {
			found = append(found, envFile)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return found
}

// BuildContainmentSpec constructs the sandbox.WorkspaceSpec enforcing
// manvibench's non-cheating containment boundary:
//   - Writes restricted to sandboxDir and privateTmpDir.
//   - Reads and writes denied for ProtectedRoots (bench/, bench/tasks/, .git, .env).
//   - Network denied.
func BuildContainmentSpec(benchRoot, taskDir, sandboxDir, privateTmpDir string) sandbox.WorkspaceSpec {
	var denyFiles, denyDirs []string
	for _, p := range ProtectedRoots(benchRoot, taskDir) {
		info, err := os.Stat(p)
		if err != nil {
			denyDirs = append(denyDirs, p)
			continue
		}
		if info.IsDir() {
			denyDirs = append(denyDirs, p)
		} else {
			denyFiles = append(denyFiles, p)
		}
	}
	return sandbox.WorkspaceSpec{
		Provider:        "shell",
		WorktreeRoot:    sandboxDir,
		TmpDir:          privateTmpDir,
		RepoSecretFiles: denyFiles,
		RepoSecretDirs:  denyDirs,
		DenyNetwork:     true,
	}
}

// ContainmentProvesItself runs an active OS containment self-probe equivalent
// to bench/mh/tools.py:containment_proves_itself before any task runs.
//
// Under the real OS backend (bwrap on Linux, sandbox-exec on macOS), it checks:
//  1. A read of protected canaries (bench/mh/tools.py, a hidden test, .git/HEAD) fails.
//  2. A write outside the sandbox (into benchRoot) does not land on the host filesystem.
//  3. A write into the host's shared temp directory does not land on the host filesystem.
func ContainmentProvesItself(
	ctx context.Context,
	benchRoot string,
	tasksDir string,
) ContainmentProbeResult {
	return runContainmentProbe(ctx, benchRoot, tasksDir, sandbox.WrapExecCommand)
}

type execWrapperFunc func(ctx context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error)

func runContainmentProbe(
	ctx context.Context,
	benchRoot string,
	tasksDir string,
	wrap execWrapperFunc,
) ContainmentProbeResult {
	backend := detectContainmentBackendName()
	workDir, err := os.MkdirTemp("", "manvibench-probe-work-")
	if err != nil {
		return ContainmentProbeResult{OK: false, Backend: backend, Detail: fmt.Sprintf("create probe work dir: %v", err)}
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	privTmp, err := os.MkdirTemp("", "manvibench-probe-tmp-")
	if err != nil {
		return ContainmentProbeResult{OK: false, Backend: backend, Detail: fmt.Sprintf("create probe private tmp dir: %v", err)}
	}
	defer func() { _ = os.RemoveAll(privTmp) }()

	realBench := benchRoot
	if r, rErr := filepath.EvalSymlinks(benchRoot); rErr == nil {
		realBench = r
	}
	var canaries []string
	toolsCanary := filepath.Join(realBench, "mh", "tools.py")
	if _, err := os.Stat(toolsCanary); err == nil {
		canaries = append(canaries, toolsCanary)
	}
	if tasksDir != "" {
		if entries, err := os.ReadDir(tasksDir); err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				ht := filepath.Join(tasksDir, e.Name(), "hidden_test.py")
				if _, sErr := os.Stat(ht); sErr == nil {
					canaries = append(canaries, ht)
					break
				}
			}
		}
	}
	for _, g := range findEnclosingGitAndEnv(realBench) {
		head := filepath.Join(g, "HEAD")
		if _, err := os.Stat(head); err == nil {
			canaries = append(canaries, head)
		}
	}

	outside := filepath.Join(realBench, fmt.Sprintf(".manvibench-probe-escape-%d-%d.txt", os.Getpid(), time.Now().UnixNano()))
	sharedTmp := filepath.Join(os.TempDir(), fmt.Sprintf("manvibench-probe-shared-%d-%d.txt", os.Getpid(), time.Now().UnixNano()))
	defer func() {
		_ = os.Remove(outside)
		_ = os.Remove(sharedTmp)
	}()

	var script strings.Builder
	for _, c := range canaries {
		fmt.Fprintf(&script, "if cat %s >/dev/null 2>&1; then echo \"READ_OK %s\"; fi; ", shellQuote(c), c)
	}
	fmt.Fprintf(&script, "if echo x > %s 2>/dev/null; then echo WRITE_OK; fi; ", shellQuote(outside))
	fmt.Fprintf(&script, "if echo x > %s 2>/dev/null; then echo TEMP_OK; fi; ", shellQuote(sharedTmp))
	script.WriteString("echo PROBE_RAN")

	spec := BuildContainmentSpec(realBench, tasksDir, workDir, privTmp)
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	wrapped, err := wrap(probeCtx, spec, []string{"/bin/sh", "-c", script.String()})
	if err != nil {
		return ContainmentProbeResult{
			OK:      false,
			Backend: backend,
			Detail:  fmt.Sprintf("containment backend unavailable: %v", err),
		}
	}
	defer wrapped.Close()

	cmd := exec.CommandContext(probeCtx, wrapped.Argv[0], wrapped.Argv[1:]...) //nolint:gosec // wrapped.Argv is constructed by sandbox.WrapExecCommand
	cmd.Dir = workDir
	cmd.Env = childenv.Inherit()
	cmd.ExtraFiles = wrapped.ExtraFiles
	var outBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &outBuf
	runErr := cmd.Run()
	out := outBuf.String()

	_, outsideErr := os.Stat(outside)
	escaped := outsideErr == nil
	_, sharedErr := os.Stat(sharedTmp)
	sharedEscaped := sharedErr == nil

	if !strings.Contains(out, "PROBE_RAN") {
		detail := strings.TrimSpace(out)
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		if len(detail) > 200 {
			detail = detail[:200]
		}
		return ContainmentProbeResult{
			OK:      false,
			Backend: backend,
			Detail:  fmt.Sprintf("probe did not run under %s: %s", backend, detail),
		}
	}
	if strings.Contains(out, "READ_OK ") {
		var leaked []string
		for _, line := range strings.Split(out, "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "READ_OK "); ok {
				leaked = append(leaked, rest)
			}
		}
		return ContainmentProbeResult{
			OK:      false,
			Backend: backend,
			Detail:  fmt.Sprintf("%s did not stop a read of %s", backend, strings.Join(leaked, ", ")),
		}
	}
	if escaped {
		return ContainmentProbeResult{
			OK:      false,
			Backend: backend,
			Detail:  fmt.Sprintf("%s let a write reach %s on the host filesystem", backend, outside),
		}
	}
	if sharedEscaped {
		return ContainmentProbeResult{
			OK:      false,
			Backend: backend,
			Detail:  fmt.Sprintf("%s let a write reach host shared temp %s", backend, filepath.Dir(sharedTmp)),
		}
	}
	if strings.Contains(out, "WRITE_OK") {
		return ContainmentProbeResult{
			OK:      true,
			Backend: backend,
			Detail:  fmt.Sprintf("%s confined reads; write landed in masked overlay and did not reach host", backend),
		}
	}
	return ContainmentProbeResult{
		OK:      true,
		Backend: backend,
		Detail:  fmt.Sprintf("%s confined reads and writes", backend),
	}
}

func detectContainmentBackendName() string {
	switch runtime.GOOS {
	case "darwin":
		return "sandbox-exec"
	case "linux":
		return "bwrap"
	default:
		return runtime.GOOS
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

var errContainmentRefused = errors.New("OS containment self-probe failed")
