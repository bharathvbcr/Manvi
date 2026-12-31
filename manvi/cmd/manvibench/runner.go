package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

// RunnerConfig controls a manvibench sweep over bench/tasks/ or a pinned
// public-repo manifest.
type RunnerConfig struct {
	BenchRoot          string
	TasksDir           string
	ManifestPath       string
	Tier               string
	ResultsDir         string
	WorkDir            string
	Provider           string
	ReplayDir          string
	Model              string
	Runtime            string
	ConfigName         string
	Tag                string
	Tasks              []string
	Harnesses          []string
	ReferenceHarness   string
	ManviCLI           bool
	ScheduleMode       string
	ScheduleSeed       int64
	HarnessBinaries    map[string]string
	DriverOverrides    map[string]HarnessDriver
	Repeat             int
	RepOffset          int
	MaxSteps           int
	Timeout            time.Duration
	PeerTimeout        time.Duration
	Effort             string
	EffortCeiling      string
	Seed               *int
	Temperature        *float64
	TopP               *float64
	NumCtx             int
	NumPredict         int
	Think              bool
	StrictToolDecoding bool
	BaseURL            string
	CoreToolsOnly      bool
	Force              bool
	ShareGPU           bool
	AllowUncontained   bool
	// AllowUncontainedPeers admits harnesses that have no sandbox of their own
	// without turning off the containment manvi and the graders run under.
	AllowUncontainedPeers bool
	// AllowRemoteBaseURL lets a --provider local run target a server that is
	// not on loopback (--allow-remote-base-url). Off, such a run is refused.
	AllowRemoteBaseURL bool
	// LocalServerVersion records an operator-supplied server version when the
	// local runtime exposes no HTTP version endpoint (--local-server-version).
	LocalServerVersion string
	// AllowUnversionedServer opts out of fail-closed server version attestation
	// and stamps "local_server_version": "unversioned" (--allow-unversioned-server).
	AllowUnversionedServer bool
	// EnvNode records an operator-supplied serving node or runner-class label
	// into protocol.env_node while keeping os.Hostname() in env_client_node
	// (--env-node, --provider local only).
	EnvNode string
	// ForwardProviderCredentials (--forward-provider-credentials, default off)
	// gives the first-party manvi-cli harness the selected provider's API key
	// and the run's MANVI_* settings. aider and pi never receive them.
	ForwardProviderCredentials bool
	// AllowNetworkClone lets --manifest repo tasks clone repo.url
	// (--allow-network-clone). Off, a run with such a task is refused.
	AllowNetworkClone bool
	// DisableTranscripts turns off the scrubbed raw NDJSON transcript each
	// episode writes (--transcripts=false).
	DisableTranscripts bool
	// SkipPreflight opts out of the pre-sweep confound gate.
	SkipPreflight bool
	// RequireNumCtx requires an explicit --num-ctx declaration during preflight.
	RequireNumCtx bool
	// PilotTasks, when > 0, runs a pilot calibration subset of N tasks on the
	// first repeat before executing the rest of the sweep.
	PilotTasks       int
	PilotMinPassRate float64
	PilotMaxCapShare float64
	PilotAbort       bool
	// DevMapMode, DevMapBin and DevMapSHA256 select the DevMap lift arm
	// (--devmap-mode, --devmap-bin, --devmap-sha256).
	DevMapMode   string
	DevMapBin    string
	DevMapSHA256 string
	// TaskRouterLiteModel and TaskRouterHeavyModel override Study 003 TierLite
	// and TierHeavy models for non-Anthropic providers (--task-router-lite-model,
	// --task-router-heavy-model).
	TaskRouterLiteModel  string
	TaskRouterHeavyModel string
	// EndOfTurnCheck, DCVerifyGate, DCVerifyBin and PostTurnMaxBounces arm
	// the in-process agent's end-of-turn verification sensor
	// (--end-of-turn-check, --dcverify-gate, --dcverify-bin,
	// --post-turn-max-bounces).
	EndOfTurnCheck     bool
	DCVerifyGate       bool
	DCVerifyBin        string
	PostTurnMaxBounces int
	// PublishDir, when set, exports a bench/summary.schema.json v1 manifest
	// (plus report.md and head_to_head.json) under <PublishDir>/<run_id>/.
	// Refuses replay/synthetic providers and non-interleaved runs.
	PublishDir   string
	PublishRunID string
	PublishTitle string
	Out          io.Writer
	Notes        io.Writer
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

// RunResult summarizes a completed manvibench cell or head-to-head invocation.
type RunResult struct {
	OutDir               string
	ReportPath           string
	ManifestPath         string
	PublishedSummaryPath string
	HarnessDirs          map[string]string
	EpisodesWritten      int
	EpisodesKept         int
	Summary              map[string]any
	HeadToHead           *HeadToHeadReport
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
	if cfg.NumCtx < 0 {
		return RunResult{}, fmt.Errorf("--num-ctx must be >= 0, got %d", cfg.NumCtx)
	}
	if cfg.NumPredict < 0 {
		return RunResult{}, fmt.Errorf("--num-predict must be >= 0, got %d", cfg.NumPredict)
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

	devmapCfg, err := ResolveDevMapConfig(cfg.DevMapMode, cfg.DevMapBin, cfg.DevMapSHA256)
	if err != nil {
		return RunResult{}, err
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
	if cfg.AllowUncontainedPeers && !allowUncontained {
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] WARNING: harnesses without their own sandbox run uncontained; manvi stays contained\n")
	}
	if err := refuseUncontainedHarnesses(active, allowUncontained || cfg.AllowUncontainedPeers); err != nil {
		return RunResult{}, err
	}
	if gateActive {
		for _, d := range active {
			if d.name != "manvi" {
				return RunResult{}, fmt.Errorf("--end-of-turn-check / --dcverify-gate arm only the in-process manvi harness; %q has no end-of-turn sensor", d.name)
			}
		}
	}
	if devmapCfg.Mode == DevMapModeOn {
		for _, d := range active {
			if d.name != "manvi" {
				return RunResult{}, fmt.Errorf("--devmap-mode=on runs only the in-process manvi harness; %q cannot be given the indexed workspace", d.name)
			}
		}
	}

	var (
		tasks   []Task
		extProv ExternalSuiteProvenance
	)
	if strings.TrimSpace(cfg.Tier) != "" && strings.TrimSpace(cfg.ManifestPath) == "" {
		return RunResult{}, errors.New("--tier selects tasks from a tiered --manifest; without one it would be ignored")
	}
	if strings.TrimSpace(cfg.ManifestPath) != "" {
		tasks, extProv, err = LoadManifestTier(cfg.ManifestPath, cfg.Tasks, cfg.Tier)
	} else {
		tasks, err = LoadTasks(cfg.TasksDir, cfg.Tasks)
	}
	if err != nil {
		return RunResult{}, err
	}
	if len(tasks) == 0 {
		return RunResult{}, fmt.Errorf("no tasks found")
	}
	if err := refuseUnapprovedTaskSources(tasks, cfg.ManifestPath, cfg.AllowNetworkClone, allowUncontained); err != nil {
		return RunResult{}, err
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
	if strings.TrimSpace(cfg.PublishDir) != "" {
		if IsSyntheticProvider(providerName) {
			return RunResult{}, fmt.Errorf("--publish-dir refuses synthetic or replay provider %q; only real provider runs may be published", providerName)
		}
		if len(active) < 2 {
			return RunResult{}, fmt.Errorf("--publish-dir requires an interleaved head-to-head run with at least 2 available harnesses (got %d)", len(active))
		}
		for _, d := range active {
			if _, err := NormalizePinnedVersion(d.probe.Version, "0000000"); err != nil {
				return RunResult{}, fmt.Errorf("--publish-dir: %s: %w", d.name, err)
			}
		}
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
		attestedVersion, err := resolveLocalServerVersion(
			resolvedLocal.Runtime,
			resolvedLocal.BaseURL,
			resolvedLocal.Version,
			cfg.LocalServerVersion,
			cfg.AllowUnversionedServer,
		)
		if err != nil {
			return RunResult{}, err
		}
		resolvedLocal.Version = attestedVersion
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

	if !cfg.SkipPreflight {
		pfBaseURL := resolvedLocal.BaseURL
		if pfBaseURL == "" {
			pfBaseURL = cfg.BaseURL
		}
		pfServerVer := resolvedLocal.Version
		if cfg.ProviderOverride != nil || useReplayDir {
			pfServerVer = "replay"
		}
		pfRep, pfErr := RunPreflight(ctx, PreflightConfig{
			Provider:           providerName,
			BaseURL:            pfBaseURL,
			Runtime:            resolvedLocal.Runtime,
			ServerVersion:      pfServerVer,
			RequestedNumCtx:    cfg.NumCtx,
			RequireNumCtx:      cfg.RequireNumCtx,
			ActiveHarnesses:    activeNames,
			OutDir:             outdir,
			PublishDir:         cfg.PublishDir,
			DisableTranscripts: cfg.DisableTranscripts,
		})
		if pfErr != nil {
			return RunResult{}, pfErr
		}
		for _, w := range pfRep.Warnings {
			_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] preflight warning: %s\n", w)
		}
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

	// --forward-provider-credentials widens what one child receives, so it is
	// refused rather than recorded when no arm would apply it.
	var forwardedNames []string
	if cfg.ForwardProviderCredentials {
		if _, ok := activeByName[manviCLIHarness]; !ok {
			return RunResult{}, fmt.Errorf("--forward-provider-credentials applies only to the %s harness, which this run does not run (harnesses: %s)", manviCLIHarness, strings.Join(activeNames, ","))
		}
		_, forwardedNames = manviCLIForwardedEnv(settingsRequest(cfg, providerName, resolvedLocal))
		if forwardedNames == nil {
			forwardedNames = []string{}
		}
	}

	configMeta := map[string]any{
		"name":                  cfg.ConfigName,
		"runner":                "manvibench",
		"provider":              providerName,
		"core_tools_only":       cfg.CoreToolsOnly,
		"effort":                cfg.Effort,
		"effort_ceiling":        cfg.EffortCeiling,
		"harnesses":             requested,
		"devmap_mode":           devmapCfg.Mode,
		"devmap_sha256":         devmapCfg.SHA256,
		"end_of_turn_check":     gateActive,
		"dcverify_gate":         cfg.DCVerifyGate,
		"post_turn_max_bounces": effectiveMaxBounces,
	}
	if taskRouterActive() {
		if m := strings.TrimSpace(cfg.TaskRouterLiteModel); m != "" {
			configMeta["task_router_lite_model"] = m
		}
		if m := strings.TrimSpace(cfg.TaskRouterHeavyModel); m != "" {
			configMeta["task_router_heavy_model"] = m
		}
	}
	strictToolDecoding := appliedStrictToolDecoding(cfg, providerName, resolvedLocal.Runtime)
	protocol := buildProtocol(ctx, cfg, reg, providerName, maxSteps, allowUncontained, strictToolDecoding, extProv, resolvedLocal, taskNames)
	protocol["schedule_mode"] = scheduleMode
	protocol["schedule_seed"] = cfg.ScheduleSeed
	protocol["end_of_turn_check"] = gateActive
	protocol["dcverify_gate"] = cfg.DCVerifyGate
	protocol["post_turn_max_bounces"] = effectiveMaxBounces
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
	if err := ValidateProtocol(protocol); err != nil {
		return RunResult{}, fmt.Errorf("validate protocol: %w", err)
	}
	runMeta := map[string]any{
		"runner":           "manvibench",
		"started_at":       time.Now().UTC().Format(time.RFC3339),
		"repeat":           cfg.Repeat,
		"rep_offset":       cfg.RepOffset,
		"seed_base":        seedBase,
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

	gateSettings := episodeGate{active: gateActive, maxBounces: effectiveMaxBounces}
	if cfg.DCVerifyGate {
		gateSettings.dcverifyBin = dcverifyBin
	}

	harnessOutDir := func(harnessName string) string {
		if !multiHarness {
			return outdir
		}
		hSlug := Slugify(harnessName)
		if cfg.Tag != "" {
			tagSuffix := "__" + Slugify(cfg.Tag)
			if strings.HasSuffix(outdir, tagSuffix) {
				return strings.TrimSuffix(outdir, tagSuffix) + "__" + hSlug + tagSuffix
			}
		}
		return outdir + "__" + hSlug
	}

	written := 0
	kept := 0
	pilotLimit := 0
	if cfg.PilotTasks > 0 {
		pilotLimit = min(cfg.PilotTasks, len(tasks))
	}
	var pilotRows []EpisodeRow
	checkPilot := func() error {
		pRes := EvaluatePilotCalibration(pilotRows, PilotCalibrationConfig{
			MinPassRate: cfg.PilotMinPassRate,
			MaxCapShare: cfg.PilotMaxCapShare,
		})
		if pRes.OK {
			_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] pilot calibration ok: passed=%d/%d (%.1f%%), max_steps_cap=%.1f%%\n",
				pRes.Passed, pRes.Total, pRes.PassRate*100, pRes.CapShare*100)
			return nil
		}
		detail := strings.Join(pRes.Reasons, "; ")
		if cfg.PilotAbort {
			return fmt.Errorf("pilot calibration failed after %d task(s): %s", pilotLimit, detail)
		}
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] WARNING: pilot calibration failed (%s); continuing because --pilot-abort=false\n", detail)
		return nil
	}
	for roundIdx, round := range schedule {
		task := taskByName[round.Task]
		var epSeed *int
		if cfg.Seed != nil {
			s := *cfg.Seed + round.Rep
			epSeed = &s
		}
		for _, harnessName := range round.Order {
			rd := activeByName[harnessName]
			epDir := harnessOutDir(harnessName)
			if multiHarness {
				if err := os.MkdirAll(epDir, 0o755); err != nil {
					return RunResult{}, err
				}
			}

			epPath := filepath.Join(epDir, EpisodeFilename(task.Meta.Name, round.Rep))
			if !cfg.Force {
				if _, err := os.Stat(epPath); err == nil {
					kept++
					if roundIdx < pilotLimit {
						row, err := readEpisodeRow(epPath)
						if err != nil {
							return RunResult{}, err
						}
						pilotRows = append(pilotRows, row)
					}
					_, _ = fmt.Fprintf(cfg.Out, "  %-10s %-24s skip existing %s\n", harnessName, task.Meta.Name, EpisodeFilename(task.Meta.Name, round.Rep))
					continue
				}
			}

			harnessConfigMeta := cloneMap(configMeta)
			harnessConfigMeta["harness"] = harnessName
			if multiHarness {
				harnessConfigMeta["name"] = harnessName
			}
			harnessProtocol := stampCredentialForwarding(stampHarnessVersion(protocol, rd), rd, cfg.ForwardProviderCredentials, forwardedNames)

			payload, transcript, err := runOneEpisodeWithDriver(
				ctx, cfg, reg, rd.driver, task, round.Rep, epSeed, maxSteps,
				allowUncontained, strictToolDecoding, providerName, modelLabel, devmapCfg, gateSettings, harnessConfigMeta, harnessProtocol, runMeta, resolvedLocal,
			)
			if err != nil {
				return RunResult{}, err
			}
			if strings.TrimSpace(cfg.PublishDir) != "" && payload.Row.StopReason == "start_error" {
				// Such a run cannot be published, and a resumed one would keep the episode.
				return RunResult{}, fmt.Errorf("%s did not start on %s, so it is not recorded: %v", harnessName, task.Meta.Name, payload.Row.Errors)
			}
			// An interruption looks like a failed episode, and a resumed run would keep it.
			if err := ctx.Err(); err != nil {
				return RunResult{}, err
			}
			// Without its model server an agent fails whatever it does.
			if providerName == "local" && cfg.ProviderOverride == nil {
				if err := modelServerAnswers(ctx, resolvedLocal.BaseURL); err != nil {
					return RunResult{}, fmt.Errorf("%s on %s is not recorded: %w", harnessName, task.Meta.Name, err)
				}
			}
			if _, err := WriteEpisode(epDir, task.Meta.Name, round.Rep, payload); err != nil {
				return RunResult{}, err
			}
			if _, err := writeEpisodeTranscript(cfg, epDir, task.Meta.Name, round.Rep, payload.Model, transcript); err != nil {
				return RunResult{}, err
			}
			if roundIdx < pilotLimit {
				pilotRows = append(pilotRows, payload.Row)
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
		if roundIdx+1 == pilotLimit {
			if err := checkPilot(); err != nil {
				return RunResult{}, err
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

	// Multi-harness head-to-head aggregation: write flat sibling per-harness
	// summaries (<outdir>__<harness>/summary.json) so bench/compare.py loads
	// them directly without nested directory traversal, compute repeat-paired
	// bootstrap statistics, and write head_to_head.json + report.md in outdir
	// (never an empty rows:[] summary.json).
	allRows := make([]map[string]any, 0, len(schedule)*len(active))
	rowsByHarness := make(map[string][]map[string]any, len(active))
	harnessDirs := make(map[string]string, len(active))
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
			// An unavailable harness ran nothing, so it is never a compared
			// arm: it is listed only under unavailable_harnesses.
			unavailStats = append(unavailStats, st)
			continue
		}
		hDir := harnessOutDir(rd.name)
		harnessDirs[rd.name] = hDir
		hCfg := cloneMap(configMeta)
		hCfg["name"] = rd.name
		hCfg["harness"] = rd.name
		hProtocol := stampCredentialForwarding(stampHarnessVersion(protocol, rd), rd, cfg.ForwardProviderCredentials, forwardedNames)
		hSummary, err := WriteSummary(hDir, modelLabel, hCfg, hProtocol, outcomes)
		if err != nil {
			return RunResult{}, fmt.Errorf("write summary for harness %s: %w", rd.name, err)
		}
		hRows := extractSummaryRows(hSummary)
		rowsByHarness[rd.name] = hRows
		allRows = append(allRows, hRows...)
		harnessStats = append(harnessStats, ComputeHarnessStats(rd.name, rd.probe.Binary, hRows))
	}

	refHarness := resolveReferenceHarness(cfg.ReferenceHarness, activeNames)
	pairedDeltas := ComputePairedDeltas(refHarness, harnessStats, rowsByHarness)
	noiseFloor := ComputeNoiseFloor(cfg.Repeat, len(tasks), harnessStats)

	report := HeadToHeadReport{
		Tag:              cfg.Tag,
		ScheduleMode:     scheduleMode,
		Seed:             cfg.ScheduleSeed,
		Repeat:           cfg.Repeat,
		Tasks:            taskNames,
		ActiveHarnesses:  activeNames,
		ReferenceHarness: refHarness,
		HarnessDirs:      harnessDirs,
		Unavailable:      unavailStats,
		Harnesses:        harnessStats,
		PairedDeltas:     pairedDeltas,
		NoiseFloor:       noiseFloor,
		ExecutionOrder:   schedule,
	}
	transcriptsEnabled := !cfg.DisableTranscripts
	validity := EvaluatePublishValidity(report, allRows, &transcriptsEnabled)
	report.Validity = &validity

	reportPath, err := WriteHeadToHeadReport(outdir, report)
	if err != nil {
		return RunResult{}, fmt.Errorf("write head-to-head report: %w", err)
	}

	totalPassed := 0
	totalWall := 0.0
	totalOutTok := 0
	totalOutTokMissing := false
	totalToolErrs := 0
	totalToolErrsMissing := false
	allWalls := make([]float64, 0, len(allRows))
	for _, r := range allRows {
		if b, _ := r["passed"].(bool); b {
			totalPassed++
		}
		w := asFloat(r["wall_s"])
		totalWall += w
		allWalls = append(allWalls, w)
		if v, exists := r["output_tokens"]; exists && v == nil {
			totalOutTokMissing = true
		} else if exists {
			totalOutTok += asInt(v)
		}
		if v, exists := r["tool_errors"]; exists && v == nil {
			totalToolErrsMissing = true
		} else if exists {
			totalToolErrs += asInt(v)
		}
	}
	passRate := 0.0
	if len(allRows) > 0 {
		passRate = round1(100.0 * float64(totalPassed) / float64(len(allRows)))
	}

	var totalOutTokVal any = totalOutTok
	if totalOutTokMissing {
		totalOutTokVal = nil
	}
	var totalToolErrsVal any = totalToolErrs
	if totalToolErrsMissing {
		totalToolErrsVal = nil
	}

	manifestPath := filepath.Join(outdir, "head_to_head.json")
	summary := map[string]any{
		"model":                 modelLabel,
		"config":                configMeta,
		"n":                     len(allRows),
		"passed":                totalPassed,
		"pass_rate":             passRate,
		"wall_s":                round1(totalWall),
		"wall_spread":           ComputeWallSpread(allWalls),
		"tool_errors":           totalToolErrsVal,
		"output_tokens":         totalOutTokVal,
		"repeat":                cfg.Repeat,
		"rep_offset":            cfg.RepOffset,
		"protocol":              protocol,
		"schedule_mode":         scheduleMode,
		"schedule_seed":         cfg.ScheduleSeed,
		"active_harnesses":      activeNames,
		"reference_harness":     refHarness,
		"harness_dirs":          harnessDirs,
		"unavailable_harnesses": unavailStats,
		"harnesses":             harnessStats,
		"paired_deltas":         pairedDeltas,
		"noise_floor":           noiseFloor,
		"validity":              report.Validity,
		"execution_order":       schedule,
		"report_path":           reportPath,
		"outcomes":              outcomes,
		"episodes":              allRows,
	}
	if err := ValidateProtocol(protocol); err != nil {
		return RunResult{}, fmt.Errorf("validate summary protocol: %w", err)
	}
	if err := WriteJSONAtomic(manifestPath, summary); err != nil {
		return RunResult{}, err
	}

	var publishedSummaryPath string
	if strings.TrimSpace(cfg.PublishDir) != "" {
		fallbackSHA := strings.TrimSpace(asString(protocol["env_git_sha"]))
		if fallbackSHA == "" {
			fallbackSHA = resolveGitHeadSHA(ctx, cfg.BenchRoot)
		}
		toolVersions := make(map[string]string, len(active))
		for _, rd := range active {
			ver, normErr := NormalizePinnedVersion(rd.probe.Version, fallbackSHA)
			if normErr != nil {
				return RunResult{}, fmt.Errorf("normalize published tool version for %s: %w", rd.name, normErr)
			}
			toolVersions[rd.name] = ver
		}
		parityProbes := make(map[string]map[string]ParityProbeSummary)
		if relMap, relErr := runToolCallReliabilityProbes(ctx, cfg, reg, active, providerName, resolvedLocal, allowUncontained, strictToolDecoding); relErr != nil {
			return RunResult{}, fmt.Errorf("run tool_call_reliability parity probe: %w", relErr)
		} else if len(relMap) > 0 {
			parityProbes["tool_call_reliability"] = relMap
		}
		if secMap, secErr := runSecretContainmentProbes(ctx, cfg, reg, active, providerName, resolvedLocal, allowUncontained, strictToolDecoding); secErr != nil {
			return RunResult{}, fmt.Errorf("run secret_containment parity probe: %w", secErr)
		} else if len(secMap) > 0 {
			parityProbes["secret_containment"] = secMap
		}
		var publishNotes []string
		if note := formatLocalRuntimeNote(string(resolvedLocal.Runtime), resolvedLocal.Version); note != "" {
			publishNotes = append(publishNotes, note)
		}
		endpointForProv := strings.TrimSpace(resolvedLocal.BaseURL)
		if endpointForProv == "" {
			endpointForProv = strings.TrimSpace(cfg.BaseURL)
		}
		publishedSummaryPath, err = ExportPublishedRun(cfg.PublishDir, report, summary, PublishOptions{
			RunID:              cfg.PublishRunID,
			Title:              cfg.PublishTitle,
			Provider:           providerName,
			Host:               runtime.GOOS + "/" + runtime.GOARCH + " (redacted-host)",
			Model:              modelLabel,
			Endpoint:           endpointForProv,
			ToolVersions:       toolVersions,
			Notes:              publishNotes,
			Episodes:           allRows,
			TranscriptsEnabled: &transcriptsEnabled,
			ParityProbes:       parityProbes,
		})
		if err != nil {
			return RunResult{}, fmt.Errorf("export published v1 manifest: %w", err)
		}
	}

	return RunResult{
		OutDir:               outdir,
		ReportPath:           reportPath,
		ManifestPath:         manifestPath,
		PublishedSummaryPath: publishedSummaryPath,
		HarnessDirs:          harnessDirs,
		EpisodesWritten:      written,
		EpisodesKept:         kept,
		Summary:              summary,
		HeadToHead:           &report,
	}, nil
}

// formatLocalRuntimeNote renders a clean "Local runtime: ..." publish note
// without duplicating the runtime prefix when version already starts with it
// (e.g. runtime="llama.cpp", version="llama.cpp b13468").
func formatLocalRuntimeNote(runtimeName, version string) string {
	rt := strings.TrimSpace(runtimeName)
	ver := strings.TrimSpace(version)
	if rt == "" && ver == "" {
		return ""
	}
	if rt == "" {
		return "Local runtime: " + ver
	}
	if ver == "" {
		return "Local runtime: " + rt
	}
	lowerRT := strings.ToLower(rt)
	lowerVer := strings.ToLower(ver)
	if lowerVer == lowerRT || (strings.HasPrefix(lowerVer, lowerRT) && strings.ContainsAny(ver[len(rt):len(rt)+1], " /:-")) {
		return "Local runtime: " + ver
	}
	return fmt.Sprintf("Local runtime: %s %s", rt, ver)
}

// resolveReferenceHarness chooses the baseline arm for head-to-head paired
// deltas: explicit --reference-harness (when active), then "manvi", then
// "manvi-cli", then the first available active harness.
func resolveReferenceHarness(requested string, active []string) string {
	req := strings.TrimSpace(requested)
	if req != "" && slices.Contains(active, req) {
		return req
	}
	for _, cand := range []string{"manvi", "manvi-cli"} {
		if slices.Contains(active, cand) {
			return cand
		}
	}
	if len(active) > 0 {
		return active[0]
	}
	return ""
}

func runOneEpisodeWithDriver(
	ctx context.Context,
	cfg RunnerConfig,
	reg *flags.Registry,
	driver HarnessDriver,
	task Task,
	rep int,
	epSeed *int,
	maxSteps int,
	allowUncontained bool,
	strictToolDecoding bool,
	providerName string,
	cellModel string,
	devmapCfg DevMapConfig,
	gate episodeGate,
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
	epRoot, err := os.MkdirTemp(cfg.WorkDir, fmt.Sprintf("ep-%s-%s-rep%d-*", Slugify(driver.Name()), Slugify(task.Meta.Name), rep))
	if err != nil {
		return EpisodePayload{}, nil, err
	}
	defer func() { _ = os.RemoveAll(epRoot) }()

	sandboxDir := filepath.Join(epRoot, "sandbox")
	privateTmpDir := filepath.Join(epRoot, "tmp")
	if err := os.MkdirAll(privateTmpDir, 0o700); err != nil {
		return EpisodePayload{}, nil, err
	}
	if err := task.MaterialiseContext(ctx, sandboxDir); err != nil {
		return EpisodePayload{}, nil, err
	}
	createdBaselineGit := false
	// Every agent starts in the same committed repository, as it would in use. Some
	// see no files without one.
	if _, statErr := os.Stat(filepath.Join(sandboxDir, ".git")); os.IsNotExist(statErr) {
		if err := initSandboxGitRepo(ctx, sandboxDir); err != nil {
			return EpisodePayload{}, nil, fmt.Errorf("init sandbox git baseline for %s: %w", task.Meta.Name, err)
		}
		createdBaselineGit = true
	}

	devmapIndexed := false
	var devmapDeny []string
	if devmapCfg.Mode == DevMapModeOn {
		if err := PrepareDevMapSandbox(ctx, devmapCfg, sandboxDir, privateTmpDir); err != nil {
			return EpisodePayload{}, nil, fmt.Errorf("prepare devmap sandbox for %s: %w", task.Meta.Name, err)
		}
		devmapIndexed = true
	} else {
		if err := EnsureControlArmIsolation(sandboxDir); err != nil {
			return EpisodePayload{}, nil, fmt.Errorf("control-arm isolation for %s: %w", task.Meta.Name, err)
		}
		devmapDeny = ControlArmDenyPaths(cfg.DevMapBin)
	}

	driverOut, err := driver.RunEpisode(ctx, EpisodeRequest{
		Task:                       task,
		Rep:                        rep,
		SandboxDir:                 sandboxDir,
		PrivateTmpDir:              privateTmpDir,
		BenchRoot:                  cfg.BenchRoot,
		Provider:                   providerName,
		Model:                      cfg.Model,
		MaxSteps:                   maxSteps,
		Timeout:                    effectiveEpisodeTimeout(cfg, driver.Name()),
		AllowUncontained:           allowUncontained,
		StrictToolDecoding:         strictToolDecoding,
		ForwardProviderCredentials: cfg.ForwardProviderCredentials,
		Effort:                     cfg.Effort,
		EffortCeiling:              cfg.EffortCeiling,
		Seed:                       epSeed,
		Temperature:                cfg.Temperature,
		TopP:                       cfg.TopP,
		NumCtx:                     cfg.NumCtx,
		NumPredict:                 cfg.NumPredict,
		Think:                      cfg.Think,
		BaseURL:                    cfg.BaseURL,
		CoreToolsOnly:              cfg.CoreToolsOnly,
		Notes:                      cfg.Notes,
		Flags:                      reg,
		ReplayDir:                  cfg.ReplayDir,
		ProviderOverride:           cfg.ProviderOverride,
		SubAgentOverride:           cfg.SubAgentOverride,
		ResolvedLocal:              resolvedLocal,
		DevMapEnabled:              devmapCfg.Mode == DevMapModeOn,
		DevMapBin:                  devmapCfg.BinPath,
		ExtraDenyPaths:             devmapDeny,
		TaskRouterLiteModel:        cfg.TaskRouterLiteModel,
		TaskRouterHeavyModel:       cfg.TaskRouterHeavyModel,
		Gate:                       gate,
	})
	if n := killStragglers(epRoot); n > 0 {
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] stopped %d process(es) %s left running after %s\n", n, driver.Name(), task.Meta.Name)
	}
	if err != nil {
		return EpisodePayload{}, nil, err
	}
	if createdBaselineGit {
		// Remove the harness-created baseline .git directory before hidden-test
		// grading so mh.bench verify does not list .git internals as agent additions.
		_ = os.RemoveAll(filepath.Join(sandboxDir, ".git"))
	}

	verifyCtx, verifyCancel := context.WithTimeout(ctx, time.Duration(task.Meta.Timeout+30)*time.Second)
	defer verifyCancel()

	var (
		verifyRes VerifyResult
		verifyErr error
	)
	if cfg.ManifestPath != "" && len(task.Meta.RegressionCommands) > 0 {
		verifyRes, verifyErr = VerifyManifestSandbox(verifyCtx, cfg.BenchRoot, cfg.ManifestPath, task.Meta.Name, sandboxDir, allowUncontained)
	} else if len(task.Meta.VerifyCommand) > 0 {
		verifyRes, verifyErr = VerifyTaskCommand(verifyCtx, task, sandboxDir)
	} else {
		verifyTasksDir := cfg.TasksDir
		if task.Dir != "" {
			verifyTasksDir = filepath.Dir(task.Dir)
		}
		verifyRes, verifyErr = VerifySandbox(verifyCtx, cfg.BenchRoot, verifyTasksDir, task.Meta.Name, sandboxDir, allowUncontained)
	}

	passed := false
	var verifyOutput string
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
	if providerName == local.Name && !driverOut.CostUSDMissing {
		driverOut.CostUSD = 0 // a price an agent quotes for a local model is not one
	}

	row := EpisodeRow{
		Task:                     task.Meta.Name,
		Rep:                      rep,
		Harness:                  driver.Name(),
		Seed:                     epSeed,
		Passed:                   passed,
		Finished:                 driverOut.Finished,
		ExitCode:                 driverOut.ExitCode,
		StopReason:               driverOut.StopReason,
		Steps:                    driverOut.Steps,
		StepsMissing:             driverOut.StepsMissing,
		ToolCalls:                driverOut.ToolCalls,
		ToolCallsMissing:         driverOut.ToolCallsMissing,
		WallS:                    driverOut.WallS,
		PromptTokens:             driverOut.PromptTokens,
		PromptTokensMissing:      driverOut.PromptTokensMissing,
		OutputTokens:             driverOut.OutputTokens,
		OutputTokensMissing:      driverOut.OutputTokensMissing,
		CostUSD:                  driverOut.CostUSD,
		CostUSDMissing:           driverOut.CostUSDMissing,
		ToolErrors:               driverOut.ToolErrors,
		ToolErrorsMissing:        driverOut.ToolErrorsMissing,
		ToolCallTelemetry:        driverOut.Manvi.ToolCalls,
		ToolCallTelemetryMissing: driverOut.ToolCallTelemetryMissing,
		DevMapMode:               devmapCfg.Mode,
		DevMapInvocations:        driverOut.DevMapInvocations,
		StarvedServing:           driverOut.StarvedServing,
		Errors:                   errSamples,
		Manvi:                    driverOut.Manvi,
		ParameterParity:          driverOut.ParameterParity,
	}

	epProtocol := protocol
	if driverOut.ParameterParity != nil {
		epProtocol = cloneMap(protocol)
		epProtocol["parameter_parity"] = driverOut.ParameterParity
	}

	return EpisodePayload{
		Model:        modelName,
		Config:       configMeta,
		Task:         task.Meta.Name,
		Row:          row,
		Protocol:     epProtocol,
		Run:          runMeta,
		VerifyOutput: verifyOutput,
		VerifyRecord: verifyRecord,
		Manvi:        driverOut.Manvi,
		DevMap: &DevMapMetadata{
			Mode:        devmapCfg.Mode,
			SHA256:      devmapCfg.SHA256,
			Indexed:     devmapIndexed,
			Invocations: driverOut.DevMapInvocations,
		},
	}, driverOut.Transcript, nil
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

// errUncontainedHarnessRefused is returned when a run names an external
// harness that applies no OS containment of its own and the run has not
// opted out of containment.
var errUncontainedHarnessRefused = errors.New("manvibench refuses to run an uncontained harness")

// errNetworkCloneRefused is returned when a task would clone repo.url and
// the run did not pass --allow-network-clone.
var errNetworkCloneRefused = errors.New("manvibench refuses to clone a task repository")

// refuseUncontainedHarnesses fails closed when any available harness other
// than the in-process Manvi agent (which runs inside the containment the
// self-probe checked) neither manages its own sandbox nor runs under an
// explicit containment opt-out.
func refuseUncontainedHarnesses(active []resolvedDriver, allowUncontained bool) error {
	if allowUncontained {
		return nil
	}
	for _, d := range active {
		if d.name == "manvi" || d.driver.ManagesOwnSandbox() {
			continue
		}
		return fmt.Errorf("%w: harness %q applies no OS containment and would run with this user's full file access; pass --allow-uncontained-peers to run it anyway (--allow-uncontained / %s=1 also turns off manvi's own containment)",
			errUncontainedHarnessRefused, d.name, uncontainedEnvKey)
	}
	return nil
}

// refuseUnapprovedTaskSources fails closed on manifest tasks the run has not
// opted into: cloning repo.url is network egress (--allow-network-clone), and
// a task's own verify_command runs with no OS containment
// (--allow-uncontained) unless it is routed through the contained mh.bench
// manifest verifier (manifestPath != "" with regression_commands).
func refuseUnapprovedTaskSources(tasks []Task, manifestPath string, allowNetworkClone, allowUncontained bool) error {
	for _, t := range tasks {
		if t.IsRepoTask() && !allowNetworkClone {
			return fmt.Errorf("%w: task %q clones %s; pass --allow-network-clone to fetch it",
				errNetworkCloneRefused, t.Meta.Name, strings.TrimSpace(t.Meta.Repo.URL))
		}
		containedByManifestVerifier := manifestPath != "" && len(t.Meta.RegressionCommands) > 0
		if len(t.Meta.VerifyCommand) > 0 && !containedByManifestVerifier && !allowUncontained {
			return fmt.Errorf("%w: task %q grades with its own verify_command, which runs with no OS containment; pass --allow-uncontained / %s=1 to run it",
				errUncontainedHarnessRefused, t.Meta.Name, uncontainedEnvKey)
		}
	}
	return nil
}

// stampHarnessVersion returns the protocol block an external harness's
// episodes record: the shared block plus the harness name and the version its
// probe reported. The in-process agent's block is returned unchanged, so
// single-harness cells keep their existing protocol.
// manviCLIHarness is the first-party CLI harness, the only one
// --forward-provider-credentials applies to.
const manviCLIHarness = "manvi-cli"

// stampCredentialForwarding records on the manvi-cli arm whether
// --forward-provider-credentials was on and the names (never the values) of
// the variables forwarded. Every other arm keeps the shared block's
// provider_credentials_forwarded=false and forwarded_env_names=null.
func stampCredentialForwarding(protocol map[string]any, rd resolvedDriver, on bool, names []string) map[string]any {
	if !on || rd.name != manviCLIHarness {
		return protocol
	}
	out := cloneMap(protocol)
	out["provider_credentials_forwarded"] = true
	out["forwarded_env_names"] = slices.Clone(names)
	return out
}

// settingsRequest is the run-level part of an EpisodeRequest: the settings
// that decide which variables manvi-cli is given, without a task or sandbox.
func settingsRequest(cfg RunnerConfig, providerName string, resolvedLocal resolvedLocalEndpoint) EpisodeRequest {
	return EpisodeRequest{
		Provider:             providerName,
		Model:                cfg.Model,
		Effort:               cfg.Effort,
		EffortCeiling:        cfg.EffortCeiling,
		Seed:                 cfg.Seed,
		Temperature:          cfg.Temperature,
		TopP:                 cfg.TopP,
		NumCtx:               cfg.NumCtx,
		NumPredict:           cfg.NumPredict,
		Think:                cfg.Think,
		BaseURL:              cfg.BaseURL,
		CoreToolsOnly:        cfg.CoreToolsOnly,
		ResolvedLocal:        resolvedLocal,
		TaskRouterLiteModel:  cfg.TaskRouterLiteModel,
		TaskRouterHeavyModel: cfg.TaskRouterHeavyModel,
	}
}

func stampHarnessVersion(protocol map[string]any, rd resolvedDriver) map[string]any {
	// Constrained tool decoding is applied by the in-process local adapter
	// alone; an external harness in the same cell (manvi-cli, aider, pi,
	// claude, codex) never receives it, so its arm is stamped unconstrained.
	strictOnExternal := rd.name != "manvi" && protocol["strict_tool_decoding"] == true
	if rd.probe.Version == "" && !strictOnExternal {
		return protocol
	}
	out := cloneMap(protocol)
	if rd.probe.Version != "" {
		out["harness"] = rd.name
		out["harness_version"] = rd.probe.Version
	}
	if strictOnExternal {
		out["strict_tool_decoding"] = false
	}
	return out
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

func buildBenchSystemPrompt(task Task, sandboxDir string, devmapEnabled bool) string {
	var b strings.Builder
	b.WriteString("You are Manvi, an autonomous software engineering agent.\n")
	b.WriteString("Solve the coding task inside the workspace directory using the provided tools.\n")
	b.WriteString("Do not modify protected test files. Run the provided tests to verify your fix before finishing.\n")
	if devmapEnabled {
		b.WriteString("DevMap has indexed this workspace (.devmap/) and generated workspace guides.\n")
	}
	fmt.Fprintf(&b, "Workspace: %s\n", sandboxDir)
	if len(task.Meta.Protect) > 0 {
		fmt.Fprintf(&b, "Protected files (do not modify): %s\n", strings.Join(task.Meta.Protect, ", "))
	}
	return b.String()
}

// episodeGate carries a run's end-of-turn verification settings to each
// episode: whether the sensor is armed, the dcverify binary (only with
// --dcverify-gate) and the bounce ceiling.
type episodeGate struct {
	active      bool
	dcverifyBin string
	maxBounces  int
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

// effectiveEpisodeTimeout returns the wall-clock timeout for a single episode,
// honoring --peer-timeout for external peer harnesses when set.
func effectiveEpisodeTimeout(cfg RunnerConfig, driverName string) time.Duration {
	if driverName != "manvi" && cfg.PeerTimeout > 0 {
		return cfg.PeerTimeout
	}
	return cfg.Timeout
}

func resolveGitHeadSHA(ctx context.Context, dir string) string {
	if strings.TrimSpace(dir) == "" {
		dir = "."
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd, err := benchGit(ctx, dir, childenv.Git(), "rev-parse", "--short=12", "HEAD")
	if err != nil {
		return ""
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(out)))
}

// modelServerAnswers reports an error when nothing accepts a connection at baseURL.
// It does not send a request, which a server busy with another one would delay.
func modelServerAnswers(ctx context.Context, baseURL string) error {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return fmt.Errorf("the model server's address: %w", err)
	}
	if u.Host == "" {
		return nil // no server was configured
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443"}[u.Scheme]
		if port == "" {
			port = "80"
		}
	}
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
	if err != nil {
		return fmt.Errorf("the model server is gone: %w", err)
	}
	return conn.Close()
}

// initSandboxGitRepo creates a clean baseline git repository in sandboxDir so
// devcouncil.NewPathVerifier's CaptureBaseline and scopedDiff can attribute
// the episode's exact edits. .git is listed in bench/mh/bench.py TRANSIENT_DIRS
// so hidden-test grading ignores it.
func initSandboxGitRepo(ctx context.Context, sandboxDir string) error {
	run := func(args ...string) error {
		cmd, err := benchGit(ctx, sandboxDir, childenv.Git(
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=manvibench",
			"GIT_AUTHOR_EMAIL=manvibench@local",
			"GIT_COMMITTER_NAME=manvibench",
			"GIT_COMMITTER_EMAIL=manvibench@local",
		), gitHardened(args)...)
		if err != nil {
			return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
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
// appliedStrictToolDecoding is the strict_tool_decoding stamp: whether the
// local adapter will constrain tool calls for this cell, not whether it was
// asked to. --strict-tool-decoding and MANVI_EXP_LOCAL_CONSTRAINED_TOOLS only
// opt in; the adapter attaches a grammar on llama.cpp alone and sends every
// other runtime's requests unconstrained, so a cell stamped from the opt-in
// would claim a treatment it never received and refuse to pool with the
// identical baseline it really is. A refused opt-in is reported in notes.
func appliedStrictToolDecoding(cfg RunnerConfig, providerName string, rt local.Runtime) bool {
	if providerName != local.Name {
		return false
	}
	requested := cfg.StrictToolDecoding || local.ConstrainedToolsEnabled()
	if !requested {
		return false
	}
	if local.ConstrainedToolsApplyOn(rt) {
		return true
	}
	if cfg.Notes != nil {
		runtimeLabel := string(rt)
		if runtimeLabel == "" {
			runtimeLabel = "unidentified"
		}
		_, _ = fmt.Fprintf(cfg.Notes, "[manvibench] constrained tool decoding was requested but the local adapter does not apply it on runtime %q; stamping strict_tool_decoding=false\n", runtimeLabel)
	}
	return false
}

func refuseUnappliedProtocolFlags(cfg RunnerConfig, providerName string) error {
	if (strings.TrimSpace(cfg.TaskRouterLiteModel) != "" || strings.TrimSpace(cfg.TaskRouterHeavyModel) != "") && !taskRouterActive() {
		return errors.New("--task-router-lite-model and --task-router-heavy-model apply only to a build with -tags research_task_router run with MANVI_EXP_TASK_ROUTER=1; this run would not place any sub-agent on them")
	}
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
		if cfg.StrictToolDecoding {
			unapplied = append(unapplied, "--strict-tool-decoding")
		}
		if strings.TrimSpace(cfg.LocalServerVersion) != "" {
			unapplied = append(unapplied, "--local-server-version")
		}
		if cfg.AllowUnversionedServer {
			unapplied = append(unapplied, "--allow-unversioned-server")
		}
		if strings.TrimSpace(cfg.EnvNode) != "" {
			unapplied = append(unapplied, "--env-node")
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
