package main

import (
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
// differently.
type turnFace struct {
	maxTokens int
	maxSteps  int
	readOnly  bool
	check     *sensor
	chatOnly  bool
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
}

// turnSurface is the projected tool registry and effective dynamic mode for a
// single turn.
type turnSurface struct {
	tools   *tools.Registry
	dynamic bool
}

// newTurnLoop builds the agent loop for one turn of any face via the shared
// harnessrun.NewTurnLoop owner.
func newTurnLoop(face turnFace, deps turnDeps) (*agent.Loop, error) {
	return harnessrun.NewTurnLoop(harnessrun.TurnFace{
		MaxTokens:      face.maxTokens,
		MaxSteps:       face.maxSteps,
		ReadOnly:       face.readOnly,
		ChatOnly:       face.chatOnly,
		EndOfTurnCheck: face.check != nil,
		AttachBus: func(loopBus *bus.Bus) error {
			if err := attachSensor(loopBus, face.check); err != nil {
				return fmt.Errorf("the end-of-turn check could not be attached: %w", err)
			}
			return nil
		},
	}, harnessrun.TurnDeps{
		Provider:        deps.provider,
		Models:          deps.models,
		Model:           deps.model,
		Effort:          deps.effort,
		EffortCeiling:   deps.effortCeiling,
		SystemPrompt:    deps.systemPrompt,
		CoreToolsOnly:   deps.coreToolsOnly,
		AssertInvariant: deps.assertInvariant,
		SessionID:       deps.sessionID,
		Log:             deps.log,
		Tools:           deps.tools,
		Inbox:           deps.inbox,
	})
}

func stepPrice(provider llm.Provider, model string) func(llm.Usage) (int64, error) {
	return harnessrun.StepPrice(provider, model)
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

const createArtifactTool = "devcouncil_create_artifact"

func artifactToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return harnessrun.ArtifactToolsOffered(pipeline, coreOnly)
}

func subagentToolsOffered(pipeline *tools.Registry, coreOnly bool) bool {
	return harnessrun.SubagentToolsOffered(pipeline, coreOnly)
}

func toolOffered(pipeline *tools.Registry, coreOnly bool, name string) bool {
	return harnessrun.ToolOffered(pipeline, coreOnly, name)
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

func toolIdleTurns(reg *flags.Registry) int {
	return harnessrun.ToolIdleTurns(reg)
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
