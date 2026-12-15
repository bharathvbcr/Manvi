package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// RunnerConfig controls a manvibench sweep over bench/tasks/.
type RunnerConfig struct {
	BenchRoot          string
	TasksDir           string
	ResultsDir         string
	WorkDir            string
	Provider           string
	Model              string
	ConfigName         string
	Tag                string
	Tasks              []string
	Repeat             int
	RepOffset          int
	MaxSteps           int
	Timeout            time.Duration
	Effort             string
	EffortCeiling      string
	CoreToolsOnly      bool
	Force              bool
	ShareGPU           bool
	AllowUncontained   bool
	EndOfTurnCheck     bool
	DCVerifyGate       bool
	DCVerifyBin        string
	PostTurnMaxBounces int
	Out                io.Writer
	Notes              io.Writer
	// ProviderOverride, when non-nil, injects a deterministic provider (such as
	// replay.Provider) for testing without contacting a live LLM endpoint.
	ProviderOverride llm.Provider
}

// RunResult summarizes a completed manvibench cell invocation.
type RunResult struct {
	OutDir          string
	EpisodesWritten int
	EpisodesKept    int
	Summary         map[string]any
}

// Run executes the configured tasks across repeats, driving agent.Loop
// in-process via internal/harnessrun and delegating grading to
// `python3 -m mh.bench verify`.
func Run(ctx context.Context, cfg RunnerConfig) (RunResult, error) {
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.Notes == nil {
		cfg.Notes = os.Stderr
	}
	if cfg.Repeat <= 0 {
		return RunResult{}, fmt.Errorf("--repeat must be >= 1, got %d", cfg.Repeat)
	}
	if cfg.RepOffset < 0 {
		return RunResult{}, fmt.Errorf("--rep-offset must be >= 0, got %d", cfg.RepOffset)
	}
	if cfg.PostTurnMaxBounces < 0 {
		return RunResult{}, fmt.Errorf("--post-turn-max-bounces must be >= 0, got %d", cfg.PostTurnMaxBounces)
	}
	gateActive := cfg.EndOfTurnCheck || cfg.DCVerifyGate
	effectiveMaxBounces := cfg.PostTurnMaxBounces
	if gateActive && effectiveMaxBounces == 0 {
		effectiveMaxBounces = agent.MaxCheckpointBounces
	}
	dcverifyBin := resolveDCVerifyBin(cfg.DCVerifyBin)
	if cfg.DCVerifyGate {
		if dcverifyBin == "" {
			return RunResult{}, fmt.Errorf("--dcverify-gate requires a healthy dcverify binary via --dcverify-bin or MANVI_VERIFY_BINARY")
		}
		if err := devcouncil.VerifierAvailable(ctx, dcverifyBin); err != nil {
			return RunResult{}, fmt.Errorf("--dcverify-gate startup probe failed for %q: %w", dcverifyBin, err)
		}
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] dcverify startup probe ok: %s\n", dcverifyBin)
	}
	if cfg.ConfigName == "" {
		cfg.ConfigName = "manvi"
	}
	if cfg.Tag == "" {
		cfg.Tag = time.Now().UTC().Format("20060102T150405Z")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Minute
	}
	if cfg.TasksDir == "" {
		cfg.TasksDir = filepath.Join(cfg.BenchRoot, "tasks")
	}
	if cfg.ResultsDir == "" {
		cfg.ResultsDir = filepath.Join(cfg.BenchRoot, "results")
	}
	if cfg.WorkDir == "" {
		cfg.WorkDir = filepath.Join(cfg.BenchRoot, ".manvibench-work")
	}

	allowUncontained := IsUncontainedOptOut(cfg.AllowUncontained)
	if !allowUncontained {
		probe := ContainmentProvesItself(ctx, cfg.BenchRoot, cfg.TasksDir)
		if !probe.OK {
			return RunResult{}, fmt.Errorf("%w (%s): %s; fix the backend or pass --allow-uncontained / %s=1",
				errContainmentRefused, probe.Backend, probe.Detail, uncontainedEnvKey)
		}
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] containment self-probe ok (%s): %s\n", probe.Backend, probe.Detail)
	} else {
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] WARNING: running with OS containment opted out\n")
	}

	tasks, err := LoadTasks(cfg.TasksDir, cfg.Tasks)
	if err != nil {
		return RunResult{}, err
	}
	if len(tasks) == 0 {
		return RunResult{}, fmt.Errorf("no tasks found in %s", cfg.TasksDir)
	}

	flagOverrides := map[string]string{
		flags.HarnessPosture: flags.PostureDev,
	}
	if cfg.Provider != "" {
		flagOverrides[flags.LLMDefaultProvider] = cfg.Provider
	}
	if cfg.CoreToolsOnly {
		flagOverrides[harnessrun.CoreToolsOnlyKey] = "true"
	}
	if cfg.Effort != "" {
		flagOverrides[flags.LLMEffort] = cfg.Effort
	}
	if cfg.EffortCeiling != "" {
		flagOverrides[flags.LLMEffortCeiling] = cfg.EffortCeiling
	}

	reg, err := harnessrun.BuildFlagRegistry(flagOverrides)
	if err != nil {
		return RunResult{}, err
	}

	maxSteps := cfg.MaxSteps
	if maxSteps <= 0 {
		maxSteps = harnessrun.MaxSteps(reg)
	}

	providerName := cfg.Provider
	if cfg.ProviderOverride != nil {
		providerName = cfg.ProviderOverride.Name()
	} else if providerName == "" {
		providerName, _, _ = reg.String(flags.LLMDefaultProvider)
	}

	// Coordinate local GPU memory residency before running local model episodes.
	var releaseLease func()
	if cfg.ProviderOverride == nil && providerName == local.Name {
		baseURL, _, _ := reg.String(flags.LLMLocalBaseURL)
		if err := CheckLocalResidency(ctx, cfg.ResultsDir, baseURL, cfg.Model, cfg.ShareGPU); err != nil {
			return RunResult{}, err
		}
		releaseLease, err = AcquireRunnerLease(cfg.ResultsDir, cfg.Model)
		if err != nil {
			return RunResult{}, err
		}
		defer releaseLease()
	}

	modelLabel := cfg.Model
	if modelLabel == "" {
		modelLabel = providerName
	}
	cellDirName := fmt.Sprintf("%s__%s__%s", Slugify(modelLabel), Slugify(cfg.ConfigName), Slugify(cfg.Tag))
	outdir := filepath.Join(cfg.ResultsDir, cellDirName)
	if err := os.MkdirAll(outdir, 0o755); err != nil {
		return RunResult{}, err
	}

	configMeta := map[string]any{
		"name":                  cfg.ConfigName,
		"runner":                "manvibench",
		"provider":              providerName,
		"core_tools_only":       cfg.CoreToolsOnly,
		"effort":                cfg.Effort,
		"effort_ceiling":        cfg.EffortCeiling,
		"end_of_turn_check":     gateActive,
		"dcverify_gate":         cfg.DCVerifyGate,
		"post_turn_max_bounces": effectiveMaxBounces,
	}
	hostNode, _ := os.Hostname()
	protocol := map[string]any{
		"runner":                "manvibench",
		"max_steps":             maxSteps,
		"max_wall":              int(cfg.Timeout.Seconds()),
		"reasoning_effort":      cfg.Effort,
		"share_gpu":             cfg.ShareGPU,
		"concurrency":           1,
		"env_platform":          runtime.GOOS + "/" + runtime.GOARCH,
		"env_client_node":       hostNode,
		"containment":           !allowUncontained,
		"end_of_turn_check":     gateActive,
		"dcverify_gate":         cfg.DCVerifyGate,
		"post_turn_max_bounces": effectiveMaxBounces,
	}
	runMeta := map[string]any{
		"runner":     "manvibench",
		"started_at": time.Now().UTC().Format(time.RFC3339),
		"repeat":     cfg.Repeat,
		"rep_offset": cfg.RepOffset,
		"seed_base":  nil,
		"tag":        cfg.Tag,
	}

	written := 0
	kept := 0
	for i := range cfg.Repeat {
		rep := cfg.RepOffset + i
		for _, task := range tasks {
			epPath := filepath.Join(outdir, EpisodeFilename(task.Meta.Name, rep))
			if !cfg.Force {
				if _, err := os.Stat(epPath); err == nil {
					kept++
					_, _ = fmt.Fprintf(cfg.Out, "  %-24s skip existing %s\n", task.Meta.Name, EpisodeFilename(task.Meta.Name, rep))
					continue
				}
			}
			payload, err := runOneEpisode(ctx, cfg, reg, task, rep, maxSteps, allowUncontained, gateActive, dcverifyBin, effectiveMaxBounces, configMeta, protocol, runMeta)
			if err != nil {
				return RunResult{}, err
			}
			if _, err := WriteEpisode(outdir, task.Meta.Name, rep, payload); err != nil {
				return RunResult{}, err
			}
			written++
			mark := "fail"
			if payload.Row.Passed {
				mark = "PASS"
			}
			_, _ = fmt.Fprintf(cfg.Out, "  %-24s %s  steps=%-3d calls=%-3d %5.1fs  out_tok=%-6d %s\n",
				task.Meta.Name, mark, payload.Row.Steps, payload.Row.ToolCalls,
				payload.Row.WallS, payload.Row.OutputTokens, payload.Row.StopReason)
		}
	}

	outcomes := map[string]any{
		"run":              runMeta,
		"episodes_written": written,
		"episodes_kept":    kept,
		"force":            cfg.Force,
	}
	summary, err := WriteSummary(outdir, modelLabel, configMeta, protocol, outcomes)
	if err != nil {
		return RunResult{}, err
	}
	return RunResult{
		OutDir:          outdir,
		EpisodesWritten: written,
		EpisodesKept:    kept,
		Summary:         summary,
	}, nil
}

func runOneEpisode(
	ctx context.Context,
	cfg RunnerConfig,
	reg *flags.Registry,
	task Task,
	rep int,
	maxSteps int,
	allowUncontained bool,
	gateActive bool,
	dcverifyBin string,
	effectiveMaxBounces int,
	configMeta map[string]any,
	protocol map[string]any,
	runMeta map[string]any,
) (EpisodePayload, error) {
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return EpisodePayload{}, err
	}
	epRoot, err := os.MkdirTemp(cfg.WorkDir, fmt.Sprintf("ep-%s-rep%d-*", task.Meta.Name, rep))
	if err != nil {
		return EpisodePayload{}, err
	}
	defer func() { _ = os.RemoveAll(epRoot) }()

	sandboxDir := filepath.Join(epRoot, "sandbox")
	privateTmpDir := filepath.Join(epRoot, "tmp")
	if err := os.MkdirAll(privateTmpDir, 0o700); err != nil {
		return EpisodePayload{}, err
	}
	if err := task.Materialise(sandboxDir); err != nil {
		return EpisodePayload{}, err
	}
	if gateActive {
		if err := initSandboxGitRepo(ctx, sandboxDir); err != nil {
			return EpisodePayload{}, fmt.Errorf("init sandbox git baseline for %s: %w", task.Meta.Name, err)
		}
	}

	containmentMode := devcouncil.ContainmentWorkspace
	if allowUncontained {
		containmentMode = devcouncil.ContainmentOff
	}
	denyPaths := ProtectedRoots(cfg.BenchRoot, task.Dir)

	pipeline, err := harnessrun.BuildPipeline(harnessrun.PipelineConfig{
		Flags:                    reg,
		Root:                     sandboxDir,
		ExecContainment:          containmentMode,
		ExecContainmentDenyPaths: denyPaths,
		ExecContainmentTmpDir:    privateTmpDir,
	})
	if err != nil {
		return EpisodePayload{}, err
	}
	defer pipeline.Close()

	epCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	env, err := harnessrun.BuildRunEnv(epCtx, cfg.Notes, reg, pipeline.Tools, harnessrun.RunEnvHooks{
		ProviderOverride:      cfg.ProviderOverride,
		ModelOverride:         cfg.Model,
		EffortOverride:        cfg.Effort,
		EffortCeilingOverride: cfg.EffortCeiling,
	})
	if err != nil {
		return EpisodePayload{}, err
	}

	log := session.NewLog()
	coreOnly := harnessrun.CoreToolsOnly(reg, env.Provider.Name())
	harnessrun.ReplayToolActivations(log, pipeline.Tools)
	harnessrun.AttachToolActivationLogger(log, pipeline.Tools)
	surface := harnessrun.BuildTurnSurface(pipeline.Tools, coreOnly, harnessrun.DynamicToolsEnabled(reg, env.Provider.Name()), nil)
	if surface.Dynamic {
		harnessrun.PrepareSessionTools(reg, log, surface.Tools, env.Provider.Name())
	}

	busStats := &BusTelemetry{}
	subMeter := &SubAgentMeter{}
	sessionID := fmt.Sprintf("manvibench-%s-rep%d-%d", task.Meta.Name, rep, time.Now().UnixNano())
	systemPrompt := buildBenchSystemPrompt(task, sandboxDir)

	var sensor *harnessrun.Sensor
	if gateActive {
		verifierBin := ""
		if cfg.DCVerifyGate {
			verifierBin = dcverifyBin
		}
		verifier, err := devcouncil.NewPathVerifier(sandboxDir, verifierBin, "")
		if err != nil {
			return EpisodePayload{}, fmt.Errorf("build path verifier for %s: %w", task.Meta.Name, err)
		}
		var policy harnessrun.TurnStoppingPolicy
		if effectiveMaxBounces > 0 {
			policy = harnessrun.PostTurnPolicyFromSpec(&harness.PostTurnPolicy{
				MaxBounces: effectiveMaxBounces,
			}, reg)
		}
		sensor = &harnessrun.Sensor{
			Native:  verifier,
			Log:     log,
			Flags:   reg,
			Policy:  policy,
			Command: harnessrun.OperatorVerifyCommand(),
		}
	}

	loop, err := harnessrun.NewTurnLoop(harnessrun.TurnFace{
		MaxSteps:       maxSteps,
		EndOfTurnCheck: gateActive,
		AttachBus: func(loopBus *bus.Bus) error {
			if err := busStats.Attach(loopBus); err != nil {
				return err
			}
			if sensor != nil {
				if err := harnessrun.AttachSensor(loopBus, sensor); err != nil {
					return fmt.Errorf("attach end-of-turn sensor: %w", err)
				}
			}
			return nil
		},
	}, harnessrun.TurnDeps{
		Provider:        env.Provider,
		Models:          env.Models,
		Model:           env.Model,
		Effort:          env.Effort,
		EffortCeiling:   env.EffortCeiling,
		SystemPrompt:    systemPrompt,
		CoreToolsOnly:   coreOnly,
		AssertInvariant: harnessrun.AssertInvariant(reg),
		SessionID:       sessionID,
		RepoPath:        sandboxDir,
		Log:             log,
		Tools:           surface.Tools,
	})
	if err != nil {
		return EpisodePayload{}, err
	}

	started := time.Now()
	outcome, loopErr := loop.Run(epCtx, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: task.Instruction}},
	})
	wallS := round1(time.Since(started).Seconds())

	tel, toolErrors, errSamples := CollectTelemetry(outcome, log, busStats, subMeter)

	if gateActive {
		// Remove the harness-created baseline .git directory before hidden-test
		// grading so mh.bench verify does not list .git internals as agent additions.
		_ = os.RemoveAll(filepath.Join(sandboxDir, ".git"))
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, time.Duration(task.Meta.Timeout+30)*time.Second)
	defer verifyCancel()
	verifyRes, verifyErr := VerifySandbox(verifyCtx, cfg.BenchRoot, cfg.TasksDir, task.Meta.Name, sandboxDir, allowUncontained)

	passed := false
	verifyOutput := ""
	var verifyRecord map[string]any
	if verifyErr != nil {
		verifyOutput = "VERIFY BRIDGE ERROR: " + verifyErr.Error()
		errSamples = append(errSamples, verifyOutput)
	} else {
		passed = verifyRes.Passed
		verifyOutput = verifyRes.Output
		verifyRecord = verifyRes.Record
	}

	stopReason := string(outcome.StopReason)
	finished := loopErr == nil && !outcome.TruncatedBySteps && !outcome.FinalTruncated && !outcome.FinalEmpty
	if loopErr != nil {
		stopReason = "loop_error"
		errSamples = append(errSamples, env.Scrubber.Clean(loopErr.Error()))
	} else if outcome.TruncatedBySteps {
		stopReason = "max_steps"
	} else if stopReason == "" {
		stopReason = "end_turn"
	}

	modelName := cfg.Model
	if modelName == "" {
		modelName = env.Model
	}

	row := EpisodeRow{
		Task:         task.Meta.Name,
		Rep:          rep,
		Seed:         nil,
		Passed:       passed,
		Finished:     finished,
		StopReason:   stopReason,
		Steps:        outcome.Steps,
		ToolCalls:    outcome.ToolCalls,
		WallS:        wallS,
		PromptTokens: outcome.Usage.InputTokens,
		OutputTokens: outcome.Usage.OutputTokens,
		ToolErrors:   toolErrors,
		Errors:       errSamples,
		Manvi:        tel,
	}

	return EpisodePayload{
		Model:        modelName,
		Config:       configMeta,
		Task:         task.Meta.Name,
		Row:          row,
		Protocol:     protocol,
		Run:          runMeta,
		VerifyOutput: verifyOutput,
		VerifyRecord: verifyRecord,
		Manvi:        tel,
	}, nil
}

func buildBenchSystemPrompt(task Task, sandboxDir string) string {
	var b strings.Builder
	b.WriteString("You are Manvi, an autonomous software engineering agent.\n")
	b.WriteString("Solve the coding task inside the workspace directory using the provided tools.\n")
	b.WriteString("Do not modify protected test files. Run the provided tests to verify your fix before finishing.\n")
	fmt.Fprintf(&b, "Workspace: %s\n", sandboxDir)
	if len(task.Meta.Protect) > 0 {
		fmt.Fprintf(&b, "Protected files (do not modify): %s\n", strings.Join(task.Meta.Protect, ", "))
	}
	return b.String()
}

func resolveDCVerifyBin(flagVal string) string {
	bin := strings.TrimSpace(flagVal)
	if bin == "" {
		bin = strings.TrimSpace(os.Getenv("MANVI_VERIFY_BINARY"))
	}
	if bin != "" && (strings.ContainsRune(bin, os.PathSeparator) || strings.Contains(bin, "/")) {
		if abs, err := filepath.Abs(bin); err == nil {
			return abs
		}
	}
	return bin
}

// initSandboxGitRepo creates a clean baseline git repository in sandboxDir so
// devcouncil.NewPathVerifier's CaptureBaseline and scopedDiff can attribute
// the episode's exact edits. .git is listed in bench/mh/bench.py TRANSIENT_DIRS
// so hidden-test grading ignores it.
func initSandboxGitRepo(ctx context.Context, sandboxDir string) error {
	run := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // fixed git subcommands on episode sandbox
		cmd.Dir = sandboxDir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=manvibench",
			"GIT_AUTHOR_EMAIL=manvibench@local",
			"GIT_COMMITTER_NAME=manvibench",
			"GIT_COMMITTER_EMAIL=manvibench@local",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err := run("init", "-q"); err != nil {
		return err
	}
	if err := run("add", "-A"); err != nil {
		return err
	}
	return run("-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "initial task setup")
}
