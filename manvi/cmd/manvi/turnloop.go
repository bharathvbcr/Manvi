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

// ToolSurfaceMode is the mutually exclusive tool surface mode for one turn.
type ToolSurfaceMode = tools.ToolSurfaceMode

const (
	ToolSurfaceModeFull     = tools.ToolSurfaceModeFull
	ToolSurfaceModeDynamic  = tools.ToolSurfaceModeDynamic
	ToolSurfaceModeCoreOnly = tools.ToolSurfaceModeCoreOnly
)

// turnDeps is what every face supplies the same way.
type turnDeps struct {
	provider          llm.Provider
	models            *llm.Registry
	model             string
	effort            string
	effortCeiling     string
	systemPrompt      string
	toolSurface       ToolSurfaceMode
	assertInvariant   bool
	serialLookups     agent.SerialLookups
	checkpointBounces int
	log               *session.Log
	tools             *tools.Registry
	inbox             <-chan string
	calibrator        *agent.Calibrator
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
		Provider:             deps.provider,
		Registry:             deps.models,
		Model:                deps.model,
		Effort:               deps.effort,
		EffortCeiling:        deps.effortCeiling,
		SystemPrompt:         deps.systemPrompt,
		MaxSteps:             face.maxSteps,
		MaxTokens:            face.maxTokens,
		ReadOnly:             face.readOnly,
		ChatOnly:             face.chatOnly,
		EndOfTurnCheck:       face.check != nil,
		ToolSurface:          deps.toolSurface,
		AssertInvariant:      deps.assertInvariant,
		SerialLookups:        deps.serialLookups,
		MaxCheckpointBounces: deps.checkpointBounces,
		Price:                stepPrice(deps.provider, deps.model),
		Calibrator:           deps.calibrator,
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

// stepPrice prices one response's usage from the table the provider publishes
// for model, or is nil when it publishes none — a local server, or a model the
// table does not list — so the loop counts those steps as unpriced rather than
// as free.
//
// Every face builds its loop here, so the parent's turn and every child's are
// priced by the same function from the same table the spend cap uses.
func stepPrice(provider llm.Provider, model string) func(llm.Usage) (int64, error) {
	pricer, ok := provider.(budget.Pricer)
	if !ok {
		return nil
	}
	prices, ok := pricer.PriceOf(model)
	if !ok {
		return nil
	}
	return prices.Charge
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

// resolveToolSurfaceMode resolves the single mutually exclusive tool surface
// mode for one turn from harness.tool_surface, harness.tool_profile,
// llm.local.tool_surface, and deprecated boolean fallbacks. When legacy
// booleans are used, it returns a deprecation (and, if conflicting,
// conflict-resolution) notice.
//
// Precedence:
//  1. harness.tool_surface (when non-empty) applies to every provider.
//  2. On the local provider, llm.local.tool_surface applies when explicitly set
//     (origin != OriginDefault).
//  3. Deprecated core_tools_only booleans (harness.core_tools_only, and on
//     local llm.local.core_tools_only) select CoreOnly, which also wins over a
//     conflicting dynamic_tools.
//  4. An explicit harness.tool_profile: full selects Full, minimal and
//     standard select Dynamic.
//  5. Deprecated dynamic_tools booleans (harness.dynamic_tools, and on local
//     llm.local.dynamic_tools) when explicitly set: true selects Dynamic,
//     false selects Full.
//  6. Defaults: harness.tool_profile's default (minimal, so Dynamic) for every
//     provider; on local, llm.local.tool_surface's default.
func resolveToolSurfaceMode(reg *flags.Registry, provider string) (ToolSurfaceMode, string) {
	if reg == nil {
		return ToolSurfaceModeDynamic, ""
	}

	if v, _, err := reg.String(toolSurfaceKey); err == nil && v != "" {
		return ToolSurfaceMode(v), ""
	}

	hCore, _, _ := reg.Bool(coreToolsOnlyKey)
	hDyn, hDynOrigin, _ := reg.Bool(dynamicToolsKey)
	profile, profileExplicit := toolProfileSetting(reg)

	if provider != local.Name {
		switch {
		case hCore && hDyn:
			return ToolSurfaceModeCoreOnly,
				"deprecated conflicting flags harness.core_tools_only=true and harness.dynamic_tools=true; " +
					"using core_only mode — set harness.tool_surface=core_only instead"
		case hCore:
			return ToolSurfaceModeCoreOnly,
				"harness.core_tools_only is deprecated; set harness.tool_surface=core_only instead"
		case profileExplicit:
			return surfaceModeForProfile(profile), ""
		case hDyn:
			return ToolSurfaceModeDynamic,
				"harness.dynamic_tools is deprecated; set harness.tool_surface=dynamic instead"
		case hDynOrigin != flags.OriginDefault:
			return ToolSurfaceModeFull,
				"harness.dynamic_tools is deprecated; set harness.tool_surface=full instead"
		default:
			return surfaceModeForProfile(profile), ""
		}
	}

	localVal, localOrigin, localErr := reg.String(flags.LLMLocalToolSurface)
	if localErr == nil && localVal != "" && localOrigin != flags.OriginDefault {
		return ToolSurfaceMode(localVal), ""
	}

	lCore, _, _ := reg.Bool(flags.LLMLocalCoreToolsOnly)
	lDyn, lDynOrigin, _ := reg.Bool(flags.LLMLocalDynamicTools)

	coreOn := hCore || lCore
	dynExplicitOn := hDyn || (lDynOrigin != flags.OriginDefault && lDyn)
	dynExplicitOff := !hDyn && ((hDynOrigin != flags.OriginDefault) || (lDynOrigin != flags.OriginDefault && !lDyn))

	switch {
	case coreOn && dynExplicitOn:
		return ToolSurfaceModeCoreOnly,
			"deprecated conflicting core_tools_only and dynamic_tools flags are both true; " +
				"using core_only mode — set llm.local.tool_surface=core_only (or harness.tool_surface=core_only) instead"
	case coreOn:
		if hCore {
			return ToolSurfaceModeCoreOnly,
				"harness.core_tools_only is deprecated; set harness.tool_surface=core_only instead"
		}
		return ToolSurfaceModeCoreOnly,
			"llm.local.core_tools_only is deprecated; set llm.local.tool_surface=core_only instead"
	case profileExplicit:
		return surfaceModeForProfile(profile), ""
	case dynExplicitOn:
		if hDyn {
			return ToolSurfaceModeDynamic,
				"harness.dynamic_tools is deprecated; set harness.tool_surface=dynamic instead"
		}
		return ToolSurfaceModeDynamic,
			"llm.local.dynamic_tools is deprecated; set llm.local.tool_surface=dynamic instead"
	case dynExplicitOff:
		if hDynOrigin != flags.OriginDefault {
			return ToolSurfaceModeFull,
				"harness.dynamic_tools is deprecated; set harness.tool_surface=full instead"
		}
		return ToolSurfaceModeFull,
			"llm.local.dynamic_tools is deprecated; set llm.local.tool_surface=full instead"
	}

	if localErr == nil && localVal != "" {
		return ToolSurfaceMode(localVal), ""
	}
	return ToolSurfaceModeDynamic, ""
}

// toolProfileSetting reads harness.tool_profile and reports whether it was set
// explicitly. An unknown value falls back to minimal.
func toolProfileSetting(reg *flags.Registry) (tools.Profile, bool) {
	if reg == nil {
		return tools.ProfileMinimal, false
	}
	mode, origin, err := reg.String(toolProfileKey)
	if err != nil {
		return tools.ProfileMinimal, false
	}
	switch tools.Profile(mode) {
	case tools.ProfileMinimal, tools.ProfileStandard, tools.ProfileFull:
		return tools.Profile(mode), origin != flags.OriginDefault
	}
	return tools.ProfileMinimal, false
}

// surfaceModeForProfile maps a tool profile onto the surface mode it implies:
// full offers everything up front, minimal and standard load on demand.
func surfaceModeForProfile(p tools.Profile) ToolSurfaceMode {
	if p.IsDynamic() {
		return ToolSurfaceModeDynamic
	}
	return ToolSurfaceModeFull
}

// taskCheckoutTool is the task lifecycle's entry point, and the one tool whose
// presence decides which task section the prompt carries.
const taskCheckoutTool = "devcouncil_checkout_task"

// taskToolsOffered reports whether the profile this turn will actually offer
// still contains the task-lifecycle entry point.
//
// It asks the registry rather than reading the surface flag directly, because
// the flag is a request for a smaller surface, not a statement about what is
// in it. Derived from the same inputs agent.Loop uses to pick the set, so the
// prompt and the offered tools cannot drift apart again without the loop's own
// selection changing with them.
func taskToolsOffered(pipeline *tools.Registry, mode ToolSurfaceMode) bool {
	return toolOffered(pipeline, mode, taskCheckoutTool)
}

// batchToolOffered reports whether devcouncil_batch is in the profile the
// model is handed, so the prompt names it only when it can be called.
func batchToolOffered(pipeline *tools.Registry, mode ToolSurfaceMode) bool {
	return toolOffered(pipeline, mode, tools.BatchToolName)
}

// createArtifactTool is the artifact store's write entry point, and the tool
// whose presence decides whether the prompt may mention creating artifacts.
const createArtifactTool = "devcouncil_create_artifact"

// artifactToolsOffered reports whether the profile offers artifact tools.
func artifactToolsOffered(pipeline *tools.Registry, mode ToolSurfaceMode) bool {
	return toolOffered(pipeline, mode, createArtifactTool)
}

// subagentToolsOffered reports whether the profile offers subagent dispatch.
func subagentToolsOffered(pipeline *tools.Registry, mode ToolSurfaceMode) bool {
	return toolOffered(pipeline, mode, spawnSubagentsTool)
}

// toolOffered reports whether name is in the schemas the profile offers: the
// whole registry, or its core when ToolSurfaceModeCoreOnly narrows it.
func toolOffered(pipeline *tools.Registry, mode ToolSurfaceMode, name string) bool {
	if pipeline == nil {
		return false
	}
	offered := pipeline.Schemas()
	if mode == ToolSurfaceModeCoreOnly {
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

// buildTurnSurface projects the tool registry one turn runs with from the
// session's base registry, so prompt options, sub-agents, the reflector and the
// loop all read one surface.
//
// Under ToolSurfaceModeCoreOnly it returns a Registry.Subset that structurally
// excludes every Extended tool and the discovery tools
// (devcouncil_search_tools, devcouncil_activate_tools), with dynamic mode off;
// Subset rebuilds the devcouncil_batch and devcouncil_script descriptions from
// the batchable tools that remain. The shared session registry is not touched.
//
// Under Full and Dynamic the base registry itself is returned: dynamic mode,
// activations and idle eviction are session state that prepareSessionTools
// keeps on the base pipeline across turns.
func buildTurnSurface(base *tools.Registry, mode ToolSurfaceMode) *tools.Registry {
	if base == nil || mode != ToolSurfaceModeCoreOnly {
		return base
	}
	sub := base.Subset(func(t tools.Tool) bool {
		return !t.Extended &&
			t.Schema.Name != tools.SearchToolName &&
			t.Schema.Name != tools.ActivateToolName
	})
	sub.SetDynamicMode(false)
	return sub
}

// resolveToolProfile resolves the effective tool profile for provider. The
// surface mode (resolveToolSurfaceMode) decides whether tools load on demand:
// Full and CoreOnly map to ProfileFull (dynamic mode off, discovery tools
// omitted); Dynamic maps to harness.tool_profile when it names a dynamic
// profile (standard), and to minimal otherwise.
//
// Effective precedence, therefore:
//  1. harness.tool_surface, llm.local.tool_surface (local) and the deprecated
//     core_tools_only booleans.
//  2. Explicit harness.tool_profile (minimal, standard, full).
//  3. Explicit harness.dynamic_tools alias (true -> minimal, false -> full).
//  4. For the local provider, explicit llm.local.dynamic_tools alias.
//  5. Default: minimal (dynamic) for all providers.
func resolveToolProfile(reg *flags.Registry, provider string) tools.Profile {
	mode, _ := resolveToolSurfaceMode(reg, provider)
	if mode != ToolSurfaceModeDynamic {
		return tools.ProfileFull
	}
	if p, _ := toolProfileSetting(reg); p.IsDynamic() {
		return p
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
// tool profile.
func dynamicToolsEnabled(reg *flags.Registry, provider string) bool {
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

func guidanceRouterEnabled(reg *flags.Registry, provider string) bool {
	if provider != local.Name {
		return false
	}
	on, _, err := reg.Bool(flags.LLMLocalGuidanceRouter)
	return err == nil && on
}
