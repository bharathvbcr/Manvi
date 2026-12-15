package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/cmd/manvibench/swebench"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func runSWEBenchSweep(ctx context.Context, cfg RunnerConfig, reg *flags.Registry, posture string, maxSteps int) (RunResult, error) {
	ds, err := swebench.LoadDataset(cfg.DatasetPath, cfg.SplitPath, cfg.DatasetFormat, cfg.Tasks)
	if err != nil {
		return RunResult{}, err
	}

	rt := cfg.ContainerRuntimeOverride
	if rt == nil {
		detected, err := swebench.DetectRuntime(ctx, cfg.ContainerRuntime)
		if err != nil {
			return RunResult{}, err
		}
		rt = detected
	}

	// Verify every selected instance's pinned container image digest up front
	// and fail loudly before executing any episode if a digest disagrees.
	verifiedRefs := make(map[string]string, len(ds.Instances))
	for _, inst := range ds.Instances {
		ref, err := rt.VerifyImageDigest(ctx, inst.Image, inst.ImageDigest)
		if err != nil {
			return RunResult{}, fmt.Errorf("instance %s: %w", inst.InstanceID, err)
		}
		verifiedRefs[inst.InstanceID] = ref
	}
	_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] verified %d pinned container image(s) via %s (dataset=%s)\n",
		len(ds.Instances), rt.Name(), ds.Digest)

	providerName := cfg.Provider
	if cfg.ProviderOverride != nil {
		providerName = cfg.ProviderOverride.Name()
	} else if cfg.ProviderFactory != nil {
		providerName = "replay"
	} else if providerName == "" {
		providerName, _, _ = reg.String(flags.LLMDefaultProvider)
	}

	var releaseLease func()
	if cfg.ProviderOverride == nil && cfg.ProviderFactory == nil && providerName == local.Name {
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
		"name":            cfg.ConfigName,
		"runner":          "manvibench",
		"provider":        providerName,
		"devmap":          cfg.DevMap,
		"core_tools_only": cfg.CoreToolsOnly,
		"harness_posture": posture,
		"effort":          cfg.Effort,
		"effort_ceiling":  cfg.EffortCeiling,
	}
	hostNode, _ := os.Hostname()
	protocol := map[string]any{
		"runner":                  "manvibench",
		"max_steps":               maxSteps,
		"max_wall":                int(cfg.Timeout.Seconds()),
		"reasoning_effort":        cfg.Effort,
		"share_gpu":               cfg.ShareGPU,
		"concurrency":             1,
		"env_platform":            runtime.GOOS + "/" + runtime.GOARCH,
		"env_client_node":         hostNode,
		"containment":             true,
		"containment_backend":     "container:" + rt.Name(),
		"network_disabled":        true,
		"private_tmp":             true,
		"isolated_eval_container": true,
		"dataset_format":          ds.Format,
		"dataset_digest":          ds.Digest,
		"image_digest":            ds.ImageDigest,
	}
	var seedBaseVal any
	if cfg.SeedBase != nil {
		seedBaseVal = *cfg.SeedBase
	}
	runMeta := map[string]any{
		"runner":     "manvibench",
		"started_at": time.Now().UTC().Format(time.RFC3339),
		"repeat":     cfg.Repeat,
		"rep_offset": cfg.RepOffset,
		"seed_base":  seedBaseVal,
		"tag":        cfg.Tag,
		"dataset":    filepath.Base(ds.ManifestPath),
	}

	written := 0
	kept := 0
	for i := range cfg.Repeat {
		rep := cfg.RepOffset + i
		for _, inst := range ds.Instances {
			epPath := filepath.Join(outdir, EpisodeFilename(inst.InstanceID, rep))
			if !cfg.Force {
				if _, err := os.Stat(epPath); err == nil {
					kept++
					_, _ = fmt.Fprintf(cfg.Out, "  %-32s skip existing %s\n", inst.InstanceID, EpisodeFilename(inst.InstanceID, rep))
					continue
				}
			}
			payload, err := runOneSWEBenchEpisode(
				ctx, cfg, reg, rt, inst, verifiedRefs[inst.InstanceID],
				rep, maxSteps, configMeta, protocol, runMeta,
			)
			if err != nil {
				return RunResult{}, err
			}
			if _, err := WriteEpisode(outdir, inst.InstanceID, rep, payload); err != nil {
				return RunResult{}, err
			}
			written++
			mark := "fail"
			if payload.Row.Passed {
				mark = "PASS"
			}
			_, _ = fmt.Fprintf(cfg.Out, "  %-32s [%s] %s  f2p=%d/%d p2p_reg=%d  steps=%-3d calls=%-3d %5.1fs  out_tok=%-6d %s\n",
				inst.InstanceID, inst.Language, mark,
				payload.Row.FailToPassPassed, payload.Row.FailToPassTotal,
				payload.Row.PassToPassRegressions,
				payload.Row.Steps, payload.Row.ToolCalls,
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

func runOneSWEBenchEpisode(
	ctx context.Context,
	cfg RunnerConfig,
	reg *flags.Registry,
	rt swebench.Runtime,
	inst swebench.Instance,
	verifiedImageRef string,
	rep int,
	maxSteps int,
	configMeta map[string]any,
	protocol map[string]any,
	runMeta map[string]any,
) (EpisodePayload, error) {
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return EpisodePayload{}, err
	}
	epRoot, err := os.MkdirTemp(cfg.WorkDir, fmt.Sprintf("swe-%s-rep%d-*", Slugify(inst.InstanceID), rep))
	if err != nil {
		return EpisodePayload{}, err
	}
	defer func() { _ = os.RemoveAll(epRoot) }()

	workspaceDir := filepath.Join(epRoot, "workspace")
	stateDir := filepath.Join(epRoot, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return EpisodePayload{}, err
	}

	// 1. Extract pristine repository at base_commit from the pinned image.
	if err := rt.ExtractRepoFromImage(ctx, verifiedImageRef, inst.WorkDir, workspaceDir, inst.BaseCommit); err != nil {
		return EpisodePayload{}, fmt.Errorf("extract repo for %s: %w", inst.InstanceID, err)
	}

	// 2. Build DevMap index inside the instance workspace when --devmap=on.
	var mapClient *devmap.Client
	devmapReport := swebench.DevMapReport{Enabled: cfg.DevMap}
	if cfg.DevMap {
		if cfg.DevMapBuilderOverride != nil {
			var dmErr error
			mapClient, devmapReport, dmErr = cfg.DevMapBuilderOverride(ctx, workspaceDir)
			if dmErr != nil {
				return EpisodePayload{}, fmt.Errorf("devmap build for %s: %w", inst.InstanceID, dmErr)
			}
		} else {
			var dmErr error
			mapClient, devmapReport, dmErr = swebench.PrepareDevMap(ctx, workspaceDir, cfg.DevMapBin, 3*time.Minute)
			if dmErr != nil {
				return EpisodePayload{}, fmt.Errorf("devmap build for %s: %w", inst.InstanceID, dmErr)
			}
		}
	}

	// 3. Start per-instance agent container with --network=none, private /tmp,
	//    and read-only mounts for any host benchmark tooling.
	var roMounts []swebench.ReadOnlyMount
	if strings.TrimSpace(cfg.HostToolsDir) != "" {
		absTools, err := filepath.Abs(cfg.HostToolsDir)
		if err != nil {
			return EpisodePayload{}, fmt.Errorf("resolve host-tools-dir: %w", err)
		}
		roMounts = append(roMounts, swebench.ReadOnlyMount{
			HostPath:      absTools,
			ContainerPath: "/opt/manvibench-tools",
		})
	}
	agentCtr, err := rt.StartAgentContainer(ctx, swebench.AgentContainerOpts{
		InstanceID:     inst.InstanceID,
		ImageRef:       verifiedImageRef,
		WorkspaceHost:  workspaceDir,
		WorkDir:        inst.WorkDir,
		ReadOnlyMounts: roMounts,
	})
	if err != nil {
		return EpisodePayload{}, err
	}
	agentClosed := false
	closeAgent := func() {
		if agentClosed {
			return
		}
		agentClosed = true
		_ = agentCtr.Close(context.Background())
	}
	defer closeAgent()

	// 4. Build native tool pipeline with container ExecCommandWrapper and optional DevMap.
	pipeline, err := harnessrun.BuildPipeline(harnessrun.PipelineConfig{
		Flags:                 reg,
		Root:                  workspaceDir,
		ExecContainment:       devcouncil.ContainmentOff, // enforced by agent container (--network=none, private /tmp)
		ExecContainmentTmpDir: stateDir,
		ExecCommandWrapper:    agentCtr.WrapCommand,
		Map:                   mapClient,
	})
	if err != nil {
		return EpisodePayload{}, err
	}
	defer pipeline.Close()

	epCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	providerOverride := cfg.ProviderOverride
	if cfg.ProviderFactory != nil {
		providerOverride = cfg.ProviderFactory(inst, rep, cfg.DevMap, cfg.CoreToolsOnly)
	}

	env, err := harnessrun.BuildRunEnv(epCtx, cfg.Notes, reg, pipeline.Tools, harnessrun.RunEnvHooks{
		ProviderOverride:      providerOverride,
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
	sessionID := fmt.Sprintf("manvibench-swe-%s-rep%d-%d", Slugify(inst.InstanceID), rep, time.Now().UnixNano())
	systemPrompt := buildSWEBenchSystemPrompt(inst, workspaceDir, cfg.DevMap)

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
		RepoPath:        workspaceDir,
		Log:             log,
		Tools:           surface.Tools,
	})
	if err != nil {
		return EpisodePayload{}, err
	}

	// 5. Execute agent loop.
	started := time.Now()
	outcome, loopErr := loop.Run(epCtx, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: buildSWEBenchUserPrompt(inst)}},
	})
	wallS := round1(time.Since(started).Seconds())

	// Tear down agent container before extracting diff and grading in a fresh eval container.
	closeAgent()

	tel, toolErrors, errSamples := CollectTelemetry(outcome, log, busStats, subMeter)

	// 6. Export candidate git diff against base_commit.
	candidatePatch, diffErr := swebench.ExtractGitDiff(ctx, workspaceDir, inst.BaseCommit)
	if diffErr != nil {
		errSamples = append(errSamples, "git diff error: "+diffErr.Error())
	}

	// 7. Grade candidate patch in a fresh, isolated evaluation container with hidden test_patch.
	gradeTimeout := time.Duration(inst.TimeoutSec) * time.Second
	if gradeTimeout <= 0 {
		gradeTimeout = cfg.Timeout
	}
	gradeRes, gradeErr := rt.GradePatchInFreshContainer(ctx, swebench.GradeOpts{
		Instance:       inst,
		ImageRef:       verifiedImageRef,
		CandidatePatch: candidatePatch,
		Timeout:        gradeTimeout,
	})

	passed := false
	verifyOutput := ""
	var verifyRecord map[string]any
	patchApplied := false
	if gradeErr != nil {
		verifyOutput = "EVAL CONTAINER ERROR: " + gradeErr.Error()
		errSamples = append(errSamples, verifyOutput)
	} else {
		passed = gradeRes.Passed
		patchApplied = gradeRes.PatchApplied
		verifyOutput = gradeRes.Output
		verifyRecord = map[string]any{
			"engine":                   rt.Name(),
			"agent_container_id":       agentCtr.ID(),
			"eval_container_id":        gradeRes.EvalContainerID,
			"image_digest":             inst.ImageDigest,
			"base_commit":              inst.BaseCommit,
			"language":                 inst.Language,
			"patch_applied":            gradeRes.PatchApplied,
			"patch_apply_error":        gradeRes.PatchApplyError,
			"patch_bytes":              len(candidatePatch),
			"fail_to_pass_total":       gradeRes.FailToPassTotal,
			"fail_to_pass_passed":      gradeRes.FailToPassPassed,
			"fail_to_pass_results":     gradeRes.FailToPassResults,
			"pass_to_pass_total":       gradeRes.PassToPassTotal,
			"pass_to_pass_passed":      gradeRes.PassToPassPassed,
			"pass_to_pass_regressions": gradeRes.PassToPassRegressions,
			"pass_to_pass_results":     gradeRes.PassToPassResults,
			"devmap":                   devmapReport,
		}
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

	var seedPtr *int
	if cfg.SeedBase != nil {
		s := *cfg.SeedBase + rep
		seedPtr = &s
	}

	row := EpisodeRow{
		Task:                  inst.InstanceID,
		Rep:                   rep,
		Seed:                  seedPtr,
		Passed:                passed,
		Finished:              finished,
		StopReason:            stopReason,
		Steps:                 outcome.Steps,
		ToolCalls:             outcome.ToolCalls,
		WallS:                 wallS,
		PromptTokens:          outcome.Usage.InputTokens,
		OutputTokens:          outcome.Usage.OutputTokens,
		ToolErrors:            toolErrors,
		Errors:                errSamples,
		Language:              inst.Language,
		FailToPassTotal:       gradeRes.FailToPassTotal,
		FailToPassPassed:      gradeRes.FailToPassPassed,
		PassToPassTotal:       gradeRes.PassToPassTotal,
		PassToPassPassed:      gradeRes.PassToPassPassed,
		PassToPassRegressions: gradeRes.PassToPassRegressions,
		PatchApplied:          &patchApplied,
		ImageDigest:           inst.ImageDigest,
		Manvi:                 tel,
	}

	return EpisodePayload{
		Model:        modelName,
		Config:       configMeta,
		Task:         inst.InstanceID,
		Row:          row,
		Protocol:     protocol,
		Run:          runMeta,
		VerifyOutput: verifyOutput,
		VerifyRecord: verifyRecord,
		Manvi:        tel,
	}, nil
}

func buildSWEBenchSystemPrompt(inst swebench.Instance, workspaceDir string, devmapEnabled bool) string {
	var b strings.Builder
	b.WriteString("You are Manvi, an autonomous software engineering agent.\n")
	b.WriteString("Resolve the reported issue in the repository using the provided tools.\n")
	b.WriteString("Do not attempt network access; the execution container runs with networking disabled.\n")
	if devmapEnabled {
		b.WriteString("A DevMap code-graph index is built for this workspace; use devcouncil_code to inspect symbols, callers, and affected tests.\n")
	}
	fmt.Fprintf(&b, "Instance: %s (%s, language=%s)\n", inst.InstanceID, inst.Repo, inst.Language)
	fmt.Fprintf(&b, "Base commit: %s\n", inst.BaseCommit)
	fmt.Fprintf(&b, "Workspace: %s\n", workspaceDir)
	return b.String()
}

func buildSWEBenchUserPrompt(inst swebench.Instance) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(inst.ProblemStatement))
	if strings.TrimSpace(inst.HintsText) != "" {
		b.WriteString("\n\nAdditional context:\n")
		b.WriteString(strings.TrimSpace(inst.HintsText))
	}
	return b.String()
}
