package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// turnFace is what the faces that run an agent loop deliberately do
// differently. Each difference is a field here rather than a line one face's
// copy of the construction happened to have, which is how `manvi run` and the
// TUI came to name different output bounds without either saying so.
type turnFace struct {
	// maxTokens is the output bound the face names. Zero leaves it to the
	// adapter, which applies the window it discovered — what `manvi run` and a
	// sub-agent want. The TUI names one; see tuiMaxTokens.
	maxTokens int
	// maxSteps is the turn's step ceiling.
	maxSteps int
	// readOnly offers only non-mutating tools, for a search child.
	readOnly bool
	// check is the end-of-turn sensor. Nil runs the loop without one, which
	// only a sub-agent does: its written paths return to the parent through
	// SubAgentResult.Wrote, and the parent's check covers them.
	check *sensor
	// chatOnly offers the model no tools. The zero value keeps a child
	// tool-capable. A chat-only parent has no schemas, so it cannot spawn.
	chatOnly bool
}

// turnDeps is what every face supplies the same way.
type turnDeps struct {
	provider        llm.Provider
	models          *llm.Registry
	model           string
	effort          string
	effortCeiling   string
	systemPrompt    string
	sessionID       string
	coreToolsOnly   bool
	assertInvariant bool
	log             *session.Log
	tools           *tools.Registry
	inbox           <-chan string
}

var (
	processSessionOnce sync.Once
	processSessionID   string
)

// standaloneProcessSessionID mints one stable session ID per standalone Manvi
// process when no host (e.g. GitPulse) injected MANVI_SESSION_ID.
func standaloneProcessSessionID() string {
	processSessionOnce.Do(func() {
		id, err := session.NewID()
		if err != nil || strings.TrimSpace(id) == "" {
			id = fmt.Sprintf("manvi-standalone-%d", os.Getpid())
		}
		processSessionID = id
	})
	return processSessionID
}

// resolveSessionEnvelope returns the immutable session ID for spend-breaker
// and ledger accounting. A host-injected MANVI_SESSION_ID (or legacy
// WAYLODE_SESSION_ID) always takes precedence so every turn and sub-agent in
// a GitPulse-launched process shares one workspace session envelope. Outside a
// host, faceSessionID (e.g. CLI/TUI/ACP session ID) is used, falling back to
// the single process-start session ID.
func resolveSessionEnvelope(faceSessionID string) string {
	for _, envKey := range []string{"MANVI_SESSION_ID", "WAYLODE_SESSION_ID"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(faceSessionID); v != "" {
		return v
	}
	return standaloneProcessSessionID()
}

// newTurnLoop builds the agent loop for one turn of any face.
//
// It owns the bus. The loop registers compaction on the bus it is given, and
// the end-of-turn check is attached here to that same instance: a listener on
// any other bus is a listener that never fires, which is how compaction was
// nearly shipped inert. One bus per call, so nothing a previous turn
// registered survives into this one.
//
// A check that fails to attach fails the construction rather than being
// logged. A harness that silently ran without its end-of-turn check would
// report every turn as finished, which is the exact condition the check was
// built to make impossible.
func newTurnLoop(face turnFace, deps turnDeps) (*agent.Loop, error) {
	loopBus := bus.New()
	loop, err := agent.NewLoop(agent.Config{
		Provider:        deps.provider,
		Registry:        deps.models,
		Model:           deps.model,
		Effort:          deps.effort,
		EffortCeiling:   deps.effortCeiling,
		SystemPrompt:    deps.systemPrompt,
		SessionID:       deps.sessionID,
		MaxSteps:        face.maxSteps,
		MaxTokens:       face.maxTokens,
		ReadOnly:        face.readOnly,
		ChatOnly:        face.chatOnly,
		EndOfTurnCheck:  face.check != nil,
		CoreToolsOnly:   deps.coreToolsOnly,
		AssertInvariant: deps.assertInvariant,
		Price:           stepPrice(deps.provider, deps.model),
	}, loopBus, deps.log, deps.tools)
	if err != nil {
		return nil, err
	}
	if err := attachSensor(loopBus, face.check); err != nil {
		return nil, fmt.Errorf("the end-of-turn check could not be attached: %w", err)
	}
	if deps.inbox != nil {
		if _, err := bus.OnWaterfall(loopBus, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
			var incoming []string
		drain:
			for {
				select {
				case msg, ok := <-deps.inbox:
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
					if _, err := deps.log.Append(session.UserMessage, session.MessageData{
						Message: llm.Message{
							Role:    llm.RoleUser,
							Content: []llm.ContentBlock{llm.TextBlock{Text: "[Message from parent agent]: " + msg}},
						},
					}); err != nil {
						e.Reject = err
						return e
					}
				}
				updated, err := deps.log.DeriveMessagesView()
				if err != nil {
					e.Reject = err
					return e
				}
				e.Messages = updated
			}
			return next(e)
		}); err != nil {
			return nil, fmt.Errorf("the sub-agent inbox consumer could not be attached: %w", err)
		}
	}
	return loop, nil
}

// stepPrice prices one response's usage from the host-RPC Authorizer's settled
// cost when available, falling back to the provider's budget.Pricer table
// loaded from pricing_catalog.json. It returns nil for providers with no
// pricing (such as local servers), so the loop counts those steps as unpriced
// rather than as free.
//
// Every face builds its loop here, so the parent's turn and every child's are
// priced by the same function from the same authority the spend cap uses.
func stepPrice(provider llm.Provider, model string) func(llm.Usage) (int64, error) {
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

// maxSteps bounds a turn. A ceiling in code, not a prompt instruction.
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
var warnMaxSteps sync.Once

func maxSteps(reg *flags.Registry) int {
	n, origin, err := reg.Int(flags.MaxSteps)
	if err != nil || n <= 0 {
		warnMaxSteps.Do(func() {
			fmt.Fprintf(os.Stderr,
				"manvi: %s is not a positive whole number (origin %s); using the default ceiling of %d\n",
				flags.MaxSteps, origin, flags.DefaultMaxSteps)
		})
		return flags.DefaultMaxSteps
	}
	return n
}

// coreToolsOnly reports whether to offer the reduced tool surface. The
// operator's harness.core_tools_only asks for it on any provider;
// llm.local.core_tools_only asks for it on the local provider alone, because
// that setting is about a smaller model choosing from a long list and names
// that provider for the same reason every other llm.local.* setting does.
func coreToolsOnly(reg *flags.Registry, provider string) bool {
	if harnessBool(reg, coreToolsOnlyKey) {
		return true
	}
	if provider != local.Name {
		return false
	}
	return harnessBool(reg, flags.LLMLocalCoreToolsOnly)
}

// taskCheckoutTool is the task lifecycle's entry point, and the one tool whose
// presence decides which task section the prompt carries.
const taskCheckoutTool = "devcouncil_checkout_task"

// taskToolsOffered reports whether the profile this turn will actually offer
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
func taskToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return toolOffered(pipeline, coreOnly, taskCheckoutTool)
}

// batchToolOffered reports whether devcouncil_batch is in the profile the
// model is handed, so the prompt names it only when it can be called.
func batchToolOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return toolOffered(pipeline, coreOnly, tools.BatchToolName)
}

// createArtifactTool is the artifact store's write entry point, and the tool
// whose presence decides whether the prompt may mention creating artifacts.
const createArtifactTool = "devcouncil_create_artifact"

// artifactToolsOffered reports whether the profile offers artifact tools.
func artifactToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return toolOffered(pipeline, coreOnly, createArtifactTool)
}

// subagentToolsOffered reports whether the profile offers subagent dispatch.
func subagentToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return toolOffered(pipeline, coreOnly, spawnSubagentsTool)
}

// toolOffered reports whether name is in the schemas the profile offers: the
// whole registry, or its core when core_tools_only narrows it.
func toolOffered(pipeline *tools.Registry, coreOnly bool, name string) bool {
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

func assertInvariant(reg *flags.Registry) bool {
	on, _, err := reg.Bool(flags.LogModelVisibleAssert)
	return err == nil && on
}

// turnSurface is the projected tool registry and effective dynamic mode for a
// single turn.
type turnSurface struct {
	tools   *tools.Registry
	dynamic bool
}

// buildTurnSurface projects a turn-scoped tool registry from base via
// Registry.Subset so each turn owns its offered surface without mutating the
// shared session registry.
//
// When coreOnly is true, the subset structurally excludes all Extended tools
// and the discovery tools (devcouncil_search_tools, devcouncil_activate_tools),
// leaves dynamic mode disabled, and rebuilds devcouncil_batch and
// description from the remaining batchable tools.
//
// When coreOnly is false and dynamicRequested is true, dynamic mode is enabled
// on the projected copy; if prevDynamic is non-nil and dynamic, its active
// tools are copied forward so consecutive dynamic turns preserve activations.
func buildTurnSurface(base *tools.Registry, coreOnly, dynamicRequested bool, prevDynamic *tools.Registry) turnSurface {
	if base == nil {
		return turnSurface{}
	}
	if coreOnly {
		sub := base.Subset(func(t tools.Tool) bool {
			return !t.Extended &&
				t.Schema.Name != tools.SearchToolName &&
				t.Schema.Name != tools.ActivateToolName
		})
		sub.SetDynamicMode(false)
		return turnSurface{tools: sub, dynamic: false}
	}
	sub := base.Subset(func(tools.Tool) bool { return true })
	if dynamicRequested {
		if prevDynamic != nil && prevDynamic.IsDynamic() {
			sub.CopyModeFrom(prevDynamic)
		} else {
			// Keeps whatever a resumed session replayed onto the base and adds
			// the bootstrap set; EnableDynamic would drop the replayed tools.
			sub.SyncToolProfile(tools.ProfileMinimal)
		}
		return turnSurface{tools: sub, dynamic: true}
	}
	sub.SetDynamicMode(false)
	return turnSurface{tools: sub, dynamic: false}
}

// resolveToolProfile resolves the effective tool profile for provider.
//
// Precedence:
//  1. Explicit harness.tool_profile (minimal, standard, full).
//  2. Explicit harness.dynamic_tools alias (true -> minimal, false -> full).
//  3. For the local provider, explicit llm.local.dynamic_tools alias.
//  4. Default: minimal (dynamic) for all providers.
func resolveToolProfile(reg *flags.Registry, provider string) tools.Profile {
	if mode, origin, err := reg.String(toolProfileKey); err == nil && origin != flags.OriginDefault {
		switch tools.Profile(mode) {
		case tools.ProfileMinimal, tools.ProfileStandard, tools.ProfileFull:
			return tools.Profile(mode)
		}
	}
	if on, origin, err := reg.Bool(dynamicToolsKey); err == nil && origin != flags.OriginDefault {
		if on {
			return tools.ProfileMinimal
		}
		return tools.ProfileFull
	}
	if provider == local.Name {
		if on, origin, err := reg.Bool(flags.LLMLocalDynamicTools); err == nil && origin != flags.OriginDefault {
			if on {
				return tools.ProfileMinimal
			}
			return tools.ProfileFull
		}
	}
	if mode, _, err := reg.String(toolProfileKey); err == nil {
		switch tools.Profile(mode) {
		case tools.ProfileMinimal, tools.ProfileStandard, tools.ProfileFull:
			return tools.Profile(mode)
		}
	}
	return tools.ProfileMinimal
}

// toolIdleTurns returns the configured idle-turn eviction window. Zero or
// negative values disable idle eviction.
func toolIdleTurns(reg *flags.Registry) int {
	n, _, err := reg.Int(toolIdleTurnsKey)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// dynamicToolsEnabled reports whether tools load on demand under the resolved
// tool profile. core_tools_only takes strict precedence: when it is enabled,
// dynamic loading is disabled so discovery and activation tools are never
// offered.
func dynamicToolsEnabled(reg *flags.Registry, provider string) bool {
	if coreToolsOnly(reg, provider) {
		return false
	}
	return resolveToolProfile(reg, provider).IsDynamic()
}

// replayToolActivations replays recorded tool activation, deactivation, and
// extended-tool-use events from log onto pipeline. Existing session logs that
// contain no tool-activation events are a clean no-op and fall back to the
// bootstrap set.
func replayToolActivations(log *session.Log, pipeline *tools.Registry) {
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

// attachToolActivationLogger records dynamic tool activations and
// deactivations into log so resumed sessions restore the active working set.
func attachToolActivationLogger(log *session.Log, pipeline *tools.Registry) {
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

// prepareSessionTools synchronizes pipeline to the active profile for provider
// and evicts extended groups that have gone unused past the idle turn window
// before the next user turn starts.
func prepareSessionTools(reg *flags.Registry, log *session.Log, pipeline *tools.Registry, provider string) bool {
	profile := resolveToolProfile(reg, provider)
	nextTurn := 1
	if log != nil {
		nextTurn = log.Turn() + 1
	}
	pipeline.SetTurn(nextTurn)
	pipeline.SyncToolProfile(profile)
	pipeline.EvictIdle(nextTurn, toolIdleTurns(reg))
	return profile.IsDynamic()
}

// explicitBool reports whether key is set to true from a non-default origin.
func explicitBool(reg *flags.Registry, key string) bool {
	if reg == nil {
		return false
	}
	on, origin, err := reg.Bool(key)
	return err == nil && on && origin != flags.OriginDefault
}

// coreOnlyOverridesDynamicNotice returns an operator-facing notice when both
// core_tools_only and dynamic_tools were explicitly set to true for provider,
// or "" when there is no explicit conflict (for example when
// llm.local.dynamic_tools is merely at its shipped default).
func coreOnlyOverridesDynamicNotice(reg *flags.Registry, provider string) string {
	coreExplicit := explicitBool(reg, coreToolsOnlyKey) ||
		(provider == local.Name && explicitBool(reg, flags.LLMLocalCoreToolsOnly))
	if !coreExplicit {
		return ""
	}
	dynamicExplicit := explicitBool(reg, dynamicToolsKey) ||
		(provider == local.Name && explicitBool(reg, flags.LLMLocalDynamicTools))
	if !dynamicExplicit {
		return ""
	}
	return "core_tools_only and dynamic_tools are both explicitly enabled; core_tools_only takes precedence and dynamic tool loading is disabled"
}

func guidanceRouterEnabled(reg *flags.Registry, provider string) bool {
	if provider != local.Name {
		return false
	}
	on, _, err := reg.Bool(flags.LLMLocalGuidanceRouter)
	return err == nil && on
}
