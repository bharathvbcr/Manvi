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
)

func main() {
	if err := runCLI(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "manvibench: %v\n", err)
		os.Exit(1)
	}
}

func runCLI(args []string) error {
	fs := flag.NewFlagSet("manvibench", flag.ContinueOnError)
	var (
		benchRoot        string
		tasksDir         string
		resultsDir       string
		workDir          string
		provider         string
		replayDir        string
		model            string
		configName       string
		tag              string
		tasksCSV         string
		repeat           int
		repOffset        int
		maxSteps         int
		timeout          time.Duration
		effort           string
		effortCeiling    string
		seedVal          int
		tempVal          float64
		topPVal          float64
		numCtx           int
		numPredict       int
		think            bool
		baseURL          string
		coreToolsOnly    bool
		devmapMode       string
		devmapBin        string
		harnessPosture   string
		datasetPath      string
		splitPath        string
		datasetFormat    string
		containerRuntime string
		hostToolsDir     string
		seedBase         int
		force            bool
		shareGPU         bool
		allowUncontained bool
		cpuProfile       string
		memProfile       string
	)
	fs.StringVar(&benchRoot, "bench-root", defaultBenchRoot(), "Path to the bench/ directory")
	fs.StringVar(&tasksDir, "tasks-dir", "", "Path to bench/tasks/ (default: <bench-root>/tasks)")
	fs.StringVar(&resultsDir, "results-dir", "", "Path to bench/results/ (default: <bench-root>/results)")
	fs.StringVar(&workDir, "work-dir", "", "Working directory for episode sandboxes")
	fs.StringVar(&provider, "provider", "", "LLM provider adapter (anthropic, gemini, xai, local, labs, bedrock, replay)")
	fs.StringVar(&replayDir, "replay-dir", "", "Directory of per-task replay JSON fixtures (implies --provider replay)")
	fs.StringVar(&model, "model", "", "Model ID to evaluate")
	fs.StringVar(&configName, "config", "manvi", "Benchmark cell config name")
	fs.StringVar(&tag, "tag", "", "Benchmark cell tag (default: UTC timestamp)")
	fs.StringVar(&tasksCSV, "tasks", "", "Comma-separated subset of task names (default: all 19 tasks or all dataset instances)")
	fs.IntVar(&repeat, "repeat", 1, "Number of repeats per task")
	fs.IntVar(&repOffset, "rep-offset", 0, "Starting repeat index")
	fs.IntVar(&maxSteps, "max-steps", 0, "Maximum agent steps per episode (0 uses harness default)")
	fs.DurationVar(&timeout, "timeout", 10*time.Minute, "Wall-clock timeout per episode")
	fs.StringVar(&effort, "effort", "", "Initial reasoning effort tier")
	fs.StringVar(&effortCeiling, "effort-ceiling", "", "Maximum reasoning effort escalation ceiling")
	fs.IntVar(&seedVal, "seed", 0, "Base RNG seed, repeat r uses seed + r (--provider local only)")
	fs.Float64Var(&tempVal, "temperature", 0, "Sampling temperature (--provider local only)")
	fs.Float64Var(&topPVal, "top-p", 0, "Nucleus sampling top_p (--provider local only)")
	fs.IntVar(&numCtx, "num-ctx", 0, "Context window size in tokens, 0 uses the server default (--provider local only)")
	fs.IntVar(&numPredict, "num-predict", 0, "Maximum output tokens per turn, 0 uses the server default (--provider local only)")
	fs.BoolVar(&think, "think", false, "Declare the local server supports reasoning (--provider local only)")
	fs.StringVar(&baseURL, "base-url", "", "Override the provider API base URL (local, xai and gemini only)")
	fs.BoolVar(&coreToolsOnly, "core-tools-only", false, "Restrict offered tools to the core subset")
	fs.StringVar(&devmapMode, "devmap", "off", "Enable DevMap code-graph index (on|off)")
	fs.StringVar(&devmapBin, "devmap-bin", "", "Path to devmap binary (default: MANVI_MAP_BINARY or PATH)")
	fs.StringVar(&harnessPosture, "harness-posture", "dev", "Harness policy posture (strict|dev|yolo)")
	fs.StringVar(&datasetPath, "dataset", "", "Path to SWE-bench-Multilingual or Multi-SWE-bench JSONL manifest")
	fs.StringVar(&splitPath, "split", "", "Optional path to split file listing dataset instance IDs")
	fs.StringVar(&datasetFormat, "dataset-format", "auto", "Dataset schema format (auto|swebench-multilingual|multi-swe-bench)")
	fs.StringVar(&containerRuntime, "container-runtime", "auto", "Container runtime for dataset episodes (auto|docker|podman)")
	fs.StringVar(&hostToolsDir, "host-tools-dir", "", "Optional host benchmark tooling directory mounted read-only into agent containers")
	fs.IntVar(&seedBase, "seed-base", -1, "Optional base seed for paired repeats (>= 0 enables seed stamping)")
	fs.BoolVar(&force, "force", false, "Re-run episodes even if {task}.rep{n}.json already exists")
	fs.BoolVar(&shareGPU, "share-gpu", false, "Allow one peer local model to remain resident on GPU")
	fs.BoolVar(&allowUncontained, "allow-uncontained", false, "Explicitly opt out of OS containment (unsafe)")
	fs.StringVar(&cpuProfile, "cpuprofile", "", "Write Go CPU profile to this file")
	fs.StringVar(&memProfile, "memprofile", "", "Write Go heap memory profile to this file")

	if err := fs.Parse(args); err != nil {
		return err
	}

	devmapEnabled, err := parseOnOffFlag("devmap", devmapMode)
	if err != nil {
		return err
	}
	var seedBasePtr *int
	if seedBase >= 0 {
		v := seedBase
		seedBasePtr = &v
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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	res, err := Run(ctx, RunnerConfig{
		BenchRoot:        benchRoot,
		TasksDir:         tasksDir,
		ResultsDir:       resultsDir,
		WorkDir:          workDir,
		Provider:         provider,
		ReplayDir:        replayDir,
		Model:            model,
		ConfigName:       configName,
		Tag:              tag,
		Tasks:            taskNames,
		Repeat:           repeat,
		RepOffset:        repOffset,
		MaxSteps:         maxSteps,
		Timeout:          timeout,
		Effort:           effort,
		EffortCeiling:    effortCeiling,
		Seed:             seedPtr,
		Temperature:      tempPtr,
		TopP:             topPPtr,
		NumCtx:           numCtx,
		NumPredict:       numPredict,
		Think:            think,
		BaseURL:          baseURL,
		CoreToolsOnly:    coreToolsOnly,
		DevMap:           devmapEnabled,
		DevMapBin:        devmapBin,
		HarnessPosture:   harnessPosture,
		DatasetPath:      datasetPath,
		SplitPath:        splitPath,
		DatasetFormat:    datasetFormat,
		ContainerRuntime: containerRuntime,
		HostToolsDir:     hostToolsDir,
		SeedBase:         seedBasePtr,
		Force:            force,
		ShareGPU:         shareGPU,
		AllowUncontained: allowUncontained,
		Out:              os.Stdout,
		Notes:            os.Stderr,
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
	return nil
}

func parseOnOffFlag(name, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "on", "true", "1":
		return true, nil
	case "off", "false", "0", "":
		return false, nil
	default:
		return false, fmt.Errorf("--%s must be on or off, got %q", name, raw)
	}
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
