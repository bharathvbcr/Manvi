//go:build !research_task_router

package main

import (
	"context"

	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func taskRouterDevMapBin(_ EpisodeRequest) string {
	return ""
}

func taskRouterTierProfile(_ llm.Provider, _, _, _ string) agents.TierProfile {
	return nil
}

func (r *meteredSubAgentRunner) runWithTaskRouter(
	_ context.Context,
	_ *benchSubAgentConfig,
	_ devcouncil.SubAgentRequest,
	_ *tools.Registry,
	_ *SubAgentMeter,
) (devcouncil.SubAgentResult, error, bool) {
	return devcouncil.SubAgentResult{}, nil, false
}
