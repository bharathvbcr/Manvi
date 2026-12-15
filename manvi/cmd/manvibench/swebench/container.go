package swebench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// ErrDigestMismatch is returned when a container image's digest does not match
// the pinned digest in the dataset manifest.
var ErrDigestMismatch = errors.New("container image digest mismatch")

// ReadOnlyMount maps a host path into the container read-only.
type ReadOnlyMount struct {
	HostPath      string
	ContainerPath string
}

// AgentContainerOpts configures the per-instance agent container.
type AgentContainerOpts struct {
	InstanceID     string
	ImageRef       string
	WorkspaceHost  string
	WorkDir        string
	ReadOnlyMounts []ReadOnlyMount
	TmpfsSizeMB    int
}

// AgentContainer represents a running, network-disabled per-instance container
// with private /tmp and read-only host tool mounts.
type AgentContainer interface {
	ID() string
	WorkDir() string
	WrapCommand(ctx context.Context, argv []string) (*sandbox.WrappedCommand, error)
	Close(ctx context.Context) error
}

// GradeOpts configures isolated patch grading in a fresh evaluation container.
type GradeOpts struct {
	Instance       Instance
	ImageRef       string
	CandidatePatch string
	Timeout        time.Duration
}

// GradeResult records fail-to-pass resolution and pass-to-pass regression counts
// from the isolated evaluation container.
type GradeResult struct {
	Passed                bool            `json:"passed"`
	PatchApplied          bool            `json:"patch_applied"`
	PatchApplyError       string          `json:"patch_apply_error,omitempty"`
	FailToPassTotal       int             `json:"fail_to_pass_total"`
	FailToPassPassed      int             `json:"fail_to_pass_passed"`
	PassToPassTotal       int             `json:"pass_to_pass_total"`
	PassToPassPassed      int             `json:"pass_to_pass_passed"`
	PassToPassRegressions int             `json:"pass_to_pass_regressions"`
	FailToPassResults     map[string]bool `json:"fail_to_pass_results"`
	PassToPassResults     map[string]bool `json:"pass_to_pass_results"`
	EvalContainerID       string          `json:"eval_container_id,omitempty"`
	Output                string          `json:"output"`
}

// Runtime abstracts Docker/Podman container operations so unit tests can mock
// container execution while production sweeps use the real CLI runtime.
type Runtime interface {
	Name() string
	VerifyImageDigest(ctx context.Context, image, expectedDigest string) (string, error)
	ExtractRepoFromImage(ctx context.Context, imageRef, containerWorkdir, hostDestDir, baseCommit string) error
	StartAgentContainer(ctx context.Context, opts AgentContainerOpts) (AgentContainer, error)
	GradePatchInFreshContainer(ctx context.Context, opts GradeOpts) (GradeResult, error)
}

// CLIRuntime implements Runtime via the `docker` or `podman` CLI.
type CLIRuntime struct {
	Binary string // resolved path to docker or podman
	Engine string // "docker" or "podman"
}

// DetectRuntime finds and verifies a usable Docker or Podman CLI runtime.
func DetectRuntime(ctx context.Context, preference string) (*CLIRuntime, error) {
	pref := strings.ToLower(strings.TrimSpace(preference))
	var candidates []string
	switch pref {
	case "", "auto":
		candidates = []string{"docker", "podman"}
	case "docker", "podman":
		candidates = []string{pref}
	default:
		return nil, fmt.Errorf("unsupported container runtime %q (want auto, docker, or podman)", preference)
	}

	var errs []string
	for _, eng := range candidates {
		bin, err := exec.LookPath(eng)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: not in PATH", eng))
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(probeCtx, bin, "info", "--format", "{{.OSType}}") //nolint:gosec // probing configured container engine
		out, runErr := cmd.CombinedOutput()
		cancel()
		if runErr != nil {
			errs = append(errs, fmt.Sprintf("%s: daemon unreachable (%v: %s)", eng, runErr, strings.TrimSpace(string(out))))
			continue
		}
		return &CLIRuntime{Binary: bin, Engine: eng}, nil
	}
	return nil, fmt.Errorf("no usable container runtime available (%s)", strings.Join(errs, "; "))
}

func (r *CLIRuntime) Name() string { return r.Engine }

// VerifyImageDigest checks that image exists (pulling by pinned digest if not
// present locally) and that its inspected digest matches expectedDigest.
// Fails loudly with ErrDigestMismatch if the digest does not match.
func (r *CLIRuntime) VerifyImageDigest(ctx context.Context, image, expectedDigest string) (string, error) {
	expected := strings.ToLower(strings.TrimSpace(expectedDigest))
	if !IsValidSHA256Digest(expected) {
		return "", fmt.Errorf("%w: invalid expected digest %q", ErrDigestMismatch, expectedDigest)
	}

	// First try inspecting the local image reference as given.
	digests, imgID, err := r.inspectImage(ctx, image)
	if err != nil {
		// Not present locally: pull by pinned digest.
		pullRef := image
		if !strings.Contains(pullRef, "@sha256:") {
			pullRef = image + "@" + expected
		}
		if pullErr := r.runNoOutput(ctx, "pull", pullRef); pullErr != nil {
			return "", fmt.Errorf("pull pinned image %s: %w", pullRef, pullErr)
		}
		digests, imgID, err = r.inspectImage(ctx, pullRef)
		if err != nil {
			return "", fmt.Errorf("inspect pulled image %s: %w", pullRef, err)
		}
		if digestMatches(expected, digests, imgID) {
			return pullRef, nil
		}
		return "", fmt.Errorf("%w for %s: expected %s, got repo_digests=%v id=%s",
			ErrDigestMismatch, pullRef, expected, digests, imgID)
	}

	if digestMatches(expected, digests, imgID) {
		return image, nil
	}
	return "", fmt.Errorf("%w for %s: expected %s, got repo_digests=%v id=%s",
		ErrDigestMismatch, image, expected, digests, imgID)
}

func (r *CLIRuntime) inspectImage(ctx context.Context, ref string) ([]string, string, error) {
	out, err := r.runCombined(ctx, "image", "inspect", "--format", `{{json .RepoDigests}}||{{.Id}}`, ref)
	if err != nil {
		return nil, "", err
	}
	parts := strings.SplitN(strings.TrimSpace(out), "||", 2)
	if len(parts) != 2 {
		return nil, "", fmt.Errorf("unexpected inspect output for %s: %q", ref, out)
	}
	var repoDigests []string
	if strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[0]) != "null" {
		if err := json.Unmarshal([]byte(parts[0]), &repoDigests); err != nil {
			return nil, "", fmt.Errorf("parse RepoDigests for %s: %w", ref, err)
		}
	}
	return repoDigests, strings.ToLower(strings.TrimSpace(parts[1])), nil
}

func digestMatches(expected string, repoDigests []string, imageID string) bool {
	if strings.ToLower(strings.TrimSpace(imageID)) == expected {
		return true
	}
	for _, rd := range repoDigests {
		rd = strings.ToLower(strings.TrimSpace(rd))
		if rd == expected || strings.HasSuffix(rd, "@"+expected) {
			return true
		}
	}
	return false
}

// ExtractRepoFromImage copies containerWorkdir out of a stopped container
// created from imageRef into hostDestDir and ensures baseCommit is checked out.
func (r *CLIRuntime) ExtractRepoFromImage(ctx context.Context, imageRef, containerWorkdir, hostDestDir, baseCommit string) error {
	if err := os.RemoveAll(hostDestDir); err != nil {
		return fmt.Errorf("clean workspace %s: %w", hostDestDir, err)
	}
	if err := os.MkdirAll(hostDestDir, 0o755); err != nil {
		return fmt.Errorf("create workspace %s: %w", hostDestDir, err)
	}
	cidOut, err := r.runCombined(ctx, "create", "--network=none", imageRef, "true")
	if err != nil {
		return fmt.Errorf("create extract container for %s: %w", imageRef, err)
	}
	cid := strings.TrimSpace(cidOut)
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = r.runNoOutput(cleanCtx, "rm", "-f", cid)
	}()

	src := fmt.Sprintf("%s:%s/.", cid, strings.TrimRight(containerWorkdir, "/"))
	if err := r.runNoOutput(ctx, "cp", src, hostDestDir); err != nil {
		return fmt.Errorf("copy %s to %s: %w", src, hostDestDir, err)
	}
	if baseCommit != "" {
		if _, err := os.Stat(filepath.Join(hostDestDir, ".git")); err == nil {
			if _, err := runGit(ctx, hostDestDir, "checkout", "-f", baseCommit); err != nil {
				return fmt.Errorf("checkout base_commit %s: %w", baseCommit, err)
			}
			_, _ = runGit(ctx, hostDestDir, "clean", "-fd")
		}
	}
	return nil
}

// BuildAgentRunArgs constructs the container launch arguments enforcing:
//   - --network=none (no network during agent execution)
//   - --tmpfs /tmp:rw,nosuid,nodev,size=<N>m (private /tmp, never host /tmp)
//   - read-only mounts for any host benchmark tooling
//   - workspace bind mount at opts.WorkDir
func BuildAgentRunArgs(opts AgentContainerOpts) []string {
	tmpfsMB := opts.TmpfsSizeMB
	if tmpfsMB <= 0 {
		tmpfsMB = 512
	}
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = "/testbed"
	}
	args := []string{
		"run", "-d",
		"--network=none",
		"--tmpfs", fmt.Sprintf("/tmp:rw,nosuid,nodev,size=%dm", tmpfsMB),
		"--label", "manvibench.role=agent",
		"--label", "manvibench.instance=" + opts.InstanceID,
		"-w", workDir,
		"-v", fmt.Sprintf("%s:%s:rw", opts.WorkspaceHost, workDir),
	}
	for _, m := range opts.ReadOnlyMounts {
		if strings.TrimSpace(m.HostPath) == "" || strings.TrimSpace(m.ContainerPath) == "" {
			continue
		}
		args = append(args, "-v", fmt.Sprintf("%s:%s:ro", m.HostPath, m.ContainerPath))
	}
	args = append(args, opts.ImageRef, "sh", "-c", "while true; do sleep 3600; done")
	return args
}

// StartAgentContainer starts a detached per-instance agent container.
func (r *CLIRuntime) StartAgentContainer(ctx context.Context, opts AgentContainerOpts) (AgentContainer, error) {
	args := BuildAgentRunArgs(opts)
	out, err := r.runCombined(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("start agent container for %s: %w", opts.InstanceID, err)
	}
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = "/testbed"
	}
	return &cliAgentContainer{
		rt:      r,
		id:      strings.TrimSpace(out),
		workDir: workDir,
	}, nil
}

type cliAgentContainer struct {
	rt      *CLIRuntime
	id      string
	workDir string
}

func (c *cliAgentContainer) ID() string      { return c.id }
func (c *cliAgentContainer) WorkDir() string { return c.workDir }

func (c *cliAgentContainer) WrapCommand(_ context.Context, argv []string) (*sandbox.WrappedCommand, error) {
	wrapped := make([]string, 0, len(argv)+5)
	wrapped = append(wrapped, c.rt.Binary, "exec", "-w", c.workDir, c.id)
	wrapped = append(wrapped, argv...)
	return &sandbox.WrappedCommand{Argv: wrapped}, nil
}

func (c *cliAgentContainer) Close(ctx context.Context) error {
	cleanCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return c.rt.runNoOutput(cleanCtx, "rm", "-f", c.id)
}

// GradePatchInFreshContainer launches a brand-new, isolated evaluation
// container from opts.ImageRef (--network=none, private /tmp, read-only patch
// mount), applies the candidate patch and hidden test_patch, and runs all
// FAIL_TO_PASS and PASS_TO_PASS tests.
func (r *CLIRuntime) GradePatchInFreshContainer(ctx context.Context, opts GradeOpts) (GradeResult, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = time.Duration(opts.Instance.TimeoutSec) * time.Second
	}
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	evalCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	patchDir, err := os.MkdirTemp("", "manvibench-eval-*")
	if err != nil {
		return GradeResult{}, fmt.Errorf("create eval patch dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(patchDir) }()
	// Make patchDir readable by any container UID.
	_ = os.Chmod(patchDir, 0o755)

	candPath := filepath.Join(patchDir, "candidate.patch")
	testPatchPath := filepath.Join(patchDir, "test.patch")
	if err := os.WriteFile(candPath, []byte(opts.CandidatePatch), 0o644); err != nil {
		return GradeResult{}, fmt.Errorf("write candidate.patch: %w", err)
	}
	if err := os.WriteFile(testPatchPath, []byte(opts.Instance.TestPatch), 0o644); err != nil {
		return GradeResult{}, fmt.Errorf("write test.patch: %w", err)
	}

	workDir := opts.Instance.WorkDir
	if workDir == "" {
		workDir = "/testbed"
	}

	// Start a fresh evaluation container completely separate from the agent container.
	runArgs := []string{
		"run", "-d",
		"--network=none",
		"--tmpfs", "/tmp:rw,nosuid,nodev,size=512m",
		"--label", "manvibench.role=eval",
		"--label", "manvibench.instance=" + opts.Instance.InstanceID,
		"-w", workDir,
		"-v", fmt.Sprintf("%s:/eval:ro", patchDir),
		opts.ImageRef,
		"sh", "-c", "while true; do sleep 3600; done",
	}
	cidOut, err := r.runCombined(evalCtx, runArgs...)
	if err != nil {
		return GradeResult{}, fmt.Errorf("start fresh eval container for %s: %w", opts.Instance.InstanceID, err)
	}
	cid := strings.TrimSpace(cidOut)
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		_ = r.runNoOutput(cleanCtx, "rm", "-f", cid)
	}()

	res := GradeResult{
		FailToPassTotal:   len(opts.Instance.FailToPass),
		PassToPassTotal:   len(opts.Instance.PassToPass),
		FailToPassResults: make(map[string]bool, len(opts.Instance.FailToPass)),
		PassToPassResults: make(map[string]bool, len(opts.Instance.PassToPass)),
		EvalContainerID:   cid,
	}
	var outBuf strings.Builder

	// 1. Reset repository to base_commit inside the fresh eval container.
	resetScript := fmt.Sprintf("git -c safe.directory='*' checkout -f %s && git -c safe.directory='*' clean -fd",
		shellQuote(opts.Instance.BaseCommit))
	if out, err := r.execInContainer(evalCtx, cid, workDir, resetScript); err != nil {
		outBuf.WriteString("[reset error]\n" + out + "\n")
		res.PatchApplyError = fmt.Sprintf("reset to base_commit failed: %v", err)
		res.Output = truncateOutput(outBuf.String())
		return res, nil
	}

	// 2. Apply candidate patch if non-empty.
	if strings.TrimSpace(opts.CandidatePatch) != "" {
		applyOut, applyErr := r.execInContainer(evalCtx, cid, workDir,
			"git -c safe.directory='*' apply --whitespace=nowarn /eval/candidate.patch")
		if applyErr != nil {
			outBuf.WriteString("[candidate patch apply failed]\n" + applyOut + "\n")
			res.PatchApplied = false
			res.PatchApplyError = strings.TrimSpace(applyOut)
			if res.PatchApplyError == "" {
				res.PatchApplyError = applyErr.Error()
			}
			res.Output = truncateOutput(outBuf.String())
			return res, nil
		}
	}
	res.PatchApplied = true

	// 3. Apply hidden benchmark test_patch if non-empty.
	if strings.TrimSpace(opts.Instance.TestPatch) != "" {
		testApplyOut, testApplyErr := r.execInContainer(evalCtx, cid, workDir,
			"git -c safe.directory='*' apply --whitespace=nowarn /eval/test.patch")
		if testApplyErr != nil {
			outBuf.WriteString("[hidden test_patch apply failed]\n" + testApplyOut + "\n")
			res.PatchApplyError = "hidden test_patch apply failed: " + strings.TrimSpace(testApplyOut)
			res.Output = truncateOutput(outBuf.String())
			return res, nil
		}
	}

	// 4. Execute FAIL_TO_PASS tests.
	for _, testID := range opts.Instance.FailToPass {
		cmdStr := BuildTestCommand(opts.Instance, testID)
		tOut, tErr := r.execInContainer(evalCtx, cid, workDir, cmdStr)
		ok := tErr == nil
		res.FailToPassResults[testID] = ok
		if ok {
			res.FailToPassPassed++
		}
		fmt.Fprintf(&outBuf, "=== FAIL_TO_PASS %s (pass=%v) ===\n%s\n", testID, ok, strings.TrimSpace(tOut))
	}

	// 5. Execute PASS_TO_PASS regression tests.
	for _, testID := range opts.Instance.PassToPass {
		cmdStr := BuildTestCommand(opts.Instance, testID)
		tOut, tErr := r.execInContainer(evalCtx, cid, workDir, cmdStr)
		ok := tErr == nil
		res.PassToPassResults[testID] = ok
		if ok {
			res.PassToPassPassed++
		} else {
			res.PassToPassRegressions++
		}
		fmt.Fprintf(&outBuf, "=== PASS_TO_PASS %s (pass=%v) ===\n%s\n", testID, ok, strings.TrimSpace(tOut))
	}

	res.Passed = res.PatchApplied &&
		res.FailToPassPassed == res.FailToPassTotal &&
		res.PassToPassRegressions == 0
	res.Output = truncateOutput(outBuf.String())
	return res, nil
}

// BuildTestCommand constructs the shell command to run a single test target
// inside the evaluation container for Go, Rust, TypeScript, or Python.
func BuildTestCommand(inst Instance, testID string) string {
	if strings.TrimSpace(inst.TestCmdTemplate) != "" {
		return strings.ReplaceAll(inst.TestCmdTemplate, "{{test}}", shellQuote(testID))
	}
	if strings.TrimSpace(inst.TestCmd) != "" {
		return inst.TestCmd + " " + shellQuote(testID)
	}
	switch inst.Language {
	case "go":
		// Supports either "./pkg::TestName" or plain "TestName" / "./pkg".
		if pkg, fn, ok := strings.Cut(testID, "::"); ok {
			return fmt.Sprintf("go test -v %s -run %s", shellQuote(pkg), shellQuote("^"+fn+"$"))
		}
		if strings.HasPrefix(testID, "./") || strings.Contains(testID, "/") {
			return fmt.Sprintf("go test -v %s", shellQuote(testID))
		}
		return fmt.Sprintf("go test -v ./... -run %s", shellQuote("^"+testID+"$"))
	case "rust":
		return fmt.Sprintf("cargo test %s -- --exact", shellQuote(testID))
	case "typescript":
		return fmt.Sprintf("npm test -- %s", shellQuote(testID))
	case "python":
		return fmt.Sprintf("pytest -q %s", shellQuote(testID))
	default:
		return testID
	}
}

func (r *CLIRuntime) execInContainer(ctx context.Context, cid, workDir, script string) (string, error) {
	return r.runCombined(ctx, "exec", "-w", workDir, cid, "sh", "-c", script)
}

func (r *CLIRuntime) runCombined(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, r.Binary, args...) //nolint:gosec // container CLI with controlled arguments
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if err != nil {
		return buf.String(), fmt.Errorf("%s %s: %w (%s)", r.Engine, strings.Join(args[:min(len(args), 3)], " "), err, strings.TrimSpace(buf.String()))
	}
	return buf.String(), nil
}

func (r *CLIRuntime) runNoOutput(ctx context.Context, args ...string) error {
	_, err := r.runCombined(ctx, args...)
	return err
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func truncateOutput(s string) string {
	const maxBytes = 64 << 10
	if len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "\n... [truncated]"
}
