//go:build !research_task_router

package main

import (
	"context"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func useMechanicalEffortPlan(_ devcouncil.SubAgentRequest) bool {
	return false
}

func planChildTierEffort(capability llm.Capability, effort, sessionCeiling string, _ bool) (agent.EffortPlan, string, string, error) {
	plan, err := agent.PlanTierEffort(capability, effort, sessionCeiling)
	return plan, effort, sessionCeiling, err
}

func (r *subAgentRunner) escalateWithTaskRouter(
	_ context.Context,
	_ *subAgentConfig,
	_ devcouncil.SubAgentRequest,
	_ attemptResult,
	_ error,
) (devcouncil.SubAgentResult, error, bool) {
	return devcouncil.SubAgentResult{}, nil, false
}
