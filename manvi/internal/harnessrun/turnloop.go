// Package harnessrun owns the shared turn-setup, tool-surface projection,
// provider resolution, and agent.Loop construction used by both `manvi run`
// and `manvibench` so they execute the exact same harness path.
package harnessrun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock/awsprofile"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	// ToolProfileKey selects minimal, standard, or full tool profile.
	ToolProfileKey = "harness.tool_profile"
	// ToolIdleTurnsKey bounds how many turns an unused extended group remains active.
	ToolIdleTurnsKey = "harness.tool_idle_turns"
	// CoreToolsOnlyKey requests the reduced core tool surface on any provider.
	CoreToolsOnlyKey = "harness.core_tools_only"
	// DynamicToolsKey is the boolean alias for dynamic tool loading.
	DynamicToolsKey = "harness.dynamic_tools"
	// AutoCompactKey has an agent turn summarize the conversation when it has
	// nearly filled the context window.
	AutoCompactKey = "harness.auto_compact"
	// BedrockRegionKey configures the AWS Bedrock region.
	BedrockRegionKey = "llm.bedrock.region"
	// BedrockModelKey configures the AWS Bedrock model ID.
	BedrockModelKey = "llm.bedrock.model"

	taskCheckoutTool   = "devcouncil_checkout_task"
	createArtifactTool = "devcouncil_create_artifact"
	spawnSubagentsTool = "devcouncil_spawn_subagents"
)

// warnMaxSteps says once that MaxSteps fell back to the shipped ceiling.
var warnMaxSteps sync.Once

// TurnFace is what the faces that run an agent loop deliberately configure
// differently.
type TurnFace struct {
	// MaxTokens is the output bound the face names. Zero leaves it to the
	// adapter, which applies the window it discovered.
	MaxTokens int
	// MaxSteps is the turn's step ceiling.
	MaxSteps int
	// ReadOnly offers only non-mutating tools, for a search child.
	ReadOnly bool
	// ChatOnly offers the model no tools. A chat-only parent has no schemas,
	// so it cannot spawn.
	ChatOnly bool
	// EndOfTurnCheck tells the loop an end-of-turn sensor is attached (through
	// AttachBus). Only a sub-agent runs without one: its written paths return
	// to the parent, whose check covers them.
	EndOfTurnCheck bool
	// AutoCompact summarizes the conversation when it has nearly filled the
	// window (agent.Config.AutoSummarize). A face that measures turns leaves it
	// off, so a summary request never appears in its figures.
	AutoCompact bool
	// AttachBus, when non-nil, registers face-specific listeners (such as an
	// end-of-turn sensor or telemetry observers) onto the exact bus owned by
	// the loop.
	AttachBus func(*bus.Bus) error
}

// TurnDeps is what every face supplies to NewTurnLoop.
type TurnDeps struct {
	Provider         llm.Provider
	Models           *llm.Registry
	Model            string
	Effort           string
	EffortCeiling    string
	SystemPrompt     string
	CoreToolsOnly    bool
	AssertInvariant  bool
	SessionID        string
	RepoPath         string
	Log              *session.Log
	Tools            *tools.Registry
	Inbox            <-chan string
	Credentials      redact.CredentialCleaner
	RearmCredentials func()
	DCRedact         *dcredact.Scrubber
	// EgressGuarded says the caller already decided, for this very Provider,
	// whether what it is sent is redacted, and wrapped it if so. NewTurnLoop
	// then uses Provider as given. Only a face with its own egress rule sets
	// it; every other turn is wrapped.
	EgressGuarded bool
}

// TurnSurface is the projected tool registry and effective dynamic mode for a
// single turn.
type TurnSurface struct {
	Tools   *tools.Registry
	Dynamic bool
}

type inboxLog interface {
	Append(t session.Type, payload any) (session.Event, error)
	DeriveMessagesView() ([]llm.Message, error)
}

func attachInboxConsumer(loopBus *bus.Bus, inbox <-chan string, log inboxLog) (bus.Dispose, error) {
	if log == nil {
		return nil, fmt.Errorf("nil session log")
	}
	return bus.OnWaterfall(loopBus, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
		var incoming []string
	drain:
		for {
			select {
			case msg, ok := <-inbox:
				if !ok {
					break drain
				}
				if trimmed := strings.TrimSpace(msg); trimmed != "" {
					incoming = append(incoming, trimmed)
				}
			default:
				break drain
			}
		}
		if len(incoming) > 0 {
			for _, msg := range incoming {
				if _, err := log.Append(session.UserMessage, session.MessageData{
					Message: llm.Message{
						Role:    llm.RoleUser,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "[Message from parent agent]: " + msg}},
					},
				}); err != nil {
					e.Reject = err
					return e
				}
			}
			updated, err := log.DeriveMessagesView()
			if err != nil {
				e.Reject = err
				return e
			}
			e.Messages = updated
		}
		return next(e)
	})
}

// NewTurnLoop builds the agent loop for one turn of any face.
//
// It owns the bus. When deps.Inbox is set, the inbox consumer is registered on
// the bus first so mid-turn parent messages are appended to deps.Log and
// projected before agent.NewLoop's compaction stage runs. The loop then
// registers compaction on the same bus, and face.AttachBus attaches end-of-turn
// checks and observers after it: a listener on any other bus is a listener that
// never fires, which is how compaction was nearly shipped inert. One bus per
// call, so nothing a previous turn registered survives into this one.
//
// A check that fails to attach fails the construction rather than being
// logged. A harness that silently ran without its end-of-turn check would
// report every turn as finished, which is the exact condition the check was
// built to make impossible.
func NewTurnLoop(ctx context.Context, face TurnFace, deps TurnDeps) (*agent.Loop, error) {
	loopBus := bus.New()
	var disposeInbox bus.Dispose
	if deps.Inbox != nil {
		if deps.Log == nil {
			return nil, fmt.Errorf("the sub-agent inbox consumer could not be attached: nil session log")
		}
		var err error
		disposeInbox, err = attachInboxConsumer(loopBus, deps.Inbox, deps.Log)
		if err != nil {
			return nil, fmt.Errorf("the sub-agent inbox consumer could not be attached: %w", err)
		}
	}
	provider := wrapEgressRedaction(deps)
	loop, err := agent.NewLoopContext(ctx, agent.Config{
		Provider:        provider,
		Registry:        deps.Models,
		Model:           deps.Model,
		Effort:          deps.Effort,
		EffortCeiling:   deps.EffortCeiling,
		SystemPrompt:    deps.SystemPrompt,
		MaxSteps:        face.MaxSteps,
		MaxTokens:       face.MaxTokens,
		ReadOnly:        face.ReadOnly,
		ChatOnly:        face.ChatOnly,
		EndOfTurnCheck:  face.EndOfTurnCheck,
		AutoSummarize:   face.AutoCompact,
		CoreToolsOnly:   deps.CoreToolsOnly,
		AssertInvariant: deps.AssertInvariant,
		SessionID:       deps.SessionID,
		RepoPath:        deps.RepoPath,
		Price:           StepPrice(provider, deps.Model),
	}, loopBus, deps.Log, deps.Tools)
	if err != nil {
		if disposeInbox != nil {
			_ = disposeInbox()
		}
		return nil, err
	}
	if face.AttachBus != nil {
		if err := face.AttachBus(loopBus); err != nil {
			if disposeInbox != nil {
				_ = disposeInbox()
			}
			return nil, err
		}
	}
	return loop, nil
}

// wrapEgressRedaction wraps deps.Provider with fail-closed redact.Provider
// outside budget.Provider so every general agent turn (manvi run, TUI, ACP,
// subagents, and manvibench) scrubs outbound requests with credentials.Scrubber
// and dcredact.Scrubber before budget reservation.
func wrapEgressRedaction(deps TurnDeps) llm.Provider {
	if deps.Provider == nil {
		return nil
	}
	if deps.EgressGuarded {
		return deps.Provider
	}
	if _, already := deps.Provider.(*redact.Provider); already {
		return deps.Provider
	}
	creds := deps.Credentials
	rearm := deps.RearmCredentials
	if creds == nil {
		resolver := credentials.NewResolver()
		scrubber := credentials.NewScrubber()
		scrubber.WatchAll(resolver)
		awsprofile.Redact(scrubber)
		creds = scrubber
		rearm = func() {
			scrubber.WatchAll(resolver)
			awsprofile.Redact(scrubber)
		}
	}
	dcScrubber := deps.DCRedact
	if dcScrubber == nil {
		dcScrubber = &dcredact.Scrubber{}
	}
	return &redact.Provider{
		Inner:            deps.Provider,
		DCRedact:         dcScrubber,
		Credentials:      creds,
		RearmCredentials: rearm,
	}
}

// StepPrice prices one response's usage from the host-RPC Authorizer's settled
// cost when available, falling back to the provider's published table or the
// local fallback catalog for hosted providers (Anthropic, Gemini, xAI). It
// returns nil for providers with no pricing (such as local servers), so the
// loop counts those steps as unpriced rather than as free.
//
// Every face builds its loop here, so the parent's turn and every child's are
// priced by the same function from the same authority the spend cap uses.
func StepPrice(provider llm.Provider, model string) func(llm.Usage) (int64, error) {
	if provider == nil {
		return nil
	}
	reporter, hasReporter := provider.(budget.CostReporter)
	var fallback budget.Prices
	var hasFallback bool
	if pricer, ok := provider.(budget.Pricer); ok {
		if prices, ok := pricer.PriceOf(model); ok {
			fallback = prices
			hasFallback = true
		}
	}
	if !hasFallback {
		if prices, ok := budget.FallbackPriceOf(provider.Name(), model); ok {
			fallback = prices
			hasFallback = true
		}
	}
	if !hasReporter && !hasFallback {
		return nil
	}
	return func(u llm.Usage) (int64, error) {
		if hasReporter {
			if cost, ok := reporter.SettledCost(model, u); ok {
				return cost, nil
			}
		}
		if hasFallback {
			return fallback.Charge(u)
		}
		return 0, fmt.Errorf("budget: no price for %s model %q", provider.Name(), model)
	}
}

// MaxSteps bounds a turn. A ceiling in code, not a prompt instruction.
//
// 500, and it is a backstop rather than a work budget.
//
// 24 was measured wrong, not merely tight: against a local Qwen3.8-27B, turns
// were repeatedly cut off at exactly 24 steps while still making progress, so
// the harness was reporting "ran out of steps" for work it had no reason to
// stop. A real change is locate (5-15 searches) plus read (5-15) plus edit
// (5-20) plus two or three build-and-fix rounds of a dozen each — over a
// hundred steps before anything has gone wrong. A ceiling set near the middle
// of legitimate work is not a safety bound, it is a random failure mode, and
// the exit-2 that reports it stops meaning anything.
//
// 500 is where kon, a comparable harness, sits, and no smaller number can be
// justified from evidence here: what was measured is that 24 is too low, not
// where the real distribution ends.
//
// The turn is not held together by this number. Context is bounded by the
// budget and compaction (agent/compaction.go), verbatim churn by RepeatLimit,
// and near-duplicate churn by NoProgressLimit — and since agent.StallCost
// charges a step that changed nothing three units instead of one, a turn that
// never gets anywhere hits the ceiling after about 170 steps rather than 500.
// This is the last line, for the turn that is bounded by nothing else.
// MANVI_MAX_STEPS is the escape hatch, and it used to be read here straight
// from the environment with fmt.Sscanf(v, "%d", &n) — a second, weaker config
// path standing beside the registry every other setting goes through. Sscanf
// stops at the first byte it cannot use and reports success for what it
// consumed, so "12x" became 12 and "1e3" became 1: an operator writing 1e3
// meaning a thousand got a ceiling of one step, and every turn ended after a
// single tool call reporting "ran out of steps". Nothing distinguished that
// from work that genuinely hit the ceiling, and because the key was not in the
// catalogue, `manvi flags --all` could not show it and Lookup could not say
// where it came from.
//
// It is flags.MaxSteps now, so a malformed value is refused at boot by
// LoadEnv, a config file can set it, and its origin is reportable.
//
// What is left here is the one thing the registry's KindInt validation cannot
// express: zero and negatives parse as integers perfectly well and would end
// every turn before it began. Those fall back to the shipped ceiling rather
// than to something smaller — this is the last line for a turn bounded by
// nothing else, and no misconfiguration should be able to tighten it. The
// fallback is said out loud, once: a ceiling that quietly reverted is how the
// original defect stayed invisible, and the resolved value cannot change while
// the harness runs, so there is exactly one thing to say.
func MaxSteps(reg *flags.Registry) int {
	n, origin, err := reg.Int(flags.MaxSteps)
	if err != nil || n <= 0 {
		warnMaxSteps.Do(func() {
			_, _ = fmt.Fprintf(os.Stderr,
				"manvi: %s is not a positive whole number (origin %s); using the default ceiling of %d\n",
				flags.MaxSteps, origin, flags.DefaultMaxSteps)
		})
		return flags.DefaultMaxSteps
	}
	return n
}

// CoreToolsOnly reports whether to offer the reduced tool surface. The
// operator's harness.core_tools_only asks for it on any provider;
// llm.local.core_tools_only asks for it on the local provider alone, because
// that setting is about a smaller model choosing from a long list and names
// that provider for the same reason every other llm.local.* setting does.
func CoreToolsOnly(reg *flags.Registry, provider string) bool {
	if regBool(reg, CoreToolsOnlyKey) {
		return true
	}
	if provider != local.Name {
		return false
	}
	if surface, ok := explicitLocalToolSurface(reg); ok {
		return surface == flags.ToolSurfaceCoreOnly
	}
	return regBool(reg, flags.LLMLocalCoreToolsOnly)
}

// explicitLocalToolSurface returns llm.local.tool_surface when the operator
// set it. That key (DevCouncil 1d82b1cf) supersedes the deprecated
// llm.local.core_tools_only / llm.local.dynamic_tools pair, so an explicit
// value decides the local surface in both directions. An unset key gives way to
// a deprecated key the operator did set, and otherwise its shipped default holds.
func explicitLocalToolSurface(reg *flags.Registry) (string, bool) {
	if reg == nil {
		return "", false
	}
	surface, origin, err := reg.String(flags.LLMLocalToolSurface)
	if err != nil || origin == flags.OriginDefault {
		return "", false
	}
	return surface, true
}

// TaskToolsOffered reports whether the profile this turn will actually offer
// still contains the task-lifecycle entry point.
//
// It asks the registry rather than reading llm.local.core_tools_only, because
// the flag is a request for a smaller surface, not a statement about what is
// in it. The prompt used to compute `!coreToolsOnly(...)`, which was a second,
// hand-maintained copy of devcouncil's profile rule living in a different
// package from the rule — and it went stale the first time the rule moved.
// Closing the core profile under its own prerequisites made
// devcouncil_checkout_task core, so core_tools_only stopped removing it; the
// prompt went on saying "There is no task to check out here" while the tool
// sat in the model's list, and `manvi run --task T` held a lease while telling
// the model there was no task to hold.
//
// Derived from the same two inputs agent.Loop uses to pick the set, so the
// prompt and the offered tools cannot drift apart again without the loop's own
// selection changing with them.
func TaskToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, taskCheckoutTool)
}

// BatchToolOffered reports whether devcouncil_batch is in the profile the
// model is handed, so the prompt names it only when it can be called.
func BatchToolOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, tools.BatchToolName)
}

// ArtifactToolsOffered reports whether the profile offers artifact tools.
func ArtifactToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, createArtifactTool)
}

// SubagentToolsOffered reports whether the profile offers subagent dispatch.
func SubagentToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, spawnSubagentsTool)
}

// ToolOffered reports whether name is in the schemas the profile offers: the
// whole registry, or its core when core_tools_only narrows it.
func ToolOffered(pipeline *tools.Registry, coreOnly bool, name string) bool {
	if pipeline == nil {
		return false
	}
	offered := pipeline.Schemas()
	if coreOnly {
		offered = pipeline.CoreSchemas()
	}
	for _, s := range offered {
		if s.Name == name {
			return true
		}
	}
	return false
}

// AssertInvariant reports whether model-visible-means-logged runtime assertions
// are enabled.
func AssertInvariant(reg *flags.Registry) bool {
	on, _, err := reg.Bool(flags.LogModelVisibleAssert)
	return err == nil && on
}

// BuildTurnSurface projects a turn-scoped tool registry from base via
// Registry.Subset so each turn owns its offered surface without mutating the
// shared session registry.
//
// The turn is the base's own work, not a sub-agent's, so the projection keeps the
// base's claim verifier (nil unless enabled), which Subset leaves out.
//
// When coreOnly is true, the subset structurally excludes all Extended tools
// and the discovery tools (devcouncil_search_tools, devcouncil_activate_tools),
// leaves dynamic mode disabled, and rebuilds devcouncil_batch and
// description from the remaining batchable tools.
//
// When coreOnly is false and dynamicRequested is true, dynamic mode is enabled
// on the projected copy; if prevDynamic is non-nil and dynamic, its active
// tools are copied forward so consecutive dynamic turns preserve activations.
func BuildTurnSurface(base *tools.Registry, coreOnly, dynamicRequested bool, prevDynamic *tools.Registry) TurnSurface {
	if base == nil {
		return TurnSurface{}
	}
	if coreOnly {
		sub := base.Subset(func(t tools.Tool) bool {
			return !t.Extended &&
				t.Schema.Name != tools.SearchToolName &&
				t.Schema.Name != tools.ActivateToolName
		})
		sub.SetClaimVerifier(base.ClaimVerifier())
		sub.SetDynamicMode(false)
		return TurnSurface{Tools: sub, Dynamic: false}
	}
	sub := base.Subset(func(tools.Tool) bool { return true })
	sub.SetClaimVerifier(base.ClaimVerifier())
	if dynamicRequested {
		if prevDynamic != nil && prevDynamic.IsDynamic() {
			sub.CopyModeFrom(prevDynamic)
		} else {
			sub.SyncToolProfile(tools.ProfileMinimal)
		}
		return TurnSurface{Tools: sub, Dynamic: true}
	}
	sub.SetDynamicMode(false)
	return TurnSurface{Tools: sub, Dynamic: false}
}

// ResolveToolProfile resolves the effective tool profile for provider.
//
// Precedence:
//  1. Explicit harness.tool_profile (minimal, standard, full).
//  2. Explicit harness.dynamic_tools alias (true -> minimal, false -> full).
//  3. For the local provider, an explicit llm.local.tool_surface (dynamic ->
//     minimal, full or core_only -> full); otherwise an explicit
//     llm.local.core_tools_only=true (full, narrowed to the core set) or
//     llm.local.dynamic_tools (true -> minimal, false -> full); otherwise the
//     shipped default of llm.local.tool_surface, which is dynamic. Loading a
//     tool changes the tool list, so a local server then reads its whole prompt
//     again; full keeps the list fixed for a session that would rather pay for
//     every tool up front.
//  4. Default: minimal (dynamic) for hosted providers.
func ResolveToolProfile(reg *flags.Registry, provider string) tools.Profile {
	if mode, origin, err := reg.String(ToolProfileKey); err == nil && origin != flags.OriginDefault {
		switch tools.Profile(mode) {
		case tools.ProfileMinimal, tools.ProfileStandard, tools.ProfileFull:
			return tools.Profile(mode)
		}
	}
	if on, origin, err := reg.Bool(DynamicToolsKey); err == nil && origin != flags.OriginDefault {
		if on {
			return tools.ProfileMinimal
		}
		return tools.ProfileFull
	}
	if provider == local.Name {
		if surface, ok := explicitLocalToolSurface(reg); ok {
			if surface == flags.ToolSurfaceDynamic {
				return tools.ProfileMinimal
			}
			return tools.ProfileFull
		}
		if regBool(reg, flags.LLMLocalCoreToolsOnly) {
			return tools.ProfileFull
		}
		if on, origin, err := reg.Bool(flags.LLMLocalDynamicTools); err == nil && origin != flags.OriginDefault {
			if on {
				return tools.ProfileMinimal
			}
			return tools.ProfileFull
		}
		if surface, _, err := reg.String(flags.LLMLocalToolSurface); err == nil && surface == flags.ToolSurfaceDynamic {
			return tools.ProfileMinimal
		}
		return tools.ProfileFull
	}
	if mode, _, err := reg.String(ToolProfileKey); err == nil {
		switch tools.Profile(mode) {
		case tools.ProfileMinimal, tools.ProfileStandard, tools.ProfileFull:
			return tools.Profile(mode)
		}
	}
	return tools.ProfileMinimal
}

// ToolIdleTurns returns the configured idle-turn eviction window. Zero or
// negative values disable idle eviction.
func ToolIdleTurns(reg *flags.Registry) int {
	n, _, err := reg.Int(ToolIdleTurnsKey)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// DynamicToolsEnabled reports whether tools load on demand under the resolved
// tool profile. core_tools_only takes strict precedence: when it is enabled,
// dynamic loading is disabled so discovery and activation tools are never
// offered.
func DynamicToolsEnabled(reg *flags.Registry, provider string) bool {
	if CoreToolsOnly(reg, provider) {
		return false
	}
	return ResolveToolProfile(reg, provider).IsDynamic()
}

// ReplayToolActivations replays recorded tool activation, deactivation, and
// extended-tool-use events from log onto pipeline. Existing session logs that
// contain no tool-activation events are a clean no-op and fall back to the
// bootstrap set.
func ReplayToolActivations(log *session.Log, pipeline *tools.Registry) {
	if log == nil || pipeline == nil {
		return
	}
	for _, ev := range log.Events() {
		switch ev.Type {
		case session.ToolActivated:
			var data session.ToolActivationData
			if err := json.Unmarshal(ev.Data, &data); err == nil && len(data.Tools) > 0 {
				pipeline.ReplayActivation(data.Tools, ev.Turn)
			}
		case session.ToolDeactivated:
			var data session.ToolDeactivationData
			if err := json.Unmarshal(ev.Data, &data); err == nil && len(data.Tools) > 0 {
				pipeline.ReplayDeactivation(data.Tools)
			}
		case session.ToolCall:
			var data session.ToolCallData
			if err := json.Unmarshal(ev.Data, &data); err == nil && data.Name != "" {
				pipeline.ReplayToolUse(data.Name, ev.Turn)
			}
		}
	}
	pipeline.SetTurn(log.Turn())
}

// AttachToolActivationLogger records dynamic tool activations and
// deactivations into log so resumed sessions restore the active working set.
func AttachToolActivationLogger(log *session.Log, pipeline *tools.Registry) {
	if log == nil || pipeline == nil {
		return
	}
	pipeline.OnActivationChange(func(ev tools.ActivationEvent) {
		if len(ev.Tools) == 0 {
			return
		}
		if ev.Activated {
			_, _ = log.Append(session.ToolActivated, session.ToolActivationData{
				Tools:  ev.Tools,
				Groups: ev.Groups,
				Reason: ev.Reason,
			})
		} else {
			_, _ = log.Append(session.ToolDeactivated, session.ToolDeactivationData{
				Tools:  ev.Tools,
				Groups: ev.Groups,
				Reason: ev.Reason,
			})
		}
	})
}

// PrepareSessionTools synchronizes pipeline to the active profile for provider
// and evicts extended groups that have gone unused past the idle turn window
// before the next user turn starts.
func PrepareSessionTools(reg *flags.Registry, log *session.Log, pipeline *tools.Registry, provider string) bool {
	profile := ResolveToolProfile(reg, provider)
	nextTurn := 1
	if log != nil {
		nextTurn = log.Turn() + 1
	}
	pipeline.SetTurn(nextTurn)
	pipeline.SyncToolProfile(profile)
	pipeline.EvictIdle(nextTurn, ToolIdleTurns(reg))
	return profile.IsDynamic()
}

// CoreOnlyOverridesDynamicNotice returns an operator-facing notice when both
// core_tools_only and dynamic_tools were explicitly set to true for provider,
// or "" when there is no explicit conflict (for example when
// llm.local.dynamic_tools is merely at its shipped default).
func CoreOnlyOverridesDynamicNotice(reg *flags.Registry, provider string) string {
	coreExplicit := explicitBool(reg, CoreToolsOnlyKey) ||
		(provider == local.Name && explicitBool(reg, flags.LLMLocalCoreToolsOnly))
	if !coreExplicit {
		return ""
	}
	dynamicExplicit := explicitBool(reg, DynamicToolsKey) ||
		(provider == local.Name && explicitBool(reg, flags.LLMLocalDynamicTools))
	if !dynamicExplicit {
		return ""
	}
	return "core_tools_only and dynamic_tools are both explicitly enabled; core_tools_only takes precedence and dynamic tool loading is disabled"
}

// GuidanceRouterEnabled reports whether the local guidance router is enabled.
func GuidanceRouterEnabled(reg *flags.Registry, provider string) bool {
	if provider != local.Name {
		return false
	}
	on, _, err := reg.Bool(flags.LLMLocalGuidanceRouter)
	return err == nil && on
}

func regBool(reg *flags.Registry, key string) bool {
	if reg == nil {
		return false
	}
	on, _, err := reg.Bool(key)
	return err == nil && on
}

func explicitBool(reg *flags.Registry, key string) bool {
	if reg == nil {
		return false
	}
	on, origin, err := reg.Bool(key)
	return err == nil && on && origin != flags.OriginDefault
}
