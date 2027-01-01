package main

import (
	"bufio"
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/harness"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/internal/proctree"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

const (
	maxDriverOutputBytes = 4 << 20 // 4 MiB cap on subprocess stdout/stderr
	driverWaitDelay      = 2 * time.Second
	// versionProbeTimeout bounds the "<binary> --version" probe each external
	// harness must answer before a sweep starts.
	versionProbeTimeout = 30 * time.Second
	// standaloneLeaseGrace is how far the standalone task's lease outlasts the
	// episode timeout, so verification after the model loop still holds it.
	standaloneLeaseGrace = 5 * time.Minute
	maxVersionLen        = 200
)

// CapabilitySpec describes a bounded CLI help probe that verifies an external
// harness binary exposes required non-interactive, model, and local-endpoint
// flags before any episode runs, and discovers optional structured telemetry,
// step-ceiling, and sampling flags supported by the installed CLI version.
type CapabilitySpec struct {
	// HelpArgs are passed to the binary during Probe (e.g. {"run", "--help"}
	// or {"--help"}). Defaults to {"--help"} when empty.
	HelpArgs []string
	// RequiredTokens lists flag groups that must all appear in the help output.
	// Each group is a list of acceptable aliases; at least one alias per group
	// must match as a CLI flag token.
	RequiredTokens [][]string
	// OptionalTokens maps logical capability keys (e.g. "json_output",
	// "max_steps", "temperature", "top_p", "seed") to ordered candidate CLI
	// flag tokens. The first token in each slice that appears in help output is
	// recorded in ProbedCapabilities.
	OptionalTokens map[string][]string
}

// ProbedCapabilities holds optional CLI flags discovered from a binary's help
// output during capability probing.
type ProbedCapabilities struct {
	Flags map[string]string `json:"flags,omitempty"`
}

// Flag returns the probed CLI flag token for a logical capability key.
func (p ProbedCapabilities) Flag(capability string) (string, bool) {
	if len(p.Flags) == 0 {
		return "", false
	}
	v, ok := p.Flags[capability]
	return v, ok && v != ""
}

// ParameterParity records which requested benchmark parameters (such as
// json_output, max_steps, temperature, top_p, seed, base_url) were forwarded to
// the harness versus dropped because the peer CLI does not expose a matching
// flag or configuration field.
type ParameterParity struct {
	Forwarded   []string `json:"forwarded,omitempty"`
	Unsupported []string `json:"unsupported,omitempty"`
	// EnforcedByProxy lists the settings the harness cannot take but the
	// accounting proxy applied to every one of its model requests.
	EnforcedByProxy []string `json:"enforced_by_proxy,omitempty"`
}

// DriverProbe records whether a harness driver can run on the current host.
type DriverProbe struct {
	Available bool   `json:"available"`
	Binary    string `json:"binary,omitempty"`
	// Version is the first line the binary printed for its version flag; it
	// is stamped as protocol.harness_version on every episode it runs.
	Version string `json:"version,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Capabilities records optional CLI flags discovered during help probing.
	Capabilities map[string]string `json:"capabilities,omitempty"`
}

// EpisodeRequest describes a single isolated task episode to execute.
type EpisodeRequest struct {
	Task               Task
	Rep                int
	SandboxDir         string
	PrivateTmpDir      string
	BenchRoot          string
	Provider           string
	Model              string
	MaxSteps           int
	Timeout            time.Duration
	AllowUncontained   bool
	StrictToolDecoding bool
	// ForwardProviderCredentials (--forward-provider-credentials, default off)
	// lets the first-party manvi-cli driver receive the selected provider's
	// API key and the run's MANVI_* settings. Every other driver ignores it.
	ForwardProviderCredentials bool
	Effort                     string
	EffortCeiling              string
	Seed                       *int
	Temperature                *float64
	TopP                       *float64
	NumCtx                     int
	NumPredict                 int
	Think                      bool
	BaseURL                    string
	CoreToolsOnly              bool
	Notes                      io.Writer
	Flags                      *flags.Registry
	ReplayDir                  string
	ProviderOverride           llm.Provider
	SubAgentOverride           devcouncil.SubAgentRunner
	// ResolvedLocal is the local endpoint Run resolved and vetted for a
	// --provider local cell; the in-process driver serves the episode from it.
	ResolvedLocal resolvedLocalEndpoint
	// DevMapEnabled tells the in-process agent the sandbox carries a DevMap
	// index (--devmap-mode=on); ExtraDenyPaths are further paths its OS
	// containment denies (the control arm's host devmap binaries).
	DevMapEnabled        bool
	DevMapBin            string
	ExtraDenyPaths       []string
	TaskRouterLiteModel  string
	TaskRouterHeavyModel string
	// Gate arms the in-process agent's end-of-turn verification sensor.
	Gate episodeGate
}

// DriverOutcome is the normalized result of executing one episode under any
// HarnessDriver.
type DriverOutcome struct {
	WallS                    float64
	ExitCode                 int
	Finished                 bool
	StopReason               string
	Steps                    int
	StepsMissing             bool
	ToolCalls                int
	ToolCallsMissing         bool
	PromptTokens             int
	PromptTokensMissing      bool
	OutputTokens             int
	OutputTokensMissing      bool
	CostUSD                  float64
	CostUSDMissing           bool
	ToolErrors               int
	ToolErrorsMissing        bool
	ToolCallTelemetryMissing bool
	Errors                   []string
	Model                    string
	Manvi                    ManviTelemetry
	RawOutput                string
	// Transcript is set by the in-process driver only: the episode's session
	// log, usage and credential scrubber, for --transcripts.
	Transcript *episodeTranscript
	// DevMapInvocations counts the in-process agent's DevMap tool calls.
	DevMapInvocations int
	// StarvedServing is set ONLY by drivers that directly observe a first-turn
	// local model-server timeout with zero generated output. External harness
	// drivers leave this false so subprocess timeouts are always scored as failures.
	StarvedServing bool
	// ParameterParity discloses which requested episode parameters were
	// forwarded to the harness versus unsupported by the harness CLI.
	ParameterParity *ParameterParity
}

// newMissingDriverOutcome returns a DriverOutcome with all seven optional
// telemetry fields marked missing so unmeasured metrics serialize as JSON null
// rather than fabricated zeros.
func newMissingDriverOutcome() DriverOutcome {
	return DriverOutcome{
		StepsMissing:             true,
		ToolCallsMissing:         true,
		ToolErrorsMissing:        true,
		ToolCallTelemetryMissing: true,
		PromptTokensMissing:      true,
		OutputTokensMissing:      true,
		CostUSDMissing:           true,
	}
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
	"openhands",
	"swe-agent",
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
		// opencode-ai v1.19.6 configures custom local OpenAI-compatible
		// endpoints via OPENCODE_CONFIG_CONTENT rather than a --base-url CLI
		// flag.
		return &GenericCLIDriver{
			DriverName: "opencode",
			Binary:     pick(os.Getenv("MANVIBENCH_OPENCODE_BIN"), "opencode"),
			Capability: &CapabilitySpec{
				HelpArgs: []string{"run", "--help"},
				RequiredTokens: [][]string{
					{"--model", "-m"},
				},
				OptionalTokens: map[string][]string{
					"json_output": {"--format", "--output-format", "--json"},
					"title":       {"--title"},
					"max_steps":   {"--max-steps", "--max-turns"},
					"temperature": {"--temperature"},
					"top_p":       {"--top-p"},
					"seed":        {"--seed"},
				},
			},
			BuildArgsWithCaps: func(req EpisodeRequest, prompt string, caps ProbedCapabilities) ([]string, *ParameterParity) {
				args := []string{"run"}
				baseURL := effectiveLocalBaseURL(req)
				if req.Model != "" {
					model := req.Model
					if baseURL != "" && !strings.Contains(model, "/") {
						model = "local/" + model
					}
					args = append(args, "--model", model)
				}
				if _, ok := caps.Flag("title"); ok {
					// Untitled, it spends a model request on naming the session.
					args = append(args, "--title", "task")
				}
				var cfgForwarded map[string]bool
				if baseURL != "" {
					cfgForwarded = map[string]bool{"num_ctx": true}
				}
				var parity *ParameterParity
				args, parity = appendProbedPeerFlags(args, req, caps, cfgForwarded)
				return append(args, "--", prompt), parity
			},
			BuildEnv: func(req EpisodeRequest) []string {
				if baseURL := effectiveLocalBaseURL(req); baseURL != "" {
					env := []string{"OPENAI_BASE_URL=" + baseURL}
					if cfgJSON, err := buildOpencodeConfigContent(baseURL, req.Model, req.NumCtx); err == nil && cfgJSON != "" {
						env = append(env, "OPENCODE_CONFIG_CONTENT="+cfgJSON)
					}
					return env
				}
				return nil
			},
		}, nil
	case "openhands":
		// OpenHands headless mode receives local OpenAI-compatible endpoint and
		// model wiring via LLM_BASE_URL and LLM_MODEL environment variables
		// rather than --base-url / --model CLI flags.
		return &GenericCLIDriver{
			DriverName: "openhands",
			Binary:     pick(os.Getenv("MANVIBENCH_OPENHANDS_BIN"), "openhands"),
			Capability: &CapabilitySpec{
				HelpArgs: []string{"--help"},
				RequiredTokens: [][]string{
					{"--headless"},
					{"--task", "-t"},
					{"--override-with-envs"},
				},
				OptionalTokens: map[string][]string{
					"json_output": {"--json", "--output-format", "--format"},
					"max_steps":   {"--max-iterations", "--max-steps"},
					"temperature": {"--temperature", "--llm-temperature"},
					"top_p":       {"--top-p", "--llm-top-p"},
					"seed":        {"--seed", "--llm-seed"},
				},
			},
			BuildArgsWithCaps: func(req EpisodeRequest, prompt string, caps ProbedCapabilities) ([]string, *ParameterParity) {
				// Without the override it ignores LLM_BASE_URL and LLM_MODEL.
				args := []string{"--headless", "--override-with-envs"}
				var parity *ParameterParity
				args, parity = appendProbedPeerFlags(args, req, caps, nil)
				return append(args, "--task="+prompt), parity
			},
			BuildEnv: func(req EpisodeRequest) []string {
				baseURL := effectiveLocalBaseURL(req)
				var env []string
				if baseURL != "" {
					env = append(env,
						"LLM_BASE_URL="+baseURL,
						"LLM_API_KEY=local",
						"OPENAI_BASE_URL="+baseURL,
					)
				}
				if model := strings.TrimSpace(req.Model); model != "" {
					if baseURL != "" && !strings.Contains(model, "/") {
						model = "openai/" + model
					}
					env = append(env, "LLM_MODEL="+model)
				}
				return env
			},
		}, nil
	case "swe-agent":
		return &GenericCLIDriver{
			DriverName: "swe-agent",
			Binary:     pick(os.Getenv("MANVIBENCH_SWE_AGENT_BIN"), "sweagent"),
			// 1.1.0 rejects --version and prints its version above any help.
			VersionArgs: []string{"run", "--help"},
			AfterRun:    applySWEAgentPatch,
			Capability: &CapabilitySpec{
				HelpArgs: []string{"run", "--help"},
				// 1.1.0's help shows only examples, so the other options below
				// cannot be probed for.
				RequiredTokens: [][]string{
					{"--agent.model.name"},
					{"--env.repo.path"},
				},
				OptionalTokens: map[string][]string{
					"json_output": {"--output_format", "--output-format", "--json"},
					"max_steps":   {"--agent.model.per_instance_call_limit", "--max_steps", "--max-steps"},
					"temperature": {"--agent.model.temperature", "--temperature"},
					"top_p":       {"--agent.model.top_p", "--top-p"},
					"seed":        {"--agent.model.seed", "--seed"},
				},
			},
			BuildArgsWithCaps: func(req EpisodeRequest, prompt string, caps ProbedCapabilities) ([]string, *ParameterParity) {
				args := []string{"run"}
				baseURL := effectiveLocalBaseURL(req)
				if model := req.Model; model != "" {
					if baseURL != "" && !strings.Contains(model, "/") {
						model = "openai/" + model
					}
					args = append(args, "--agent.model.name", model)
				}
				if baseURL != "" {
					// Its cost limits refuse a model that has no list price, and its
					// client refuses to start without a key.
					args = append(args, "--agent.model.api_base", baseURL, "--agent.model.api_key=local",
						"--agent.model.per_instance_cost_limit=0", "--agent.model.total_cost_limit=0")
				}
				if ws := strings.TrimSpace(req.SandboxDir); ws != "" {
					// It edits a copy in a container and writes the patch back when asked to.
					args = append(args, "--env.repo.path="+ws, "--actions.apply_patch_locally=true")
				}
				if tmp := strings.TrimSpace(req.PrivateTmpDir); tmp != "" {
					// Its trajectories otherwise land among the task's files.
					args = append(args, "--output_dir="+filepath.Join(tmp, "swe-agent"))
				}
				var parity *ParameterParity
				args, parity = appendProbedPeerFlags(args, req, caps, nil)
				return append(args, "--problem_statement.text="+prompt), parity
			},
			BuildEnv: func(req EpisodeRequest) []string {
				if baseURL := effectiveLocalBaseURL(req); baseURL != "" {
					return []string{"OPENAI_BASE_URL=" + baseURL}
				}
				return nil
			},
		}, nil
	case "aider":
		// Flags checked against aider 0.86.1 --help and
		// aider.chat/docs/config/options.html: --yes-always, --no-auto-commits,
		// --model, --openai-api-base, --openai-api-key, --message, --version.
		// The prompt is joined to --message so one that begins with "-" is not
		// read as an option.
		return &GenericCLIDriver{
			DriverName: "aider",
			Binary:     pick(os.Getenv("MANVIBENCH_AIDER_BIN"), "aider"),
			Capability: &CapabilitySpec{
				HelpArgs: []string{"--help"},
				RequiredTokens: [][]string{
					{"--yes-always"},
					{"--no-auto-commits"},
					{"--model"},
					{"--openai-api-base"},
					{"--message"},
				},
				OptionalTokens: map[string][]string{
					"json_output": {"--json", "--output-format"},
					"max_steps":   {"--max-steps", "--max-turns"},
					"temperature": {"--temperature"},
					"top_p":       {"--top-p"},
					"seed":        {"--seed"},
				},
			},
			BuildArgsWithCaps: func(req EpisodeRequest, prompt string, caps ProbedCapabilities) ([]string, *ParameterParity) {
				args := []string{"--yes-always", "--no-auto-commits"}
				baseURL := effectiveLocalBaseURL(req)
				if baseURL != "" {
					args = append(args, "--openai-api-base", baseURL)
					if strings.EqualFold(strings.TrimSpace(req.Provider), "local") || strings.TrimSpace(req.ResolvedLocal.BaseURL) != "" {
						// Dummy non-secret literal required by litellm's OpenAI client
						// constructor for loopback local endpoints; host API keys remain
						// withheld via childenv.Inherit().
						args = append(args, "--openai-api-key", "local")
					}
				}
				if req.Model != "" {
					model := req.Model
					if baseURL != "" && !strings.Contains(model, "/") {
						model = "openai/" + model
					}
					args = append(args, "--model", model)
				}
				var parity *ParameterParity
				args, parity = appendProbedPeerFlags(args, req, caps, nil)
				return append(args, "--message="+prompt), parity
			},
			BuildEnv: func(req EpisodeRequest) []string {
				if baseURL := effectiveLocalBaseURL(req); baseURL != "" {
					return []string{
						"OPENAI_API_BASE=" + baseURL,
						"OPENAI_BASE_URL=" + baseURL,
						"AIDER_CHECK_UPDATE=false",
						"AIDER_SHOW_MODEL_WARNINGS=false",
						"AIDER_SHOW_RELEASE_NOTES=false",
						"AIDER_ANALYTICS_DISABLE=true",
						"AIDER_PRETTY=false",
						"AIDER_DETECT_URLS=false",
						"BROWSER=true",
					}
				}
				return nil
			},
		}, nil
	case "pi":
		// Flags checked against @mariozechner/pi-coding-agent 0.73.1 --help:
		// --print/-p, --provider, --model, --mode, --version/-v. Local
		// OpenAI-compatible endpoints are configured via --provider local with
		// an ephemeral models.json under PI_CODING_AGENT_DIR plus
		// OPENAI_BASE_URL/OPENAI_API_BASE.
		return &GenericCLIDriver{
			DriverName: "pi",
			Binary:     pick(os.Getenv("MANVIBENCH_PI_BIN"), "pi"),
			Capability: &CapabilitySpec{
				HelpArgs: []string{"--help"},
				RequiredTokens: [][]string{
					{"--print", "-p"},
					{"--provider"},
					{"--model"},
				},
				OptionalTokens: map[string][]string{
					"json_output": {"--mode", "--json", "--output-format"},
					"max_steps":   {"--max-steps", "--max-turns"},
					"temperature": {"--temperature"},
					"top_p":       {"--top-p"},
					"seed":        {"--seed"},
				},
			},
			BuildArgsWithCaps: func(req EpisodeRequest, prompt string, caps ProbedCapabilities) ([]string, *ParameterParity) {
				args := []string{"--print"}
				baseURL := effectiveLocalBaseURL(req)
				if baseURL != "" {
					args = append(args, "--provider", "local")
				}
				if req.Model != "" {
					args = append(args, "--model", req.Model)
				}
				var cfgForwarded map[string]bool
				if baseURL != "" && strings.TrimSpace(req.PrivateTmpDir) != "" {
					cfgForwarded = map[string]bool{
						"temperature": true,
						"top_p":       true,
						"seed":        true,
						"num_ctx":     true,
					}
				}
				var parity *ParameterParity
				args, parity = appendProbedPeerFlags(args, req, caps, cfgForwarded)
				return append(args, prompt), parity
			},
			BuildEnv: func(req EpisodeRequest) []string {
				if baseURL := effectiveLocalBaseURL(req); baseURL != "" {
					env := []string{
						"OPENAI_API_BASE=" + baseURL,
						"OPENAI_BASE_URL=" + baseURL,
						"PI_OFFLINE=1",
					}
					if cfgDir, err := writePiLocalConfig(req.PrivateTmpDir, baseURL, req.Model, req.Temperature, req.TopP, req.Seed, req.NumCtx); err == nil && cfgDir != "" {
						env = append(env, "PI_CODING_AGENT_DIR="+cfgDir)
					}
					return env
				}
				return nil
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

// benchmarkStandaloneTask constructs a pre-checked-out task scope for an
// isolated manvibench in-process episode so devcouncil_verify_task and policy
// gates resolve cleanly without requiring an external dcstore checkout.
func benchmarkStandaloneTask(task Task) *dc.Task {
	id := "bench-" + Slugify(task.Meta.Name)
	if id == "bench-" {
		id = "bench-task"
	}
	return &dc.Task{
		ID:    id,
		Title: task.Meta.Name,
		PlannedFiles: []dc.PlannedFile{
			{Path: "**", AllowedChange: dc.ChangeModify},
			{Path: "**", AllowedChange: dc.ChangeCreate},
			{Path: "**", AllowedChange: dc.ChangeDelete},
		},
		ForbiddenChanges: append([]string(nil), task.Meta.Protect...),
	}
}

// companionBinary finds a program `manvi` runs beside itself: the path in the
// variable, else the one on PATH, else none.
func companionBinary(variable, name string) string {
	if path := strings.TrimSpace(os.Getenv(variable)); path != "" {
		return path
	}
	path, _ := exec.LookPath(name)
	return path
}

func (d *ManviInProcessDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	containmentMode := devcouncil.ContainmentWorkspace
	if req.AllowUncontained {
		containmentMode = devcouncil.ContainmentOff
	}
	denyPaths := append(ProtectedRoots(req.BenchRoot, req.Task.Dir), req.ExtraDenyPaths...)

	subMeter := &SubAgentMeter{}
	subRunner := newMeteredSubAgentRunner(subMeter, req.SubAgentOverride)

	devMapBin := ""
	if req.DevMapEnabled {
		devMapBin = req.DevMapBin
	}

	pipeline, err := harnessrun.BuildPipeline(ctx, harnessrun.PipelineConfig{
		Flags:                    req.Flags,
		Root:                     req.SandboxDir,
		DevMapBin:                devMapBin,
		GrepBin:                  companionBinary(dcgrep.BinaryEnv, "dcgrep"),
		VerifierBin:              companionBinary("MANVI_VERIFY_BINARY", "dcverify"),
		ExecContainment:          containmentMode,
		ExecContainmentDenyPaths: denyPaths,
		ExecContainmentTmpDir:    req.PrivateTmpDir,
		SubAgent:                 subRunner,
		StandaloneTask:           benchmarkStandaloneTask(req.Task),
		// Nothing renews the standalone lease while the episode runs, so it is
		// taken for the whole episode and the scoring after it; Close gives it
		// back as soon as the episode ends.
		StandaloneLeaseTTL: req.Timeout + standaloneLeaseGrace,
	})
	if err != nil {
		return DriverOutcome{}, err
	}
	defer pipeline.Close()

	codeMapConfigured := pipeline.Native.CodeMapConfigured()
	if req.DevMapEnabled && !codeMapConfigured {
		return DriverOutcome{}, fmt.Errorf("manvibench: devmap enabled (--devmap-mode=on) but code map is not configured (devmap_bin=%q)", req.DevMapBin)
	}
	if !req.DevMapEnabled && codeMapConfigured {
		return DriverOutcome{}, fmt.Errorf("manvibench: devmap disabled (--devmap-mode=off) but code map is unexpectedly configured")
	}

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
			LocalConstrainedTools: req.StrictToolDecoding,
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
			tiers:           taskRouterTierProfile(env.Provider, env.Model, req.TaskRouterLiteModel, req.TaskRouterHeavyModel),
			coreToolsOnly:   coreOnly,
			assertInvariant: harnessrun.AssertInvariant(req.Flags),
			systemPrompt:    systemPrompt,
			sessionID:       sessionID,
			repoPath:        req.SandboxDir,
			native:          pipeline.Native,
			tools:           surface.Tools,
		})
	}

	loop, err := harnessrun.NewTurnLoop(ctx, harnessrun.TurnFace{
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
		switch {
		case errors.Is(epCtx.Err(), context.DeadlineExceeded) || errors.Is(loopErr, context.DeadlineExceeded):
			stopReason = "timeout"
			exitCode = 124
		case errors.Is(epCtx.Err(), context.Canceled):
			stopReason = "canceled"
			exitCode = 130
		default:
			stopReason = "loop_error"
			exitCode = 1
		}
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

	starvedServing := env.Provider != nil &&
		env.Provider.Name() == "local" &&
		outcome.Steps <= 1 &&
		outcome.Usage.OutputTokens == 0 &&
		isServingTimeoutErr(epCtx, loopErr)

	return DriverOutcome{
		WallS:          wallS,
		ExitCode:       exitCode,
		Finished:       finished,
		StopReason:     stopReason,
		Steps:          outcome.Steps,
		ToolCalls:      outcome.ToolCalls,
		PromptTokens:   outcome.Usage.InputTokens,
		OutputTokens:   outcome.Usage.OutputTokens,
		ToolErrors:     toolErrors,
		Errors:         errSamples,
		Model:          modelName,
		Manvi:          tel,
		Transcript:     &episodeTranscript{log: log, usage: outcome.Usage, scrub: env.Scrubber.Clean},
		StarvedServing: starvedServing,

		DevMapInvocations: CountDevMapInvocations(log),
	}, nil
}

// isServingTimeoutErr reports whether a model loop failure was caused by a
// request or episode timeout (as opposed to cancellation, HTTP 5xx, or other
// errors).
func isServingTimeoutErr(epCtx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || (epCtx != nil && errors.Is(epCtx.Err(), context.DeadlineExceeded)) {
		return true
	}
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}

// ManviCLIDriver executes the `manvi run --json` CLI binary in a subprocess for
// end-to-end startup parity against competitor CLI harnesses.
type ManviCLIDriver struct {
	Binary string
}

func (d *ManviCLIDriver) Name() string            { return "manvi-cli" }
func (d *ManviCLIDriver) ManagesOwnSandbox() bool { return true }

func (d *ManviCLIDriver) Probe(ctx context.Context) DriverProbe {
	probe := probeBinary(ctx, d.Binary, "manvi")
	if IsValidPinnedVersion(extractSemverTokenRe.FindString(probe.Version)) {
		return probe
	}
	// A build that is not a release prints no version, but Go records its commit.
	if info, err := buildinfo.ReadFile(probe.Binary); err == nil {
		for _, setting := range info.Settings {
			switch {
			case setting.Key == "vcs.revision":
				probe.Version = setting.Value
			case setting.Key == "vcs.modified" && setting.Value == "true":
				probe.Version = "uncommitted build" // no commit names its source
				return probe
			}
		}
	}
	return probe
}

func (d *ManviCLIDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	bin, err := resolveBinary(d.Binary, "manvi")
	if err != nil {
		return DriverOutcome{}, err
	}
	var proxy *accountingProxy
	if upstream := effectiveLocalBaseURL(req); upstream != "" && !req.ForwardProviderCredentials {
		proxy, err = startAccountingProxy(ctx, accountingProxyConfig{
			UpstreamBaseURL: upstream,
			MaxSteps:        req.MaxSteps,
			Temperature:     req.Temperature,
			Seed:            req.Seed,
			TopP:            req.TopP,
		})
		if err != nil {
			return DriverOutcome{}, fmt.Errorf("harness manvi-cli: %w", err)
		}
		defer func() { _ = proxy.Close() }() //nolint:contextcheck // the proxy is shut down after the episode, whose context may have ended
		req.BaseURL = proxy.URL()
		req.ResolvedLocal.BaseURL = proxy.URL()
	}
	args := []string{"run", "--json"}
	// Its own limit charges a repeated or fruitless step more than one. Where the
	// proxy counts requests, as it does for every other harness, that is the limit.
	if req.MaxSteps > 0 && proxy == nil {
		args = append(args, "--max-steps", fmt.Sprintf("%d", req.MaxSteps))
	}
	if req.Timeout > 0 {
		args = append(args, "--timeout", req.Timeout.String())
	}
	args = append(args, "-p", buildExternalPrompt(req.Task))

	// Off by default: the child gets childenv.Inherit(), the same withheld
	// environment every other child process gets. A local endpoint's settings
	// are not credentials.
	env := childenv.Inherit()
	if req.ForwardProviderCredentials {
		env, _ = manviCLIForwardedEnv(req)
	} else if proxy != nil {
		env = mergeNonCredentialEnv(env, manviCLIFlagEnv(req))
	}
	res := runSubprocessWithEnv(ctx, bin, args, req.SandboxDir, req.Timeout, env)
	pending := 0
	if proxy != nil {
		pending = proxy.CutOffRequests(res.exited)
		_ = proxy.Close() //nolint:contextcheck // the proxy is shut down after the episode, whose context may have ended
	}
	out := newMissingDriverOutcome()
	out.WallS = res.wallS
	out.ExitCode = res.exitCode
	out.Finished = res.exitCode == 0 && !res.timedOut
	out.StopReason = res.stopReason
	out.Model = req.Model
	out.RawOutput = res.stdout
	if res.errMsg != "" {
		out.Errors = append(out.Errors, res.errMsg)
	}
	// Parse optional NDJSON metrics emitted by `manvi run --json`.
	parseManviJSONEvents(res.stdout, &out)
	if !res.timedOut && res.exitCode == 10 {
		// Exit 10 reports a completed turn whose post-turn check failed.
		out.Finished = true
		out.StopReason = "end_turn"
	} else if !res.timedOut && res.exitCode == 11 {
		// Preserve exit 11 (errVerifyNotRun) distinctly so verification gaps
		// are never silently masked as normal end_turn completions.
		out.ExitCode = 11
		out.Finished = false
		out.StopReason = "verify_not_run"
	}
	if proxy != nil {
		parity := &ParameterParity{Forwarded: []string{"base_url", "json_output"}}
		if req.Seed != nil {
			parity.Forwarded = append(parity.Forwarded, "seed")
		}
		if req.Temperature != nil {
			parity.Forwarded = append(parity.Forwarded, "temperature")
		}
		if req.TopP != nil {
			parity.Forwarded = append(parity.Forwarded, "top_p")
		}
		if req.NumCtx > 0 {
			parity.Forwarded = append(parity.Forwarded, "num_ctx")
		}
		if req.MaxSteps > 0 {
			parity.Unsupported = []string{"max_steps"}
		}
		slices.Sort(parity.Forwarded)
		slices.Sort(parity.Unsupported)
		out.ParameterParity = parity
	}
	proxy.MergeInto(&out)
	markCutOff(&out, pending)
	return out, nil
}

// manviCLIForwardedEnv is the environment the manvi-cli child gets under
// --forward-provider-credentials, and the names (never values) of the
// variables restored or set on top of childenv.Inherit(), sorted. The runner
// stamps those names into the arm's protocol.
func manviCLIForwardedEnv(req EpisodeRequest) (env []string, names []string) {
	return scopedDriverEnv(req.Provider, req.Model, manviCLIFlagEnv(req))
}

// manviCLIFlagEnv forwards provider, model, effort, and sampling flags from
// EpisodeRequest into the `MANVI_*` environment variables read by `manvi run`.
func manviCLIFlagEnv(req EpisodeRequest) []string {
	var extra []string
	setFlag := func(flagKey, val string) {
		if strings.TrimSpace(val) == "" {
			return
		}
		envKey := "MANVI_" + strings.ToUpper(strings.ReplaceAll(flagKey, ".", "_"))
		extra = append(extra, envKey+"="+val)
	}
	setFlag(flags.HarnessPosture, flags.PostureDev)
	provider := strings.TrimSpace(req.Provider)
	if provider != "" && provider != "replay" {
		setFlag(flags.LLMDefaultProvider, provider)
	}
	if model := strings.TrimSpace(req.Model); model != "" {
		extra = append(extra, "MANVI_MODEL="+model)
		if provider == "local" {
			setFlag(flags.LLMLocalModel, model)
		}
	}
	if req.Effort != "" {
		setFlag(flags.LLMEffort, req.Effort)
	}
	if req.EffortCeiling != "" {
		setFlag(flags.LLMEffortCeiling, req.EffortCeiling)
	}
	if req.CoreToolsOnly {
		setFlag(harnessrun.CoreToolsOnlyKey, "true")
	}
	if req.Seed != nil {
		setFlag(flags.LLMLocalSeed, strconv.Itoa(*req.Seed))
	}
	if req.Temperature != nil {
		setFlag(flags.LLMLocalTemperature, strconv.FormatFloat(*req.Temperature, 'g', -1, 64))
	}
	if req.TopP != nil {
		setFlag(flags.LLMLocalTopP, strconv.FormatFloat(*req.TopP, 'g', -1, 64))
	}
	if req.NumCtx > 0 {
		setFlag(flags.LLMLocalContextWindow, strconv.Itoa(req.NumCtx))
	}
	if req.NumPredict > 0 {
		setFlag(flags.LLMLocalMaxOutputTokens, strconv.Itoa(req.NumPredict))
	}
	if req.Think {
		setFlag(flags.LLMLocalSupportsReasoning, "true")
	}
	baseURL := strings.TrimSpace(req.BaseURL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(req.ResolvedLocal.BaseURL)
	}
	if baseURL != "" {
		switch provider {
		case "xai":
			setFlag(flags.LLMXAIBaseURL, baseURL)
		case "gemini":
			setFlag(flags.LLMGeminiBaseURL, baseURL)
		default:
			setFlag(flags.LLMLocalBaseURL, baseURL)
		}
	}
	return extra
}

func parseManviJSONEvents(ndjson string, out *DriverOutcome) {
	var (
		sawSummary    bool
		summaryEv     ui.Event
		fallbackModel string

		sawToolStart  bool
		toolCalls     int
		sawToolResult bool
		toolErrors    int

		sawStepUsage      bool
		stepCount         int
		stepInputTokens   int
		stepOutputTokens  int
		stepCostNanoUSD   int64
		stepUnpricedSteps int

		sawTurnUsage bool
		turnUsageEv  ui.Event

		sawDecodingDiag  bool
		diagTel          ToolCallTelemetry
		unknownKindSet   = map[string]struct{}{}
		unknownKindsMore int
	)

	scanner := bufio.NewScanner(strings.NewReader(ndjson))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var ev ui.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Kind == "" {
			continue
		}
		switch ev.Kind {
		case ui.KindRunSummary:
			sawSummary = true
			summaryEv = ev
		case ui.KindSessionStart:
			if ev.Model != "" {
				fallbackModel = ev.Model
			}
		case ui.KindToolStart:
			if ev.Agent == "" {
				sawToolStart = true
				toolCalls++
			}
		case ui.KindToolResult:
			if ev.Agent == "" {
				sawToolResult = true
				if ev.IsError {
					toolErrors++
				}
			}
		case ui.KindStepUsage:
			sawStepUsage = true
			if ev.Agent == "" {
				stepCount++
			}
			stepInputTokens += ev.InputTokens
			stepOutputTokens += ev.OutputTokens
			stepCostNanoUSD += ev.CostNanoUSD
			stepUnpricedSteps += ev.UnpricedSteps
		case ui.KindUsage:
			sawTurnUsage = true
			turnUsageEv = ev
		case ui.KindDiagnostic:
			if ev.Agent != "" {
				continue
			}
			switch session.Type(ev.Type) {
			case session.MalformedToolCall:
				sawDecodingDiag = true
				diagTel.MalformedCalls++
				var m session.MalformedCallData
				reason := "malformed"
				if err := json.Unmarshal(ev.Data, &m); err == nil && strings.TrimSpace(m.Reason) != "" {
					reason = strings.TrimSpace(m.Reason)
				}
				if diagTel.MalformedReasons == nil {
					diagTel.MalformedReasons = map[string]int{}
				}
				diagTel.MalformedReasons[reason]++
			case session.MalformedRecovery:
				sawDecodingDiag = true
				var r session.MalformedRecoveryData
				if err := json.Unmarshal(ev.Data, &r); err == nil {
					switch strings.TrimSpace(strings.ToLower(r.Action)) {
					case "narrow_surface", "narrowed", "narrow_tool_surface":
						diagTel.ToolSurfaceNarrowed = true
					case "exhausted", "abort":
						diagTel.MalformedExhausted = true
						if diagTel.MalformedExhaustedReason == "" && r.Reason != "" {
							diagTel.MalformedExhaustedReason = r.Reason
						}
					}
				}
			case session.DecodingCompensated:
				sawDecodingDiag = true
				var d session.DecodingData
				if err := json.Unmarshal(ev.Data, &d); err == nil {
					if d.FallbackFormat != "" {
						diagTel.FallbackParses++
						if diagTel.FallbackFormats == nil {
							diagTel.FallbackFormats = map[string]int{}
						}
						diagTel.FallbackFormats[d.FallbackFormat]++
					}
					if d.ArgumentsRepaired {
						diagTel.ArgumentsRepaired++
					}
					if d.DuplicateIDsRefused {
						diagTel.DuplicateIDsRefused++
					}
					if d.ReasoningReclassified {
						diagTel.ReasoningReclassified++
					}
					if d.PrefillDisproved {
						diagTel.PrefillDisproved++
					}
					for _, k := range d.UnknownKinds {
						if k != "" {
							unknownKindSet[k] = struct{}{}
						}
					}
					unknownKindsMore += d.UnknownKindsMore
				}
			}
		}
	}

	if sawSummary {
		out.Steps = summaryEv.Steps
		out.StepsMissing = false
		out.ToolCalls = summaryEv.ToolCalls
		out.ToolCallsMissing = false
		out.ToolErrors = summaryEv.ToolErrors
		out.ToolErrorsMissing = false
		out.PromptTokens = summaryEv.InputTokens
		out.PromptTokensMissing = false
		out.OutputTokens = summaryEv.OutputTokens
		out.OutputTokensMissing = false
		if summaryEv.UnpricedSteps == 0 || summaryEv.CostNanoUSD > 0 {
			out.CostUSD = float64(summaryEv.CostNanoUSD) / 1e9
			out.CostUSDMissing = false
		}
		if summaryEv.Model != "" {
			out.Model = summaryEv.Model
		} else if fallbackModel != "" {
			out.Model = fallbackModel
		}
		out.Manvi.ToolCalls = ToolCallTelemetry{
			MalformedCalls:           summaryEv.MalformedCalls,
			MalformedExhausted:       summaryEv.MalformedExhausted,
			MalformedExhaustedReason: summaryEv.MalformedExhaustedReason,
			ToolSurfaceNarrowed:      summaryEv.ToolSurfaceNarrowed,
			FallbackParses:           summaryEv.FallbackParses,
			FallbackFormats:          cloneIntMap(summaryEv.FallbackFormats),
			ArgumentsRepaired:        summaryEv.ArgumentsRepaired,
			DuplicateIDsRefused:      summaryEv.DuplicateIDsRefused,
			ReasoningReclassified:    summaryEv.ReasoningReclassified,
			PrefillDisproved:         summaryEv.PrefillDisproved,
			UnknownKinds:             summaryEv.UnknownKinds,
			ExecutionErrors:          summaryEv.ToolErrors,
			Panicked:                 summaryEv.Panicked,
			MalformedReasons:         cloneIntMap(summaryEv.MalformedReasons),
		}
		out.Manvi.Loop.Malformed = summaryEv.MalformedCalls
		out.Manvi.Loop.MalformedExhausted = summaryEv.MalformedExhausted
		out.Manvi.Loop.MalformedExhaustedReason = summaryEv.MalformedExhaustedReason
		out.Manvi.Loop.ToolSurfaceNarrowed = summaryEv.ToolSurfaceNarrowed
		out.Manvi.Loop.Panicked = summaryEv.Panicked
		out.ToolCallTelemetryMissing = false
		return
	}

	if fallbackModel != "" {
		out.Model = fallbackModel
	}
	if sawToolStart {
		out.ToolCalls = toolCalls
		out.ToolCallsMissing = false
	}
	if sawToolResult {
		out.ToolErrors = toolErrors
		out.ToolErrorsMissing = false
	}
	if sawStepUsage {
		if stepCount > 0 {
			out.Steps = stepCount
			out.StepsMissing = false
		}
		if !sawTurnUsage {
			out.PromptTokens = stepInputTokens
			out.PromptTokensMissing = false
			out.OutputTokens = stepOutputTokens
			out.OutputTokensMissing = false
			if stepUnpricedSteps == 0 || stepCostNanoUSD > 0 {
				out.CostUSD = float64(stepCostNanoUSD) / 1e9
				out.CostUSDMissing = false
			}
		}
	}
	if sawTurnUsage {
		out.PromptTokens = turnUsageEv.InputTokens
		out.PromptTokensMissing = false
		out.OutputTokens = turnUsageEv.OutputTokens
		out.OutputTokensMissing = false
		if turnUsageEv.UnpricedSteps == 0 || turnUsageEv.CostNanoUSD > 0 {
			out.CostUSD = float64(turnUsageEv.CostNanoUSD) / 1e9
			out.CostUSDMissing = false
		}
	}
	if sawDecodingDiag {
		diagTel.UnknownKinds = len(unknownKindSet) + unknownKindsMore
		if sawToolResult {
			diagTel.ExecutionErrors = toolErrors
		}
		out.Manvi.ToolCalls = diagTel
		out.ToolCallTelemetryMissing = false
	}
}

func cloneIntMap(src map[string]int) map[string]int {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]int, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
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

func claudeDriverOptions(bin, absSandbox string, req EpisodeRequest) (codingagent.Options, *ParameterParity) {
	maxTurns := req.MaxSteps
	if maxTurns > codingagent.MaxClaudeTurnsBound {
		maxTurns = codingagent.MaxClaudeTurnsBound
	}
	baseURL := effectiveLocalBaseURL(req)
	opts := codingagent.Options{
		Provider:    "claude",
		Program:     bin,
		Cwd:         absSandbox,
		Mode:        "preapproved",
		MaxTurns:    maxTurns,
		Model:       req.Model,
		BaseURL:     baseURL,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Seed:        req.Seed,
	}
	parity := &ParameterParity{
		Forwarded: []string{"json_output"},
	}
	if req.MaxSteps > 0 {
		parity.Forwarded = append(parity.Forwarded, "max_steps")
	}
	if baseURL != "" {
		parity.Forwarded = append(parity.Forwarded, "base_url")
	}
	if req.Temperature != nil {
		parity.Unsupported = append(parity.Unsupported, "temperature")
	}
	if req.TopP != nil {
		parity.Unsupported = append(parity.Unsupported, "top_p")
	}
	if req.Seed != nil {
		parity.Unsupported = append(parity.Unsupported, "seed")
	}
	if req.NumCtx > 0 {
		parity.Unsupported = append(parity.Unsupported, "num_ctx")
	}
	slices.Sort(parity.Forwarded)
	slices.Sort(parity.Unsupported)
	return opts, parity
}

// writeClaudeLocalConfig gives one episode its own Claude Code settings, which allow
// editing files and running commands. Its preapproved mode denies whatever no rule
// allows, and there is nobody to ask. No login is needed for a local model.
func writeClaudeLocalConfig(privateTmpDir string) (string, error) {
	dir := filepath.Join(privateTmpDir, "claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	const settings = `{"permissions":{"allow":["Bash","Edit","Write","NotebookEdit"]}}`
	return dir, os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o600)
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

	opts, parity := claudeDriverOptions(bin, absSandbox, req)

	var (
		proxy *accountingProxy
	)
	if upstream := effectiveLocalBaseURL(req); upstream != "" {
		proxy, err = startAccountingProxy(epCtx, accountingProxyConfig{
			UpstreamBaseURL: upstream,
			MaxSteps:        req.MaxSteps,
			Temperature:     req.Temperature,
			Seed:            req.Seed,
			TopP:            req.TopP,
		})
		if err != nil {
			return DriverOutcome{}, fmt.Errorf("harness claude: %w", err)
		}
		defer func() { _ = proxy.Close() }()
		proxyURL := proxy.URL()
		opts.BaseURL = proxyURL
		if req.PrivateTmpDir != "" {
			cfgDir, err := writeClaudeLocalConfig(req.PrivateTmpDir)
			if err != nil {
				return DriverOutcome{}, fmt.Errorf("harness claude: %w", err)
			}
			opts.ExtraEnv = []string{"CLAUDE_CONFIG_DIR=" + cfgDir}
		}
	}

	started := time.Now()
	sess, err := codingagent.StartClaude(epCtx, opts)
	if err != nil {
		out := newMissingDriverOutcome()
		out.WallS = round1(time.Since(started).Seconds())
		out.ExitCode = 1
		out.Finished = false
		out.StopReason = "start_error"
		out.Errors = []string{truncateErr(err.Error())}
		out.ParameterParity = parity
		proxy.MergeInto(&out)
		return out, nil
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(epCtx); err != nil {
		exit, _ := sess.Close()
		out := newMissingDriverOutcome()
		out.WallS = round1(time.Since(started).Seconds())
		out.ExitCode = nonZeroExit(exit.Code)
		out.Finished = false
		out.StopReason = "init_error"
		out.Errors = []string{truncateErr(err.Error())}
		out.ParameterParity = parity
		proxy.MergeInto(&out)
		return out, nil
	}

	if err := sess.StartTurn(epCtx, buildExternalPrompt(req.Task)); err != nil {
		exit, _ := sess.Close()
		out := newMissingDriverOutcome()
		out.WallS = round1(time.Since(started).Seconds())
		out.ExitCode = nonZeroExit(exit.Code)
		out.Finished = false
		out.StopReason = "turn_start_error"
		out.Errors = []string{truncateErr(err.Error())}
		out.ParameterParity = parity
		proxy.MergeInto(&out)
		return out, nil
	}

	pending := 0
	out, err := drainManagedSession(epCtx, started, req.Model, sess.Effective, sess.Next, sess.Respond, func() (codingagent.Exit, error) {
		pending = proxy.InFlight()
		return sess.Close()
	})
	out.ParameterParity = parity
	if err != nil {
		return out, err
	}
	proxy.MergeInto(&out)
	markCutOff(&out, pending)
	return out, nil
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

func codexDriverOptions(bin, absSandbox string, req EpisodeRequest) (codingagent.Options, *ParameterParity) {
	baseURL := effectiveLocalBaseURL(req)
	opts := codingagent.Options{
		Provider:    "codex",
		Program:     bin,
		Cwd:         absSandbox,
		Mode:        "preapproved",
		MaxTurns:    req.MaxSteps,
		Model:       req.Model,
		BaseURL:     baseURL,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Seed:        req.Seed,
	}
	parity := &ParameterParity{
		Forwarded: []string{"json_output"},
	}
	if req.MaxSteps > 0 {
		// Codex has no step limit of its own; the proxy in front of a local endpoint
		// enforces it, and nothing does for a hosted model.
		parity.Unsupported = append(parity.Unsupported, "max_steps")
	}
	if baseURL != "" {
		parity.Forwarded = append(parity.Forwarded, "base_url")
	}
	if req.Temperature != nil {
		parity.Unsupported = append(parity.Unsupported, "temperature")
	}
	if req.TopP != nil {
		parity.Unsupported = append(parity.Unsupported, "top_p")
	}
	if req.Seed != nil {
		parity.Unsupported = append(parity.Unsupported, "seed")
	}
	if req.NumCtx > 0 {
		parity.Unsupported = append(parity.Unsupported, "num_ctx")
	}
	slices.Sort(parity.Forwarded)
	slices.Sort(parity.Unsupported)
	return opts, parity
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

	opts, parity := codexDriverOptions(bin, absSandbox, req)

	var (
		proxy *accountingProxy
	)
	if upstream := effectiveLocalBaseURL(req); upstream != "" {
		proxy, err = startAccountingProxy(epCtx, accountingProxyConfig{
			UpstreamBaseURL: upstream,
			MaxSteps:        req.MaxSteps,
			Temperature:     req.Temperature,
			Seed:            req.Seed,
			TopP:            req.TopP,
		})
		if err != nil {
			return DriverOutcome{}, fmt.Errorf("harness codex: %w", err)
		}
		defer func() { _ = proxy.Close() }()
		proxyURL := proxy.URL()
		opts.BaseURL = proxyURL
		opts.ExtraEnv = []string{
			"OPENAI_BASE_URL=" + proxyURL,
			"OPENAI_API_BASE=" + proxyURL,
		}
	}

	started := time.Now()
	sess, err := codingagent.StartCodex(epCtx, opts)
	if err != nil {
		out := newMissingDriverOutcome()
		out.WallS = round1(time.Since(started).Seconds())
		out.ExitCode = 1
		out.Finished = false
		out.StopReason = "start_error"
		out.Errors = []string{truncateErr(err.Error())}
		out.ParameterParity = parity
		proxy.MergeInto(&out)
		return out, nil
	}
	defer func() { _, _ = sess.Close() }()

	if err := sess.Initialize(epCtx); err != nil {
		exit, _ := sess.Close()
		out := newMissingDriverOutcome()
		out.WallS = round1(time.Since(started).Seconds())
		out.ExitCode = nonZeroExit(exit.Code)
		out.Finished = false
		out.StopReason = "init_error"
		out.Errors = []string{truncateErr(err.Error())}
		out.ParameterParity = parity
		proxy.MergeInto(&out)
		return out, nil
	}

	if err := sess.StartTurn(epCtx, buildExternalPrompt(req.Task)); err != nil {
		exit, _ := sess.Close()
		out := newMissingDriverOutcome()
		out.WallS = round1(time.Since(started).Seconds())
		out.ExitCode = nonZeroExit(exit.Code)
		out.Finished = false
		out.StopReason = "turn_start_error"
		out.Errors = []string{truncateErr(err.Error())}
		out.ParameterParity = parity
		proxy.MergeInto(&out)
		return out, nil
	}

	pending := 0
	out, err := drainManagedSession(epCtx, started, req.Model, sess.Effective, sess.Next, sess.Respond, func() (codingagent.Exit, error) {
		pending = proxy.InFlight()
		return sess.Close()
	})
	out.ParameterParity = parity
	if err != nil {
		return out, err
	}
	proxy.MergeInto(&out)
	markCutOff(&out, pending)
	return out, nil
}

// stopCutOff marks an episode the benchmark closed while the agent was waiting.
const stopCutOff = "cut_off_error"

// markCutOff records a turn that ended while pending model requests were still
// waiting. They belong to background agents, which plain claude -p waits for; the
// managed session cannot, so closing it cut their work short.
func markCutOff(out *DriverOutcome, pending int) {
	if pending == 0 || !out.Finished {
		return
	}
	out.Finished = false
	out.StopReason = stopCutOff
	out.Errors = appendErrSample(out.Errors, fmt.Sprintf("the benchmark closed the session while %d model request(s) of its background agents were waiting", pending))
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
		sawPromptTokens  bool
		sawOutputTokens  bool
		sawSteps         bool
		sawTools         bool
		sawCostUSD       bool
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
				sawTools = true
			}
		}
		if ev.CostUSD > 0 {
			if ev.CostUSD > costUSD {
				costUSD = ev.CostUSD
			}
			sawCostUSD = true
		}
		if ev.PromptTokens > 0 {
			if ev.PromptTokens > promptTokens {
				promptTokens = ev.PromptTokens
			}
			sawPromptTokens = true
		}
		if ev.OutputTokens > 0 {
			if ev.OutputTokens > outputTokens {
				outputTokens = ev.OutputTokens
			}
			sawOutputTokens = true
		}
		if ev.Steps > 0 {
			if ev.Steps > steps {
				steps = ev.Steps
			}
			sawSteps = true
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
		WallS:               wallS,
		ExitCode:            exitCode,
		Finished:            finished,
		StopReason:          stopReason,
		Steps:               steps,
		StepsMissing:        !sawSteps,
		ToolCalls:           len(seenTools),
		ToolCallsMissing:    !sawTools,
		PromptTokens:        promptTokens,
		PromptTokensMissing: !sawPromptTokens,
		OutputTokens:        outputTokens,
		OutputTokensMissing: !sawOutputTokens,
		CostUSD:             costUSD,
		CostUSDMissing:      !sawCostUSD,
		ToolErrors:          toolErrors,
		ToolErrorsMissing:   !sawTools,
		Errors:              errSamples,
		Model:               model,
		RawOutput:           textBuf.String(),
	}, nil
}

// GenericCLIDriver runs a non-interactive competitor CLI (such as aider, pi,
// opencode, openhands, or swe-agent) via os/exec using childenv.Inherit()
// credential hygiene and process-group teardown. It applies no OS containment
// of its own, so Run refuses it unless the run opted out of containment
// (--allow-uncontained).
type GenericCLIDriver struct {
	DriverName string
	Binary     string
	// VersionArgs prints the version; empty means --version.
	VersionArgs []string
	BuildArgs   func(req EpisodeRequest, prompt string) []string
	// BuildArgsWithCaps, when set, builds CLI arguments using the optional
	// flags discovered by Capability probing and returns effective parameter
	// parity metadata for the episode.
	BuildArgsWithCaps func(req EpisodeRequest, prompt string, caps ProbedCapabilities) ([]string, *ParameterParity)
	// BuildEnv optionally supplies non-credential environment overrides (such as
	// local endpoint base URLs) layered on top of childenv.Inherit(). Any key
	// listed in childenv.Withheld() is dropped so paid provider API keys are
	// never forwarded to third-party drivers.
	BuildEnv func(req EpisodeRequest) []string
	// Capability, when non-nil, runs a bounded help probe during Probe (and
	// defensively before RunEpisode) to verify required non-interactive, model,
	// and local-endpoint CLI flags before executing an episode.
	Capability *CapabilitySpec
	// probed holds what Capability found, so that a run asks once.
	probed *ProbedCapabilities
	// AfterRun, when set, finishes what the harness leaves undone in the sandbox
	// when it is stopped early.
	AfterRun func(ctx context.Context, req EpisodeRequest) error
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
	probe := probeBinary(ctx, d.Binary, d.DriverName, d.VersionArgs...)
	if !probe.Available {
		return probe
	}
	if d.Capability != nil {
		caps, err := probeCapabilities(ctx, probe.Binary, *d.Capability)
		if err != nil {
			return DriverProbe{
				Available: false,
				Binary:    probe.Binary,
				Version:   probe.Version,
				Reason:    err.Error(),
			}
		}
		d.probed = &caps
		if len(caps.Flags) > 0 {
			probe.Capabilities = caps.Flags
		}
	}
	return probe
}

func (d *GenericCLIDriver) RunEpisode(ctx context.Context, req EpisodeRequest) (DriverOutcome, error) {
	if d.Unverified != "" {
		return DriverOutcome{}, fmt.Errorf("harness %s: %s", d.DriverName, d.Unverified)
	}
	bin, err := resolveBinary(d.Binary, d.DriverName)
	if err != nil {
		return DriverOutcome{}, err
	}
	var caps ProbedCapabilities
	if d.probed != nil {
		caps = *d.probed
	} else if d.Capability != nil {
		caps, err = probeCapabilities(ctx, bin, *d.Capability)
		if err != nil {
			return DriverOutcome{}, fmt.Errorf("harness %s: %w", d.DriverName, err)
		}
	}
	proxyReq := req
	var proxy *accountingProxy
	if upstream := effectiveLocalBaseURL(req); upstream != "" {
		proxy, err = startAccountingProxy(ctx, accountingProxyConfig{
			UpstreamBaseURL: upstream,
			MaxSteps:        req.MaxSteps,
			Temperature:     req.Temperature,
			Seed:            req.Seed,
			TopP:            req.TopP,
		})
		if err != nil {
			return DriverOutcome{}, fmt.Errorf("harness %s: %w", d.DriverName, err)
		}
		defer func() { _ = proxy.Close() }() //nolint:contextcheck // shutting down must outlive the episode's own context
		proxyReq.BaseURL = proxy.URL()
		proxyReq.ResolvedLocal.BaseURL = proxy.URL()
	}

	prompt := buildExternalPrompt(proxyReq.Task)
	var (
		args   []string
		parity *ParameterParity
	)
	if d.BuildArgsWithCaps != nil {
		args, parity = d.BuildArgsWithCaps(proxyReq, prompt, caps)
	} else if d.BuildArgs != nil {
		args = d.BuildArgs(proxyReq, prompt)
	} else {
		args = []string{prompt}
	}

	// Third-party CLIs get the same withheld environment as every other child:
	// paid provider API keys are never forwarded. Non-credential local endpoint
	// overrides (e.g. OPENAI_BASE_URL) are layered safely on top of
	// childenv.Inherit() with withheld keys filtered out.
	var env []string
	if d.BuildEnv != nil {
		if extra := d.BuildEnv(proxyReq); len(extra) > 0 {
			env = mergeNonCredentialEnv(childenv.Inherit(), extra)
		}
	}
	res := runSubprocessWithEnv(ctx, bin, args, proxyReq.SandboxDir, proxyReq.Timeout, env)
	pending := 0
	if proxy != nil {
		pending = proxy.CutOffRequests(res.exited)
		_ = proxy.Close() //nolint:contextcheck // shutting down must outlive the episode's own context
	}
	out := newMissingDriverOutcome()
	out.WallS = res.wallS
	out.ExitCode = res.exitCode
	out.Finished = res.exitCode == 0 && !res.timedOut
	out.StopReason = res.stopReason
	out.Model = req.Model
	out.RawOutput = res.stdout
	out.ParameterParity = parity
	if res.errMsg != "" {
		out.Errors = append(out.Errors, res.errMsg)
	}
	if d.AfterRun != nil {
		if err := d.AfterRun(ctx, proxyReq); err != nil {
			out.Errors = append(out.Errors, truncateErr(err.Error()))
		}
	}
	proxy.MergeInto(&out)
	markCutOff(&out, pending)
	if proxy != nil && !res.timedOut && proxy.Snapshot().Steps == 0 {
		// It quit without one model call, typically over a flag or config key this
		// version rejects, and some exit 0: nothing about the task was measured.
		out.StopReason = "start_error"
		out.Finished = false
	}
	parsed := newMissingDriverOutcome()
	parseGenericCLIMetrics(res.stdout, res.stderr, &parsed)
	mergeFallbackOutcome(&out, parsed)
	return out, nil
}

// applySWEAgentPatch applies the patch SWE-agent saved but did not apply. It edits a
// copy in a container and writes back only a patch it submitted itself, so when its
// step limit stops it, its edits exist only in its output folder.
func applySWEAgentPatch(ctx context.Context, req EpisodeRequest) error {
	patches, _ := filepath.Glob(filepath.Join(req.PrivateTmpDir, "swe-agent", "*", "*.patch"))
	if len(patches) != 1 {
		return nil
	}
	info, err := os.Stat(patches[0])
	if err != nil || info.Size() == 0 {
		return err
	}
	if status, err := gitOutput(ctx, req.SandboxDir, "status", "--porcelain"); err != nil || status != "" {
		return err // it applied the patch itself
	}
	// Compiled files the tests left behind come without the content git needs.
	// Nor may git change the line endings the agent wrote.
	if err := runGit(ctx, req.SandboxDir, "-c", "core.autocrlf=false", "apply", "--exclude=*.pyc", patches[0]); err != nil {
		return fmt.Errorf("apply the patch it left behind: %w", err)
	}
	return nil
}

// appendProbedPeerFlags appends probed optional telemetry, step-ceiling, and
// sampling flags to args and returns a ParameterParity summary disclosing which
// requested parameters were forwarded vs unsupported.
func appendProbedPeerFlags(args []string, req EpisodeRequest, caps ProbedCapabilities, configForwarded map[string]bool) ([]string, *ParameterParity) {
	parity := &ParameterParity{}
	if effectiveLocalBaseURL(req) != "" {
		parity.Forwarded = append(parity.Forwarded, "base_url")
	}
	if flag, ok := caps.Flag("json_output"); ok {
		if flag == "--json" {
			args = append(args, "--json")
		} else {
			args = append(args, flag, "json")
		}
		parity.Forwarded = append(parity.Forwarded, "json_output")
	} else {
		parity.Unsupported = append(parity.Unsupported, "json_output")
	}
	if req.MaxSteps > 0 {
		if flag, ok := caps.Flag("max_steps"); ok {
			args = append(args, flag, strconv.Itoa(req.MaxSteps))
			parity.Forwarded = append(parity.Forwarded, "max_steps")
		} else if configForwarded["max_steps"] {
			parity.Forwarded = append(parity.Forwarded, "max_steps")
		} else {
			parity.Unsupported = append(parity.Unsupported, "max_steps")
		}
	}
	if req.Temperature != nil {
		if flag, ok := caps.Flag("temperature"); ok {
			args = append(args, flag, strconv.FormatFloat(*req.Temperature, 'g', -1, 64))
			parity.Forwarded = append(parity.Forwarded, "temperature")
		} else if configForwarded["temperature"] {
			parity.Forwarded = append(parity.Forwarded, "temperature")
		} else {
			parity.Unsupported = append(parity.Unsupported, "temperature")
		}
	}
	if req.TopP != nil {
		if flag, ok := caps.Flag("top_p"); ok {
			args = append(args, flag, strconv.FormatFloat(*req.TopP, 'g', -1, 64))
			parity.Forwarded = append(parity.Forwarded, "top_p")
		} else if configForwarded["top_p"] {
			parity.Forwarded = append(parity.Forwarded, "top_p")
		} else {
			parity.Unsupported = append(parity.Unsupported, "top_p")
		}
	}
	if req.Seed != nil {
		if flag, ok := caps.Flag("seed"); ok {
			args = append(args, flag, strconv.Itoa(*req.Seed))
			parity.Forwarded = append(parity.Forwarded, "seed")
		} else if configForwarded["seed"] {
			parity.Forwarded = append(parity.Forwarded, "seed")
		} else {
			parity.Unsupported = append(parity.Unsupported, "seed")
		}
	}
	if req.NumCtx > 0 {
		if flag, ok := caps.Flag("num_ctx"); ok {
			args = append(args, flag, strconv.Itoa(req.NumCtx))
			parity.Forwarded = append(parity.Forwarded, "num_ctx")
		} else if configForwarded["num_ctx"] {
			parity.Forwarded = append(parity.Forwarded, "num_ctx")
		} else {
			parity.Unsupported = append(parity.Unsupported, "num_ctx")
		}
	}
	slices.Sort(parity.Forwarded)
	slices.Sort(parity.Unsupported)
	return args, parity
}

var (
	aiderTokensRe    = regexp.MustCompile(`(?i)tokens:\s*([0-9][0-9.,]*[km]?)\s+sent,\s*([0-9][0-9.,]*[km]?)\s+received`)
	aiderCostRe      = regexp.MustCompile(`(?i)cost:[^\n]*\$([0-9]+(?:\.[0-9]+)?)\s+session`)
	aiderMsgCost     = regexp.MustCompile(`(?i)cost:\s*\$([0-9]+(?:\.[0-9]+)?)`)
	textPromptRe     = regexp.MustCompile(`(?i)(?:prompt|input)[ _]tokens\s*[:=]\s*([0-9][0-9.,]*[km]?)`)
	textOutputRe     = regexp.MustCompile(`(?i)output[ _]tokens\s*[:=]\s*([0-9][0-9.,]*[km]?)`)
	textStepsRe      = regexp.MustCompile(`(?i)\b(?:steps|turns|num_turns)\s*[:=]\s*([0-9]+)`)
	textToolCallsRe  = regexp.MustCompile(`(?i)\btool[ _]calls?\s*[:=]\s*([0-9]+)`)
	textToolErrorsRe = regexp.MustCompile(`(?i)\btool[ _]errors?\s*[:=]\s*([0-9]+)`)
)

func parseScaledTokenCount(raw string) (int, bool) {
	s := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, ",", "")))
	if s == "" {
		return 0, false
	}
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mult = 1000.0
		s = strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult = 1_000_000.0
		s = strings.TrimSuffix(s, "m")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return int(v*mult + 0.5), true
}

// parseGenericCLIMetrics extracts available token, step, tool-call, tool-error,
// and cost telemetry from stdout/stderr emitted by generic external CLIs (such
// as aider, pi, opencode, openhands, or swe-agent). Any metric not observed in
// the output remains marked *Missing so episode rows distinguish unrecorded
// telemetry (JSON null) from a measured zero.
func parseGenericCLIMetrics(stdout, stderr string, out *DriverOutcome) {
	combined := stdout
	if stderr != "" {
		if combined != "" {
			combined += "\n"
		}
		combined += stderr
	}
	if strings.TrimSpace(combined) == "" {
		return
	}

	// 1. Check for JSON/NDJSON telemetry lines, tracking both explicit summary
	// fields and per-event tool/step/usage accumulators.
	var (
		evPromptTokens   int
		evOutputTokens   int
		evSteps          int
		evToolCalls      int
		evToolErrors     int
		evCostUSD        float64
		sawEvPrompt      bool
		sawEvOutput      bool
		sawEvSteps       bool
		sawEvToolCalls   bool
		sawEvToolResults bool
		sawEvCost        bool
	)
	scanner := bufio.NewScanner(strings.NewReader(combined))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			continue
		}
		evType := strings.ToLower(strings.TrimSpace(firstJSONString(obj, "type", "event", "kind")))

		// Count tool-call and tool-error events in NDJSON streams.
		switch evType {
		case "tool_use", "tool_call", "tool_start", "tool_execution_start", "tool.call":
			sawEvToolCalls = true
			evToolCalls++
			if part, ok := obj["part"].(map[string]any); ok {
				if state, ok := part["state"].(map[string]any); ok {
					st := strings.ToLower(strings.TrimSpace(asString(state["status"])))
					if st != "" {
						sawEvToolResults = true
						if st == "error" || st == "failed" || st == "denied" {
							evToolErrors++
						}
					}
				}
			}
		case "tool_result", "tool_execution_end", "tool_end", "tool.result", "tool_error", "observation", "observationevent", "agenterrorevent":
			sawEvToolResults = true
			// OpenHands nests the result and its error flag.
			nested, _ := obj["observation"].(map[string]any)
			if evType == "agenterrorevent" || isJSONToolErrorEvent(obj, evType) || isJSONToolErrorEvent(nested, evType) {
				evToolErrors++
			}
		}

		// OpenAI-style assistant message with a tool_calls array.
		if arr, ok := obj["tool_calls"].([]any); ok && len(arr) > 0 {
			sawEvToolCalls = true
			evToolCalls += len(arr)
		}
		if msg, ok := obj["message"].(map[string]any); ok {
			if arr, ok := msg["tool_calls"].([]any); ok && len(arr) > 0 {
				sawEvToolCalls = true
				evToolCalls += len(arr)
			}
		}

		// Accumulate per-step usage/cost events (e.g. opencode step_finish, pi message_end).
		isStepEvent := evType == "step_finish" || evType == "turn_end"
		if evType == "message_end" {
			if msg, ok := obj["message"].(map[string]any); ok {
				if strings.EqualFold(strings.TrimSpace(asString(msg["role"])), "assistant") {
					isStepEvent = true
				}
			}
		}
		if isStepEvent {
			sawEvSteps = true
			evSteps++
			if pt, ok := extractNestedInt(obj, "prompt_tokens", "input_tokens", "input", "tokens_sent"); ok {
				evPromptTokens += pt
				sawEvPrompt = true
			}
			if ot, ok := extractNestedInt(obj, "output_tokens", "completion_tokens", "output", "tokens_received"); ok {
				evOutputTokens += ot
				sawEvOutput = true
			}
			if c, ok := extractNestedCost(obj); ok {
				evCostUSD += c
				sawEvCost = true
			}
			continue
		}

		// Summary or standalone metric JSON objects.
		applyJSONMetrics(obj, out)
		for _, subKey := range []string{"usage", "tokens", "metrics", "stats", "info"} {
			if sub, ok := obj[subKey].(map[string]any); ok {
				applyJSONMetrics(sub, out)
				if ms, ok := sub["model_stats"].(map[string]any); ok {
					applyJSONMetrics(ms, out)
				}
			}
		}
	}

	if out.PromptTokensMissing && sawEvPrompt {
		out.PromptTokens = evPromptTokens
		out.PromptTokensMissing = false
	}
	if out.OutputTokensMissing && sawEvOutput {
		out.OutputTokens = evOutputTokens
		out.OutputTokensMissing = false
	}
	if out.StepsMissing && sawEvSteps {
		out.Steps = evSteps
		out.StepsMissing = false
	}
	if out.ToolCallsMissing && sawEvToolCalls {
		out.ToolCalls = evToolCalls
		out.ToolCallsMissing = false
	}
	if out.ToolErrorsMissing && sawEvToolResults {
		out.ToolErrors = evToolErrors
		out.ToolErrorsMissing = false
	}
	if out.CostUSDMissing && sawEvCost {
		out.CostUSD = evCostUSD
		out.CostUSDMissing = false
	}

	// 2. Check for aider-style summary lines: "Tokens: 1.2k sent, 345 received. Cost: $0.01 message, $0.02 session."
	if matches := aiderTokensRe.FindAllStringSubmatch(combined, -1); len(matches) > 0 {
		last := matches[len(matches)-1]
		if pt, ok := parseScaledTokenCount(last[1]); ok {
			out.PromptTokens = pt
			out.PromptTokensMissing = false
		}
		if ot, ok := parseScaledTokenCount(last[2]); ok {
			out.OutputTokens = ot
			out.OutputTokensMissing = false
		}
	}
	if matches := aiderCostRe.FindAllStringSubmatch(combined, -1); len(matches) > 0 {
		if c, err := strconv.ParseFloat(matches[len(matches)-1][1], 64); err == nil && c >= 0 {
			if out.CostUSDMissing || c > out.CostUSD {
				out.CostUSD = c
			}
			out.CostUSDMissing = false
		}
	} else if matches := aiderMsgCost.FindAllStringSubmatch(combined, -1); len(matches) > 0 {
		if c, err := strconv.ParseFloat(matches[len(matches)-1][1], 64); err == nil && c >= 0 {
			if out.CostUSDMissing || c > out.CostUSD {
				out.CostUSD = c
			}
			out.CostUSDMissing = false
		}
	}

	// 3. Fallback plain-text key-value lines.
	if out.PromptTokensMissing {
		if m := textPromptRe.FindAllStringSubmatch(combined, -1); len(m) > 0 {
			if pt, ok := parseScaledTokenCount(m[len(m)-1][1]); ok {
				out.PromptTokens = pt
				out.PromptTokensMissing = false
			}
		}
	}
	if out.OutputTokensMissing {
		if m := textOutputRe.FindAllStringSubmatch(combined, -1); len(m) > 0 {
			if ot, ok := parseScaledTokenCount(m[len(m)-1][1]); ok {
				out.OutputTokens = ot
				out.OutputTokensMissing = false
			}
		}
	}
	if out.StepsMissing {
		if m := textStepsRe.FindAllStringSubmatch(combined, -1); len(m) > 0 {
			if st, err := strconv.Atoi(m[len(m)-1][1]); err == nil && st >= 0 {
				out.Steps = st
				out.StepsMissing = false
			}
		}
	}
	if out.ToolCallsMissing {
		if m := textToolCallsRe.FindAllStringSubmatch(combined, -1); len(m) > 0 {
			if tc, err := strconv.Atoi(m[len(m)-1][1]); err == nil && tc >= 0 {
				out.ToolCalls = tc
				out.ToolCallsMissing = false
			}
		}
	}
	if out.ToolErrorsMissing {
		if m := textToolErrorsRe.FindAllStringSubmatch(combined, -1); len(m) > 0 {
			if te, err := strconv.Atoi(m[len(m)-1][1]); err == nil && te >= 0 {
				out.ToolErrors = te
				out.ToolErrorsMissing = false
			}
		}
	}
}

func firstJSONString(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := obj[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func isJSONToolErrorEvent(obj map[string]any, evType string) bool {
	if evType == "tool_error" {
		return true
	}
	for _, k := range []string{"isError", "is_error"} {
		if b, ok := obj[k].(bool); ok && b {
			return true
		}
	}
	if errVal, ok := obj["error"]; ok && errVal != nil {
		switch e := errVal.(type) {
		case bool:
			if e {
				return true
			}
		case string:
			if strings.TrimSpace(e) != "" {
				return true
			}
		default:
			return true
		}
	}
	st := strings.ToLower(strings.TrimSpace(asString(obj["status"])))
	if st == "error" || st == "failed" || st == "denied" {
		return true
	}
	if ec, ok := obj["exit_code"]; ok && ec != nil {
		if n, ok := asJSONInt(ec); ok && n != 0 {
			return true
		}
	}
	return false
}

func asJSONInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
		return int(n), true
	default:
		return 0, false
	}
}

func extractNestedInt(obj map[string]any, keys ...string) (int, bool) {
	candidates := []map[string]any{obj}
	for _, k := range []string{"usage", "tokens", "part", "message", "metrics", "stats", "info"} {
		if sub, ok := obj[k].(map[string]any); ok {
			candidates = append(candidates, sub)
			for _, nested := range []string{"usage", "tokens", "model_stats"} {
				if deep, ok := sub[nested].(map[string]any); ok {
					candidates = append(candidates, deep)
				}
			}
		}
	}
	for _, m := range candidates {
		for _, k := range keys {
			if v, ok := m[k]; ok && v != nil {
				if n, ok := asJSONInt(v); ok && n >= 0 {
					return n, true
				}
			}
		}
	}
	return 0, false
}

func extractNestedCost(obj map[string]any) (float64, bool) {
	candidates := []map[string]any{obj}
	for _, k := range []string{"usage", "part", "message", "metrics", "stats", "info"} {
		if sub, ok := obj[k].(map[string]any); ok {
			candidates = append(candidates, sub)
			for _, nested := range []string{"usage", "model_stats"} {
				if deep, ok := sub[nested].(map[string]any); ok {
					candidates = append(candidates, deep)
				}
			}
		}
	}
	for _, m := range candidates {
		for _, k := range []string{"total_cost_usd", "cost_usd", "accumulated_cost", "instance_cost", "cost"} {
			v, ok := m[k]
			if !ok || v == nil {
				continue
			}
			if c, ok := asFiniteFloat(v); ok && c >= 0 {
				return c, true
			}
			if cm, ok := v.(map[string]any); ok {
				if c, ok := asFiniteFloat(cm["total"]); ok && c >= 0 {
					return c, true
				}
			}
		}
	}
	return 0, false
}

func applyJSONMetrics(obj map[string]any, out *DriverOutcome) {
	for _, key := range []string{"prompt_tokens", "input_tokens", "tokens_sent"} {
		if v, ok := obj[key]; ok && v != nil {
			if n, ok := asJSONInt(v); ok && n >= 0 {
				out.PromptTokens = n
				out.PromptTokensMissing = false
			}
		}
	}
	for _, key := range []string{"output_tokens", "completion_tokens", "tokens_received"} {
		if v, ok := obj[key]; ok && v != nil {
			if n, ok := asJSONInt(v); ok && n >= 0 {
				out.OutputTokens = n
				out.OutputTokensMissing = false
			}
		}
	}
	for _, key := range []string{"steps", "num_turns", "turns", "api_calls", "iterations"} {
		if v, ok := obj[key]; ok && v != nil {
			if n, ok := asJSONInt(v); ok && n >= 0 {
				out.Steps = n
				out.StepsMissing = false
			}
		}
	}
	for _, key := range []string{"total_cost_usd", "cost_usd", "accumulated_cost", "instance_cost"} {
		if v, ok := obj[key]; ok && v != nil {
			if c, ok := asFiniteFloat(v); ok && c >= 0 {
				if out.CostUSDMissing || c > out.CostUSD {
					out.CostUSD = c
				}
				out.CostUSDMissing = false
			}
		}
	}
	if v, ok := obj["tool_calls"]; ok && v != nil {
		if n, ok := asJSONInt(v); ok && n >= 0 {
			out.ToolCalls = n
			out.ToolCallsMissing = false
		}
	}
	if v, ok := obj["tool_errors"]; ok && v != nil {
		if n, ok := asJSONInt(v); ok && n >= 0 {
			out.ToolErrors = n
			out.ToolErrorsMissing = false
		}
	}
}

// scopedProviderEnvNames returns the minimal set of provider credential
// environment variable names needed by an external benchmark driver for the
// given provider or model. Returns nil for offline/replay or unknown providers
// so unrelated keys remain withheld by childenv.Inherit().
func scopedProviderEnvNames(provider, model string) []string {
	p := strings.ToLower(strings.TrimSpace(provider))
	m := strings.ToLower(strings.TrimSpace(model))
	if p == "replay" {
		return nil
	}
	if p == "" {
		switch {
		case strings.Contains(m, "claude") || strings.HasPrefix(m, "anthropic/"):
			p = "anthropic"
		case strings.HasPrefix(m, "openai/") || strings.HasPrefix(m, "gpt-") ||
			strings.HasPrefix(m, "o1") || strings.HasPrefix(m, "o3") ||
			strings.HasPrefix(m, "o4") || strings.Contains(m, "codex"):
			p = "openai"
		case strings.Contains(m, "gemini") || strings.HasPrefix(m, "google/"):
			p = "gemini"
		case strings.Contains(m, "grok") || strings.HasPrefix(m, "xai/"):
			p = "xai"
		case strings.HasPrefix(m, "bedrock/"):
			p = "bedrock"
		}
	}
	switch p {
	case "anthropic":
		return []string{"ANTHROPIC_API_KEY", credentials.AnthropicWorkspaceEnv}
	case "openai":
		return []string{"OPENAI_API_KEY"}
	case "gemini":
		return []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}
	case "xai":
		return []string{"XAI_API_KEY", "GROK_API_KEY"}
	case "local":
		return []string{"LOCAL_API_KEY", "OPENAI_API_KEY"}
	case "bedrock":
		return []string{"AWS_BEARER_TOKEN_BEDROCK", "AWS_SECRET_ACCESS_KEY", "AWS_ACCESS_KEY_ID", "AWS_PROFILE", "AWS_REGION"}
	default:
		return nil
	}
}

// scopedDriverEnv builds the subprocess environment for the `manvi-cli`
// driver under --forward-provider-credentials, starting from
// childenv.Inherit() (so unrelated provider credentials stay withheld),
// selectively restoring only the credential variables for the active
// provider/model, and applying extra overrides (e.g. MANVI_* flags). It also
// returns the sorted names of the variables it restored or set. Third-party
// drivers (aider, pi) never get it: they run on childenv.Inherit() alone.
func scopedDriverEnv(provider, model string, extra []string) ([]string, []string) {
	base := childenv.Inherit()
	override := make(map[string]string, len(extra)+4)
	var order, names []string
	add := func(k, v string) {
		key := childenv.Key(k)
		if _, exists := override[key]; !exists {
			order = append(order, key)
			names = append(names, k)
		}
		override[key] = k + "=" + v
	}
	for _, name := range scopedProviderEnvNames(provider, model) {
		if val, ok := os.LookupEnv(name); ok && strings.TrimSpace(val) != "" {
			add(name, val)
		}
	}
	for _, kv := range extra {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		add(k, v)
	}
	slices.Sort(names)
	if len(override) == 0 {
		return base, names
	}
	env := make([]string, 0, len(base)+len(override))
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		if _, replaced := override[childenv.Key(k)]; replaced {
			continue
		}
		env = append(env, entry)
	}
	for _, key := range order {
		env = append(env, override[key])
	}
	return env, names
}

type subprocessResult struct {
	wallS      float64
	exitCode   int
	timedOut   bool
	stopReason string
	stdout     string
	stderr     string
	errMsg     string
	// exited is when the program ended, before what it left behind was killed.
	exited time.Time
}

func runSubprocess(ctx context.Context, bin string, args []string, cwd string, timeout time.Duration) subprocessResult {
	return runSubprocessWithEnv(ctx, bin, args, cwd, timeout, nil)
}

func runSubprocessWithEnv(ctx context.Context, bin string, args []string, cwd string, timeout time.Duration, env []string) subprocessResult {
	epCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(epCtx, bin, args...) //nolint:gosec // driver binary and args are operator-configured benchmark targets
	cmd.Dir = cwd
	if env != nil {
		cmd.Env = env
	} else {
		cmd.Env = childenv.Inherit()
	}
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
	tree, err := proctree.Start(cmd)
	if err != nil {
		return subprocessResult{
			wallS:      round1(time.Since(started).Seconds()),
			exitCode:   1,
			stopReason: "start_error",
			errMsg:     truncateErr(err.Error()),
		}
	}
	defer tree.Close()

	var stdoutBuf, stderrBuf bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&stdoutBuf, io.LimitReader(stdoutPipe, maxDriverOutputBytes))
		close(outDone)
	}()
	_, _ = io.Copy(&stderrBuf, io.LimitReader(stderrPipe, maxDriverOutputBytes))
	<-outDone

	waitErr := cmd.Wait()
	exited := time.Now()
	// Always tear down any surviving child processes.
	tree.Kill()

	wallS := round1(time.Since(started).Seconds())
	res := subprocessResult{
		wallS:  wallS,
		stdout: stdoutBuf.String(),
		stderr: stderrBuf.String(),
		exited: exited,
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
func probeBinary(ctx context.Context, configured, fallback string, versionArgs ...string) DriverProbe {
	resolved, err := resolveBinary(configured, fallback)
	if err != nil {
		target := strings.TrimSpace(configured)
		if target == "" {
			target = fallback
		}
		return DriverProbe{Available: false, Binary: target, Reason: err.Error()}
	}
	version, err := probeVersion(ctx, resolved, versionArgs)
	if err != nil {
		return DriverProbe{Available: false, Binary: resolved, Reason: err.Error()}
	}
	return DriverProbe{Available: true, Binary: resolved, Version: version}
}

// probeVersion runs "<bin> --version", or bin with args when given, from the system temp directory (never a
// task sandbox or this checkout) with the scrubbed child environment and
// returns the first non-empty line it printed.
func probeVersion(ctx context.Context, bin string, args []string) (string, error) {
	if len(args) == 0 {
		args = []string{"--version"}
	}
	shown := strings.Join(args, " ")
	res := runSubprocess(ctx, bin, args, os.TempDir(), versionProbeTimeout)
	if res.exitCode != 0 {
		detail := res.errMsg
		if detail == "" {
			detail = res.stopReason
		}
		return "", fmt.Errorf("version probe %q %s failed (exit %d): %s", bin, shown, res.exitCode, detail)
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
	return "", fmt.Errorf("version probe %q %s printed nothing", bin, shown)
}

// effectiveLocalBaseURL returns the configured local endpoint URL from the
// request, preferring an explicit req.BaseURL over auto-discovered ResolvedLocal.
func effectiveLocalBaseURL(req EpisodeRequest) string {
	if b := strings.TrimSpace(req.BaseURL); b != "" {
		return b
	}
	return strings.TrimSpace(req.ResolvedLocal.BaseURL)
}

// buildOpencodeConfigContent returns the JSON payload for OPENCODE_CONFIG_CONTENT
// configuring an OpenAI-compatible "local" provider pointing at baseURL so
// opencode-ai v1.19.6+ targets the local endpoint without a --base-url CLI flag.
func buildOpencodeConfigContent(baseURL, model string, numCtx int) (string, error) {
	url := strings.TrimSpace(baseURL)
	if url == "" {
		return "", nil
	}
	modelID := strings.TrimSpace(model)
	modelID = strings.TrimPrefix(modelID, "local/")
	if modelID == "" {
		modelID = "local"
	}
	entry := map[string]any{"name": modelID}
	if numCtx > 0 {
		// Both are required once limit is present.
		entry["limit"] = map[string]any{"context": numCtx, "output": min(numCtx/4, 32000)}
	}
	payload := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"local": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "Local",
				"options": map[string]any{
					"baseURL": url,
					"apiKey":  "local",
				},
				"models": map[string]any{
					modelID: entry,
				},
			},
		},
		"model": "local/" + modelID,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// writePiLocalConfig writes an ephemeral models.json inside <privateTmpDir>/pi-agent
// so @mariozechner/pi-coding-agent targets the local OpenAI-compatible endpoint
// with matched sampling parameters without requiring a manual ~/.pi/agent/models.json
// file or forwarding host keys.
func writePiLocalConfig(privateTmpDir, baseURL, model string, temperature, topP *float64, seed *int, numCtx int) (string, error) {
	root := strings.TrimSpace(privateTmpDir)
	if root == "" {
		return "", nil
	}
	cfgDir := filepath.Join(root, "pi-agent")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		return "", err
	}
	modelID := strings.TrimSpace(model)
	if modelID == "" {
		modelID = "local"
	}
	modelEntry := map[string]any{"id": modelID}
	if temperature != nil {
		modelEntry["temperature"] = *temperature
	}
	if topP != nil {
		modelEntry["topP"] = *topP
	}
	if seed != nil {
		modelEntry["seed"] = *seed
	}
	if numCtx > 0 {
		modelEntry["contextWindow"] = numCtx
	}
	payload := map[string]any{
		"providers": map[string]any{
			"local": map[string]any{
				"baseUrl": baseURL,
				"api":     "openai-completions",
				"apiKey":  "local",
				"models":  []map[string]any{modelEntry},
			},
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "models.json"), raw, 0o600); err != nil {
		return "", err
	}
	return cfgDir, nil
}

// mergeNonCredentialEnv layers extra KEY=VALUE entries on top of base (which
// should come from childenv.Inherit()), dropping any key listed in
// childenv.Withheld() so paid provider credentials can never be injected.
func mergeNonCredentialEnv(base, extra []string) []string {
	withheld := make(map[string]struct{}, len(childenv.Withheld()))
	for _, k := range childenv.Withheld() {
		withheld[childenv.Key(k)] = struct{}{}
	}
	override := make(map[string]string, len(extra))
	var order []string
	for _, kv := range extra {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			continue
		}
		folded := childenv.Key(k)
		if _, banned := withheld[folded]; banned {
			continue
		}
		if _, exists := override[folded]; !exists {
			order = append(order, folded)
		}
		override[folded] = kv
	}
	if len(override) == 0 {
		return base
	}
	env := make([]string, 0, len(base)+len(override))
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		if _, replaced := override[childenv.Key(k)]; replaced {
			continue
		}
		env = append(env, entry)
	}
	for _, key := range order {
		env = append(env, override[key])
	}
	return env
}

// probeCapabilities runs a bounded help command (<bin> <spec.HelpArgs...>) from
// the system temp directory with the scrubbed child environment, verifies that
// every required flag group appears in the help output, and records any matched
// optional capability flags in ProbedCapabilities.
func probeCapabilities(ctx context.Context, bin string, spec CapabilitySpec) (ProbedCapabilities, error) {
	helpArgs := spec.HelpArgs
	if len(helpArgs) == 0 {
		helpArgs = []string{"--help"}
	}
	res := runSubprocess(ctx, bin, helpArgs, os.TempDir(), versionProbeTimeout)
	if res.exitCode != 0 {
		detail := res.errMsg
		if detail == "" {
			detail = res.stopReason
		}
		return ProbedCapabilities{}, fmt.Errorf("capability probe %q %s failed (exit %d): %s",
			bin, strings.Join(helpArgs, " "), res.exitCode, detail)
	}
	combined := res.stdout
	if res.stderr != "" {
		if combined != "" {
			combined += "\n"
		}
		combined += res.stderr
	}
	var missing []string
	for _, group := range spec.RequiredTokens {
		matched := false
		for _, tok := range group {
			if containsFlagToken(combined, tok) {
				matched = true
				break
			}
		}
		if !matched && len(group) > 0 {
			missing = append(missing, strings.Join(group, "/"))
		}
	}
	if len(missing) > 0 {
		return ProbedCapabilities{}, fmt.Errorf("capability probe %q %s missing required flags: %s",
			bin, strings.Join(helpArgs, " "), strings.Join(missing, ", "))
	}
	var caps ProbedCapabilities
	if len(spec.OptionalTokens) > 0 {
		found := make(map[string]string, len(spec.OptionalTokens))
		for key, candidates := range spec.OptionalTokens {
			for _, tok := range candidates {
				if containsFlagToken(combined, tok) {
					found[key] = tok
					break
				}
			}
		}
		if len(found) > 0 {
			caps.Flags = found
		}
	}
	return caps, nil
}

// containsFlagToken reports whether tok appears in helpText as a standalone CLI
// flag/token (not as a prefix of a longer flag like "--model-dir").
func containsFlagToken(helpText, tok string) bool {
	if tok == "" {
		return false
	}
	isIdentChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
			(b >= '0' && b <= '9') || b == '-' || b == '_' || b == '.'
	}
	for start := 0; start < len(helpText); {
		idx := strings.Index(helpText[start:], tok)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(tok)
		leftOK := pos == 0 || !isIdentChar(helpText[pos-1])
		rightOK := end == len(helpText) || !isIdentChar(helpText[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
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
	if len(s) > 1000 {
		return s[:1000]
	}
	return s
}
