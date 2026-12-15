package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// RunnerConfig controls a manvibench sweep over bench/tasks/.
type RunnerConfig struct {
	BenchRoot        string
	TasksDir         string
	ResultsDir       string
	WorkDir          string
	Provider         string
	ReplayDir        string
	Model            string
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
	Seed             *int
	Temperature      *float64
	TopP             *float64
	NumCtx           int
	NumPredict       int
	Think            bool
	BaseURL          string
	CoreToolsOnly    bool
	Force            bool
	ShareGPU         bool
	AllowUncontained bool
	// AllowRemoteBaseURL lets a --provider local run target a server that is
	// not on loopback (--allow-remote-base-url). Off, such a run is refused.
	AllowRemoteBaseURL bool
	// Transcripts opts in to writing each episode's scrubbed raw NDJSON
	// transcript under <outdir>/transcripts/ (--transcripts).
	Transcripts bool
	Out         io.Writer
	Notes       io.Writer
	// ProviderOverride, when non-nil, injects a deterministic provider (such as
	// replay.Provider) for testing without contacting a live LLM endpoint.
	ProviderOverride llm.Provider
	// LocalEndpoints, when non-empty, overrides local.WellKnownEndpoints during
	// auto-discovery so tests can exercise ResolveEndpoint against httptest servers.
	LocalEndpoints []local.Endpoint
	// SubAgentOverride, when non-nil, injects a custom devcouncil.SubAgentRunner
	// (such as a mock runner in tests) wrapped by the episode's SubAgentMeter.
	SubAgentOverride devcouncil.SubAgentRunner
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
	if cfg.NumCtx < 0 {
		return RunResult{}, fmt.Errorf("--num-ctx must be >= 0, got %d", cfg.NumCtx)
	}
	if cfg.NumPredict < 0 {
		return RunResult{}, fmt.Errorf("--num-predict must be >= 0, got %d", cfg.NumPredict)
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

	useReplayDir := strings.TrimSpace(cfg.ReplayDir) != ""
	if cfg.Provider == "replay" && !useReplayDir && cfg.ProviderOverride == nil {
		return RunResult{}, fmt.Errorf("--provider replay requires --replay-dir")
	}
	if useReplayDir && cfg.Provider != "" && cfg.Provider != "replay" {
		return RunResult{}, fmt.Errorf("--replay-dir cannot be combined with --provider %q", cfg.Provider)
	}
	if useReplayDir && cfg.ProviderOverride == nil {
		for i := range cfg.Repeat {
			rep := cfg.RepOffset + i
			for _, task := range tasks {
				if _, err := resolveReplayFixturePath(cfg.ReplayDir, task.Meta.Name, rep); err != nil {
					return RunResult{}, err
				}
			}
		}
	}

	flagOverrides := map[string]string{
		flags.HarnessPosture: flags.PostureDev,
	}
	if cfg.Provider != "" && cfg.Provider != "replay" {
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
	if cfg.NumCtx > 0 {
		flagOverrides[flags.LLMLocalContextWindow] = strconv.Itoa(cfg.NumCtx)
	}
	if cfg.NumPredict > 0 {
		flagOverrides[flags.LLMLocalMaxOutputTokens] = strconv.Itoa(cfg.NumPredict)
	}
	if cfg.Temperature != nil {
		flagOverrides[flags.LLMLocalTemperature] = strconv.FormatFloat(*cfg.Temperature, 'g', -1, 64)
	}
	if cfg.TopP != nil {
		flagOverrides[flags.LLMLocalTopP] = strconv.FormatFloat(*cfg.TopP, 'g', -1, 64)
	}
	if cfg.Think {
		flagOverrides[flags.LLMLocalSupportsReasoning] = "true"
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
	} else if useReplayDir {
		providerName = "replay"
	} else if providerName == "" {
		providerName, _, _ = reg.String(flags.LLMDefaultProvider)
	}

	if err := refuseUnappliedProtocolFlags(cfg, providerName); err != nil {
		return RunResult{}, err
	}

	if baseURL := strings.TrimSpace(cfg.BaseURL); baseURL != "" {
		switch providerName {
		case local.Name:
			if err := reg.Set(flags.Human, flags.LLMLocalBaseURL, baseURL); err != nil {
				return RunResult{}, err
			}
		case xai.Name:
			if err := reg.Set(flags.Human, flags.LLMXAIBaseURL, baseURL); err != nil {
				return RunResult{}, err
			}
		case gemini.Name:
			if err := reg.Set(flags.Human, flags.LLMGeminiBaseURL, baseURL); err != nil {
				return RunResult{}, err
			}
		}
	}

	// Coordinate local endpoint discovery and GPU residency before running local model episodes.
	var (
		releaseLease  func()
		resolvedLocal resolvedLocalEndpoint
	)
	if cfg.ProviderOverride == nil && !useReplayDir && providerName == local.Name {
		requestedRuntime, err := normalizeLocalRuntime(cfg.Runtime)
		if err != nil {
			return RunResult{}, err
		}
		resolvedLocal, err = resolveBenchLocalEndpoint(ctx, reg, cfg, requestedRuntime)
		if err != nil {
			return RunResult{}, err
		}
		// The residency, sole-tenant and lease checks below assume the server
		// is on this machine; refuse anything else before contacting it.
		if err := checkLocalBaseURL(resolvedLocal.BaseURL, cfg.AllowRemoteBaseURL); err != nil {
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
	protocol := buildProtocol(ctx, cfg, reg, providerName, maxSteps, allowUncontained)
	var seedBase any
	if cfg.Seed != nil {
		seedBase = *cfg.Seed
	}
	if useReplayDir {
		// Deterministic offline replay is host-OS independent; record the client
		// platform as provenance so Linux and macOS CI runners share one baseline.
		protocol["env_api_provider"] = "replay"
		protocol["env_platform"] = "replay"
		protocol["env_client_platform"] = runtime.GOOS + "/" + runtime.GOARCH
	}
	stampLocalEndpoint(protocol, resolvedLocal)
	runMeta := map[string]any{
		"runner":     "manvibench",
		"started_at": time.Now().UTC().Format(time.RFC3339),
		"repeat":     cfg.Repeat,
		"rep_offset": cfg.RepOffset,
		"seed_base":  seedBase,
		"tag":        cfg.Tag,
	}

	written := 0
	kept := 0
	for i := range cfg.Repeat {
		rep := cfg.RepOffset + i
		var epSeed *int
		if cfg.Seed != nil {
			s := *cfg.Seed + rep
			epSeed = &s
		}
		for _, task := range tasks {
			epPath := filepath.Join(outdir, EpisodeFilename(task.Meta.Name, rep))
			if !cfg.Force {
				if _, err := os.Stat(epPath); err == nil {
					kept++
					_, _ = fmt.Fprintf(cfg.Out, "  %-24s skip existing %s\n", task.Meta.Name, EpisodeFilename(task.Meta.Name, rep))
					continue
				}
			}
			payload, transcript, err := runOneEpisode(ctx, cfg, reg, task, rep, epSeed, maxSteps, allowUncontained, configMeta, protocol, runMeta, resolvedLocal)
			if err != nil {
				return RunResult{}, err
			}
			if _, err := WriteEpisode(outdir, task.Meta.Name, rep, payload); err != nil {
				return RunResult{}, err
			}
			if _, err := writeEpisodeTranscript(cfg, outdir, task.Meta.Name, rep, payload.Model, transcript); err != nil {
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
	epSeed *int,
	maxSteps int,
	allowUncontained bool,
	configMeta map[string]any,
	protocol map[string]any,
	runMeta map[string]any,
	resolvedLocal resolvedLocalEndpoint,
) (EpisodePayload, *episodeTranscript, error) {
	if epSeed != nil {
		if err := reg.Set(flags.Human, flags.LLMLocalSeed, strconv.Itoa(*epSeed)); err != nil {
			return EpisodePayload{}, nil, fmt.Errorf("set repeat seed %d: %w", *epSeed, err)
		}
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return EpisodePayload{}, nil, err
	}
	epRoot, err := os.MkdirTemp(cfg.WorkDir, fmt.Sprintf("ep-%s-rep%d-*", task.Meta.Name, rep))
	if err != nil {
		return EpisodePayload{}, nil, err
	}
	defer func() { _ = os.RemoveAll(epRoot) }()

	sandboxDir := filepath.Join(epRoot, "sandbox")
	privateTmpDir := filepath.Join(epRoot, "tmp")
	if err := os.MkdirAll(privateTmpDir, 0o700); err != nil {
		return EpisodePayload{}, nil, err
	}
	if err := task.Materialise(sandboxDir); err != nil {
		return EpisodePayload{}, nil, err
	}

	containmentMode := devcouncil.ContainmentWorkspace
	if allowUncontained {
		containmentMode = devcouncil.ContainmentOff
	}
	denyPaths := ProtectedRoots(cfg.BenchRoot, task.Dir)

	subMeter := &SubAgentMeter{}
	subRunner := newMeteredSubAgentRunner(subMeter, cfg.SubAgentOverride)

	pipeline, err := harnessrun.BuildPipeline(harnessrun.PipelineConfig{
		Flags:                    reg,
		Root:                     sandboxDir,
		ExecContainment:          containmentMode,
		ExecContainmentDenyPaths: denyPaths,
		ExecContainmentTmpDir:    privateTmpDir,
		SubAgent:                 subRunner,
	})
	if err != nil {
		return EpisodePayload{}, nil, err
	}
	defer pipeline.Close()

	epCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	providerOverride := cfg.ProviderOverride
	if providerOverride == nil && strings.TrimSpace(cfg.ReplayDir) != "" {
		fixturePath, fErr := resolveReplayFixturePath(cfg.ReplayDir, task.Meta.Name, rep)
		if fErr != nil {
			return EpisodePayload{}, nil, fErr
		}
		rp, lErr := replay.Load(fixturePath)
		if lErr != nil {
			return EpisodePayload{}, nil, lErr
		}
		providerOverride = rp
	}

	env, err := harnessrun.BuildRunEnv(epCtx, cfg.Notes, reg, pipeline.Tools, harnessrun.RunEnvHooks{
		ProviderOverride:      providerOverride,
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
		return EpisodePayload{}, nil, err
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
	sessionID := fmt.Sprintf("manvibench-%s-rep%d-%d", task.Meta.Name, rep, time.Now().UnixNano())
	systemPrompt := buildBenchSystemPrompt(task, sandboxDir)

	if cfg.SubAgentOverride == nil {
		subRunner.attach(benchSubAgentConfig{
			provider:        env.Provider,
			models:          env.Models,
			model:           env.Model,
			effort:          env.Effort,
			effortCeiling:   env.EffortCeiling,
			coreToolsOnly:   coreOnly,
			assertInvariant: harnessrun.AssertInvariant(reg),
			systemPrompt:    systemPrompt,
			sessionID:       sessionID,
			repoPath:        sandboxDir,
			native:          pipeline.Native,
			tools:           surface.Tools,
		})
	}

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
		return EpisodePayload{}, nil, err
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
		Task:              task.Meta.Name,
		Rep:               rep,
		Seed:              epSeed,
		Passed:            passed,
		Finished:          finished,
		StopReason:        stopReason,
		Steps:             outcome.Steps,
		ToolCalls:         outcome.ToolCalls,
		WallS:             wallS,
		PromptTokens:      outcome.Usage.InputTokens,
		OutputTokens:      outcome.Usage.OutputTokens,
		ToolErrors:        toolErrors,
		ToolCallTelemetry: tel.ToolCalls,
		Errors:            errSamples,
		Manvi:             tel,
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
	}, &episodeTranscript{log: log, usage: outcome.Usage, scrub: env.Scrubber.Clean}, nil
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

// refuseUnappliedProtocolFlags refuses a sampling or endpoint flag that the
// selected provider would never receive.
//
// --seed, --temperature, --top-p, --num-ctx, --num-predict and --think are
// written to the llm.local.* settings, which only the local adapter reads, and
// --base-url is applied only to the local, xAI and Gemini adapters. Yet every
// one of them is also recorded in the episode's protocol block and, for the
// seed, in EpisodeRow.Seed. Accepting them for a provider that ignores them
// would publish a run as seeded and sampled at values that were never sent,
// which is exactly the mislabelled baseline compare.py would then pool as
// comparable. An injected provider (ProviderOverride, the replay fixtures) is
// exempt: it answers from a script and records what it was configured with.
func refuseUnappliedProtocolFlags(cfg RunnerConfig, providerName string) error {
	if cfg.ProviderOverride != nil || strings.TrimSpace(cfg.ReplayDir) != "" {
		return nil
	}
	if providerName != local.Name {
		var unapplied []string
		if cfg.Seed != nil {
			unapplied = append(unapplied, "--seed")
		}
		if cfg.Temperature != nil {
			unapplied = append(unapplied, "--temperature")
		}
		if cfg.TopP != nil {
			unapplied = append(unapplied, "--top-p")
		}
		if cfg.NumCtx > 0 {
			unapplied = append(unapplied, "--num-ctx")
		}
		if cfg.NumPredict > 0 {
			unapplied = append(unapplied, "--num-predict")
		}
		if cfg.Think {
			unapplied = append(unapplied, "--think")
		}
		if len(unapplied) > 0 {
			return fmt.Errorf("%s apply only to --provider %s; provider %q would not receive them, so recording them in the run's protocol would mislabel it",
				strings.Join(unapplied, ", "), local.Name, providerName)
		}
	}
	if strings.TrimSpace(cfg.BaseURL) != "" {
		switch providerName {
		case local.Name, xai.Name, gemini.Name:
		default:
			return fmt.Errorf("--base-url is not applied to provider %q (only %s, %s and %s accept it); refusing rather than recording an endpoint the run did not use",
				providerName, local.Name, xai.Name, gemini.Name)
		}
	}
	return nil
}

func resolveReplayFixturePath(replayDir, taskName string, rep int) (string, error) {
	repPath := filepath.Join(replayDir, fmt.Sprintf("%s.rep%d.json", taskName, rep))
	if info, err := os.Stat(repPath); err == nil && !info.IsDir() {
		return repPath, nil
	}
	taskPath := filepath.Join(replayDir, taskName+".json")
	if info, err := os.Stat(taskPath); err == nil && !info.IsDir() {
		return taskPath, nil
	}
	return "", fmt.Errorf("replay fixture not found for task %q rep %d in %s (expected %s or %s)",
		taskName, rep, replayDir, filepath.Base(repPath), filepath.Base(taskPath))
}
