package clidocs

import (
	"fmt"
	"slices"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	_ "github.com/bharathvbcr/Manvi/manvi/internal/scriptenv" // the scripts' MANVI_* variables; see the package doc
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Flag keys owned by Manvi (outside DevCouncil's shared flags catalogue).
const (
	TierPrefix = "llm.tier."
	RosterKey  = TierPrefix + "roster"

	WebSearchKey            = "llm.anthropic.web_search"
	WebSearchMaxUsesKey     = "llm.anthropic.web_search_max_uses"
	WebSearchOn             = "on"
	WebSearchOff            = "off"
	DefaultWebSearchMaxUses = 3

	HarnessSpecKey               = "harness.spec"
	ExecContainmentKey           = "harness.exec_containment"
	ExecContainmentAllowPathsKey = "harness.exec_containment_allow_paths"
	ExecContainmentOff           = "off"
	ExecContainmentSecrets       = "secrets"
	ExecContainmentWorkspace     = "workspace"

	ToolProfileKey   = "harness.tool_profile"
	ToolIdleTurnsKey = "harness.tool_idle_turns"
	CoreToolsOnlyKey = "harness.core_tools_only"
	DynamicToolsKey  = "harness.dynamic_tools"
	AutoCompactKey   = "harness.auto_compact"
	BatchToolKey     = "harness.batch_tool"
	BatchToolOn      = "on"
	BatchToolOff     = "off"

	BedrockRegionKey = "llm.bedrock.region"
	BedrockModelKey  = "llm.bedrock.model"
)

// EndpointKeys are the settings that decide where a provider credential is sent
// or which credential is used.
var endpointKeys = []string{
	flags.LLMXAIBaseURL,
	flags.LLMGeminiBaseURL,
	flags.LLMLocalBaseURL,
	flags.LLMDefaultProvider,
}

// EndpointKeys returns a defensive copy of the operator-scope endpoint and
// provider selection keys.
func EndpointKeys() []string {
	out := make([]string, len(endpointKeys))
	copy(out, endpointKeys)
	return out
}

// IsTierKey reports whether key belongs to the llm.tier.* namespace.
func IsTierKey(key string) bool {
	return key == strings.TrimSuffix(TierPrefix, ".") || strings.HasPrefix(key, TierPrefix)
}

// IsEndpointKey reports whether key is one of EndpointKeys.
func IsEndpointKey(key string) bool {
	return slices.Contains(endpointKeys, key)
}

// IsWebSearchKey reports whether key is one of the hosted web search keys.
func IsWebSearchKey(key string) bool {
	return key == WebSearchKey || key == WebSearchMaxUsesKey
}

// IsUserConfigKey reports whether the global user config
// (<user config dir>/manvi/config.yaml) is allowed to set key.
func IsUserConfigKey(key string) bool {
	return IsTierKey(key) ||
		IsEndpointKey(key) ||
		IsWebSearchKey(key) ||
		key == flags.LLMLocalModel ||
		key == BedrockRegionKey ||
		key == BedrockModelKey
}

// UserConfigAllowlistEntry describes one entry in the generated User Config
// Allowlist table.
type UserConfigAllowlistEntry struct {
	KeyPattern string
	Scope      string
	Purpose    string
}

// UserConfigAllowlist returns the structured rows describing every key accepted
// by IsUserConfigKey, in deterministic order.
func UserConfigAllowlist() []UserConfigAllowlistEntry {
	return []UserConfigAllowlistEntry{
		{
			KeyPattern: "`llm.tier.*` (tier models, `.effort`, `.fallback`, and `llm.tier.roster`)",
			Scope:      "Operator scope only (refused in `.devcouncil/config.yaml`)",
			Purpose:    "Choose models, reasoning efforts, failovers, and team roster entries per tier.",
		},
		{
			KeyPattern: "`llm.xai.base_url`, `llm.gemini.base_url`, `llm.local.base_url`, `llm.provider.default`",
			Scope:      "Operator scope only (refused in `.devcouncil/config.yaml`)",
			Purpose:    "Select the default provider and provider base URLs without letting a cloned repo redirect credentials.",
		},
		{
			KeyPattern: "`llm.anthropic.web_search`, `llm.anthropic.web_search_max_uses`",
			Scope:      "Operator scope only (refused in `.devcouncil/config.yaml`)",
			Purpose:    "Enable Anthropic's hosted web search tool and cap per-request search uses.",
		},
		{
			KeyPattern: "`llm.local.model`",
			Scope:      "Shared (also allowed in `.devcouncil/config.yaml`; user config wins over repo config)",
			Purpose:    "Pin the default local model ID (`manvi use local --model` writes this key).",
		},
		{
			KeyPattern: "`llm.bedrock.region`, `llm.bedrock.model`",
			Scope:      "Shared (user config wins over repo config)",
			Purpose:    "Configure AWS region and Bedrock model/inference profile ID (`manvi use bedrock` writes these keys).",
		},
	}
}

// TierModelKey returns the model key for tier t.
func TierModelKey(t agents.Tier) string { return TierPrefix + t.String() }

// TierEffortKey returns the effort key for tier t.
func TierEffortKey(t agents.Tier) string { return TierModelKey(t) + ".effort" }

// TierFallbackKey returns the fallback key for tier t.
func TierFallbackKey(t agents.Tier) string { return TierModelKey(t) + ".fallback" }

// TierFlagDefs declares the llm.tier.* settings registered by Manvi.
func TierFlagDefs() []flags.Def {
	defaults := agents.DefaultTierProfile()
	var defs []flags.Def
	for _, t := range agents.Tiers() {
		defs = append(defs,
			flags.Def{
				Key: TierModelKey(t), Kind: flags.KindString, Default: defaults[t].Model, Mutable: flags.HumanOnly,
				Description: fmt.Sprintf("Model serving the %s tier: a bare id, which runs on the session's provider, "+
					"or provider/model, which runs on that provider. "+
					"Operator scope: read from the user config, the environment, or flags set — "+
					"never from the repository's config.yaml.", t),
			},
			flags.Def{
				Key: TierFallbackKey(t), Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
				Description: fmt.Sprintf("Where a child on the %s tier re-runs, once, when its provider is rate limited, "+
					"overloaded or unavailable after retries: provider/model. Empty means no fallback. Operator scope.", t),
			},
			flags.Def{
				Key: TierEffortKey(t), Kind: flags.KindString, Default: defaults[t].Effort, Mutable: flags.HumanOnly,
				Description: fmt.Sprintf("Reasoning effort for the %s tier. Empty omits the field. "+
					"Checked against the tier's model at startup. Operator scope, as the model is.", t),
			},
		)
	}
	defs = append(defs, flags.Def{
		Key: RosterKey, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
		Description: "The team a dispatching model may choose from by name: comma-separated " +
			"name=tier:provider/model[@effort] entries, for example " +
			"fable=advisor:anthropic/claude-fable-5-2,scout=basic:gemini/gemini-4-hydrogen. " +
			"A member is admitted only at or below a role's ceiling, by its own tier. Operator scope, as a tier is.",
	})
	return defs
}

// WebSearchFlagDefs declares Anthropic hosted web search settings.
func WebSearchFlagDefs() []flags.Def {
	return []flags.Def{{
		Key: WebSearchKey, Kind: flags.KindEnum, Default: WebSearchOff,
		Values: []string{WebSearchOff, WebSearchOn}, Mutable: flags.HumanOnly,
		Description: "Lets Anthropic-served agents use Anthropic's hosted web search tool (web_search_20250305). " +
			"Off by default. On means the query text the model writes is sent to Anthropic and its search " +
			"backend, outside this machine, and results come back as untrusted text this harness cannot frame. " +
			"Billed at $10 per 1,000 searches on top of tokens. Only requests that offer tools carry it. " +
			"Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: WebSearchMaxUsesKey, Kind: flags.KindInt, Default: fmt.Sprint(DefaultWebSearchMaxUses), Mutable: flags.HumanOnly,
		Description: fmt.Sprintf("Most searches one request may make when %s is on (1 to %d). The provider "+
			"enforces it, and a request reserves that many searches against the budget ledger. Operator scope.",
			WebSearchKey, anthropic.MaxWebSearchUses),
	}}
}

// HarnessFlagDefs declares the harness-level settings registered by Manvi
// alongside DevCouncil's shared flag catalogue.
func HarnessFlagDefs() []flags.Def {
	return append(WebSearchFlagDefs(), []flags.Def{{
		Key: HarnessSpecKey, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
		Description: "Name of the harness spec this session runs with: extra prompt sections, a skills " +
			"selection, a lessons library, sub-agent roles, and an optional post-turn verification policy " +
			"(bounce limits and declarative review skill), from a spec the process registered or " +
			".devcouncil/harness/<name>.json. Empty runs none. A spec cannot set flags, tiers, posture, " +
			"the verify command, fetch hosts or MCP servers, and cannot widen a role. Operator scope: " +
			"never read from the repository's config.yaml.",
	}, {
		Key: ExecContainmentKey, Kind: flags.KindEnum, Default: ExecContainmentOff,
		Values: []string{ExecContainmentOff, ExecContainmentSecrets, ExecContainmentWorkspace}, Mutable: flags.HumanOnly,
		Description: "Whether devcouncil_exec_command and runVerifyCommand run under OS containment. " +
			"secrets uses a macOS seatbelt profile (/usr/bin/sandbox-exec) denying access to the repository's " +
			"secret files (DevCouncil's policy.SecretPathPatterns). workspace uses workspace-level OS containment " +
			"(/usr/bin/sandbox-exec on macOS, /usr/bin/bwrap on Linux). Under harness.posture=strict when unset, " +
			"defaults to secrets on darwin and workspace on linux; under dev and yolo defaults to off. " +
			"Explicit values always win. When containment is enabled and the host launcher is unavailable, " +
			"commands fail closed and never run uncontained. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: ExecContainmentAllowPathsKey, Kind: flags.KindString, Default: "", Mutable: flags.HumanOnly,
		Description: "Comma-separated list of repository-relative paths (files or directories) exempted from " +
			"secret-file denials under harness.exec_containment (for example a test fixture .env file). " +
			"Paths outside the repository root are rejected. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: ToolProfileKey, Kind: flags.KindEnum, Default: string(tools.ProfileMinimal),
		Values:  []string{string(tools.ProfileMinimal), string(tools.ProfileStandard), string(tools.ProfileFull)},
		Mutable: flags.HumanOnly,
		Description: "Tool schema exposure profile for every provider: minimal starts in dynamic mode with " +
			"bootstrap and discovery tools only; standard adds common everyday groups (git, nav) while " +
			"keeping the rest on demand; full disables dynamic mode, exposes every tool up front, and " +
			"omits discovery tools. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: ToolIdleTurnsKey, Kind: flags.KindInt, Default: "6", Mutable: flags.HumanOnly,
		Description: "Number of consecutive user turns an activated extended tool group may go unused before " +
			"being evicted at the next turn boundary (0 disables idle eviction). Operator scope: never read " +
			"from the repository's config.yaml.",
	}, {
		Key: CoreToolsOnlyKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
		Description: "Offer only the core tool set, whichever provider is in use: task lifecycle, sub-agent, " +
			"artifact and other extended tools are left out of every request. Takes precedence over " +
			"harness.dynamic_tools and llm.local.dynamic_tools: when enabled, dynamic on-demand tool loading " +
			"and its discovery/activation tools are disabled. llm.local.core_tools_only does the " +
			"same for the local provider alone; either one turns it on. Operator scope: never read from the " +
			"repository's config.yaml.",
	}, {
		Key: DynamicToolsKey, Kind: flags.KindBool, Default: "false", Mutable: flags.HumanOnly,
		Description: "Backward-compatible alias for harness.tool_profile: when harness.tool_profile is unset, " +
			"true selects minimal (dynamic) and false selects full. llm.local.dynamic_tools acts as the " +
			"local-provider alias. harness.core_tools_only (and llm.local.core_tools_only on the local provider) " +
			"takes precedence over this setting and disables dynamic loading when enabled. " +
			"Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: AutoCompactKey, Kind: flags.KindBool, Default: "true", Mutable: flags.HumanOnly,
		Description: "Summarize the conversation automatically when it has nearly filled the model's context window, " +
			"as /compact does on request: the session's model writes a summary that replaces the earlier messages, at " +
			"the cost of one model request. Applies to manvi run, the terminal UI, ACP and sub-agents, not to manvibench. false leaves a full " +
			"window to shortening old tool results and then dropping the oldest exchanges, which is also what happens " +
			"when a summary fails. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: BatchToolKey, Kind: flags.KindEnum, Default: BatchToolOn,
		Values: []string{BatchToolOn, BatchToolOff}, Mutable: flags.HumanOnly,
		Description: "Whether devcouncil_batch is offered. off removes the tool from every tool set and drops the " +
			"prompt's line about it. Operator scope: never read from the repository's config.yaml.",
	}, {
		Key: BedrockRegionKey, Kind: flags.KindString, Default: "us-east-1", Mutable: flags.HumanOnly,
		Description: "AWS region for Amazon Bedrock Runtime requests (for example us-east-1 or us-west-2).",
	}, {
		Key: BedrockModelKey, Kind: flags.KindString, Default: "anthropic.claude-3-7-sonnet-20250219-v1:0", Mutable: flags.HumanOnly,
		Description: "Amazon Bedrock model ID or inference profile ID to invoke when llm.provider.default is bedrock.",
	}}...)
}

// FullFlagRegistry builds a fresh flags.Registry containing every key that
// `manvi flags --all` exposes (DevCouncil's catalogue + Manvi's tier and
// harness definitions), without reading any local config files or environment.
func FullFlagRegistry() (*flags.Registry, error) {
	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		return nil, err
	}
	if err := reg.Define(TierFlagDefs()...); err != nil {
		return nil, err
	}
	if err := reg.Define(HarnessFlagDefs()...); err != nil {
		return nil, err
	}
	return reg, nil
}
