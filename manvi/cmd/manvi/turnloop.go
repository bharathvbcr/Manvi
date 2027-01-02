package main

import (
	"context"
	"fmt"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// turnFace is what the faces that run an agent loop deliberately do
// differently. Each difference is a field here rather than a line one face's
// copy of the construction happened to have, which is how `manvi run` and the
// TUI came to name different output bounds without either saying so.
type turnFace struct {
	// maxTokens is the output bound the face names. Zero leaves it to the
	// adapter, which applies the window it discovered — what `manvi run`,
	// sub-agents, and the TUI with the local provider want. For hosted
	// providers the TUI names 8192; see tuiMaxTokens.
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
	// autoCompact summarizes the conversation when it nearly fills the window;
	// see autoCompact.
	autoCompact bool
}

// turnDeps is what every face supplies the same way.
type turnDeps struct {
	provider        llm.Provider
	models          *llm.Registry
	model           string
	effort          string
	effortCeiling   string
	systemPrompt    string
	coreToolsOnly   bool
	assertInvariant bool
	sessionID       string
	log             *session.Log
	tools           *tools.Registry
	inbox           <-chan string
	// egressGuarded says a childGuard already decided whether what provider
	// is sent is redacted; see harnessrun.TurnDeps.EgressGuarded.
	egressGuarded bool
}

// turnSurface is the projected tool registry and effective dynamic mode for a
// single turn.
type turnSurface struct {
	tools   *tools.Registry
	dynamic bool
}

// newTurnLoop builds the agent loop for one turn of any face via the shared
// harnessrun.NewTurnLoop owner.
func newTurnLoop(ctx context.Context, face turnFace, deps turnDeps) (*agent.Loop, error) {
	scrubber := newArmedScrubber(nil)
	return harnessrun.NewTurnLoop(ctx, harnessrun.TurnFace{
		MaxTokens:      face.maxTokens,
		MaxSteps:       face.maxSteps,
		ReadOnly:       face.readOnly,
		ChatOnly:       face.chatOnly,
		EndOfTurnCheck: face.check != nil,
		AutoCompact:    face.autoCompact,
		AttachBus: func(loopBus *bus.Bus) error {
			if err := attachSensor(loopBus, face.check); err != nil {
				return fmt.Errorf("the end-of-turn check could not be attached: %w", err)
			}
			return nil
		},
	}, harnessrun.TurnDeps{
		Provider:         deps.provider,
		Models:           deps.models,
		Model:            deps.model,
		Effort:           deps.effort,
		EffortCeiling:    deps.effortCeiling,
		SystemPrompt:     deps.systemPrompt,
		CoreToolsOnly:    deps.coreToolsOnly,
		AssertInvariant:  deps.assertInvariant,
		SessionID:        deps.sessionID,
		Log:              deps.log,
		Tools:            deps.tools,
		Inbox:            deps.inbox,
		Credentials:      scrubber,
		RearmCredentials: func() { armScrubber(scrubber, nil) },
		EgressGuarded:    deps.egressGuarded,
	})
}

func stepPrice(provider llm.Provider, model string) func(llm.Usage) (int64, error) {
	return harnessrun.StepPrice(provider, model)
}

// autoCompact reads harness.auto_compact. A registry that cannot answer, which
// only one built without harnessFlagDefs can be, leaves it off: it spends money.
func autoCompact(reg *flags.Registry) bool {
	on, _, err := reg.Bool(autoCompactKey)
	return err == nil && on
}

func maxSteps(reg *flags.Registry) int {
	return harnessrun.MaxSteps(reg)
}

func coreToolsOnly(reg *flags.Registry, provider string) bool {
	return harnessrun.CoreToolsOnly(reg, provider)
}

const taskCheckoutTool = "devcouncil_checkout_task"

func taskToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return harnessrun.TaskToolsOffered(pipeline, coreOnly)
}

func batchToolOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return harnessrun.BatchToolOffered(pipeline, coreOnly)
}

func artifactToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return harnessrun.ArtifactToolsOffered(pipeline, coreOnly)
}

func subagentToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return harnessrun.SubagentToolsOffered(pipeline, coreOnly)
}

func assertInvariant(reg *flags.Registry) bool {
	return harnessrun.AssertInvariant(reg)
}

func buildTurnSurface(base *tools.Registry, coreOnly, dynamicRequested bool, prevDynamic *tools.Registry) turnSurface {
	s := harnessrun.BuildTurnSurface(base, coreOnly, dynamicRequested, prevDynamic)
	return turnSurface{tools: s.Tools, dynamic: s.Dynamic}
}

func resolveToolProfile(reg *flags.Registry, provider string) tools.Profile {
	return harnessrun.ResolveToolProfile(reg, provider)
}

func dynamicToolsEnabled(reg *flags.Registry, provider string) bool {
	return harnessrun.DynamicToolsEnabled(reg, provider)
}

func replayToolActivations(log *session.Log, pipeline *tools.Registry) {
	harnessrun.ReplayToolActivations(log, pipeline)
}

func attachToolActivationLogger(log *session.Log, pipeline *tools.Registry) {
	harnessrun.AttachToolActivationLogger(log, pipeline)
}

func prepareSessionTools(reg *flags.Registry, log *session.Log, pipeline *tools.Registry, provider string) bool {
	return harnessrun.PrepareSessionTools(reg, log, pipeline, provider)
}

func coreOnlyOverridesDynamicNotice(reg *flags.Registry, provider string) string {
	return harnessrun.CoreOnlyOverridesDynamicNotice(reg, provider)
}

func guidanceRouterEnabled(reg *flags.Registry, provider string) bool {
	return harnessrun.GuidanceRouterEnabled(reg, provider)
}
