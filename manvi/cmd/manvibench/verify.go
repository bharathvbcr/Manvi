package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/internal/proctree"
)

const maxVerifyOutputBytes = 4 << 20 // 4 MiB cap on verifier JSON stdout/stderr

// VerifyResult is the structured JSON payload emitted by
// `python3 -m mh.bench verify --task <name> --sandbox <dir>`.
type VerifyResult struct {
	Task             string         `json:"task"`
	Passed           bool           `json:"passed"`
	HiddenPassed     *bool          `json:"hidden_passed,omitempty"`
	RegressionPassed *bool          `json:"regression_passed,omitempty"`
	Output           string         `json:"output"`
	ModelFacing      string         `json:"model_facing"`
	Record           map[string]any `json:"record"`
}

// VerifySandbox delegates hidden-test verification exclusively to
// `python3 -m mh.bench verify` so manvibench never re-implements hidden-test
// grading in Go.
func VerifySandbox(
	ctx context.Context,
	benchRoot string,
	tasksDir string,
	taskName string,
	sandboxDir string,
	allowUncontained bool,
) (VerifyResult, error) {
	return verifySandboxWithArgs(ctx, benchRoot, tasksDir, "", taskName, sandboxDir, allowUncontained)
}

// VerifyManifestSandbox delegates manifest task verification (both
// verify_command and regression_commands under OS containment) to
// `python3 -m mh.bench verify --manifest <path>`.
func VerifyManifestSandbox(
	ctx context.Context,
	benchRoot string,
	manifestPath string,
	taskName string,
	sandboxDir string,
	allowUncontained bool,
) (VerifyResult, error) {
	return verifySandboxWithArgs(ctx, benchRoot, "", manifestPath, taskName, sandboxDir, allowUncontained)
}

func verifySandboxWithArgs(
	ctx context.Context,
	benchRoot string,
	tasksDir string,
	manifestPath string,
	taskName string,
	sandboxDir string,
	allowUncontained bool,
) (VerifyResult, error) {
	pythonExe := strings.TrimSpace(os.Getenv("MANVIBENCH_PYTHON"))
	if pythonExe == "" {
		pythonExe = "python3"
	}
	args := []string{
		"-m", "mh.bench", "verify",
		"--task", taskName,
		"--sandbox", sandboxDir,
	}
	if manifestPath != "" {
		args = append(args, "--manifest", manifestPath)
	} else if tasksDir != "" {
		args = append(args, "--tasks-dir", tasksDir)
	}
	cmd := exec.CommandContext(ctx, pythonExe, args...) //nolint:gosec // pythonExe and args are fixed CLI bridge arguments
	// The grader needs no provider credential: start it from childenv's
	// environment, which withholds them, as every other child is.
	env := childenv.Inherit()
	env = setEnvVar(env, "PYTHONPATH", benchRoot)
	if allowUncontained {
		env = setEnvVar(env, uncontainedEnvKey, "1")
	}
	cmd.Env = env

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return VerifyResult{}, fmt.Errorf("verify stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return VerifyResult{}, fmt.Errorf("verify stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return VerifyResult{}, fmt.Errorf("start python3 -m mh.bench verify: %w", err)
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	_, outErr := io.Copy(&stdoutBuf, io.LimitReader(stdoutPipe, maxVerifyOutputBytes))
	_, errErr := io.Copy(&stderrBuf, io.LimitReader(stderrPipe, maxVerifyOutputBytes))
	waitErr := cmd.Wait()

	if outErr != nil {
		return VerifyResult{}, fmt.Errorf("read verify stdout: %w", outErr)
	}
	if errErr != nil {
		return VerifyResult{}, fmt.Errorf("read verify stderr: %w", errErr)
	}
	if waitErr != nil {
		return VerifyResult{}, fmt.Errorf("python3 -m mh.bench verify failed (%w): %s",
			waitErr, strings.TrimSpace(stderrBuf.String()))
	}

	var res VerifyResult
	if err := json.Unmarshal(stdoutBuf.Bytes(), &res); err != nil {
		return VerifyResult{}, fmt.Errorf("decode verify JSON (%w): %s",
			err, strings.TrimSpace(stdoutBuf.String()))
	}
	return res, nil
}

// VerifyTaskCommand executes a task's configured verify_command inside
// sandboxDir using childenv.Inherit() credential hygiene and process-group
// teardown. Exit code 0 indicates pass.
func VerifyTaskCommand(
	ctx context.Context,
	task Task,
	sandboxDir string,
) (VerifyResult, error) {
	if len(task.Meta.VerifyCommand) == 0 {
		return VerifyResult{}, fmt.Errorf("task %s has no verify_command", task.Meta.Name)
	}
	workDir := sandboxDir
	if task.Meta.Repo != nil && strings.TrimSpace(task.Meta.Repo.Subdir) != "" {
		workDir = filepath.Join(sandboxDir, filepath.Clean(task.Meta.Repo.Subdir))
	}

	timeout := time.Duration(task.Meta.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	vCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	argv := task.Meta.VerifyCommand
	cmd := exec.CommandContext(vCtx, argv[0], argv[1:]...) //nolint:gosec // task verify_command is operator-configured benchmark manifest data
	cmd.Dir = workDir
	cmd.Env = setEnvVar(childenv.Inherit(), "PYTHONDONTWRITEBYTECODE", "1")
	cmd.WaitDelay = driverWaitDelay
	proc.ConfigureGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return VerifyResult{}, fmt.Errorf("verify_command stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return VerifyResult{}, fmt.Errorf("verify_command stderr pipe: %w", err)
	}
	started := time.Now()
	tree, err := proctree.Start(cmd)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("start verify_command %q: %w", argv[0], err)
	}
	defer tree.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&stdoutBuf, io.LimitReader(stdoutPipe, maxVerifyOutputBytes))
		close(outDone)
	}()
	_, _ = io.Copy(&stderrBuf, io.LimitReader(stderrPipe, maxVerifyOutputBytes))
	<-outDone

	waitErr := cmd.Wait()
	tree.Kill()

	exitCode := 0
	if errors.Is(vCtx.Err(), context.DeadlineExceeded) {
		exitCode = 124
	} else if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	combined := strings.TrimSpace(stdoutBuf.String())
	if errStr := strings.TrimSpace(stderrBuf.String()); errStr != "" {
		if combined != "" {
			combined += "\n" + errStr
		} else {
			combined = errStr
		}
	}

	return VerifyResult{
		Task:   task.Meta.Name,
		Passed: exitCode == 0,
		Output: combined,
		Record: map[string]any{
			"command":   argv,
			"exit_code": exitCode,
			"wall_s":    round1(time.Since(started).Seconds()),
		},
	}, nil
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			out = append(out, prefix+value)
			replaced = true
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}
