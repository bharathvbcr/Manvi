// Command manvibench drives Manvi's production Go agent.Loop in-process
// against the 19 hidden-test coding tasks in bench/tasks/, enforcing OS
// containment, delegating hidden-test verification to `python3 -m mh.bench verify`,
// recording white-box Go telemetry, and writing bench/compare.py-compatible
// episode and summary.json files.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func main() {
	sandbox.RegisterLandlockLauncher()
	if err := runCLI(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "manvibench: %v\n", err)
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	if len(args) > 0 && args[0] == "resolve-peer" {
		return runResolvePeerCLI(args[1:], os.Stdout)
	}
	if len(args) > 0 && args[0] == sandbox.InternalSandboxExecSubcommand {
		return sandbox.RunLandlockExec(args[1:])
	}
	fs := flag.NewFlagSet("manvibench", flag.ContinueOnError)
	var (
		benchRoot                  string
		tasksDir                   string
		manifestPath               string
		tier                       string
		resultsDir                 string
		workDir                    string
		provider                   string
		replayDir                  string
		model                      string
		localRuntime               string
		configName                 string
		tag                        string
		tasksCSV                   string
		harnessesCSV               string
		referenceHarness           string
		manviCLI                   bool
		scheduleMode               string
		scheduleSeed               int64
		repeat                     int
		repOffset                  int
		maxSteps                   int
		timeout                    time.Duration
		peerTimeout                time.Duration
		effort                     string
		effortCeiling              string
		seedVal                    int
		tempVal                    float64
		topPVal                    float64
		numCtx                     int
		numPredict                 int
		think                      bool
		strictToolDecoding         bool
		baseURL                    string
		coreToolsOnly              bool
		force                      bool
		shareGPU                   bool
		allowUncontained           bool
		allowUncontainedPeers      bool
		transcripts                bool
		skipPreflight              bool
		requireNumCtx              bool
		pilotTasks                 int
		pilotMinPassRate           float64
		pilotMaxCapShare           float64
		pilotAbort                 bool
		allowRemoteBase            bool
		localServerVersion         string
		allowUnversionedServer     bool
		envNode                    string
		forwardProviderCredentials bool
		allowClone                 bool
		devmapMode                 string
		devmapBin                  string
		devmapSHA256               string
		taskRouterLiteModel        string
		taskRouterHeavyModel       string
		endOfTurnCheck             bool
		dcverifyGate               bool
		dcverifyBin                string
		postTurnMaxBounces         int
		publishDir                 string
		publishRunID               string
		publishTitle               string
		cpuProfile                 string
		memProfile                 string
	)
	fs.StringVar(&benchRoot, "bench-root", defaultBenchRoot(), "Path to the bench/ directory")
	fs.StringVar(&tasksDir, "tasks-dir", "", "Path to bench/tasks/ (default: <bench-root>/tasks)")
	fs.StringVar(&manifestPath, "manifest", "", "Path to a pinned public-repo or tiered local task manifest JSON")
	fs.StringVar(&tier, "tier", "", "Optional tier filter when loading a tiered --manifest (e.g. local-calibration or public-fixed)")
	fs.StringVar(&resultsDir, "results-dir", "", "Path to bench/results/ (default: <bench-root>/results)")
	fs.StringVar(&workDir, "work-dir", "", "Working directory for episode sandboxes")
	fs.StringVar(&provider, "provider", "", "LLM provider adapter (anthropic, gemini, xai, local, labs, bedrock, replay)")
	fs.StringVar(&replayDir, "replay-dir", "", "Directory of per-task replay JSON fixtures (implies --provider replay)")
	fs.StringVar(&model, "model", "", "Model ID to evaluate")
	fs.StringVar(&localRuntime, "runtime", "auto", "Local server runtime (auto, ollama, vllm, lm-studio)")
	fs.StringVar(&configName, "config", "manvi", "Benchmark cell config name")
	fs.StringVar(&tag, "tag", "", "Benchmark cell tag (default: UTC timestamp)")
	fs.StringVar(&tasksCSV, "tasks", "", "Comma-separated subset of task names (default: all 19 tasks)")
	fs.StringVar(&harnessesCSV, "harnesses", "manvi", "Comma-separated harness drivers to run (manvi,manvi-cli,claude,codex,opencode,aider,pi,openhands,swe-agent)")
	fs.StringVar(&referenceHarness, "reference-harness", "", "Reference harness for head-to-head paired deltas (default: manvi, then manvi-cli, then first active harness)")
	fs.BoolVar(&manviCLI, "manvi-cli", false, "Include or run Manvi in CLI subprocess mode (manvi-cli)")
	fs.StringVar(&scheduleMode, "schedule", "rotate", "Interleaved round ordering: rotate or shuffle")
	fs.Int64Var(&scheduleSeed, "schedule-seed", 0, "Deterministic seed for --schedule=shuffle")
	fs.IntVar(&repeat, "repeat", 1, "Number of repeats per task")
	fs.IntVar(&repOffset, "rep-offset", 0, "Starting repeat index")
	fs.IntVar(&maxSteps, "max-steps", 0, "Maximum agent steps per episode (0 uses harness default)")
	fs.DurationVar(&timeout, "timeout", 10*time.Minute, "Wall-clock timeout per episode")
	fs.DurationVar(&peerTimeout, "peer-timeout", 0, "Optional wall-clock timeout override for external peer harness episodes (0 uses --timeout)")
	fs.StringVar(&effort, "effort", "", "Initial reasoning effort tier")
	fs.StringVar(&effortCeiling, "effort-ceiling", "", "Maximum reasoning effort escalation ceiling")
	fs.IntVar(&seedVal, "seed", 0, "Base RNG seed, repeat r uses seed + r (--provider local only)")
	fs.Float64Var(&tempVal, "temperature", 0, "Sampling temperature (--provider local only)")
	fs.Float64Var(&topPVal, "top-p", 0, "Nucleus sampling top_p (--provider local only)")
	fs.IntVar(&numCtx, "num-ctx", 0, "Context window size in tokens, 0 uses the server default (--provider local only)")
	fs.IntVar(&numPredict, "num-predict", 0, "Maximum output tokens per turn, 0 uses the server default (--provider local only)")
	fs.BoolVar(&think, "think", false, "Declare the local server supports reasoning (--provider local only)")
	fs.BoolVar(&strictToolDecoding, "strict-tool-decoding", false, "Enable constrained local tool decoding and stamp strict_tool_decoding=true (--provider local only)")
	fs.StringVar(&baseURL, "base-url", "", "Override the provider API base URL (local, xai and gemini only; e.g. http://127.0.0.1:8000/v1)")
	fs.BoolVar(&coreToolsOnly, "core-tools-only", false, "Restrict offered tools to the core subset")
	fs.BoolVar(&force, "force", false, "Re-run episodes even if {task}.rep{n}.json already exists")
	fs.BoolVar(&shareGPU, "share-gpu", false, "Allow one peer local model to remain resident on GPU")
	fs.BoolVar(&allowUncontained, "allow-uncontained", false, "Explicitly opt out of OS containment (unsafe)")
	fs.BoolVar(&allowUncontainedPeers, "allow-uncontained-peers", false, "Run harnesses that have no sandbox of their own with this user's file access; manvi stays contained (unsafe outside a disposable host)")
	fs.BoolVar(&allowClone, "allow-network-clone", false, "Allow --manifest repo tasks to clone repo.url over the network (each checkout is verified against repo.commit)")
	fs.BoolVar(&allowRemoteBase, "allow-remote-base-url", false, "Allow --provider local to target a server that is not on loopback (residency checks then describe that host, not this one)")
	fs.StringVar(&localServerVersion, "local-server-version", "", "Operator-supplied local server version when the runtime exposes no HTTP version endpoint (--provider local only)")
	fs.BoolVar(&allowUnversionedServer, "allow-unversioned-server", false, "Explicitly opt out of local server version attestation; stamps local_server_version=\"unversioned\" (--provider local only)")
	fs.StringVar(&envNode, "env-node", "", "Operator-supplied serving node or runner-class label to stamp into env_node while preserving os.Hostname() in env_client_node (--provider local only)")
	fs.BoolVar(&forwardProviderCredentials, "forward-provider-credentials", false, "Give the first-party manvi-cli harness the selected provider's API key and the run's MANVI_* settings (default off; aider and pi never receive them)")
	fs.BoolVar(&transcripts, "transcripts", true, "Write each episode's scrubbed raw NDJSON transcript (0600) under <cell>/transcripts/ (default true)")
	fs.BoolVar(&skipPreflight, "skip-preflight", false, "Skip pre-sweep confound preflight checks (not recommended for published sweeps)")
	fs.BoolVar(&requireNumCtx, "require-num-ctx", false, "Require explicit --num-ctx declaration during preflight on local runs")
	fs.IntVar(&pilotTasks, "pilot-tasks", 0, "Run a pilot calibration subset of N tasks before the full sweep (0 disables pilot mode)")
	fs.Float64Var(&pilotMinPassRate, "pilot-min-pass-rate", 0.15, "Minimum aggregate pass rate (0.0-1.0) required in pilot calibration mode")
	fs.Float64Var(&pilotMaxCapShare, "pilot-max-cap-share", 0.25, "Maximum max_steps cap-hit share (0.0-1.0) allowed in pilot calibration mode")
	fs.BoolVar(&pilotAbort, "pilot-abort", true, "Abort sweep when pilot calibration fails (false logs a warning and continues)")
	fs.StringVar(&devmapMode, "devmap-mode", DevMapModeOff, "DevMap lift evaluation arm mode (off or on)")
	fs.StringVar(&devmapBin, "devmap-bin", "", "Path to pinned devmap binary (used when --devmap-mode=on)")
	fs.StringVar(&devmapSHA256, "devmap-sha256", "", "Expected hex SHA-256 checksum of the devmap binary")
	fs.StringVar(&taskRouterLiteModel, "task-router-lite-model", "", "Model ID for Study 003 task-router TierLite sub-agents (enables distinct lite/heavy tier switching on non-Anthropic providers)")
	fs.StringVar(&taskRouterHeavyModel, "task-router-heavy-model", "", "Model ID for Study 003 task-router TierHeavy sub-agents (defaults to --model when --task-router-lite-model is set)")
	fs.BoolVar(&endOfTurnCheck, "end-of-turn-check", false, "Enable end-of-turn verification sensor on each episode turn")
	fs.BoolVar(&dcverifyGate, "dcverify-gate", false, "Enable dcverify rigor gates on end-of-turn verification (fails closed if binary is unhealthy)")
	fs.StringVar(&dcverifyBin, "dcverify-bin", "", "Path to dcverify binary (falls back to MANVI_VERIFY_BINARY)")
	fs.IntVar(&postTurnMaxBounces, "post-turn-max-bounces", 0, "Maximum post-turn verification bounces per turn (0 uses harness default when gate is enabled)")
	fs.StringVar(&publishDir, "publish-dir", "", "Export a v1 published manifest (bench/summary.schema.json) under <dir>/<run_id>/ (refuses replay/synthetic providers)")
	fs.StringVar(&publishRunID, "publish-run-id", "", "Override run_id for --publish-dir export (default: <YYYYMMDD>-<tag>)")
	fs.StringVar(&publishTitle, "publish-title", "", "Override manifest title for --publish-dir export")
	fs.StringVar(&cpuProfile, "cpuprofile", "", "Write Go CPU profile to this file")
	fs.StringVar(&memProfile, "memprofile", "", "Write Go heap memory profile to this file")

	if err := fs.Parse(args); err != nil {
		return err
	}

	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	var seedPtr *int
	if visited["seed"] {
		v := seedVal
		seedPtr = &v
	}
	var tempPtr *float64
	if visited["temperature"] {
		v := tempVal
		tempPtr = &v
	}
	var topPPtr *float64
	if visited["top-p"] {
		v := topPVal
		topPPtr = &v
	}

	if cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			return fmt.Errorf("create cpuprofile %q: %w", cpuProfile, err)
		}
		if err := pprof.StartCPUProfile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("start cpuprofile: %w", err)
		}
		defer func() {
			pprof.StopCPUProfile()
			_ = f.Close()
		}()
	}

	var taskNames []string
	if strings.TrimSpace(tasksCSV) != "" {
		for _, part := range strings.Split(tasksCSV, ",") {
			if t := strings.TrimSpace(part); t != "" {
				taskNames = append(taskNames, t)
			}
		}
	}

	var harnessNames []string
	if strings.TrimSpace(harnessesCSV) != "" {
		for _, part := range strings.Split(harnessesCSV, ",") {
			if h := strings.TrimSpace(part); h != "" {
				harnessNames = append(harnessNames, h)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := Run(ctx, RunnerConfig{
		BenchRoot:                  benchRoot,
		TasksDir:                   tasksDir,
		ManifestPath:               manifestPath,
		Tier:                       tier,
		ResultsDir:                 resultsDir,
		WorkDir:                    workDir,
		Provider:                   provider,
		ReplayDir:                  replayDir,
		Model:                      model,
		Runtime:                    localRuntime,
		ConfigName:                 configName,
		Tag:                        tag,
		Tasks:                      taskNames,
		Harnesses:                  harnessNames,
		ReferenceHarness:           referenceHarness,
		ManviCLI:                   manviCLI,
		ScheduleMode:               scheduleMode,
		ScheduleSeed:               scheduleSeed,
		Repeat:                     repeat,
		RepOffset:                  repOffset,
		MaxSteps:                   maxSteps,
		Timeout:                    timeout,
		PeerTimeout:                peerTimeout,
		Effort:                     effort,
		EffortCeiling:              effortCeiling,
		Seed:                       seedPtr,
		Temperature:                tempPtr,
		TopP:                       topPPtr,
		NumCtx:                     numCtx,
		NumPredict:                 numPredict,
		Think:                      think,
		StrictToolDecoding:         strictToolDecoding,
		BaseURL:                    baseURL,
		CoreToolsOnly:              coreToolsOnly,
		Force:                      force,
		ShareGPU:                   shareGPU,
		AllowUncontained:           allowUncontained,
		AllowUncontainedPeers:      allowUncontainedPeers,
		Transcripts:                transcripts,
		DisableTranscripts:         !transcripts,
		SkipPreflight:              skipPreflight,
		RequireNumCtx:              requireNumCtx,
		PilotTasks:                 pilotTasks,
		PilotMinPassRate:           pilotMinPassRate,
		PilotMaxCapShare:           pilotMaxCapShare,
		PilotAbort:                 pilotAbort,
		AllowRemoteBaseURL:         allowRemoteBase,
		LocalServerVersion:         localServerVersion,
		AllowUnversionedServer:     allowUnversionedServer,
		EnvNode:                    envNode,
		ForwardProviderCredentials: forwardProviderCredentials,
		AllowNetworkClone:          allowClone,
		DevMapMode:                 devmapMode,
		DevMapBin:                  devmapBin,
		DevMapSHA256:               devmapSHA256,
		TaskRouterLiteModel:        taskRouterLiteModel,
		TaskRouterHeavyModel:       taskRouterHeavyModel,
		EndOfTurnCheck:             endOfTurnCheck,
		DCVerifyGate:               dcverifyGate,
		DCVerifyBin:                dcverifyBin,
		PostTurnMaxBounces:         postTurnMaxBounces,
		PublishDir:                 publishDir,
		PublishRunID:               publishRunID,
		PublishTitle:               publishTitle,
		Out:                        os.Stdout,
		Notes:                      os.Stderr,
	})
	if err != nil {
		return err
	}

	if memProfile != "" {
		f, err := os.Create(memProfile)
		if err != nil {
			return fmt.Errorf("create memprofile %q: %w", memProfile, err)
		}
		runtime.GC()
		if err := pprof.WriteHeapProfile(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("write memprofile: %w", err)
		}
		_ = f.Close()
	}

	_, _ = fmt.Fprintf(os.Stdout, "[manvibench] cell %v/%v passed (%v%%)  written=%d kept=%d  -> %s\n",
		res.Summary["passed"], res.Summary["n"], res.Summary["pass_rate"],
		res.EpisodesWritten, res.EpisodesKept, res.OutDir)
	if res.ReportPath != "" {
		_, _ = fmt.Fprintf(os.Stdout, "[manvibench] head-to-head report -> %s\n", res.ReportPath)
	}
	if res.PublishedSummaryPath != "" {
		_, _ = fmt.Fprintf(os.Stdout, "[manvibench] published v1 manifest -> %s\n", res.PublishedSummaryPath)
	}
	return nil
}

func defaultBenchRoot() string {
	cwd, err := os.Getwd()
	if err != nil {
		return "bench"
	}
	for _, cand := range []string{
		filepath.Join(cwd, "bench"),
		filepath.Join(cwd, "..", "bench"),
	} {
		if info, err := os.Stat(filepath.Join(cand, "tasks")); err == nil && info.IsDir() {
			return cand
		}
	}
	return filepath.Join(cwd, "bench")
}
