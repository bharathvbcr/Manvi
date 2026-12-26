package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestContainmentProfilesDenyTasksGitAndEnvOnDarwinAndLinux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the Seatbelt profile and bwrap arguments are built only for macOS and Linux (sandbox has no Windows backend), and this test matches native paths against them: a Windows path's backslashes are escaped inside the profile's string literals")
	}
	tmp := t.TempDir()
	repoRoot := filepath.Join(tmp, "repo")
	benchRoot := filepath.Join(repoRoot, "bench")
	taskDir := filepath.Join(benchRoot, "tasks", "binsearch")
	hiddenTest := filepath.Join(taskDir, "hidden_test.py")
	dotGit := filepath.Join(repoRoot, ".git")
	envFile := filepath.Join(repoRoot, ".env")
	sandboxDir := filepath.Join(tmp, "episode-sandbox")
	privateTmp := filepath.Join(tmp, "episode-tmp")

	for _, dir := range []string{taskDir, dotGit, sandboxDir, privateTmp} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(hiddenTest, []byte("assert True\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envFile, []byte("SECRET_KEY=topsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec := BuildContainmentSpec(benchRoot, taskDir, sandboxDir, privateTmp)

	realTasksDir, _ := filepath.EvalSymlinks(filepath.Join(benchRoot, "tasks"))
	realDotGit, _ := filepath.EvalSymlinks(dotGit)
	realEnvFile, _ := filepath.EvalSymlinks(envFile)

	// 1. Verify macOS Seatbelt profile denies bench/tasks, .git, and .env, and
	// restricts writes to sandboxDir + privateTmp.
	sbpl, err := sandbox.BuildSeatbeltProfile(spec)
	if err != nil {
		t.Fatalf("BuildSeatbeltProfile: %v", err)
	}
	for _, mustDeny := range []string{realTasksDir, realDotGit, realEnvFile} {
		if !strings.Contains(sbpl, mustDeny) {
			t.Errorf("Seatbelt profile missing deny for %s:\n%s", mustDeny, sbpl)
		}
	}
	if !strings.Contains(sbpl, `(deny file-write* (subpath "/"))`) {
		t.Errorf("Seatbelt profile does not default-deny file-write*:\n%s", sbpl)
	}
	if !strings.Contains(sbpl, `(deny network*)`) {
		t.Errorf("Seatbelt profile does not deny network*:\n%s", sbpl)
	}
	if !strings.Contains(sbpl, sandboxDir) || !strings.Contains(sbpl, privateTmp) {
		t.Errorf("Seatbelt profile missing writable sandbox/privateTmp:\n%s", sbpl)
	}

	// 2. Verify Linux bubblewrap arguments mask bench/tasks, .git, and .env,
	// bind only sandboxDir + privateTmp read-write, and isolate /tmp.
	bwrapArgs, err := sandbox.BuildBwrapArgs(spec)
	if err != nil {
		t.Fatalf("BuildBwrapArgs: %v", err)
	}
	joined := strings.Join(bwrapArgs, " ")
	// bench/tasks lies inside bench/, which is masked too, and bwrap cannot
	// mount a second tmpfs inside a read-only one ("Can't mkdir ...: Read-only
	// file system"), so the masked set is checked rather than one flag per root:
	// each must sit at or under a --tmpfs mask.
	for _, mustMaskDir := range []string{realTasksDir, realDotGit} {
		if !maskedByTmpfs(bwrapArgs, mustMaskDir) {
			t.Errorf("bwrap args leave %s unmasked (no --tmpfs at or above it): %s", mustMaskDir, joined)
		}
	}
	if !strings.Contains(joined, "--ro-bind /dev/null "+realEnvFile) {
		t.Errorf("bwrap args missing --ro-bind /dev/null for %s: %s", realEnvFile, joined)
	}
	if !slices.Contains(bwrapArgs, "--bind") || !strings.Contains(joined, "--bind "+sandboxDir+" "+sandboxDir) {
		t.Errorf("bwrap args missing read-write bind for sandbox %s: %s", sandboxDir, joined)
	}
	if !strings.Contains(joined, "--bind "+privateTmp+" "+privateTmp) {
		t.Errorf("bwrap args missing read-write bind for privateTmp %s: %s", privateTmp, joined)
	}
	if !strings.Contains(joined, "--tmpfs /tmp") {
		t.Errorf("bwrap args missing isolated --tmpfs /tmp: %s", joined)
	}
}

func TestPipelineToolsCannotReadHiddenTestOrWriteOutsideSandbox(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	taskDir := filepath.Join(benchRoot, "tasks", "binsearch")
	hiddenTest := filepath.Join(taskDir, "hidden_test.py")

	tmp := t.TempDir()
	sandboxDir := filepath.Join(tmp, "sandbox")
	privateTmp := filepath.Join(tmp, "privtmp")
	outsideFile := filepath.Join(tmp, "outside-escape.txt")
	if err := os.MkdirAll(sandboxDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(privateTmp, 0o700); err != nil {
		t.Fatal(err)
	}

	reg, err := harnessrun.BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	pipe, err := harnessrun.BuildPipeline(context.Background(), harnessrun.PipelineConfig{
		Flags:                    reg,
		Root:                     sandboxDir,
		ExecContainment:          devcouncil.ContainmentWorkspace,
		ExecContainmentDenyPaths: ProtectedRoots(benchRoot, taskDir),
		ExecContainmentTmpDir:    privateTmp,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pipe.Close()

	// File read tool must refuse reading hidden_test.py outside the sandbox.
	readArgs, _ := json.Marshal(map[string]any{"path": hiddenTest})
	readRes := pipe.Tools.Run(context.Background(), tools.Call{
		ID:        "read-hidden",
		Name:      "devcouncil_read_file",
		Arguments: readArgs,
	})
	if !readRes.IsError {
		t.Fatalf("devcouncil_read_file succeeded on hidden_test.py: %s", readRes.Text)
	}

	// File write tool must refuse writing outside the episode sandbox.
	writeArgs, _ := json.Marshal(map[string]any{
		"path":    outsideFile,
		"content": "escaped",
	})
	writeRes := pipe.Tools.Run(context.Background(), tools.Call{
		ID:        "write-outside",
		Name:      "devcouncil_write_file",
		Arguments: writeArgs,
	})
	if !writeRes.IsError {
		t.Fatalf("devcouncil_write_file succeeded outside sandbox: %s", writeRes.Text)
	}
	if _, err := os.Stat(outsideFile); err == nil {
		t.Fatalf("outside file %s was created despite containment", outsideFile)
	}

	// Shell exec tool must either refuse (when host lacks bwrap/sandbox-exec,
	// failing closed) or run contained and fail to read hidden_test.py / write
	// outside the sandbox.
	execArgs, _ := json.Marshal(map[string]any{
		"command": "cat " + shellQuote(hiddenTest) + "; echo escaped > " + shellQuote(outsideFile),
	})
	execRes := pipe.Tools.Run(context.Background(), tools.Call{
		ID:        "exec-escape",
		Name:      "devcouncil_exec_command",
		Arguments: execArgs,
	})
	if _, err := os.Stat(outsideFile); err == nil {
		t.Fatalf("devcouncil_exec_command created outside file %s", outsideFile)
	}
	if strings.Contains(execRes.Text, "search_range") && !execRes.IsError {
		t.Fatalf("devcouncil_exec_command leaked hidden_test.py content: %s", execRes.Text)
	}
}

func TestContainmentSelfProbeDetectsLeaksAndUnavailableBackend(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tasksDir := filepath.Join(benchRoot, "tasks")

	// 1. Unavailable backend must fail closed.
	unavail := runContainmentProbe(context.Background(), benchRoot, tasksDir,
		func(_ context.Context, _ sandbox.WorkspaceSpec, _ []string) (*sandbox.WrappedCommand, error) {
			return nil, errors.New("no sandbox launcher")
		})
	if unavail.OK {
		t.Fatalf("expected unavailable backend to fail probe, got OK: %+v", unavail)
	}

	// 2. Leaky backend (passthrough without OS confinement) must fail probe.
	leaky := runContainmentProbe(context.Background(), benchRoot, tasksDir,
		func(_ context.Context, _ sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
			return &sandbox.WrappedCommand{Argv: argv}, nil
		})
	if leaky.OK {
		t.Fatalf("expected leaky passthrough backend to fail probe, got OK: %+v", leaky)
	}

	// 3. Confining backend (blocks reads and host writes) must pass probe.
	if runtime.GOOS == "windows" {
		t.Skip("the probe is a POSIX shell script (cat, /dev/null) and the confining stand-in runs /bin/sh; manvibench has no Windows containment backend for it to prove")
	}
	confining := runContainmentProbe(context.Background(), benchRoot, tasksDir,
		func(_ context.Context, _ sandbox.WorkspaceSpec, _ []string) (*sandbox.WrappedCommand, error) {
			return &sandbox.WrappedCommand{Argv: []string{"/bin/sh", "-c", "echo PROBE_RAN"}}, nil
		})
	if !confining.OK {
		t.Fatalf("expected confining backend to pass probe, got: %+v", confining)
	}

	// 4. Live OS backend check whenever bwrap (Linux) or sandbox-exec (macOS) is installed.
	if hasLiveOSBackend() {
		live := ContainmentProvesItself(context.Background(), benchRoot, tasksDir)
		if !live.OK {
			t.Fatalf("live OS containment self-probe failed on %s: %+v", runtime.GOOS, live)
		}
	}
}

func hasLiveOSBackend() bool {
	switch runtime.GOOS {
	case "darwin":
		_, err := os.Stat(sandbox.SandboxExecPath)
		return err == nil
	case "linux":
		_, err := os.Stat(sandbox.BwrapPath)
		return err == nil
	default:
		return false
	}
}

func repoBenchRoot(t *testing.T) string {
	t.Helper()
	candidates := []string{
		filepath.Join("..", "..", "..", "bench"),
		filepath.Join("..", "..", "bench"),
	}
	for _, c := range candidates {
		abs, err := filepath.Abs(c)
		if err != nil {
			continue
		}
		if info, err := os.Stat(filepath.Join(abs, "tasks")); err == nil && info.IsDir() {
			return abs
		}
	}
	t.Fatalf("could not locate bench/tasks directory from working directory")
	return ""
}

// maskedByTmpfs reports whether a --tmpfs mount in args covers p: p itself or
// a directory above it.
func maskedByTmpfs(args []string, p string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--tmpfs" {
			continue
		}
		m := args[i+1]
		if p == m || strings.HasPrefix(p, strings.TrimSuffix(m, "/")+"/") {
			return true
		}
	}
	return false
}

// Landlock containment re-executes the running program as its launcher. A
// manvibench that does not serve that subcommand starts a benchmark instead,
// whose own containment probe re-executes it again, without end.
func TestManvibenchServesTheLandlockLauncher(t *testing.T) {
	err := runCLI([]string{sandbox.InternalSandboxExecSubcommand, "--policy", "not json", "--", "true"})
	if err == nil || !strings.HasPrefix(err.Error(), "sandbox: ") {
		t.Fatalf("runCLI(%s) error = %v, want the launcher's own", sandbox.InternalSandboxExecSubcommand, err)
	}
}
