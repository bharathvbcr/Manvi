package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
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
	pythonExe := strings.TrimSpace(os.Getenv("MANVIBENCH_PYTHON"))
	if pythonExe == "" {
		pythonExe = "python3"
	}
	args := []string{
		"-m", "mh.bench", "verify",
		"--task", taskName,
		"--sandbox", sandboxDir,
	}
	if tasksDir != "" {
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
		return VerifyResult{}, fmt.Errorf("python3 -m mh.bench verify failed (%v): %s",
			waitErr, strings.TrimSpace(stderrBuf.String()))
	}

	var res VerifyResult
	if err := json.Unmarshal(stdoutBuf.Bytes(), &res); err != nil {
		return VerifyResult{}, fmt.Errorf("decode verify JSON (%w): %s",
			err, strings.TrimSpace(stdoutBuf.String()))
	}
	return res, nil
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
