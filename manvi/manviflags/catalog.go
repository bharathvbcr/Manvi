// Package manviflags defines Manvi's runtime, LLM, MCP, and orchestration flag
// catalog on top of DevCouncil's shared *flags.Registry engine.
package manviflags

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// EnvPrefix namespaces every variable Manvi reads. LegacyEnvPrefix is what it
// was before the harness was named manvi.
const (
	EnvPrefix       = "MANVI_"
	LegacyEnvPrefix = "DEVHARNESS_"
)

// Flag keys Manvi defines on top of DevCouncil's shared gate, policy, and
// grants catalog. Referencing a flag by constant rather than by string literal
// means a rename is a compile error instead of a silent default.
const (
	// HarnessInitEnabled governs whether an invocation scaffolds the repository
	// it is standing in before it does anything else.
	HarnessInitEnabled = "harness.init.enabled"

	// Orchestration.
	AgentsMaxSpawnDepth     = "agents.max_spawn_depth"
	AgentsMaxFanout         = "agents.max_fanout"
	SubagentsDynamicEnabled = "subagents.dynamic.enabled"

	// MCP & Open Plugins.
	MCPEnabled = "mcp.enabled"
	MCPConfig  = "mcp.config"

	// Pair programming.
	PairQuestionsEnabled = "pair.questions.enabled"

	// MaxSteps bounds one turn. Undotted and top-level, unlike every key
	// around it, because EnvKey derives the environment variable from the key
	// and this setting has always been read from MANVI_MAX_STEPS.
	MaxSteps = "max_steps"

	// Providers. Model IDs are deliberately not defaulted here — they must be
	// read from each vendor's current documentation, not from memory.
	LLMDefaultProvider = "llm.provider.default"
	LLMXAIBaseURL      = "llm.xai.base_url"
	LLMGeminiBaseURL   = "llm.gemini.base_url"
	LLMLocalBaseURL    = "llm.local.base_url"

	// The local adapter's declared dimensions.
	LLMLocalModel             = "llm.local.model"
	LLMLocalContextWindow     = "llm.local.context_window"
	LLMLocalMaxOutputTokens   = "llm.local.max_output_tokens"
	LLMLocalSupportsTools     = "llm.local.supports_tools"
	LLMLocalSupportsReasoning = "llm.local.supports_reasoning"
	LLMLocalAssumeModelServed = "llm.local.assume_model_served"
	LLMLocalTemperature       = "llm.local.temperature"
	LLMLocalTopP              = "llm.local.top_p"
	LLMLocalMinP              = "llm.local.min_p"
	LLMLocalRepetitionPenalty = "llm.local.repetition_penalty"
	LLMLocalStop              = "llm.local.stop"
	LLMLocalTopK              = "llm.local.top_k"
	LLMLocalPresencePenalty   = "llm.local.presence_penalty"
	LLMLocalFrequencyPenalty  = "llm.local.frequency_penalty"
	LLMLocalSeed              = "llm.local.seed"
	LLMLocalTrustDeclared     = "llm.local.trust_declared_context"
	LLMLocalStallTimeout      = "llm.local.stall_timeout"
	LLMLocalAssumePrefill     = "llm.local.assume_reasoning_prefill"
	LLMLocalCoreToolsOnly     = "llm.local.core_tools_only"
	LLMLocalDynamicTools      = "llm.local.dynamic_tools"
	LLMLocalGuidanceRouter    = "llm.local.guidance_router"

	// LLMEffort is the reasoning tier sent with every request, in each
	// provider's own field: Gemini's generation_config.thinking_level,
	// Anthropic's output_config.effort, xAI's reasoning_effort.
	LLMEffort = "llm.effort"

	// LLMEffortCeiling is how far the agent loop may raise LLMEffort within a
	// single turn when that turn stops making progress. Empty never raises it.
	LLMEffortCeiling = "llm.effort.max"

	// Session log.
	LogModelVisibleAssert = "log.model_visible_assert"
)

// The delegation bounds, next to the Defs that enforce them.
const (
	DefaultAgentsMaxSpawnDepth = 2
	MaxAgentsMaxSpawnDepth     = 8
	DefaultAgentsMaxFanout     = 8
	MaxAgentsMaxFanout         = 32
)

// DefaultMaxSteps is the shipped step ceiling, and the value cmd/manvi falls
// back to when the resolved one is unusable.
const DefaultMaxSteps = 500

// EnvKey is the Manvi environment variable that sets a flag: policy.file.mode
// is read from MANVI_POLICY_FILE_MODE.
func EnvKey(key string) string {
	return flags.EnvKeyFor(EnvPrefix, key)
}

// StaleEnv reports variables in environ that still carry LegacyEnvPrefix
// (DEVHARNESS_), pairing each with its MANVI_ replacement.
func StaleEnv(environ []string) []flags.Rename {
	return flags.StaleEnvFor(environ, EnvPrefix, LegacyEnvPrefix)
}

// retirements is every Manvi key removed from the catalogue.
var retirements = []flags.Retirement{
	{
		Key: "llm.provider.anthropic.enabled",
		Why: "it was never read; llm.provider.default chooses the adapter and the credential decides whether it is usable",
	},
	{
		Key: "llm.provider.gemini.enabled",
		Why: "it was never read; llm.provider.default chooses the adapter and the credential decides whether it is usable",
	},
	{
		Key: "llm.provider.xai.enabled",
		Why: "it was never read; llm.provider.default chooses the adapter and the credential decides whether it is usable",
	},
	{
		Key: "llm.provider.local.enabled",
		Why: "it was never read; llm.provider.default chooses the adapter, and setting it to 'local' is what runs a local server",
	},
	{
		Key: "devcouncil.surface",
		Why: "the migration it rolled back is finished; there is no Python CLI to bridge to, and every tool is native",
	},
	{
		Key: "codeintel.engine",
		Why: "there is one engine — the devmap Rust binary; which path executed is already reported on each navigation answer",
	},
	{
		Key: "verify.diff_coverage.enforce",
		Why: "it was never read; the diff↔coverage gate runs in dcverify, and the gap it produces is non-blocking by construction in verify/rigor.go — no code path consults this key to decide otherwise",
	},
	{
		Key: "verify.rigor.enabled",
		Why: "it was never read; stub and effort detection run in dcverify, which verify.Run spawns whenever the binary is present — reaching those gates never depended on this key",
	},
}

// reachRules classifies Manvi's snapshotted namespaces:
//   - llm.* — harnessHost.attachProvider resolves the provider, model and
//     effort once and caches them on the session. Dropping the cached provider
//     makes the next turn resolve them again.
//   - mcp.* — buildMCP builds the MCP manager while the tool surface is
//     being assembled, and the surface holds live server processes and the
//     session's lease. Rebuilding it under a running session would strand both.
var reachRules = []flags.ReachRule{
	{Prefix: "llm.", Reach: flags.ReachReload},
	{Prefix: "mcp.", Reach: flags.ReachNewSession},
}

// Retirements lists every removed Manvi setting with its MANVI_* variable
// filled in, sorted by Key.
func Retirements() []flags.Retirement {
	out := make([]flags.Retirement, 0, len(retirements))
	for _, r := range retirements {
		r.Env = EnvKey(r.Key)
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// RetiredEnv reports variables in environ that set a retired Manvi setting.
func RetiredEnv(environ []string) []flags.Retirement {
	return flags.RetiredEnvFor(environ, Retirements())
}

// RetiredConfig reports which keys in a config-file mapping are retired Manvi
// settings.
func RetiredConfig(values map[string]string) []flags.Retirement {
	return flags.RetiredConfigFor(values, Retirements())
}

// Define registers Manvi's 36 runtime flag definitions, retirements, and reach
// rules on r. Call it after flags.DefineHarnessFlags(r) and before loading
// config files or environment variables.
func Define(r *flags.Registry) error {
	defs := []flags.Def{
		{
			Key: HarnessInitEnabled, Kind: flags.KindBool, Default: "true", Mutable: flags.Startup,
			Description: "Scaffold the repository on startup: create the state directory the harness writes into, and append the managed rules to .gitignore. Off leaves the working tree untouched, and a missing state directory then surfaces as an unreachable store.",
		},
		{
			Key: AgentsMaxSpawnDepth, Kind: flags.KindInt,
			Default: strconv.Itoa(DefaultAgentsMaxSpawnDepth),
			Min:     0, Max: MaxAgentsMaxSpawnDepth,
			Mutable: flags.HumanOnly,
			Description: "Maximum sub-agent delegation depth. A ceiling in code, not a prompt instruction. " +
				"Zero means this harness delegates nothing at all; the upper bound is " +
				strconv.Itoa(MaxAgentsMaxSpawnDepth) + ", and a value past it is refused rather than clamped.",
		},
		{
			Key: AgentsMaxFanout, Kind: flags.KindInt,
			Default: strconv.Itoa(DefaultAgentsMaxFanout),
			Min:     1, Max: MaxAgentsMaxFanout,
			Mutable: flags.HumanOnly,
			Description: "Maximum concurrent sub-agents per parent, from 1 to " + strconv.Itoa(MaxAgentsMaxFanout) + ". " +
				"This is the concurrency, not a queue depth: the pool launches one goroutine per task and refuses a " +
				"batch wider than this, so the number is how many model turns run at once.",
		},
		{
			Key: SubagentsDynamicEnabled, Kind: flags.KindBool, Default: "true",
			Mutable:     flags.HumanOnly,
			Description: "Let a model define new subagent role types at runtime. Off refuses devcouncil_define_subagent, naming this setting; the built-in roles stay invocable, and fan-out is bounded by agents.max_fanout rather than by this.",
		},
		{
			Key: MCPEnabled, Kind: flags.KindBool, Default: "true",
			Mutable: flags.HumanOnly,
			Description: "Discover and register Model Context Protocol (MCP 2.0 stateless) servers and Open Plugin 1.0 manifests. " +
				"Off means no declaration file or plugin directory is read and every mcp_* tool refuses, naming this setting — " +
				"the tools are still offered to the model, because the surface is built once and the refusal is what tells it. " +
				"Read when a tool surface is built, so a change applies to sessions opened after it.",
		},
		{
			Key: MCPConfig, Kind: flags.KindString, Default: ".devcouncil/mcp.json",
			Mutable: flags.Startup,
			Description: "Server declaration file, relative to the repository root or absolute. " +
				"Set explicitly, that file and only that file is read, and it must exist: a path someone wrote down " +
				"is a statement that servers are declared there, and a missing one is refused rather than resolved into 'no servers'. " +
				"Left at the default, that path is scanned along with ./mcp.json and ./.mcp.json and absence is not an error. " +
				"Either way a file that exists and does not parse fails the run.",
		},
		{
			Key: PairQuestionsEnabled, Kind: flags.KindBool, Default: "true",
			Mutable:     flags.HumanOnly,
			Description: "Enable interactive pair programming question asking.",
		},
		{
			Key: MaxSteps, Kind: flags.KindInt, Default: strconv.Itoa(DefaultMaxSteps), Mutable: flags.HumanOnly,
			Description: "Step ceiling for one turn. Spent as a budget rather than counted: a step that made observable progress costs one, a step whose tool calls changed nothing costs three, so a turn going in circles reaches the ceiling nearer N/3 than N. A backstop rather than a work budget — context is bounded by compaction and repetition by the loop's own guards. Must be positive; 'manvi run --max-steps N' overrides it for one invocation.",
		},
		{
			Key: LLMDefaultProvider, Kind: flags.KindString, Default: "anthropic",
			Mutable:     flags.HumanOnly,
			Description: "Provider used when a role does not name one.",
		},
		{
			Key: LLMXAIBaseURL, Kind: flags.KindString, Default: "https://api.x.ai/v1", Mutable: flags.HumanOnly,
			Description: "Base URL for the xAI (Grok) adapter, from xAI's current documentation. Overridable for a proxy or gateway.",
		},
		{
			Key: LLMGeminiBaseURL, Kind: flags.KindString,
			Default: "https://generativelanguage.googleapis.com/v1beta", Mutable: flags.HumanOnly,
			Description: "Base URL for the Gemini adapter. The current API is /v1beta/interactions, not the older generateContent path.",
		},
		{
			Key: LLMLocalBaseURL, Kind: flags.KindString, Default: "http://127.0.0.1:8000/v1", Mutable: flags.HumanOnly,
			Description: "Base URL for the local OpenAI-compatible server. While this is unset the harness scans the addresses local runtimes listen on (Ollama 11434, vLLM 8000, LM Studio 1234, llama.cpp and mlx_lm.server 8080, Jan 1337) and uses the one that answers, reporting that it did; it picks nothing when several answer. Setting it stops the scan entirely — an address someone typed is used as typed. Run 'manvi local' to see what is running.",
		},
		{
			Key: LLMLocalModel, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Model id to send to the local server. Empty reads MANVI_MODEL, then falls back to the server's own answer: a server offering exactly one model that can drive a coding turn needs no setting at all, and where there is a real choice the refusal names the candidates — excluding the embedding models and tool-less models that were never candidates.",
		},
		{
			Key: LLMLocalContextWindow, Kind: flags.KindInt, Default: "32768", Mutable: flags.HumanOnly,
			Description: "Declared context window of the local model, in tokens. The OpenAI model listing carries no such field, so this is the operator's statement about their own server rather than something discovered. Under-declaring costs earlier compaction; over-declaring produces a request the server truncates mid-turn.",
		},
		{
			Key: LLMLocalMaxOutputTokens, Kind: flags.KindInt, Default: "16384", Mutable: flags.HumanOnly,
			Description: "Declared output cap for one local response. Servers that silently truncate at their own default (mlx-vlm stops at 2048) turn a long edit into a cut-off answer the agent then retries, so this is sent explicitly on every request.",
		},
		{
			Key: LLMLocalSupportsTools, Kind: flags.KindBool, Default: "true", Mutable: flags.HumanOnly,
			Description: "Declare that the local server implements tool calling. True by default because a coding harness against a server without tools can do nothing at all — better to fail loudly on the first request than to be silently useless.",
		},
		{
			Key: LLMLocalSupportsReasoning, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Declare that the local server accepts reasoning_effort. Off by default: servers that do not understand the field differ in whether they ignore it or refuse the whole request, and the second loses a turn to a parameter nobody asked for.",
		},
		{
			Key: LLMLocalAssumeModelServed, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Accept the configured model without asking the server which models it serves. The escape hatch for a server with no /v1/models endpoint. Off by default: with it on the harness takes the operator's word instead of the server's, and a wrong model id fails at request time rather than at assembly.",
		},
		{
			Key: LLMLocalTemperature, Kind: flags.KindString, Default: "0.7", Mutable: flags.HumanOnly,
			Description: "Sampling temperature for the local model. Accepted range is 0 to 2, the bounds OpenAI's request schema declares and every OpenAI-compatible server emulates. The shipped 0.7 is deliberately below the 1.0 Qwen3's generation_config.json recommends: a coding turn is tool arguments rather than prose, and a sampled-off file path costs a step. Empty omits the field and the server's own default applies.",
		},
		{
			Key: LLMLocalTopK, Kind: flags.KindString, Default: "20", Mutable: flags.HumanOnly,
			Description: "Top-k candidate cap for the local model. 20 is what Qwen3's shipped generation_config.json declares, unchanged. Must be 0 or more — the bound mlx_lm's server enforces; not an OpenAI field, so servers that do not implement it ignore it. Empty omits the field.",
		},
		{
			Key: LLMLocalPresencePenalty, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Presence penalty for the local model, between -2 and 2 as OpenAI's request schema declares. Empty omits the field. Raising it reduces repetition but can cause language mixing.",
		},
		{
			Key: LLMLocalFrequencyPenalty, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Frequency penalty for the local model, between -2 and 2 as OpenAI's request schema declares. Empty omits the field.",
		},
		{
			Key: LLMLocalSeed, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Sampling seed for the local model. Set it to make a run reproducible, which is what turns a failing turn from re-runnable into investigable. Empty omits the field.",
		},
		{
			Key: LLMLocalTrustDeclared, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Use the declared context window without asking the server for its own. Off by default: Ollama, vLLM and llama.cpp all publish the real window, and the declared default is small enough to waste most of a large model. Turn this on when the declaration is a deliberate restriction rather than a guess.",
		},
		{
			Key: LLMLocalStallTimeout, Kind: flags.KindString, Default: "5m", Mutable: flags.HumanOnly,
			Description: "Abandon a stream that produces no bytes for this long. Bounds the gap between tokens, not the length of the response, because legitimate first-token latency on a large local model can exceed a hosted model's entire reply. Unset uses the adapter default of 5m; 0, 0s, 'off' or 'none' disable it entirely. A negative value is refused — use one of those spellings to switch it off.",
		},
		{
			Key: LLMLocalCoreToolsOnly, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Offer only the core edit-loop tools to a local model, omitting task lifecycle, code-graph and sub-agent tools. Measured on Qwen3.8-27B over 240 paired trials: selection accuracy on tasks both surfaces can answer was 87.5% full vs 90.9% reduced, which is not statistically detectable (McNemar p=0.25) — though the reduced surface was never worse on any pair, and it removed the one observed distractor capture, where devcouncil_next_task answered \"delete this file\" 3 times in 8. The cost is not small and not safe: on tasks needing an omitted tool the reduced surface scored 0/32 and never once declined, substituting a confident wrong call every time (\"which task next?\" answered with list_dir). It saves 1,124 prompt tokens per request, but those sit in the cached prefix. Off by default because a measured 3.4pp that does not reach significance does not buy a silent 0%.",
		},
		{
			Key: LLMLocalDynamicTools, Kind: flags.KindBool, Default: "true", Mutable: flags.HumanOnly,
			Description: "Enable dynamic on-demand tool loading for local models. Starts with a lean core working set and loads extended tools (subagents, devmap navigation, MCP, artifacts) on demand via devcouncil_search_tools / devcouncil_activate_tools. Measured on the shipped registry: 44 tools and 5,207 estimated prompt tokens of schema become 24 and 2,550, a saving of 2,657 tokens per request — 8% of the default 32,768-token local window. The starting set is the same one llm.local.core_tools_only pins, but this is a floor rather than a ceiling: the discovery and activation tools are always offered, so a task needing an omitted tool can fetch it. That difference is the whole reason this defaults on where core_tools_only defaults off — core_tools_only was measured scoring 0/32 on tasks needing an omitted tool and never once declining, and an escape hatch is what turns that into a recoverable step. The prompt gains a tool-discovery section whenever this is on; without it the model is told an unlisted tool does not exist, which reproduces exactly that substitution. Note the saved tokens sit in the cached prefix, and activating a tool mid-turn invalidates it: the win is context headroom and selection accuracy, not per-turn prefill.",
		},
		{
			Key: LLMLocalGuidanceRouter, Kind: flags.KindBool, Default: "true", Mutable: flags.HumanOnly,
			Description: "Route the system prompt at compact density for local models: the same sections, worded tighter. Measured on the shipped local configuration, 901 estimated tokens become 696, a saving of 205 — 23%. The description this replaces claimed 50-70%, which was never measured and was reached partly by dropping the mode-guidance section outright, so turning the router on silently removed the pair-programming and YOLO guidance rather than condensing it; both densities now carry every section. Rules are never compressed and never dropped: identity, posture, the task rules, the policy rule and the tool contract are marked essential and survive any budget, so what yields under pressure is guidance and the project instructions file.",
		},
		{
			Key: LLMLocalAssumePrefill, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
			Description: "Declare that the server's chat template ends the prompt with an open thinking tag, as Qwen3's does. Off by default because the stream detects it and corrects the settled message; turning it on also makes the live view right from the first token.",
		},
		{
			Key: LLMLocalTopP, Kind: flags.KindString, Default: "0.95", Mutable: flags.HumanOnly,
			Description: "Nucleus sampling top_p threshold for the local model. 0.95 is what Qwen3's shipped generation_config.json declares, unchanged. Accepted range is 0 to 1. Empty uses provider default.",
		},
		{
			Key: LLMLocalMinP, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Min-P sampling threshold for the local model (e.g. 0.05), between 0 and 1. Scaled dynamically relative to top token probability. Not an OpenAI field; the bound is the one mlx_lm's server enforces. Empty uses provider default.",
		},
		{
			Key: LLMLocalRepetitionPenalty, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Repetition penalty for the local model, 0 or more. Not an OpenAI field; the bound is the one mlx_lm's server enforces. Empty uses provider default.",
		},
		{
			Key: LLMLocalStop, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Comma-separated stop tokens for the local model (e.g. '<|im_end|>,<|endoftext|>'). Empty omits custom stop sequences.",
		},
		{
			Key: LLMEffort, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Reasoning effort a turn starts at, sent in each provider's own field (Gemini thinking_level, Anthropic output_config.effort, xAI reasoning_effort). Empty omits the field and leaves the provider's default. Validated against the model when a session attaches.",
		},
		{
			Key: LLMEffortCeiling, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
			Description: "Highest reasoning effort the agent loop may raise llm.effort to within one turn. A tool call refused as a verbatim repeat, or refused for making no observable progress, raises the tier one rung up the model's own ladder; a turn that keeps getting somewhere never leaves llm.effort. Empty never raises it. Requires llm.effort to name the tier a turn starts at, and must be above it.",
		},
		{
			Key: LogModelVisibleAssert, Kind: flags.KindBool, Default: "true",
			Mutable: flags.Startup, Safety: true,
			Description: "Assert at runtime that everything reaching a model request is reconstructable from the session log.",
		},
	}
	if err := r.Define(defs...); err != nil {
		return fmt.Errorf("manvi flag catalogue: %w", err)
	}
	r.RegisterRetirements(retirements...)
	r.RegisterReachRules(reachRules...)
	return nil
}

// DefineAll registers both DevCouncil's 12 gate/policy/grants flags and
// Manvi's 36 runtime flags, retirements, and reach rules on r.
func DefineAll(r *flags.Registry) error {
	if err := flags.DefineHarnessFlags(r); err != nil {
		return err
	}
	return Define(r)
}

// NewRegistry returns a *flags.Registry configured with MANVI_ and DEVHARNESS_
// prefixes, all 48 flags (12 DevCouncil + 36 Manvi), Manvi retirements, and
// reach rules registered before loading configPath and environment variables.
func NewRegistry(configPath string) (*flags.Registry, error) {
	r := flags.New(
		flags.WithEnvPrefix(EnvPrefix),
		flags.WithLegacyEnvPrefix(LegacyEnvPrefix),
	)
	if err := DefineAll(r); err != nil {
		return nil, err
	}
	if err := r.RefuseRetiredConfig(configPath); err != nil {
		return nil, err
	}
	if _, err := flags.LoadConfigFile(r, configPath); err != nil {
		return nil, err
	}
	if err := r.LoadEnv(); err != nil {
		return nil, err
	}
	return r, nil
}
