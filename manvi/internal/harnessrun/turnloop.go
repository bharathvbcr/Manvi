// Package harnessrun owns the shared turn-setup, tool-surface projection,
// provider resolution, and agent.Loop construction used by both `manvi run`
// and `manvibench` so they execute the exact same harness path.
package harnessrun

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

const (
	// ToolProfileKey selects minimal, standard, or full tool profile.
	ToolProfileKey = "harness.tool_profile"
	// ToolIdleTurnsKey bounds how many turns an unused extended group remains active.
	ToolIdleTurnsKey = "harness.tool_idle_turns"
	// CoreToolsOnlyKey requests the reduced core tool surface on any provider.
	CoreToolsOnlyKey = "harness.core_tools_only"
	// DynamicToolsKey is the boolean alias for dynamic tool loading.
	DynamicToolsKey = "harness.dynamic_tools"
	// BedrockRegionKey configures the AWS Bedrock region.
	BedrockRegionKey = "llm.bedrock.region"
	// BedrockModelKey configures the AWS Bedrock model ID.
	BedrockModelKey = "llm.bedrock.model"

	taskCheckoutTool   = "devcouncil_checkout_task"
	createArtifactTool = "devcouncil_create_artifact"
	spawnSubagentsTool = "devcouncil_spawn_subagents"
)

var warnMaxSteps sync.Once

// TurnFace is what the faces that run an agent loop deliberately configure
// differently.
type TurnFace struct {
	MaxTokens      int
	MaxSteps       int
	ReadOnly       bool
	ChatOnly       bool
	EndOfTurnCheck bool
	// AttachBus, when non-nil, registers face-specific listeners (such as an
	// end-of-turn sensor or telemetry observers) onto the exact bus owned by
	// the loop.
	AttachBus func(*bus.Bus) error
}

// TurnDeps is what every face supplies to NewTurnLoop.
type TurnDeps struct {
	Provider        llm.Provider
	Models          *llm.Registry
	Model           string
	Effort          string
	EffortCeiling   string
	SystemPrompt    string
	CoreToolsOnly   bool
	AssertInvariant bool
	SessionID       string
	RepoPath        string
	Log             *session.Log
	Tools           *tools.Registry
	Inbox           <-chan string
}

// TurnSurface is the projected tool registry and effective dynamic mode for a
// single turn.
type TurnSurface struct {
	Tools   *tools.Registry
	Dynamic bool
}

// NewTurnLoop builds the agent loop for one turn of any face.
//
// It owns the bus so compaction and face listeners always attach to the same
// instance, and nothing from a previous turn survives into this one.
func NewTurnLoop(face TurnFace, deps TurnDeps) (*agent.Loop, error) {
	loopBus := bus.New()
	loop, err := agent.NewLoop(agent.Config{
		Provider:        deps.Provider,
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
		CoreToolsOnly:   deps.CoreToolsOnly,
		AssertInvariant: deps.AssertInvariant,
		SessionID:       deps.SessionID,
		RepoPath:        deps.RepoPath,
		Price:           StepPrice(deps.Provider, deps.Model),
	}, loopBus, deps.Log, deps.Tools)
	if err != nil {
		return nil, err
	}
	if face.AttachBus != nil {
		if err := face.AttachBus(loopBus); err != nil {
			return nil, err
		}
	}
	if deps.Inbox != nil {
		if _, err := bus.OnWaterfall(loopBus, func(e agent.PreStep, next bus.Next[agent.PreStep]) agent.PreStep {
			var incoming []string
		drain:
			for {
				select {
				case msg, ok := <-deps.Inbox:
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
					if _, err := deps.Log.Append(session.UserMessage, session.MessageData{
						Message: llm.Message{
							Role:    llm.RoleUser,
							Content: []llm.ContentBlock{llm.TextBlock{Text: "[Message from parent agent]: " + msg}},
						},
					}); err != nil {
						e.Reject = err
						return e
					}
				}
				updated, err := deps.Log.DeriveMessagesView()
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

// StepPrice prices one response's usage from the host-RPC Authorizer's settled
// cost when available, falling back to the provider's published table or the
// local fallback catalog for hosted providers.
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

// MaxSteps resolves the configured turn step ceiling from reg, falling back to
// flags.DefaultMaxSteps when unset or non-positive.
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

// CoreToolsOnly reports whether to offer the reduced core tool surface.
func CoreToolsOnly(reg *flags.Registry, provider string) bool {
	if regBool(reg, CoreToolsOnlyKey) {
		return true
	}
	if provider != local.Name {
		return false
	}
	return regBool(reg, flags.LLMLocalCoreToolsOnly)
}

// TaskToolsOffered reports whether devcouncil_checkout_task is offered.
func TaskToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, taskCheckoutTool)
}

// BatchToolOffered reports whether devcouncil_batch is offered.
func BatchToolOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, tools.BatchToolName)
}

// ArtifactToolsOffered reports whether artifact tools are offered.
func ArtifactToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, createArtifactTool)
}

// SubagentToolsOffered reports whether subagent dispatch tools are offered.
func SubagentToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return ToolOffered(pipeline, coreOnly, spawnSubagentsTool)
}

// ToolOffered reports whether name is in the schemas the profile offers.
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
		sub.SetDynamicMode(false)
		return TurnSurface{Tools: sub, Dynamic: false}
	}
	sub := base.Subset(func(tools.Tool) bool { return true })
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
		if on, origin, err := reg.Bool(flags.LLMLocalDynamicTools); err == nil && origin != flags.OriginDefault && on {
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

// ToolIdleTurns returns the configured idle-turn eviction window.
func ToolIdleTurns(reg *flags.Registry) int {
	n, _, err := reg.Int(ToolIdleTurnsKey)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// DynamicToolsEnabled reports whether tools load on demand under the resolved
// tool profile.
func DynamicToolsEnabled(reg *flags.Registry, provider string) bool {
	if CoreToolsOnly(reg, provider) {
		return false
	}
	return ResolveToolProfile(reg, provider).IsDynamic()
}

// ReplayToolActivations replays recorded tool activation, deactivation, and
// extended-tool-use events from log onto pipeline.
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
// deactivations into log.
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
// and evicts idle extended groups before the next user turn starts.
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

// CoreOnlyOverridesDynamicNotice returns a notice when both core_tools_only
// and dynamic_tools were explicitly set to true for provider.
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
