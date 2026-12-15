package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// RunnerConfig controls a manvibench sweep over bench/tasks/.
type RunnerConfig struct {
	BenchRoot        string
	TasksDir         string
	ResultsDir       string
	WorkDir          string
	Provider         string
	Model            string
	BaseURL          string
	Runtime          string
	ConfigName       string
	Tag              string
	Tasks            []string
	Repeat           int
	RepOffset        int
	MaxSteps         int
	Timeout          time.Duration
	Effort           string
	EffortCeiling    string
	CoreToolsOnly    bool
	Force            bool
	ShareGPU         bool
	AllowUncontained bool
	Out              io.Writer
	Notes            io.Writer
	// ProviderOverride, when non-nil, injects a deterministic provider (such as
	// replay.Provider) for testing without contacting a live LLM endpoint.
	ProviderOverride llm.Provider
	// LocalEndpoints, when non-empty, overrides local.WellKnownEndpoints during
	// auto-discovery so tests can exercise ResolveEndpoint against httptest servers.
	LocalEndpoints []local.Endpoint
}

type resolvedLocalEndpoint struct {
	BaseURL string
	Named   bool
	Runtime local.Runtime
	Version string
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
	if strings.TrimSpace(cfg.BaseURL) != "" {
		flagOverrides[flags.LLMLocalBaseURL] = strings.TrimSpace(cfg.BaseURL)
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

	// Coordinate local endpoint discovery and GPU residency before running local model episodes.
	var (
		releaseLease  func()
		resolvedLocal resolvedLocalEndpoint
	)
	if cfg.ProviderOverride == nil && providerName == local.Name {
		requestedRuntime, err := normalizeLocalRuntime(cfg.Runtime)
		if err != nil {
			return RunResult{}, err
		}
		resolvedLocal, err = resolveBenchLocalEndpoint(ctx, reg, cfg, requestedRuntime)
		if err != nil {
			return RunResult{}, err
		}
		detectedRuntime, serverVersion, err := CheckLocalResidencyForRuntime(
			ctx, cfg.ResultsDir, resolvedLocal.BaseURL, resolvedLocal.Runtime, cfg.Model, cfg.ShareGPU,
		)
		if err != nil {
			return RunResult{}, err
		}
		resolvedLocal.Runtime = detectedRuntime
		if serverVersion != "" {
			resolvedLocal.Version = serverVersion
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
		"name":            cfg.ConfigName,
		"runner":          "manvibench",
		"provider":        providerName,
		"core_tools_only": cfg.CoreToolsOnly,
		"effort":          cfg.Effort,
		"effort_ceiling":  cfg.EffortCeiling,
	}
	hostNode, _ := os.Hostname()
	protocol := map[string]any{
		"runner":           "manvibench",
		"max_steps":        maxSteps,
		"max_wall":         int(cfg.Timeout.Seconds()),
		"reasoning_effort": cfg.Effort,
		"share_gpu":        cfg.ShareGPU,
		"concurrency":      1,
		"env_platform":     runtime.GOOS + "/" + runtime.GOARCH,
		"env_client_node":  hostNode,
		"containment":      !allowUncontained,
	}
	if resolvedLocal.BaseURL != "" {
		protocol["local_runtime"] = string(resolvedLocal.Runtime)
		protocol["local_base_url"] = resolvedLocal.BaseURL
		if resolvedLocal.Version != "" {
			protocol["local_server_version"] = resolvedLocal.Version
		}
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
			payload, err := runOneEpisode(ctx, cfg, reg, task, rep, maxSteps, allowUncontained, configMeta, protocol, runMeta, resolvedLocal)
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
	configMeta map[string]any,
	protocol map[string]any,
	runMeta map[string]any,
	resolvedLocal resolvedLocalEndpoint,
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
		ProviderHooks: harnessrun.ProviderHooks{
			ResolveLocalEndpoint: func(_ context.Context, _ *flags.Registry, declared string, resolve func() (credentials.Secret, error), _ io.Writer, _ string) (string, func() (credentials.Secret, error)) {
				if resolvedLocal.BaseURL == "" {
					return declared, resolve
				}
				if resolvedLocal.Named {
					return resolvedLocal.BaseURL, resolve
				}
				return resolvedLocal.BaseURL, nil
			},
		},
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

	loop, err := harnessrun.NewTurnLoop(harnessrun.TurnFace{
		MaxSteps: maxSteps,
		AttachBus: func(loopBus *bus.Bus) error {
			return busStats.Attach(loopBus)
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

func resolveBenchLocalEndpoint(
	ctx context.Context,
	reg *flags.Registry,
	cfg RunnerConfig,
	requestedRuntime local.Runtime,
) (resolvedLocalEndpoint, error) {
	if explicit := strings.TrimSpace(cfg.BaseURL); explicit != "" {
		return resolvedLocalEndpoint{
			BaseURL: explicit,
			Named:   true,
			Runtime: requestedRuntime,
		}, nil
	}

	regBase, origin, err := reg.String(flags.LLMLocalBaseURL)
	if err == nil && origin != flags.OriginDefault && strings.TrimSpace(regBase) != "" {
		return resolvedLocalEndpoint{
			BaseURL: strings.TrimSpace(regBase),
			Named:   true,
			Runtime: requestedRuntime,
		}, nil
	}

	res := local.ResolveEndpoint(ctx, local.ResolveOptions{
		Declared:           regBase,
		DeclaredByOperator: false,
		Model:              strings.TrimSpace(cfg.Model),
		Endpoints:          cfg.LocalEndpoints,
	})

	if requestedRuntime != "" {
		if res.Found != nil && res.Found.Runtime == requestedRuntime {
			if note := res.Note(); note != "" && cfg.Notes != nil {
				_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] %s\n", note)
			}
			return resolvedLocalEndpoint{
				BaseURL: res.BaseURL,
				Named:   false,
				Runtime: res.Found.Runtime,
				Version: res.Found.Version,
			}, nil
		}
		if len(res.Ambiguous) > 0 {
			var matched []local.Server
			for _, s := range res.Ambiguous {
				if s.Runtime == requestedRuntime {
					matched = append(matched, s)
				}
			}
			if len(matched) == 1 {
				return resolvedLocalEndpoint{
					BaseURL: matched[0].BaseURL,
					Named:   false,
					Runtime: matched[0].Runtime,
					Version: matched[0].Version,
				}, nil
			}
			if len(matched) > 1 {
				return resolvedLocalEndpoint{}, formatAmbiguousLocalServers(matched)
			}
		}
		return resolvedLocalEndpoint{
			BaseURL: defaultBaseURLForRuntime(requestedRuntime),
			Named:   false,
			Runtime: requestedRuntime,
		}, nil
	}

	if len(res.Ambiguous) > 1 {
		return resolvedLocalEndpoint{}, formatAmbiguousLocalServers(res.Ambiguous)
	}
	if res.Found != nil {
		if note := res.Note(); note != "" && cfg.Notes != nil {
			_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] %s\n", note)
		}
		return resolvedLocalEndpoint{
			BaseURL: res.BaseURL,
			Named:   false,
			Runtime: res.Found.Runtime,
			Version: res.Found.Version,
		}, nil
	}

	return resolvedLocalEndpoint{
		BaseURL: res.BaseURL,
		Named:   false,
	}, nil
}

func formatAmbiguousLocalServers(servers []local.Server) error {
	descriptions := make([]string, 0, len(servers))
	flagsList := make([]string, 0, len(servers))
	for _, s := range servers {
		descriptions = append(descriptions, s.Describe())
		flagsList = append(flagsList, "--base-url "+s.BaseURL)
	}
	return fmt.Errorf("multiple local servers are running (%s); refusing to guess — pass one of: %s",
		strings.Join(descriptions, ", "), strings.Join(flagsList, " or "))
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
