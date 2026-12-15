package main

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
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/cmd/manvibench/swebench"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

const (
	mockDigestGo   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mockDigestRust = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mockDigestTS   = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	mockDigestPy   = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
)

type fakeContainerRuntime struct {
	rejectDigest   bool
	verifyCalls    int
	agentStarts    int
	evalGrades     int
	lastAgentOpts  swebench.AgentContainerOpts
	lastGradePatch string
	gradeFunc      func(opts swebench.GradeOpts) swebench.GradeResult
}

func (f *fakeContainerRuntime) Name() string { return "docker-mock" }

func (f *fakeContainerRuntime) VerifyImageDigest(_ context.Context, image, expectedDigest string) (string, error) {
	f.verifyCalls++
	if f.rejectDigest {
		return "", fmt.Errorf("%w for %s: expected %s", swebench.ErrDigestMismatch, image, expectedDigest)
	}
	return image + "@" + expectedDigest, nil
}

func (f *fakeContainerRuntime) ExtractRepoFromImage(_ context.Context, _, _, hostDestDir, _ string) error {
	if err := os.MkdirAll(hostDestDir, 0o755); err != nil {
		return err
	}
	run := func(args ...string) error {
		cmd := exec.Command("git", append([]string{"-C", hostDestDir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Bench",
			"GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
			"GIT_COMMITTER_NAME=Bench",
			"GIT_COMMITTER_EMAIL=bench@example.com",
			"GIT_COMMITTER_DATE=2026-01-01T00:00:00Z",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %v: %v (%s)", args, err, string(out))
		}
		return nil
	}
	if err := run("init"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(hostDestDir, "bug.txt"), []byte("broken\n"), 0o644); err != nil {
		return err
	}
	if err := run("add", "bug.txt"); err != nil {
		return err
	}
	return run("commit", "-m", "base")
}

func (f *fakeContainerRuntime) StartAgentContainer(_ context.Context, opts swebench.AgentContainerOpts) (swebench.AgentContainer, error) {
	f.agentStarts++
	f.lastAgentOpts = opts
	return &fakeAgentCtr{id: fmt.Sprintf("agent-%d", f.agentStarts), workDir: opts.WorkDir}, nil
}

func (f *fakeContainerRuntime) GradePatchInFreshContainer(_ context.Context, opts swebench.GradeOpts) (swebench.GradeResult, error) {
	f.evalGrades++
	f.lastGradePatch = opts.CandidatePatch
	if f.gradeFunc != nil {
		return f.gradeFunc(opts), nil
	}
	fixed := strings.Contains(opts.CandidatePatch, "fixed")
	regressed := strings.Contains(opts.CandidatePatch, "regress")
	p2pReg := 0
	p2pPassed := len(opts.Instance.PassToPass)
	if regressed && len(opts.Instance.PassToPass) > 0 {
		p2pReg = 1
		p2pPassed--
	}
	f2pPassed := 0
	if fixed {
		f2pPassed = len(opts.Instance.FailToPass)
	}
	return swebench.GradeResult{
		Passed:                fixed && p2pReg == 0,
		PatchApplied:          true,
		FailToPassTotal:       len(opts.Instance.FailToPass),
		FailToPassPassed:      f2pPassed,
		PassToPassTotal:       len(opts.Instance.PassToPass),
		PassToPassPassed:      p2pPassed,
		PassToPassRegressions: p2pReg,
		EvalContainerID:       fmt.Sprintf("eval-%d", f.evalGrades),
		Output:                "fresh eval container ok",
	}, nil
}

type fakeAgentCtr struct {
	id      string
	workDir string
}

func (c *fakeAgentCtr) ID() string      { return c.id }
func (c *fakeAgentCtr) WorkDir() string { return c.workDir }
func (c *fakeAgentCtr) WrapCommand(_ context.Context, argv []string) (*sandbox.WrappedCommand, error) {
	return &sandbox.WrappedCommand{Argv: argv}, nil
}
func (c *fakeAgentCtr) Close(_ context.Context) error { return nil }

func writeFourLangManifest(t *testing.T, dir string) (string, string) {
	t.Helper()
	lines := []string{
		`{"instance_id":"go__math-1","repo":"org/math-go","base_commit":"HEAD","language":"go","problem_statement":"Fix go bug","test_patch":"diff","FAIL_TO_PASS":["TestFix"],"PASS_TO_PASS":["TestBase"],"image":"ghcr.io/swebench/go-math:v1","image_digest":"` + mockDigestGo + `"}`,
		`{"instance_id":"rust__math-2","repo":"org/math-rs","base_commit":"HEAD","language":"rust","problem_statement":"Fix rust bug","test_patch":"diff","FAIL_TO_PASS":["test_fix"],"PASS_TO_PASS":["test_base"],"image":"ghcr.io/swebench/rust-math:v1","image_digest":"` + mockDigestRust + `"}`,
		`{"instance_id":"ts__math-3","repo":"org/math-ts","base_commit":"HEAD","language":"typescript","problem_statement":"Fix ts bug","test_patch":"diff","FAIL_TO_PASS":["test/fix.test.ts"],"PASS_TO_PASS":["test/base.test.ts"],"image":"ghcr.io/swebench/ts-math:v1","image_digest":"` + mockDigestTS + `"}`,
		`{"instance_id":"py__math-4","repo":"org/math-py","base_commit":"HEAD","language":"python","problem_statement":"Fix py bug","test_patch":"diff","FAIL_TO_PASS":["tests/test_fix.py"],"PASS_TO_PASS":["tests/test_base.py"],"image":"ghcr.io/swebench/py-math:v1","image_digest":"` + mockDigestPy + `"}`,
	}
	manifestPath := filepath.Join(dir, "manifest.jsonl")
	if err := os.WriteFile(manifestPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	splitPath := filepath.Join(dir, "split.txt")
	if err := os.WriteFile(splitPath, []byte("go__math-1\nrust__math-2\nts__math-3\npy__math-4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return manifestPath, splitPath
}

func makeWriteReplayProvider(modelName, content string, inTok, outTok int) llm.Provider {
	readArgs, _ := json.Marshal(map[string]any{"path": "bug.txt"})
	writeArgs, _ := json.Marshal(map[string]any{"path": "bug.txt", "content": content})
	return replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           modelName,
			ContextWindow:   65536,
			MaxOutputTokens: 8192,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "c0", Name: "devcouncil_read_file", Arguments: readArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 150, OutputTokens: 25},
			},
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: "c1", Name: "devcouncil_write_file", Arguments: writeArgs},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: inTok, OutputTokens: outTok},
			},
			{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "Done."}},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
			},
		},
	})
}

func TestSWEBenchDigestMismatchFailsLoudly(t *testing.T) {
	tmp := t.TempDir()
	manifestPath, splitPath := writeFourLangManifest(t, tmp)
	rt := &fakeContainerRuntime{rejectDigest: true}

	_, err := Run(context.Background(), RunnerConfig{
		BenchRoot:                repoBenchRoot(t),
		ResultsDir:               filepath.Join(tmp, "results"),
		WorkDir:                  filepath.Join(tmp, "work"),
		DatasetPath:              manifestPath,
		SplitPath:                splitPath,
		Model:                    "replay-multilang",
		ConfigName:               "full",
		Tag:                      "mismatch",
		Repeat:                   1,
		ContainerRuntimeOverride: rt,
		Out:                      &bytes.Buffer{},
		Notes:                    &bytes.Buffer{},
	})
	if err == nil {
		t.Fatal("expected digest mismatch error, got nil")
	}
	if !errors.Is(err, swebench.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch, got: %v", err)
	}
	if rt.agentStarts != 0 {
		t.Fatalf("agent container should never start on digest mismatch, got %d starts", rt.agentStarts)
	}
}

func TestSWEBenchPairedDevMapAblationsAndComparePy(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	tmp := t.TempDir()
	manifestPath, splitPath := writeFourLangManifest(t, tmp)
	resultsDir := filepath.Join(tmp, "results")
	workDir := filepath.Join(tmp, "work")

	devmapBuilds := 0
	seedBase := 100

	runArm := func(cfgName string, devmapOn, coreOnly bool) RunResult {
		rt := &fakeContainerRuntime{}
		var outBuf, notesBuf bytes.Buffer
		res, err := Run(context.Background(), RunnerConfig{
			BenchRoot:     benchRoot,
			ResultsDir:    resultsDir,
			WorkDir:       workDir,
			DatasetPath:   manifestPath,
			SplitPath:     splitPath,
			Model:         "replay-multilang",
			ConfigName:    cfgName,
			Tag:           "paired",
			Repeat:        2,
			SeedBase:      &seedBase,
			MaxSteps:      8,
			Timeout:       2 * time.Minute,
			DevMap:        devmapOn,
			CoreToolsOnly: coreOnly,
			Out:           &outBuf,
			Notes:         &notesBuf,
			ContainerRuntimeOverride: rt,
			DevMapBuilderOverride: func(_ context.Context, ws string) (*devmap.Client, swebench.DevMapReport, error) {
				devmapBuilds++
				return devmap.New("/bin/true", ws), swebench.DevMapReport{
					Enabled:      true,
					Built:        true,
					GenerationID: 1,
					NodeCount:    42,
					EdgeCount:    84,
				}, nil
			},
			ProviderFactory: func(inst swebench.Instance, _ int, dmOn, cOnly bool) llm.Provider {
				// Simulate DevMap lift: full passes all 4, no-devmap fails rust, core-tools-only regresses py.
				content := "fixed\n"
				if !dmOn && inst.Language == "rust" {
					content = "still broken\n"
				}
				if cOnly && inst.Language == "python" {
					content = "fixed\nregress\n"
				}
				return makeWriteReplayProvider("replay-multilang", content, 400, 80)
			},
		})
		if err != nil {
			t.Fatalf("arm %s failed: %v\nnotes:\n%s", cfgName, err, notesBuf.String())
		}
		if rt.evalGrades != 8 {
			t.Fatalf("arm %s: evalGrades = %d, want 8 (4 tasks x 2 repeats)", cfgName, rt.evalGrades)
		}
		return res
	}

	fullRes := runArm("full", true, false)
	noDMRes := runArm("no-devmap", false, false)
	coreRes := runArm("core-tools-only", true, true)

	if devmapBuilds != 16 {
		t.Fatalf("devmapBuilds = %d, want 16 (full + core-tools-only, 8 episodes each)", devmapBuilds)
	}
	if fullRes.Summary["passed"] != 8 || noDMRes.Summary["passed"] != 6 || coreRes.Summary["passed"] != 6 {
		t.Fatalf("unexpected arm pass counts: full=%v no-devmap=%v core=%v",
			fullRes.Summary["passed"], noDMRes.Summary["passed"], coreRes.Summary["passed"])
	}

	// Verify regression count recorded on core-tools-only python episode.
	epRaw, err := os.ReadFile(filepath.Join(coreRes.OutDir, "py__math-4.rep0.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ep EpisodePayload
	if err := json.Unmarshal(epRaw, &ep); err != nil {
		t.Fatal(err)
	}
	if ep.Row.PassToPassRegressions != 1 || ep.Row.Passed {
		t.Fatalf("expected py__math-4 regression=1 and passed=false, got %+v", ep.Row)
	}
	if ep.Row.Language != "python" || ep.Row.ImageDigest != mockDigestPy {
		t.Fatalf("expected language/image_digest populated, got %+v", ep.Row)
	}

	// Verify bench/compare.py ingests all 3 arms cleanly with zero protocol-drift errors.
	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"), "--tag", "paired")
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bench/compare.py failed: %v\noutput:\n%s", err, string(cmpOut))
	}
	outStr := string(cmpOut)
	for _, want := range []string{"replay-multilang [full]", "replay-multilang [no-devmap]", "replay-multilang [core-tools-only]"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("compare.py output missing %q:\n%s", want, outStr)
		}
	}
}

func TestRealDockerContainerIsolationAndFreshEvalGrader(t *testing.T) {
	ctx := context.Background()
	rt, err := swebench.DetectRuntime(ctx, "docker")
	if err != nil {
		t.Skipf("Docker daemon unavailable: %v", err)
	}

	// Build a tiny self-contained Docker image with git + sh for real containment & eval testing.
	buildDir := t.TempDir()
	dockerfile := `FROM alpine:3.20
RUN apk add --no-cache git
RUN mkdir -p /testbed && cd /testbed && \
    git init && \
    git config user.email "bench@example.com" && \
    git config user.name "Bench" && \
    printf 'value=bad\n' > app.cfg && \
    printf 'base=ok\n' > base.cfg && \
    git add app.cfg base.cfg && \
    git commit -m "base"
WORKDIR /testbed
`
	if err := os.WriteFile(filepath.Join(buildDir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	imgTag := "manvibench-isolation-test:local"
	buildCmd := exec.CommandContext(ctx, "docker", "build", "-q", "-t", imgTag, buildDir)
	buildOut, err := buildCmd.CombinedOutput()
	if err != nil {
		t.Skipf("docker build skipped (image pull/build unavailable): %v\n%s", err, string(buildOut))
	}
	defer func() {
		_ = exec.Command("docker", "rmi", "-f", imgTag).Run()
	}()

	idOut, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", "{{.Id}}", imgTag).Output()
	if err != nil {
		t.Fatalf("inspect image id: %v", err)
	}
	realDigest := strings.TrimSpace(string(idOut))

	// 1. Verify digest succeeds on real digest and fails loudly on wrong digest.
	verifiedRef, err := rt.VerifyImageDigest(ctx, imgTag, realDigest)
	if err != nil {
		t.Fatalf("VerifyImageDigest(real) failed: %v", err)
	}
	wrongDigest := "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := rt.VerifyImageDigest(ctx, imgTag, wrongDigest); !errors.Is(err, swebench.ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch for wrong digest, got: %v", err)
	}

	// 2. Extract repo and start agent container with --network=none, private /tmp, and :ro host tools.
	wsDir := filepath.Join(t.TempDir(), "workspace")
	if err := rt.ExtractRepoFromImage(ctx, verifiedRef, "/testbed", wsDir, "HEAD"); err != nil {
		t.Fatalf("ExtractRepoFromImage: %v", err)
	}
	hostTools := t.TempDir()
	if err := os.WriteFile(filepath.Join(hostTools, "tool.txt"), []byte("ro-tool"), 0o644); err != nil {
		t.Fatal(err)
	}

	agentCtr, err := rt.StartAgentContainer(ctx, swebench.AgentContainerOpts{
		InstanceID:    "iso__test-1",
		ImageRef:      verifiedRef,
		WorkspaceHost: wsDir,
		WorkDir:       "/testbed",
		ReadOnlyMounts: []swebench.ReadOnlyMount{
			{HostPath: hostTools, ContainerPath: "/opt/manvibench-tools"},
		},
	})
	if err != nil {
		t.Fatalf("StartAgentContainer: %v", err)
	}
	defer func() { _ = agentCtr.Close(context.Background()) }()

	// Verify private /tmp does not leak to host /tmp.
	marker := fmt.Sprintf("manvibench-private-tmp-%d.txt", time.Now().UnixNano())
	wrapped, err := agentCtr.WrapCommand(ctx, []string{"sh", "-c", "echo secret > /tmp/" + marker + " && test -f /tmp/" + marker})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, wrapped.Argv[0], wrapped.Argv[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("write inside container /tmp failed: %v\n%s", err, string(out))
	}
	if _, err := os.Stat(filepath.Join(os.TempDir(), marker)); err == nil {
		t.Fatalf("container /tmp write leaked to host %s!", filepath.Join(os.TempDir(), marker))
	}

	// Verify read-only host tools mount rejects writes.
	roWrapped, _ := agentCtr.WrapCommand(ctx, []string{"sh", "-c", "touch /opt/manvibench-tools/escape 2>/dev/null"})
	if err := exec.CommandContext(ctx, roWrapped.Argv[0], roWrapped.Argv[1:]...).Run(); err == nil {
		t.Fatal("expected write to read-only host tools mount to fail")
	}

	// 3. Edit workspace, extract git diff, and grade in a FRESH isolated evaluation container.
	if err := os.WriteFile(filepath.Join(wsDir, "app.cfg"), []byte("value=good\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch, err := swebench.ExtractGitDiff(ctx, wsDir, "HEAD")
	if err != nil {
		t.Fatalf("ExtractGitDiff: %v", err)
	}

	hiddenTestPatch := `diff --git a/hidden_check.sh b/hidden_check.sh
new file mode 100755
--- /dev/null
+++ b/hidden_check.sh
@@ -0,0 +1,5 @@
+#!/bin/sh
+case "$1" in
+  f2p_check) grep -q 'value=good' app.cfg ;;
+  p2p_check) grep -q 'base=ok' base.cfg ;;
+esac
`
	inst := swebench.Instance{
		InstanceID:      "iso__test-1",
		BaseCommit:      "HEAD",
		Language:        "go",
		WorkDir:         "/testbed",
		TestPatch:       hiddenTestPatch,
		FailToPass:      []string{"f2p_check"},
		PassToPass:      []string{"p2p_check"},
		TestCmdTemplate: "sh hidden_check.sh {{test}}",
		TimeoutSec:      60,
	}

	gradeRes, err := rt.GradePatchInFreshContainer(ctx, swebench.GradeOpts{
		Instance:       inst,
		ImageRef:       verifiedRef,
		CandidatePatch: patch,
		Timeout:        60 * time.Second,
	})
	if err != nil {
		t.Fatalf("GradePatchInFreshContainer: %v", err)
	}
	if !gradeRes.Passed || gradeRes.FailToPassPassed != 1 || gradeRes.PassToPassRegressions != 0 {
		t.Fatalf("expected passing fresh eval grade, got %+v", gradeRes)
	}
	if gradeRes.EvalContainerID == agentCtr.ID() {
		t.Fatalf("eval container must be distinct from agent container (both %s)", gradeRes.EvalContainerID)
	}

	// Verify regression detection in fresh eval container.
	if err := os.WriteFile(filepath.Join(wsDir, "base.cfg"), []byte("base=broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	regPatch, err := swebench.ExtractGitDiff(ctx, wsDir, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	regRes, err := rt.GradePatchInFreshContainer(ctx, swebench.GradeOpts{
		Instance:       inst,
		ImageRef:       verifiedRef,
		CandidatePatch: regPatch,
		Timeout:        60 * time.Second,
	})
	if err != nil {
		t.Fatalf("GradePatchInFreshContainer (regression): %v", err)
	}
	if regRes.Passed || regRes.FailToPassPassed != 1 || regRes.PassToPassRegressions != 1 {
		t.Fatalf("expected regression detection (f2p=1, p2p_reg=1, passed=false), got %+v", regRes)
	}
}

func TestDevMapFlagTogglesDevCouncilCodeCoreSurface(t *testing.T) {
	ws := t.TempDir()
	reg, err := harnessrun.BuildFlagRegistry(map[string]string{
		flags.HarnessPosture: flags.PostureStrict,
	})
	if err != nil {
		t.Fatalf("BuildFlagRegistry: %v", err)
	}

	// Without DevMap, devcouncil_code is Extended (excluded from core surface).
	pOff, err := harnessrun.BuildPipeline(harnessrun.PipelineConfig{
		Flags:                 reg,
		Root:                  ws,
		ExecContainment:       devcouncil.ContainmentOff,
		ExecContainmentTmpDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("BuildPipeline(devmap=off): %v", err)
	}
	defer pOff.Close()
	if hasSchema(pOff.Tools.CoreSchemas(), "devcouncil_code") {
		t.Fatal("expected devcouncil_code to be excluded from core tools when Map is nil")
	}

	// With DevMap attached, devcouncil_code is promoted to the core tool surface.
	pOn, err := harnessrun.BuildPipeline(harnessrun.PipelineConfig{
		Flags:                 reg,
		Root:                  ws,
		ExecContainment:       devcouncil.ContainmentOff,
		ExecContainmentTmpDir: t.TempDir(),
		Map:                   devmap.New("/bin/true", ws),
	})
	if err != nil {
		t.Fatalf("BuildPipeline(devmap=on): %v", err)
	}
	defer pOn.Close()
	if !hasSchema(pOn.Tools.CoreSchemas(), "devcouncil_code") {
		t.Fatal("expected devcouncil_code to be present in core tools when Map is attached")
	}
}

func hasSchema(list []llm.ToolSchema, name string) bool {
	for _, s := range list {
		if s.Name == name {
			return true
		}
	}
	return false
}

func TestCommittedMultilangManifestSweep(t *testing.T) {
	benchRoot := repoBenchRoot(t)
	manifestPath := filepath.Join(benchRoot, "datasets", "swebench-multilingual", "manifest.jsonl")
	splitPath := filepath.Join(benchRoot, "datasets", "swebench-multilingual", "split.txt")

	resultsDir := filepath.Join(t.TempDir(), "results")
	if os.Getenv("MANVIBENCH_REGENERATE_RESULTS") == "1" {
		resultsDir = filepath.Join(benchRoot, "results")
	}
	workDir := filepath.Join(t.TempDir(), "work")
	seedBase := 100

	arms := []struct {
		name     string
		devmapOn bool
		coreOnly bool
	}{
		{name: "full", devmapOn: true, coreOnly: false},
		{name: "no-devmap", devmapOn: false, coreOnly: false},
		{name: "core-tools-only", devmapOn: true, coreOnly: true},
	}

	for _, arm := range arms {
		rt := &fakeContainerRuntime{}
		var outBuf, notesBuf bytes.Buffer
		res, err := Run(context.Background(), RunnerConfig{
			BenchRoot:     benchRoot,
			ResultsDir:    resultsDir,
			WorkDir:       workDir,
			DatasetPath:   manifestPath,
			SplitPath:     splitPath,
			Model:         "replay-multilang-v1",
			ConfigName:    arm.name,
			Tag:           "multilang-v1",
			Repeat:        3,
			SeedBase:      &seedBase,
			Force:         true,
			MaxSteps:      12,
			Timeout:       2 * time.Minute,
			DevMap:        arm.devmapOn,
			CoreToolsOnly: arm.coreOnly,
			HarnessPosture: "dev",
			Out:           &outBuf,
			Notes:         &notesBuf,
			ContainerRuntimeOverride: rt,
			DevMapBuilderOverride: func(_ context.Context, ws string) (*devmap.Client, swebench.DevMapReport, error) {
				return devmap.New("/bin/true", ws), swebench.DevMapReport{
					Enabled:      true,
					Built:        true,
					GenerationID: 1,
					NodeCount:    128,
					EdgeCount:    312,
				}, nil
			},
			ProviderFactory: func(inst swebench.Instance, rep int, dmOn, cOnly bool) llm.Provider {
				// Deterministic harness-verification fixture exercising pass, fail,
				// and pass-to-pass regression scoring across Go, Rust, TS, and Python.
				content := "fixed\n"
				inTok, outTok := 620, 140
				if !dmOn {
					inTok, outTok = 940, 210
					switch inst.InstanceID {
					case "rust__toml-span-201":
						content = "still broken\n"
					case "ts__schema-narrow-301":
						if rep != 2 {
							content = "still broken\n"
						}
					case "go__http-router-102":
						if rep == 0 {
							content = "fixed\nregress\n"
						}
					}
				} else if cOnly {
					inTok, outTok = 780, 180
					switch inst.InstanceID {
					case "rust__graph-topo-202":
						if rep != 1 {
							content = "still broken\n"
						}
					case "py__lru-ttl-402":
						if rep == 0 {
							content = "fixed\nregress\n"
						}
					}
				} else {
					// full arm: passes 23/24 episodes (1 non-trivial failure on rep 2 of rust__graph-topo-202)
					if inst.InstanceID == "rust__graph-topo-202" && rep == 2 {
						content = "still broken\n"
					}
				}
				return makeWriteReplayProvider("replay-multilang-v1", content, inTok, outTok)
			},
		})
		if err != nil {
			t.Fatalf("arm %s failed: %v\nnotes:\n%s", arm.name, err, notesBuf.String())
		}
		if res.Summary["passed"] == 0 {
			t.Fatalf("arm %s had 0 passed episodes: %+v", arm.name, res.Summary)
		}
	}

	cmpCmd := exec.CommandContext(context.Background(), "python3", filepath.Join(benchRoot, "compare.py"), "--tag", "multilang-v1")
	cmpCmd.Env = append(os.Environ(), "MH_RESULTS="+resultsDir)
	cmpOut, err := cmpCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("compare.py failed on multilang-v1 cells: %v\n%s", err, string(cmpOut))
	}
	if !strings.Contains(string(cmpOut), "replay-multilang-v1 [full]") {
		t.Errorf("compare.py output missing replay-multilang-v1 [full]:\n%s", string(cmpOut))
	}
}
