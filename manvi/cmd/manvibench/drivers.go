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
	"regexp"
	"strconv"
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
	Provider         string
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
	Steps                  int
	StepsUnmeasured        bool
	ToolCalls              int
	PromptTokens           int
	PromptTokensUnmeasured bool
	OutputTokens           int
	OutputTokensUnmeasured bool
	CostUSD                float64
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
			ParseOutput: parseAiderOutput,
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
			ParseOutput: parsePiOutput,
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

	provider := inferProviderForDriver(req)
	env := scopedDriverEnv(provider, manviCLIEnv(req, provider)...)
	res := runSubprocess(ctx, bin, args, req.SandboxDir, req.Timeout, env)
	out := DriverOutcome{
		WallS:                  res.wallS,
		ExitCode:               res.exitCode,
		Finished:               res.exitCode == 0 && !res.timedOut,
		StopReason:             res.stopReason,
		Model:                  req.Model,
		RawOutput:              res.stdout,
		StepsUnmeasured:        true,
		PromptTokensUnmeasured: true,
		OutputTokensUnmeasured: true,
	}
	if res.errMsg != "" {
		out.Errors = append(out.Errors, res.errMsg)
	}
	// Parse optional NDJSON metrics emitted by `manvi run --json`.
	parseManviJSONEvents(res.stdout, &out)
	checkDriverModelMismatch(req.Model, &out)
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
		case "session.start", "session_start":
			if m, _ := ev["model"].(string); m != "" {
				out.Model = m
			}
		case "usage":
			if pt, ok := asPositiveOrZeroInt(ev["input_tokens"]); ok {
				out.PromptTokens = pt
				out.PromptTokensUnmeasured = false
			}
			if pt, ok := asPositiveOrZeroInt(ev["prompt_tokens"]); ok {
				out.PromptTokens = pt
				out.PromptTokensUnmeasured = false
			}
			if ot, ok := asPositiveOrZeroInt(ev["output_tokens"]); ok {
				out.OutputTokens = ot
				out.OutputTokensUnmeasured = false
			}
		case "turn.end", "session.end", "summary":
			if s, ok := asPositiveOrZeroInt(ev["steps"]); ok {
				out.Steps = s
				out.StepsUnmeasured = false
			}
			if tc := asInt(ev["tool_calls"]); tc > 0 {
				out.ToolCalls = tc
			}
			if pt, ok := asPositiveOrZeroInt(ev["input_tokens"]); ok {
				out.PromptTokens = pt
				out.PromptTokensUnmeasured = false
			}
			if pt, ok := asPositiveOrZeroInt(ev["prompt_tokens"]); ok {
				out.PromptTokens = pt
				out.PromptTokensUnmeasured = false
			}
			if ot, ok := asPositiveOrZeroInt(ev["output_tokens"]); ok {
				out.OutputTokens = ot
				out.OutputTokensUnmeasured = false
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
		Model:    req.Model,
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
		Model:    req.Model,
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
		promptTokens     int
		outputTokens     int
		steps            int
		promptSeen       bool
		outputSeen       bool
		stepsSeen        bool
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
		if ev.PromptTokens > 0 {
			if ev.PromptTokens > promptTokens {
				promptTokens = ev.PromptTokens
			}
			promptSeen = true
		}
		if ev.OutputTokens > 0 {
			if ev.OutputTokens > outputTokens {
				outputTokens = ev.OutputTokens
			}
			outputSeen = true
		}
		if ev.Steps > 0 {
			if ev.Steps > steps {
				steps = ev.Steps
			}
			stepsSeen = true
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

	out := DriverOutcome{
		WallS:                  wallS,
		ExitCode:               exitCode,
		Finished:               finished,
		StopReason:             stopReason,
		Steps:                  steps,
		StepsUnmeasured:        !stepsSeen,
		ToolCalls:              len(seenTools),
		PromptTokens:           promptTokens,
		PromptTokensUnmeasured: !promptSeen,
		OutputTokens:           outputTokens,
		OutputTokensUnmeasured: !outputSeen,
		CostUSD:                costUSD,
		ToolErrors:             toolErrors,
		Errors:                 errSamples,
		Model:                  model,
		RawOutput:              textBuf.String(),
	}
	checkDriverModelMismatch(requestedModel, &out)
	return out, nil
}

// GenericCLIDriver runs a non-interactive competitor CLI (such as aider or pi)
// via os/exec using scoped active-provider credentials and process-group
// teardown. It applies no OS containment of its own, so Run refuses it unless
// the run opted out of containment (--allow-uncontained).
type GenericCLIDriver struct {
	DriverName string
	Binary     string
	BuildArgs  func(req EpisodeRequest, prompt string) []string
	// ParseOutput optionally extracts structured token, step, cost, and model
	// telemetry from subprocess stdout/stderr. Fields not observed remain marked
	// unmeasured so they serialize as null rather than synthetic zeros.
	ParseOutput func(stdout, stderr string, out *DriverOutcome)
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

	env := scopedDriverEnv(inferProviderForDriver(req))
	res := runSubprocess(ctx, bin, args, req.SandboxDir, req.Timeout, env)
	out := DriverOutcome{
		WallS:                  res.wallS,
		ExitCode:               res.exitCode,
		Finished:               res.exitCode == 0 && !res.timedOut,
		StopReason:             res.stopReason,
		Model:                  req.Model,
		RawOutput:              res.stdout,
		StepsUnmeasured:        true,
		PromptTokensUnmeasured: true,
		OutputTokensUnmeasured: true,
	}
	if res.errMsg != "" {
		out.Errors = append(out.Errors, res.errMsg)
	}
	if d.ParseOutput != nil {
		d.ParseOutput(res.stdout, res.stderr, &out)
	}
	checkDriverModelMismatch(req.Model, &out)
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

func runSubprocess(ctx context.Context, bin string, args []string, cwd string, timeout time.Duration, env []string) subprocessResult {
	epCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(epCtx, bin, args...) //nolint:gosec // driver binary and args are operator-configured benchmark targets
	cmd.Dir = cwd
	if env == nil {
		env = childenv.Inherit()
	}
	cmd.Env = env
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
	res := runSubprocess(ctx, bin, []string{"--version"}, os.TempDir(), versionProbeTimeout, childenv.Inherit())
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

func asPositiveOrZeroInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n >= 0 {
			return int(n), true
		}
	case int:
		if n >= 0 {
			return n, true
		}
	case int64:
		if n >= 0 {
			return int(n), true
		}
	}
	return 0, false
}

// inferProviderForDriver resolves the active provider for a benchmark driver
// subprocess from req.Provider, req.Flags, or a "provider/model" prefix.
func inferProviderForDriver(req EpisodeRequest) string {
	if p := strings.ToLower(strings.TrimSpace(req.Provider)); p != "" {
		return p
	}
	if req.Flags != nil {
		if p, _, err := req.Flags.String(flags.LLMDefaultProvider); err == nil && strings.TrimSpace(p) != "" {
			return strings.ToLower(strings.TrimSpace(p))
		}
	}
	if prefix, _, ok := strings.Cut(strings.TrimSpace(req.Model), "/"); ok {
		switch strings.ToLower(strings.TrimSpace(prefix)) {
		case "anthropic", "openai", "gemini", "xai", "bedrock", "local":
			return strings.ToLower(strings.TrimSpace(prefix))
		}
	}
	return ""
}

// providerCredentialVars returns the credential environment variable names
// belonging strictly to the named active provider. Unknown or "replay"
// providers return nil so no credentials are forwarded.
func providerCredentialVars(provider string) []string {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "" || p == "replay" {
		return nil
	}
	if p == "openai" {
		return []string{"OPENAI_API_KEY"}
	}
	for _, req := range credentials.DefaultRequirements() {
		if strings.EqualFold(req.Provider, p) {
			out := make([]string, 0, len(req.EnvVars)+len(req.Related))
			out = append(out, req.EnvVars...)
			out = append(out, req.Related...)
			return out
		}
	}
	return nil
}

// scopedDriverEnv builds the child environment for a benchmark driver
// subprocess: it starts from childenv.Inherit() (all provider keys removed)
// and re-injects ONLY the active provider's API key variables from the host
// environment, plus any explicit driver config overrides in extra.
func scopedDriverEnv(provider string, extra ...string) []string {
	base := childenv.Inherit()
	overrides := make([]string, 0, len(extra)+4)
	for _, name := range providerCredentialVars(provider) {
		if val, ok := os.LookupEnv(name); ok && val != "" {
			overrides = append(overrides, name+"="+val)
		}
	}
	overrides = append(overrides, extra...)
	if len(overrides) == 0 {
		return base
	}
	overrideKeys := make(map[string]bool, len(overrides))
	for _, entry := range overrides {
		if k, _, ok := strings.Cut(entry, "="); ok && k != "" {
			overrideKeys[childenv.Key(k)] = true
		}
	}
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		if overrideKeys[childenv.Key(k)] {
			continue
		}
		env = append(env, entry)
	}
	return append(env, overrides...)
}

// manviCLIEnv translates EpisodeRequest provider, model, and sampling flags
// into MANVI_* environment variables read by `manvi run --json`.
func manviCLIEnv(req EpisodeRequest, provider string) []string {
	var env []string
	set := func(k, v string) {
		if k != "" && v != "" {
			env = append(env, k+"="+v)
		}
	}
	if provider != "" && provider != "replay" {
		set(flags.EnvKey(flags.LLMDefaultProvider), provider)
	}
	if m := strings.TrimSpace(req.Model); m != "" {
		if provider == "local" {
			set("MANVI_LLM_LOCAL_MODEL", m)
		} else {
			set("MANVI_LLM_TIER_MAIN", m)
		}
	}
	if req.Flags != nil {
		forwardKeys := []string{
			flags.LLMEffort,
			flags.LLMEffortCeiling,
			flags.LLMLocalBaseURL,
			flags.LLMXAIBaseURL,
			flags.LLMGeminiBaseURL,
			flags.LLMLocalContextWindow,
			flags.LLMLocalMaxOutputTokens,
			flags.LLMLocalTemperature,
			flags.LLMLocalTopP,
			flags.LLMLocalSeed,
			flags.LLMLocalSupportsReasoning,
			harnessrun.CoreToolsOnlyKey,
		}
		for _, key := range forwardKeys {
			if val, err := req.Flags.Lookup(key); err == nil && val.Origin != flags.OriginDefault && strings.TrimSpace(val.Raw) != "" {
				set(flags.EnvKey(key), strings.TrimSpace(val.Raw))
			}
		}
	}
	if strings.TrimSpace(req.Effort) != "" {
		set(flags.EnvKey(flags.LLMEffort), strings.TrimSpace(req.Effort))
	}
	if strings.TrimSpace(req.EffortCeiling) != "" {
		set(flags.EnvKey(flags.LLMEffortCeiling), strings.TrimSpace(req.EffortCeiling))
	}
	if strings.TrimSpace(req.ResolvedLocal.BaseURL) != "" {
		set(flags.EnvKey(flags.LLMLocalBaseURL), strings.TrimSpace(req.ResolvedLocal.BaseURL))
	}
	return env
}

// modelsMatch reports whether effective satisfies a requested model pin.
// It accepts exact matches (case-insensitive), provider-prefix stripping
// ("anthropic/claude-sonnet-4-6" == "claude-sonnet-4-6"), and dated snapshot
// suffixes when the requested pin is an undated alias.
func modelsMatch(requested, effective string) bool {
	req := strings.ToLower(strings.TrimSpace(requested))
	eff := strings.ToLower(strings.TrimSpace(effective))
	if req == "" || eff == "" {
		return true
	}
	if req == eff {
		return true
	}
	strip := func(s string) string {
		if _, after, ok := strings.Cut(s, "/"); ok && after != "" {
			return after
		}
		return s
	}
	reqBase := strip(req)
	effBase := strip(eff)
	if reqBase == effBase {
		return true
	}
	if !hasDateSuffix(reqBase) && strings.HasPrefix(effBase, reqBase+"-") {
		suffix := strings.TrimPrefix(effBase, reqBase+"-")
		if isDateToken(suffix) {
			return true
		}
	}
	return false
}

func hasDateSuffix(s string) bool {
	i := strings.LastIndexByte(s, '-')
	if i < 0 || i+1 >= len(s) {
		return false
	}
	return isDateToken(s[i+1:])
}

func isDateToken(s string) bool {
	if len(s) != 8 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func checkDriverModelMismatch(requested string, out *DriverOutcome) {
	req := strings.TrimSpace(requested)
	eff := strings.TrimSpace(out.Model)
	if req == "" || eff == "" || modelsMatch(req, eff) {
		return
	}
	out.Finished = false
	out.StopReason = "model_mismatch"
	out.ExitCode = nonZeroExit(out.ExitCode)
	out.Errors = appendErrSample(out.Errors, fmt.Sprintf("model_mismatch: requested %q, effective %q", req, eff))
}

var (
	aiderTokensRe = regexp.MustCompile(`(?i)Tokens:\s*([0-9][0-9.,]*[kKmM]?)\s+sent,\s*([0-9][0-9.,]*[kKmM]?)\s+received`)
	aiderCostRe   = regexp.MustCompile(`(?i)Cost:\s*\$([0-9]+(?:\.[0-9]+)?)\s+message(?:,\s*\$([0-9]+(?:\.[0-9]+)?)\s+session)?`)
	aiderModelRe  = regexp.MustCompile(`(?m)^(?:Main\s+)?Model:\s*([^\s(]+)`)
)

func parseCompactInt(raw string) (int, bool) {
	s := strings.TrimSpace(strings.ReplaceAll(raw, ",", ""))
	if s == "" {
		return 0, false
	}
	mult := 1.0
	switch s[len(s)-1] {
	case 'k', 'K':
		mult = 1000.0
		s = s[:len(s)-1]
	case 'm', 'M':
		mult = 1_000_000.0
		s = s[:len(s)-1]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return int(v*mult + 0.5), true
}

// parseAiderOutput extracts structured token, step, cost, and model telemetry
// from aider's stdout/stderr summary lines. Unobserved metrics stay unmeasured.
func parseAiderOutput(stdout, stderr string, out *DriverOutcome) {
	combined := stdout + "\n" + stderr
	if m := aiderModelRe.FindStringSubmatch(combined); len(m) > 1 {
		if model := strings.TrimSpace(m[1]); model != "" {
			out.Model = model
		}
	}
	matches := aiderTokensRe.FindAllStringSubmatch(combined, -1)
	if len(matches) > 0 {
		promptSum, outputSum := 0, 0
		for _, m := range matches {
			if p, ok := parseCompactInt(m[1]); ok {
				promptSum += p
			}
			if o, ok := parseCompactInt(m[2]); ok {
				outputSum += o
			}
		}
		out.PromptTokens = promptSum
		out.PromptTokensUnmeasured = false
		out.OutputTokens = outputSum
		out.OutputTokensUnmeasured = false
		out.Steps = len(matches)
		out.StepsUnmeasured = false
	}
	costMatches := aiderCostRe.FindAllStringSubmatch(combined, -1)
	if len(costMatches) > 0 {
		last := costMatches[len(costMatches)-1]
		if len(last) > 2 && last[2] != "" {
			if c, err := strconv.ParseFloat(last[2], 64); err == nil && c >= 0 {
				out.CostUSD = c
			}
		} else if len(last) > 1 && last[1] != "" {
			if c, err := strconv.ParseFloat(last[1], 64); err == nil && c >= 0 {
				out.CostUSD = c
			}
		}
	}
}

// parsePiOutput extracts structured NDJSON token, step, cost, tool, and model
// telemetry emitted by pi-mono coding-agent when available. Unobserved metrics
// stay unmeasured so they serialize as null rather than synthetic zeros.
func parsePiOutput(stdout, stderr string, out *DriverOutcome) {
	var (
		promptSum int
		outputSum int
		steps     int
		costSum   float64
		sawPrompt bool
		sawOutput bool
		sawSteps  bool
	)
	extractUsage := func(m map[string]any) {
		if m == nil {
			return
		}
		for _, k := range []string{"input", "input_tokens", "prompt_tokens"} {
			if v, ok := asPositiveOrZeroInt(m[k]); ok {
				promptSum += v
				sawPrompt = true
				break
			}
		}
		for _, k := range []string{"output", "output_tokens"} {
			if v, ok := asPositiveOrZeroInt(m[k]); ok {
				outputSum += v
				sawOutput = true
				break
			}
		}
		if costMap, ok := m["cost"].(map[string]any); ok {
			if c := asFloat(costMap["total"]); c > 0 {
				costSum += c
			}
		} else if c := asFloat(m["cost_usd"]); c > 0 {
			costSum += c
		}
	}
	for _, stream := range []string{stdout, stderr} {
		scanner := bufio.NewScanner(strings.NewReader(stream))
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "{") {
				continue
			}
			var ev map[string]any
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				continue
			}
			if m, _ := ev["model"].(string); m != "" {
				out.Model = m
			}
			evType, _ := ev["type"].(string)
			switch evType {
			case "tool_execution_start", "tool_call":
				out.ToolCalls++
			case "tool_execution_end", "tool_result":
				if isErr, _ := ev["isError"].(bool); isErr {
					out.ToolErrors++
				} else if isErr, _ := ev["is_error"].(bool); isErr {
					out.ToolErrors++
				}
			case "turn_end":
				steps++
				sawSteps = true
			case "message_end":
				if msg, ok := ev["message"].(map[string]any); ok {
					if m, _ := msg["model"].(string); m != "" {
						out.Model = m
					}
					if u, ok := msg["usage"].(map[string]any); ok {
						extractUsage(u)
					}
				}
			case "agent_end", "result", "summary":
				if s, ok := asPositiveOrZeroInt(ev["steps"]); ok {
					steps = s
					sawSteps = true
				} else if s, ok := asPositiveOrZeroInt(ev["num_turns"]); ok {
					steps = s
					sawSteps = true
				}
				if u, ok := ev["usage"].(map[string]any); ok {
					extractUsage(u)
				}
				if c := asFloat(ev["cost_usd"]); c > 0 {
					costSum = c
				}
			default:
				if u, ok := ev["usage"].(map[string]any); ok {
					extractUsage(u)
				}
			}
		}
	}
	if sawPrompt {
		out.PromptTokens = promptSum
		out.PromptTokensUnmeasured = false
	}
	if sawOutput {
		out.OutputTokens = outputSum
		out.OutputTokensUnmeasured = false
	}
	if sawSteps {
		out.Steps = steps
		out.StepsUnmeasured = false
	}
	if costSum > 0 {
		out.CostUSD = costSum
	}
}
