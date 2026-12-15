package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

// RunnerConfig controls a manvibench sweep over bench/tasks/ or a pinned
// public-repo manifest.
type RunnerConfig struct {
	BenchRoot        string
	TasksDir         string
	ManifestPath     string
	ResultsDir       string
	WorkDir          string
	Provider         string
	Model            string
	ConfigName       string
	Tag              string
	Tasks            []string
	Harnesses        []string
	ManviCLI         bool
	ScheduleMode     string
	ScheduleSeed     int64
	HarnessBinaries  map[string]string
	DriverOverrides  map[string]HarnessDriver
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
}

// RunResult summarizes a completed manvibench cell or head-to-head invocation.
type RunResult struct {
	OutDir          string
	ReportPath      string
	EpisodesWritten int
	EpisodesKept    int
	Summary         map[string]any
	HeadToHead      *HeadToHeadReport
}

type resolvedDriver struct {
	name   string
	driver HarnessDriver
	probe  DriverProbe
}

// BuildInterleavedSchedule builds the per-(task, rep) harness execution order
// for active harnesses using either round-robin rotation ("rotate") or
// deterministic seeded shuffling ("shuffle").
func BuildInterleavedSchedule(
	active []string,
	tasks []Task,
	repeat int,
	repOffset int,
	mode string,
	seed int64,
) ([]RoundOrder, error) {
	normMode := strings.ToLower(strings.TrimSpace(mode))
	if normMode == "" {
		normMode = "rotate"
	}
	if normMode != "rotate" && normMode != "shuffle" {
		return nil, fmt.Errorf("unsupported --schedule mode %q (want rotate or shuffle)", mode)
	}
	if len(active) == 0 {
		return nil, nil
	}

	rounds := make([]RoundOrder, 0, repeat*len(tasks))
	roundIdx := 0
	for i := range repeat {
		rep := repOffset + i
		for _, task := range tasks {
			order := make([]string, len(active))
			switch normMode {
			case "rotate":
				shift := roundIdx % len(active)
				for j := range active {
					order[j] = active[(j+shift)%len(active)]
				}
			case "shuffle":
				copy(order, active)
				rng := rand.New(rand.NewPCG(uint64(seed), uint64(roundIdx)+1)) //nolint:gosec // deterministic benchmark order shuffle, not cryptographic
				rng.Shuffle(len(order), func(a, b int) {
					order[a], order[b] = order[b], order[a]
				})
			}
			rounds = append(rounds, RoundOrder{
				Task:  task.Meta.Name,
				Rep:   rep,
				Order: order,
			})
			roundIdx++
		}
	}
	return rounds, nil
}

// Run executes the configured tasks across repeats and requested harnesses in
// interleaved rounds, grading each isolated sandbox and writing episode JSON,
// summary.json, and (for multi-harness runs) report.md.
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
	scheduleMode := strings.ToLower(strings.TrimSpace(cfg.ScheduleMode))
	if scheduleMode == "" {
		scheduleMode = "rotate"
	}

	requested := normalizeRequestedHarnesses(cfg.Harnesses, cfg.ManviCLI)
	allResolved, active, unavailable, err := resolveAndProbeDrivers(ctx, requested, cfg)
	if err != nil {
		return RunResult{}, err
	}
	if len(active) == 0 {
		var reasons []string
		for _, u := range unavailable {
			reasons = append(reasons, fmt.Sprintf("%s (%s)", u.name, u.probe.Reason))
		}
		return RunResult{}, fmt.Errorf("no requested harnesses are available on this host: %s", strings.Join(reasons, "; "))
	}

	hasInProcessManvi := false
	for _, d := range active {
		if d.name == "manvi" {
			hasInProcessManvi = true
			break
		}
	}

	allowUncontained := IsUncontainedOptOut(cfg.AllowUncontained)
	if hasInProcessManvi {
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
	}

	var tasks []Task
	if strings.TrimSpace(cfg.ManifestPath) != "" {
		tasks, err = LoadTasksFromManifest(cfg.ManifestPath, cfg.Tasks)
	} else {
		tasks, err = LoadTasks(cfg.TasksDir, cfg.Tasks)
	}
	if err != nil {
		return RunResult{}, err
	}
	if len(tasks) == 0 {
		return RunResult{}, fmt.Errorf("no tasks found")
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
	if hasInProcessManvi && cfg.ProviderOverride == nil && providerName == local.Name {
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

	activeNames := make([]string, 0, len(active))
	activeByName := make(map[string]resolvedDriver, len(active))
	for _, d := range active {
		activeNames = append(activeNames, d.name)
		activeByName[d.name] = d
	}

	schedule, err := BuildInterleavedSchedule(activeNames, tasks, cfg.Repeat, cfg.RepOffset, scheduleMode, cfg.ScheduleSeed)
	if err != nil {
		return RunResult{}, err
	}

	taskByName := make(map[string]Task, len(tasks))
	taskNames := make([]string, 0, len(tasks))
	for _, t := range tasks {
		taskByName[t.Meta.Name] = t
		taskNames = append(taskNames, t.Meta.Name)
	}

	multiHarness := len(requested) > 1 || (len(active) == 1 && active[0].name != "manvi")

	configMeta := map[string]any{
		"name":            cfg.ConfigName,
		"runner":          "manvibench",
		"provider":        providerName,
		"core_tools_only": cfg.CoreToolsOnly,
		"effort":          cfg.Effort,
		"effort_ceiling":  cfg.EffortCeiling,
		"harnesses":       requested,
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
		"schedule_mode":    scheduleMode,
		"schedule_seed":    cfg.ScheduleSeed,
	}
	runMeta := map[string]any{
		"runner":           "manvibench",
		"started_at":       time.Now().UTC().Format(time.RFC3339),
		"repeat":           cfg.Repeat,
		"rep_offset":       cfg.RepOffset,
		"seed_base":        nil,
		"tag":              cfg.Tag,
		"schedule_mode":    scheduleMode,
		"schedule_seed":    cfg.ScheduleSeed,
		"active_harnesses": activeNames,
		"execution_order":  schedule,
	}
	if len(unavailable) > 0 {
		unavailList := make([]map[string]any, 0, len(unavailable))
		for _, u := range unavailable {
			unavailList = append(unavailList, map[string]any{
				"harness": u.name,
				"binary":  u.probe.Binary,
				"reason":  u.probe.Reason,
			})
		}
		runMeta["unavailable_harnesses"] = unavailList
	}

	written := 0
	kept := 0
	for _, round := range schedule {
		task := taskByName[round.Task]
		for _, harnessName := range round.Order {
			rd := activeByName[harnessName]
			epDir := outdir
			if multiHarness {
				epDir = filepath.Join(outdir, Slugify(harnessName))
				if err := os.MkdirAll(epDir, 0o755); err != nil {
					return RunResult{}, err
				}
			}

			epPath := filepath.Join(epDir, EpisodeFilename(task.Meta.Name, round.Rep))
			if !cfg.Force {
				if _, err := os.Stat(epPath); err == nil {
					kept++
					_, _ = fmt.Fprintf(cfg.Out, "  %-10s %-24s skip existing %s\n", harnessName, task.Meta.Name, EpisodeFilename(task.Meta.Name, round.Rep))
					continue
				}
			}

			harnessConfigMeta := cloneMap(configMeta)
			harnessConfigMeta["harness"] = harnessName
			if multiHarness {
				harnessConfigMeta["name"] = harnessName
			}

			payload, err := runOneEpisodeWithDriver(
				ctx, cfg, reg, rd.driver, task, round.Rep, maxSteps,
				allowUncontained, modelLabel, harnessConfigMeta, protocol, runMeta,
			)
			if err != nil {
				return RunResult{}, err
			}
			if _, err := WriteEpisode(epDir, task.Meta.Name, round.Rep, payload); err != nil {
				return RunResult{}, err
			}
			written++
			mark := "fail"
			if payload.Row.Passed {
				mark = "PASS"
			}
			if multiHarness {
				_, _ = fmt.Fprintf(cfg.Out, "  %-10s %-24s %s  steps=%-3d calls=%-3d %5.1fs  out_tok=%-6d %s\n",
					harnessName, task.Meta.Name, mark, payload.Row.Steps, payload.Row.ToolCalls,
					payload.Row.WallS, payload.Row.OutputTokens, payload.Row.StopReason)
			} else {
				_, _ = fmt.Fprintf(cfg.Out, "  %-24s %s  steps=%-3d calls=%-3d %5.1fs  out_tok=%-6d %s\n",
					task.Meta.Name, mark, payload.Row.Steps, payload.Row.ToolCalls,
					payload.Row.WallS, payload.Row.OutputTokens, payload.Row.StopReason)
			}
		}
	}

	outcomes := map[string]any{
		"run":              runMeta,
		"episodes_written": written,
		"episodes_kept":    kept,
		"force":            cfg.Force,
	}

	if !multiHarness {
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

	// Multi-harness head-to-head aggregation: write per-harness summaries,
	// aggregate top-level summary.json, and render report.md.
	allRows := make([]map[string]any, 0, len(schedule)*len(active))
	var harnessStats []HarnessSummaryStats
	var unavailStats []HarnessSummaryStats

	for _, rd := range allResolved {
		if !rd.probe.Available {
			st := HarnessSummaryStats{
				Harness:           rd.name,
				Available:         false,
				Binary:            rd.probe.Binary,
				UnavailableReason: rd.probe.Reason,
			}
			harnessStats = append(harnessStats, st)
			unavailStats = append(unavailStats, st)
			continue
		}
		hDir := filepath.Join(outdir, Slugify(rd.name))
		hCfg := cloneMap(configMeta)
		hCfg["name"] = rd.name
		hCfg["harness"] = rd.name
		hSummary, err := WriteSummary(hDir, modelLabel, hCfg, protocol, outcomes)
		if err != nil {
			return RunResult{}, fmt.Errorf("write summary for harness %s: %w", rd.name, err)
		}
		hRows := extractSummaryRows(hSummary)
		allRows = append(allRows, hRows...)
		harnessStats = append(harnessStats, ComputeHarnessStats(rd.name, rd.probe.Binary, hRows))
	}

	report := HeadToHeadReport{
		Tag:             cfg.Tag,
		ScheduleMode:    scheduleMode,
		Seed:            cfg.ScheduleSeed,
		Repeat:          cfg.Repeat,
		Tasks:           taskNames,
		ActiveHarnesses: activeNames,
		Unavailable:     unavailStats,
		Harnesses:       harnessStats,
		ExecutionOrder:  schedule,
	}

	reportPath, err := WriteHeadToHeadReport(outdir, report)
	if err != nil {
		return RunResult{}, fmt.Errorf("write head-to-head report: %w", err)
	}

	totalPassed := 0
	totalWall := 0.0
	totalOutTok := 0
	totalToolErrs := 0
	allWalls := make([]float64, 0, len(allRows))
	for _, r := range allRows {
		if b, _ := r["passed"].(bool); b {
			totalPassed++
		}
		w := asFloat(r["wall_s"])
		totalWall += w
		allWalls = append(allWalls, w)
		totalOutTok += asInt(r["output_tokens"])
		totalToolErrs += asInt(r["tool_errors"])
	}
	passRate := 0.0
	if len(allRows) > 0 {
		passRate = round1(100.0 * float64(totalPassed) / float64(len(allRows)))
	}

	summary := map[string]any{
		"model":                 modelLabel,
		"config":                configMeta,
		"n":                     len(allRows),
		"passed":                totalPassed,
		"pass_rate":             passRate,
		"wall_s":                round1(totalWall),
		"wall_spread":           ComputeWallSpread(allWalls),
		"tool_errors":           totalToolErrs,
		"output_tokens":         totalOutTok,
		"repeat":                cfg.Repeat,
		"rep_offset":            cfg.RepOffset,
		"protocol":              protocol,
		"schedule_mode":         scheduleMode,
		"schedule_seed":         cfg.ScheduleSeed,
		"active_harnesses":      activeNames,
		"unavailable_harnesses": unavailStats,
		"harnesses":             harnessStats,
		"execution_order":       schedule,
		"report_path":           reportPath,
		"outcomes":              outcomes,
		"episodes":              allRows,
		"rows":                  []any{},
	}
	if err := WriteJSONAtomic(filepath.Join(outdir, "summary.json"), summary); err != nil {
		return RunResult{}, err
	}

	return RunResult{
		OutDir:          outdir,
		ReportPath:      reportPath,
		EpisodesWritten: written,
		EpisodesKept:    kept,
		Summary:         summary,
		HeadToHead:      &report,
	}, nil
}

func runOneEpisodeWithDriver(
	ctx context.Context,
	cfg RunnerConfig,
	reg *flags.Registry,
	driver HarnessDriver,
	task Task,
	rep int,
	maxSteps int,
	allowUncontained bool,
	cellModel string,
	configMeta map[string]any,
	protocol map[string]any,
	runMeta map[string]any,
) (EpisodePayload, error) {
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return EpisodePayload{}, err
	}
	epRoot, err := os.MkdirTemp(cfg.WorkDir, fmt.Sprintf("ep-%s-%s-rep%d-*", Slugify(driver.Name()), Slugify(task.Meta.Name), rep))
	if err != nil {
		return EpisodePayload{}, err
	}
	defer func() { _ = os.RemoveAll(epRoot) }()

	sandboxDir := filepath.Join(epRoot, "sandbox")
	privateTmpDir := filepath.Join(epRoot, "tmp")
	if err := os.MkdirAll(privateTmpDir, 0o700); err != nil {
		return EpisodePayload{}, err
	}
	if err := task.MaterialiseContext(ctx, sandboxDir); err != nil {
		return EpisodePayload{}, err
	}

	driverOut, err := driver.RunEpisode(ctx, EpisodeRequest{
		Task:             task,
		Rep:              rep,
		SandboxDir:       sandboxDir,
		PrivateTmpDir:    privateTmpDir,
		BenchRoot:        cfg.BenchRoot,
		Model:            cfg.Model,
		MaxSteps:         maxSteps,
		Timeout:          cfg.Timeout,
		AllowUncontained: allowUncontained,
		Effort:           cfg.Effort,
		EffortCeiling:    cfg.EffortCeiling,
		Notes:            cfg.Notes,
		Flags:            reg,
		ProviderOverride: cfg.ProviderOverride,
	})
	if err != nil {
		return EpisodePayload{}, err
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, time.Duration(task.Meta.Timeout+30)*time.Second)
	defer verifyCancel()

	var (
		verifyRes VerifyResult
		verifyErr error
	)
	if len(task.Meta.VerifyCommand) > 0 {
		verifyRes, verifyErr = VerifyTaskCommand(verifyCtx, task, sandboxDir)
	} else {
		verifyRes, verifyErr = VerifySandbox(verifyCtx, cfg.BenchRoot, cfg.TasksDir, task.Meta.Name, sandboxDir, allowUncontained)
	}

	passed := false
	verifyOutput := ""
	var verifyRecord map[string]any
	errSamples := driverOut.Errors
	if verifyErr != nil {
		verifyOutput = "VERIFY BRIDGE ERROR: " + verifyErr.Error()
		errSamples = append(errSamples, verifyOutput)
	} else {
		passed = verifyRes.Passed
		verifyOutput = verifyRes.Output
		verifyRecord = verifyRes.Record
	}

	modelName := cellModel
	if modelName == "" {
		modelName = driverOut.Model
	}

	row := EpisodeRow{
		Task:         task.Meta.Name,
		Rep:          rep,
		Harness:      driver.Name(),
		Seed:         nil,
		Passed:       passed,
		Finished:     driverOut.Finished,
		ExitCode:     driverOut.ExitCode,
		StopReason:   driverOut.StopReason,
		Steps:        driverOut.Steps,
		ToolCalls:    driverOut.ToolCalls,
		WallS:        driverOut.WallS,
		PromptTokens: driverOut.PromptTokens,
		OutputTokens: driverOut.OutputTokens,
		CostUSD:      driverOut.CostUSD,
		ToolErrors:   driverOut.ToolErrors,
		Errors:       errSamples,
		Manvi:        driverOut.Manvi,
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
		Manvi:        driverOut.Manvi,
	}, nil
}

func normalizeRequestedHarnesses(harnesses []string, manviCLI bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, h := range harnesses {
		name := strings.ToLower(strings.TrimSpace(h))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		if manviCLI {
			return []string{"manvi-cli"}
		}
		return []string{"manvi"}
	}
	if manviCLI && !seen["manvi-cli"] {
		out = append(out, "manvi-cli")
	}
	return out
}

func resolveAndProbeDrivers(
	ctx context.Context,
	requested []string,
	cfg RunnerConfig,
) (all []resolvedDriver, active []resolvedDriver, unavailable []resolvedDriver, err error) {
	factoryCfg := DriverFactoryConfig{Binaries: cfg.HarnessBinaries}
	for _, name := range requested {
		var drv HarnessDriver
		if cfg.DriverOverrides != nil {
			if override, ok := cfg.DriverOverrides[name]; ok && override != nil {
				drv = override
			}
		}
		if drv == nil {
			var rErr error
			drv, rErr = ResolveDriver(name, factoryCfg)
			if rErr != nil {
				return nil, nil, nil, rErr
			}
		}
		probe := drv.Probe(ctx)
		rd := resolvedDriver{name: drv.Name(), driver: drv, probe: probe}
		all = append(all, rd)
		if probe.Available {
			active = append(active, rd)
		} else {
			unavailable = append(unavailable, rd)
			_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] harness %q unavailable (%s); recording as unavailable and continuing\n", rd.name, probe.Reason)
		}
	}
	return all, active, unavailable, nil
}

func cloneMap(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func extractSummaryRows(summary map[string]any) []map[string]any {
	raw, err := json.Marshal(summary["rows"])
	if err != nil {
		return nil
	}
	var rows []map[string]any
	_ = json.Unmarshal(raw, &rows)
	return rows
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
