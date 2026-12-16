package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

const (
	maxDriverOutputBytes = 4 << 20 // 4 MiB cap on subprocess stdout/stderr
	driverWaitDelay      = 2 * time.Second
	// versionProbeTimeout bounds the "<binary> --version" probe each external
	// harness must answer before a sweep starts.
	versionProbeTimeout = 10 * time.Second
	maxVersionLen       = 200
)

// opencodeUnverified is why the opencode driver is never available: its
// documentation (opencode.ai/docs/cli, checked 2026-12-15) shows only
// "opencode run <prompt>" and documents neither a model flag nor --version,
// so the arguments this driver would pass cannot be confirmed.
const opencodeUnverified = "opencode CLI flags (run --model, --version) are not documented at opencode.ai/docs/cli; refusing to guess its command line"

// DriverProbe records whether a harness driver can run on the current host.
type DriverProbe struct {
	Available bool   `json:"available"`
	Binary    string `json:"binary,omitempty"`
	// Version is the first line the binary printed for its version flag; it
	// is stamped as protocol.harness_version on every episode it runs.
	Version string `json:"version,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// EpisodeRequest describes a single isolated task episode to execute.
type EpisodeRequest struct {
	Task             Task
	Rep              int
	SandboxDir       string
	PrivateTmpDir    string
	BenchRoot        string
	Model            string
	MaxSteps         int
	Timeout          time.Duration
	AllowUncontained bool
	Effort           string
	EffortCeiling    string
	Notes            io.Writer
	Flags            *flags.Registry
	ReplayDir        string
	ProviderOverride llm.Provider
	SubAgentOverride devcouncil.SubAgentRunner
	// ResolvedLocal is the local endpoint Run resolved and vetted for a
	// --provider local cell; the in-process driver serves the episode from it.
	ResolvedLocal resolvedLocalEndpoint
	// StrictToolDecoding explicitly enables constrained local tool decoding on
	// the local adapter without mutating process-wide environment variables.
	StrictToolDecoding bool
	// DevMapEnabled tells the in-process agent the sandbox carries a DevMap
	// index (--devmap-mode=on); ExtraDenyPaths are further paths its OS
	// containment denies (the control arm's host devmap binaries).
	DevMapEnabled  bool
	ExtraDenyPaths []string
	// Gate arms the in-process agent's end-of-turn verification sensor.
	Gate episodeGate
}

// DriverOutcome is the normalized result of executing one episode under any
// HarnessDriver.
type DriverOutcome struct {
	WallS        float64
	ExitCode     int
	Finished     bool
	StopReason   string
	Steps        int
	ToolCalls    int
	PromptTokens int
	OutputTokens int
	CostUSD      float64
	ToolErrors   int
	Errors       []string
	Model        string
	Manvi        ManviTelemetry
	RawOutput    string
	// Transcript is set by the in-process driver only: the episode's session
	// log, usage and credential scrubber, for --transcripts.
	Transcript *episodeTranscript
	// DevMapInvocations counts the in-process agent's DevMap tool calls.
	DevMapInvocations int
}

// HarnessDriver executes one task episode inside an isolated sandbox and
// returns normalized timing, exit status, and optional token or cost metrics.
type HarnessDriver interface {
	Name() string
	// ManagesOwnSandbox reports whether the harness CLI manages its own OS
	// sandbox (such as Claude Code or Codex CLI) and therefore must never be
	// wrapped in a nested bwrap/seatbelt sandbox.
	ManagesOwnSandbox() bool
	// Probe checks whether the harness is available on this host before a sweep
	// begins. Missing binaries return Available=false with a Reason rather than
	// aborting the benchmark.
	Probe(ctx context.Context) DriverProbe
	// RunEpisode executes one task episode inside req.SandboxDir.
	RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error)
}

// DriverFactoryConfig configures built-in harness driver resolution.
type DriverFactoryConfig struct {
	Binaries map[string]string
}

// KnownHarnesses lists all built-in harness driver names.
var KnownHarnesses = []string{
	"manvi",
	"manvi-cli",
	"claude",
	"codex",
	"opencode",
	"aider",
	"pi",
}

// ResolveDriver constructs a built-in HarnessDriver by name. A binary named in
// cfg.Binaries wins over the MANVIBENCH_<NAME>_BIN variable, which wins over
// the default name looked up on PATH. Resolving a driver never adds it to a
// run: only the names passed in --harnesses are run.
func ResolveDriver(name string, cfg DriverFactoryConfig) (HarnessDriver, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	pick := func(fromEnv, defaultBin string) string {
		if cfg.Binaries != nil {
			if b := strings.TrimSpace(cfg.Binaries[key]); b != "" {
				return b
			}
		}
		if b := strings.TrimSpace(fromEnv); b != "" {
			return b
		}
		return defaultBin
	}

	switch key {
	case "manvi":
		return &ManviInProcessDriver{}, nil
	case "manvi-cli":
		return &ManviCLIDriver{Binary: pick(os.Getenv("MANVIBENCH_MANVI_BIN"), "manvi")}, nil
	case "claude":
		bin := pick(os.Getenv("MANVIBENCH_CLAUDE_BIN"), "")
		if bin == "" {
			bin = strings.TrimSpace(os.Getenv(codingagent.ClaudeBinaryVariable))
		}
		if bin == "" {
			bin = "claude"
		}
		return &ClaudeDriver{Binary: bin}, nil
	case "codex":
		return &CodexDriver{Binary: pick(os.Getenv("MANVIBENCH_CODEX_BIN"), "codex")}, nil
	case "opencode":
		return &GenericCLIDriver{
			DriverName: "opencode",
			Binary:     pick(os.Getenv("MANVIBENCH_OPENCODE_BIN"), "opencode"),
			Unverified: opencodeUnverified,
		}, nil
	case "aider":
		// Flags checked against aider.chat/docs/config/options.html
		// (2026-12-15): --yes-always, --no-auto-commits, --model, --message,
		// --version. The prompt is joined to --message so one that begins
		// with "-" is not read as an option.
		return &GenericCLIDriver{
			DriverName: "aider",
			Binary:     pick(os.Getenv("MANVIBENCH_AIDER_BIN"), "aider"),
			BuildArgs: func(req EpisodeRequest, prompt string) []string {
				args := []string{"--yes-always", "--no-auto-commits"}
				if req.Model != "" {
					args = append(args, "--model", req.Model)
				}
				return append(args, "--message="+prompt)
			},
		}, nil
	case "pi":
		// Flags checked against pi-mono packages/coding-agent/docs/cli.md
		// (2026-12-15): -p/--print, --model, -v/--version, and "--" to stop
		// option parsing before the prompt.
		return &GenericCLIDriver{
			DriverName: "pi",
			Binary:     pick(os.Getenv("MANVIBENCH_PI_BIN"), "pi"),
			BuildArgs: func(req EpisodeRequest, prompt string) []string {
				args := []string{"--print"}
				if req.Model != "" {
					args = append(args, "--model", req.Model)
				}
				return append(args, "--", prompt)
			},
		}, nil
	default:
		return nil, fmt.Errorf("unknown harness %q (supported: %s)", name, strings.Join(KnownHarnesses, ", "))
	}
}

// ManviInProcessDriver runs Manvi's production Go agent.Loop in-process via
// internal/harnessrun with full OS containment and white-box telemetry.
type ManviInProcessDriver struct{}

func (d *ManviInProcessDriver) Name() string            { return "manvi" }
func (d *ManviInProcessDriver) ManagesOwnSandbox() bool { return false }

func (d *ManviInProcessDriver) Probe(_ context.Context) DriverProbe {
	return DriverProbe{Available: true, Binary: "in-process"}
}

func (d *ManviInProcessDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	containmentMode := devcouncil.ContainmentWorkspace
	if req.AllowUncontained {
		containmentMode = devcouncil.ContainmentOff
	}
	denyPaths := append(ProtectedRoots(req.BenchRoot, req.Task.Dir), req.ExtraDenyPaths...)

	subMeter := &SubAgentMeter{}
	subRunner := newMeteredSubAgentRunner(subMeter, req.SubAgentOverride)

	pipeline, err := harnessrun.BuildPipeline(harnessrun.PipelineConfig{
		Flags:                    req.Flags,
		Root:                     req.SandboxDir,
		ExecContainment:          containmentMode,
		ExecContainmentDenyPaths: denyPaths,
		ExecContainmentTmpDir:    req.PrivateTmpDir,
		SubAgent:                 subRunner,
	})
	if err != nil {
		return DriverOutcome{}, err
	}
	defer pipeline.Close()

	epCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	providerOverride := req.ProviderOverride
	if providerOverride == nil && strings.TrimSpace(req.ReplayDir) != "" {
		fixturePath, fErr := resolveReplayFixturePath(req.ReplayDir, req.Task.Meta.Name, req.Rep)
		if fErr != nil {
			return DriverOutcome{}, fErr
		}
		rp, lErr := replay.Load(fixturePath)
		if lErr != nil {
			return DriverOutcome{}, lErr
		}
		providerOverride = rp
	}

	env, err := harnessrun.BuildRunEnv(epCtx, req.Notes, req.Flags, pipeline.Tools, harnessrun.RunEnvHooks{
		ProviderOverride:      providerOverride,
		ModelOverride:         req.Model,
		EffortOverride:        req.Effort,
		EffortCeilingOverride: req.EffortCeiling,
		ProviderHooks: harnessrun.ProviderHooks{
			ResolveLocalEndpoint: func(_ context.Context, _ *flags.Registry, declared string, resolve func() (credentials.Secret, error), _ io.Writer, _ string) (string, func() (credentials.Secret, error)) {
				if req.ResolvedLocal.BaseURL == "" {
					return declared, resolve
				}
				if req.ResolvedLocal.Named {
					return req.ResolvedLocal.BaseURL, resolve
				}
				return req.ResolvedLocal.BaseURL, nil
			},
			LocalConstrainedTools: req.StrictToolDecoding,
		},
	})
	if err != nil {
		return DriverOutcome{}, err
	}

	log := session.NewLog()
	coreOnly := harnessrun.CoreToolsOnly(req.Flags, env.Provider.Name())
	harnessrun.ReplayToolActivations(log, pipeline.Tools)
	harnessrun.AttachToolActivationLogger(log, pipeline.Tools)
	surface := harnessrun.BuildTurnSurface(pipeline.Tools, coreOnly, harnessrun.DynamicToolsEnabled(req.Flags, env.Provider.Name()), nil)
	if surface.Dynamic {
		harnessrun.PrepareSessionTools(req.Flags, log, surface.Tools, env.Provider.Name())
	}

	busStats := &BusTelemetry{}
	sessionID := fmt.Sprintf("manvibench-%s-rep%d-%d", req.Task.Meta.Name, req.Rep, time.Now().UnixNano())
	systemPrompt := buildBenchSystemPrompt(req.Task, req.SandboxDir, req.DevMapEnabled)

	var sensor *harnessrun.Sensor
	if req.Gate.active {
		verifier, err := devcouncil.NewPathVerifier(req.SandboxDir, req.Gate.dcverifyBin, "")
		if err != nil {
			return DriverOutcome{}, fmt.Errorf("build path verifier for %s: %w", req.Task.Meta.Name, err)
		}
		var policy harnessrun.TurnStoppingPolicy
		if req.Gate.maxBounces > 0 {
			policy = harnessrun.PostTurnPolicyFromSpec(&harness.PostTurnPolicy{
				MaxBounces: req.Gate.maxBounces,
			}, req.Flags)
		}
		sensor = &harnessrun.Sensor{
			Native:  verifier,
			Log:     log,
			Flags:   req.Flags,
			Policy:  policy,
			Command: harnessrun.OperatorVerifyCommand(),
		}
	}

	if req.SubAgentOverride == nil {
		subRunner.attach(benchSubAgentConfig{
			provider:        env.Provider,
			models:          env.Models,
			model:           env.Model,
			effort:          env.Effort,
			effortCeiling:   env.EffortCeiling,
			coreToolsOnly:   coreOnly,
			assertInvariant: harnessrun.AssertInvariant(req.Flags),
			systemPrompt:    systemPrompt,
			sessionID:       sessionID,
			repoPath:        req.SandboxDir,
			native:          pipeline.Native,
			tools:           surface.Tools,
		})
	}

	loop, err := harnessrun.NewTurnLoop(harnessrun.TurnFace{
		MaxSteps:       req.MaxSteps,
		EndOfTurnCheck: req.Gate.active,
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
		AssertInvariant: harnessrun.AssertInvariant(req.Flags),
		SessionID:       sessionID,
		RepoPath:        req.SandboxDir,
		Log:             log,
		Tools:           surface.Tools,
	})
	if err != nil {
		return DriverOutcome{}, err
	}

	started := time.Now()
	outcome, loopErr := loop.Run(epCtx, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: req.Task.Instruction}},
	})
	wallS := round1(time.Since(started).Seconds())

	tel, toolErrors, errSamples := CollectTelemetry(outcome, log, busStats, subMeter)

	stopReason := string(outcome.StopReason)
	finished := loopErr == nil && !outcome.TruncatedBySteps && !outcome.FinalTruncated && !outcome.FinalEmpty
	exitCode := 0
	if loopErr != nil {
		stopReason = "loop_error"
		exitCode = 1
		errSamples = append(errSamples, env.Scrubber.Clean(loopErr.Error()))
	} else if outcome.TruncatedBySteps {
		stopReason = "max_steps"
		exitCode = 2
	} else if stopReason == "" {
		stopReason = "end_turn"
	}

	modelName := req.Model
	if modelName == "" {
		modelName = env.Model
	}

	return DriverOutcome{
		WallS:        wallS,
		ExitCode:     exitCode,
		Finished:     finished,
		StopReason:   stopReason,
		Steps:        outcome.Steps,
		ToolCalls:    outcome.ToolCalls,
		PromptTokens: outcome.Usage.InputTokens,
		OutputTokens: outcome.Usage.OutputTokens,
		ToolErrors:   toolErrors,
		Errors:       errSamples,
		Model:        modelName,
		Manvi:        tel,
		Transcript:   &episodeTranscript{log: log, usage: outcome.Usage, scrub: env.Scrubber.Clean},

		DevMapInvocations: CountDevMapInvocations(log),
	}, nil
}

// ManviCLIDriver executes the `manvi run --json` CLI binary in a subprocess for
// end-to-end startup parity against competitor CLI harnesses.
type ManviCLIDriver struct {
	Binary string
}

func (d *ManviCLIDriver) Name() string            { return "manvi-cli" }
func (d *ManviCLIDriver) ManagesOwnSandbox() bool { return true }

func (d *ManviCLIDriver) Probe(ctx context.Context) DriverProbe {
	return probeBinary(ctx, d.Binary, "manvi")
}

func (d *ManviCLIDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	bin, err := resolveBinary(d.Binary, "manvi")
	if err != nil {
		return DriverOutcome{}, err
	}
	args := []string{"run", "--json"}
	if req.MaxSteps > 0 {
		args = append(args, "--max-steps", fmt.Sprintf("%d", req.MaxSteps))
	}
	if req.Timeout > 0 {
		args = append(args, "--timeout", req.Timeout.String())
	}
	args = append(args, "-p", buildExternalPrompt(req.Task))

	res := runSubprocess(ctx, bin, args, req.SandboxDir, req.Timeout)
	out := DriverOutcome{
		WallS:      res.wallS,
		ExitCode:   res.exitCode,
		Finished:   res.exitCode == 0 && !res.timedOut,
		StopReason: res.stopReason,
		Model:      req.Model,
		RawOutput:  res.stdout,
	}
	if res.errMsg != "" {
		out.Errors = append(out.Errors, res.errMsg)
	}
	// Parse optional NDJSON metrics emitted by `manvi run --json`.
	parseManviJSONEvents(res.stdout, &out)
	return out, nil
}

func parseManviJSONEvents(ndjson string, out *DriverOutcome) {
	scanner := bufio.NewScanner(strings.NewReader(ndjson))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		evType, _ := ev["type"].(string)
		switch evType {
		case "tool.call", "tool_call":
			out.ToolCalls++
		case "tool.result", "tool_result":
			if isErr, _ := ev["is_error"].(bool); isErr {
				out.ToolErrors++
			}
		case "turn.end", "session.end", "summary":
			if s := asInt(ev["steps"]); s > 0 {
				out.Steps = s
			}
			if tc := asInt(ev["tool_calls"]); tc > 0 {
				out.ToolCalls = tc
			}
			if pt := asInt(ev["input_tokens"]); pt > 0 {
				out.PromptTokens = pt
			}
			if pt := asInt(ev["prompt_tokens"]); pt > 0 {
				out.PromptTokens = pt
			}
			if ot := asInt(ev["output_tokens"]); ot > 0 {
				out.OutputTokens = ot
			}
			if c := asFloat(ev["cost_usd"]); c > 0 {
				out.CostUSD = c
			}
			if m, _ := ev["model"].(string); m != "" {
				out.Model = m
			}
		}
	}
}

// ClaudeDriver reuses Manvi's managed codingagent.Claude adapter with
// non-interactive turn execution and process-group teardown. Claude manages its
// own sandbox, so manvibench never wraps it in a nested bwrap/seatbelt sandbox.
type ClaudeDriver struct {
	Binary string
}

func (d *ClaudeDriver) Name() string            { return "claude" }
func (d *ClaudeDriver) ManagesOwnSandbox() bool { return true }

func (d *ClaudeDriver) Probe(ctx context.Context) DriverProbe {
	return probeBinary(ctx, d.Binary, "claude")
}

func (d *ClaudeDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	bin, err := resolveBinary(d.Binary, "claude")
	if err != nil {
		return DriverOutcome{}, err
	}
	absSandbox, err := filepath.Abs(req.SandboxDir)
	if err != nil {
		return DriverOutcome{}, fmt.Errorf("resolve sandbox dir: %w", err)
	}
	epCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	maxTurns := req.MaxSteps
	if maxTurns > codingagent.MaxClaudeTurnsBound {
		maxTurns = codingagent.MaxClaudeTurnsBound
	}

	started := time.Now()
	sess, err := codingagent.StartClaude(epCtx, codingagent.Options{
		Provider: "claude",
		Program:  bin,
		Cwd:      absSandbox,
		Mode:     "preapproved",
		MaxTurns: maxTurns,
	})
	if err != nil {
		return DriverOutcome{
			WallS:      round1(time.Since(started).Seconds()),
			ExitCode:   1,
			Finished:   false,
			StopReason: "start_error",
			Errors:     []string{truncateErr(err.Error())},
		}, nil
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(epCtx); err != nil {
		exit, _ := sess.Close()
		return DriverOutcome{
			WallS:      round1(time.Since(started).Seconds()),
			ExitCode:   nonZeroExit(exit.Code),
			Finished:   false,
			StopReason: "init_error",
			Errors:     []string{truncateErr(err.Error())},
		}, nil
	}

	if err := sess.StartTurn(epCtx, buildExternalPrompt(req.Task)); err != nil {
		exit, _ := sess.Close()
		return DriverOutcome{
			WallS:      round1(time.Since(started).Seconds()),
			ExitCode:   nonZeroExit(exit.Code),
			Finished:   false,
			StopReason: "turn_start_error",
			Errors:     []string{truncateErr(err.Error())},
		}, nil
	}

	return drainManagedSession(epCtx, started, req.Model, sess.Effective, sess.Next, sess.Respond, sess.Close)
}

// CodexDriver reuses Manvi's managed codingagent.Codex adapter with
// non-interactive turn execution and process-group teardown. Codex manages its
// own workspace-write sandbox, so manvibench never nests another OS sandbox.
type CodexDriver struct {
	Binary string
}

func (d *CodexDriver) Name() string            { return "codex" }
func (d *CodexDriver) ManagesOwnSandbox() bool { return true }

func (d *CodexDriver) Probe(ctx context.Context) DriverProbe {
	return probeBinary(ctx, d.Binary, "codex")
}

func (d *CodexDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	bin, err := resolveBinary(d.Binary, "codex")
	if err != nil {
		return DriverOutcome{}, err
	}
	absSandbox, err := filepath.Abs(req.SandboxDir)
	if err != nil {
		return DriverOutcome{}, fmt.Errorf("resolve sandbox dir: %w", err)
	}
	epCtx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()

	started := time.Now()
	sess, err := codingagent.StartCodex(epCtx, codingagent.Options{
		Provider: "codex",
		Program:  bin,
		Cwd:      absSandbox,
		Mode:     "preapproved",
	})
	if err != nil {
		return DriverOutcome{
			WallS:      round1(time.Since(started).Seconds()),
			ExitCode:   1,
			Finished:   false,
			StopReason: "start_error",
			Errors:     []string{truncateErr(err.Error())},
		}, nil
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(epCtx); err != nil {
		exit, _ := sess.Close()
		return DriverOutcome{
			WallS:      round1(time.Since(started).Seconds()),
			ExitCode:   nonZeroExit(exit.Code),
			Finished:   false,
			StopReason: "init_error",
			Errors:     []string{truncateErr(err.Error())},
		}, nil
	}

	if err := sess.StartTurn(epCtx, buildExternalPrompt(req.Task)); err != nil {
		exit, _ := sess.Close()
		return DriverOutcome{
			WallS:      round1(time.Since(started).Seconds()),
			ExitCode:   nonZeroExit(exit.Code),
			Finished:   false,
			StopReason: "turn_start_error",
			Errors:     []string{truncateErr(err.Error())},
		}, nil
	}

	return drainManagedSession(epCtx, started, req.Model, sess.Effective, sess.Next, sess.Respond, sess.Close)
}

func drainManagedSession(
	ctx context.Context,
	started time.Time,
	requestedModel string,
	effectiveFn func() codingagent.Effective,
	nextFn func(context.Context) (codingagent.Event, error),
	respondFn func(context.Context, codingagent.Request, codingagent.Response) error,
	closeFn func() (codingagent.Exit, error),
) (DriverOutcome, error) {
	seenTools := map[string]codingagent.Tool{}
	var (
		textBuf          strings.Builder
		errSamples       []string
		costUSD          float64
		truncatedBySteps bool
		finalStatus      string
	)

	for {
		ev, err := nextFn(ctx)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if ctx.Err() != nil {
				finalStatus = "timeout"
			} else {
				finalStatus = "adapter_error"
				errSamples = appendErrSample(errSamples, err.Error())
			}
			break
		}
		if ev.Text != "" {
			textBuf.WriteString(ev.Text)
		}
		for _, tool := range ev.Tools {
			if tool.ID != "" {
				seenTools[tool.ID] = tool
			}
		}
		if ev.CostUSD > costUSD {
			costUSD = ev.CostUSD
		}
		if ev.TruncatedBySteps {
			truncatedBySteps = true
		}
		if ev.Request != nil {
			// Non-interactive benchmark: decline unexpected interactive approval
			// requests cleanly rather than deadlocking the episode.
			if rErr := respondFn(ctx, *ev.Request, codingagent.Response{Decision: "decline"}); rErr != nil && !errors.Is(rErr, codingagent.ErrCallbackWithdrawn) {
				errSamples = appendErrSample(errSamples, "respond: "+rErr.Error())
			}
		}
		if ev.Status != "" {
			finalStatus = ev.Status
			break
		}
	}

	exit, closeErr := closeFn()
	wallS := round1(time.Since(started).Seconds())
	if closeErr != nil {
		errSamples = appendErrSample(errSamples, "close: "+closeErr.Error())
	}

	toolErrors := 0
	for _, t := range seenTools {
		st := strings.ToLower(t.Status)
		if st == "error" || st == "failed" || st == "denied" {
			toolErrors++
		}
	}

	stopReason := finalStatus
	finished := false
	exitCode := exit.Code
	switch {
	case truncatedBySteps:
		stopReason = "max_steps"
		if exitCode == 0 {
			exitCode = 2
		}
	case finalStatus == "completed" || finalStatus == "success" || finalStatus == "end_turn":
		stopReason = "end_turn"
		finished = true
		exitCode = 0
	case finalStatus == "timeout" || ctx.Err() != nil:
		stopReason = "timeout"
		if exitCode == 0 {
			exitCode = 124
		}
	case finalStatus == "":
		if exit.Code == 0 && len(errSamples) == 0 {
			stopReason = "end_turn"
			finished = true
		} else {
			stopReason = "exit_error"
			exitCode = nonZeroExit(exitCode)
		}
	default:
		exitCode = nonZeroExit(exitCode)
	}

	model := effectiveFn().Model
	if model == "" {
		model = requestedModel
	}

	return DriverOutcome{
		WallS:      wallS,
		ExitCode:   exitCode,
		Finished:   finished,
		StopReason: stopReason,
		ToolCalls:  len(seenTools),
		CostUSD:    costUSD,
		ToolErrors: toolErrors,
		Errors:     errSamples,
		Model:      model,
		RawOutput:  textBuf.String(),
	}, nil
}

// GenericCLIDriver runs a non-interactive competitor CLI (such as aider or pi)
// via os/exec using childenv.Inherit() credential hygiene and process-group
// teardown. It applies no OS containment of its own, so Run refuses it unless
// the run opted out of containment (--allow-uncontained).
type GenericCLIDriver struct {
	DriverName string
	Binary     string
	BuildArgs  func(req EpisodeRequest, prompt string) []string
	// Unverified, when set, names why this harness's command line could not
	// be checked against its documentation; the driver is then never
	// available rather than run with guessed flags.
	Unverified string
}

func (d *GenericCLIDriver) Name() string            { return d.DriverName }
func (d *GenericCLIDriver) ManagesOwnSandbox() bool { return false }

func (d *GenericCLIDriver) Probe(ctx context.Context) DriverProbe {
	if d.Unverified != "" {
		return DriverProbe{Available: false, Binary: d.Binary, Reason: d.Unverified}
	}
	return probeBinary(ctx, d.Binary, d.DriverName)
}

func (d *GenericCLIDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	if d.Unverified != "" {
		return DriverOutcome{}, fmt.Errorf("harness %s: %s", d.DriverName, d.Unverified)
	}
	bin, err := resolveBinary(d.Binary, d.DriverName)
	if err != nil {
		return DriverOutcome{}, err
	}
	prompt := buildExternalPrompt(req.Task)
	var args []string
	if d.BuildArgs != nil {
		args = d.BuildArgs(req, prompt)
	} else {
		args = []string{prompt}
	}

	res := runSubprocess(ctx, bin, args, req.SandboxDir, req.Timeout)
	out := DriverOutcome{
		WallS:      res.wallS,
		ExitCode:   res.exitCode,
		Finished:   res.exitCode == 0 && !res.timedOut,
		StopReason: res.stopReason,
		Model:      req.Model,
		RawOutput:  res.stdout,
	}
	if res.errMsg != "" {
		out.Errors = append(out.Errors, res.errMsg)
	}
	return out, nil
}

type subprocessResult struct {
	wallS      float64
	exitCode   int
	timedOut   bool
	stopReason string
	stdout     string
	stderr     string
	errMsg     string
}

func runSubprocess(ctx context.Context, bin string, args []string, cwd string, timeout time.Duration) subprocessResult {
	epCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(epCtx, bin, args...) //nolint:gosec // driver binary and args are operator-configured benchmark targets
	cmd.Dir = cwd
	cmd.Env = childenv.Inherit()
	cmd.WaitDelay = driverWaitDelay
	proc.ConfigureGroup(cmd)

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return subprocessResult{exitCode: 1, stopReason: "pipe_error", errMsg: truncateErr(err.Error())}
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return subprocessResult{exitCode: 1, stopReason: "pipe_error", errMsg: truncateErr(err.Error())}
	}

	started := time.Now()
	if err := cmd.Start(); err != nil {
		return subprocessResult{
			wallS:      round1(time.Since(started).Seconds()),
			exitCode:   1,
			stopReason: "start_error",
			errMsg:     truncateErr(err.Error()),
		}
	}
	pid := cmd.Process.Pid

	var stdoutBuf, stderrBuf bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&stdoutBuf, io.LimitReader(stdoutPipe, maxDriverOutputBytes))
		close(outDone)
	}()
	_, _ = io.Copy(&stderrBuf, io.LimitReader(stderrPipe, maxDriverOutputBytes))
	<-outDone

	waitErr := cmd.Wait()
	// Always tear down any surviving child processes in the process group.
	proc.KillGroup(pid)

	wallS := round1(time.Since(started).Seconds())
	res := subprocessResult{
		wallS:  wallS,
		stdout: stdoutBuf.String(),
		stderr: stderrBuf.String(),
	}

	if errors.Is(epCtx.Err(), context.DeadlineExceeded) {
		res.timedOut = true
		res.exitCode = 124
		res.stopReason = "timeout"
		res.errMsg = fmt.Sprintf("episode timed out after %s", timeout)
		return res
	}
	if errors.Is(epCtx.Err(), context.Canceled) {
		res.exitCode = 130
		res.stopReason = "canceled"
		res.errMsg = "episode canceled"
		return res
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			res.exitCode = exitErr.ExitCode()
			res.stopReason = "exit_error"
		} else {
			res.exitCode = 1
			res.stopReason = "exec_error"
		}
		detail := strings.TrimSpace(res.stderr)
		if detail == "" {
			detail = waitErr.Error()
		}
		res.errMsg = truncateErr(detail)
		return res
	}

	res.exitCode = 0
	res.stopReason = "end_turn"
	return res
}

// probeBinary resolves an external harness binary to an absolute path and
// asks it for its version. A binary that is missing, resolves to a relative
// path, or does not answer "--version" with exit 0 within versionProbeTimeout
// is unavailable; the version it prints is recorded on every episode.
func probeBinary(ctx context.Context, configured, fallback string) DriverProbe {
	resolved, err := resolveBinary(configured, fallback)
	if err != nil {
		target := strings.TrimSpace(configured)
		if target == "" {
			target = fallback
		}
		return DriverProbe{Available: false, Binary: target, Reason: err.Error()}
	}
	version, err := probeVersion(ctx, resolved)
	if err != nil {
		return DriverProbe{Available: false, Binary: resolved, Reason: err.Error()}
	}
	return DriverProbe{Available: true, Binary: resolved, Version: version}
}

// probeVersion runs "<bin> --version" from the system temp directory (never a
// task sandbox or this checkout) with the scrubbed child environment and
// returns the first non-empty line it printed.
func probeVersion(ctx context.Context, bin string) (string, error) {
	res := runSubprocess(ctx, bin, []string{"--version"}, os.TempDir(), versionProbeTimeout)
	if res.exitCode != 0 {
		detail := res.errMsg
		if detail == "" {
			detail = res.stopReason
		}
		return "", fmt.Errorf("version probe %q --version failed (exit %d): %s", bin, res.exitCode, detail)
	}
	for _, out := range []string{res.stdout, res.stderr} {
		for _, line := range strings.Split(out, "\n") {
			if v := strings.TrimSpace(line); v != "" {
				if len(v) > maxVersionLen {
					v = v[:maxVersionLen]
				}
				return v, nil
			}
		}
	}
	return "", fmt.Errorf("version probe %q --version printed nothing", bin)
}

// resolveBinary turns a configured name or path into the absolute path that
// will be run. Go's LookPath already refuses a match in the current
// directory; the absolute-path check also refuses a relative PATH entry, so
// the working directory can never choose the binary.
func resolveBinary(configured, fallback string) (string, error) {
	target := strings.TrimSpace(configured)
	if target == "" {
		target = fallback
	}
	resolved, err := exec.LookPath(target)
	if err != nil {
		return "", fmt.Errorf("resolve harness binary %q: %w", target, err)
	}
	if !filepath.IsAbs(resolved) {
		return "", fmt.Errorf("resolve harness binary %q: resolved to relative path %q", target, resolved)
	}
	return resolved, nil
}

func buildExternalPrompt(task Task) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(task.Instruction))
	if len(task.Meta.Protect) > 0 {
		fmt.Fprintf(&b, "\n\nDo not modify protected files: %s", strings.Join(task.Meta.Protect, ", "))
	}
	return b.String()
}

func nonZeroExit(code int) int {
	if code == 0 {
		return 1
	}
	return code
}

func appendErrSample(samples []string, msg string) []string {
	if len(samples) >= 8 {
		return samples
	}
	return append(samples, truncateErr(msg))
}

func truncateErr(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
