//go:build !research_task_router

package devcouncil

import (
	"context"

	"github.com/bharathvbcr/Manvi/manvi/agents"
)

type taskRouterHints struct{}

func (r *Registry) collectTaskRouterHints(_ context.Context, _ []resolvedRole, _ []bool) taskRouterHints {
	return taskRouterHints{}
}

func routeChildWithTaskRouter(req *SubAgentRequest, def agents.Definition, explicitTier agents.Tier, width int, _ taskRouterHints) {
	req.Tier = agents.Route(def, req.ReadOnly, false, width)
	if explicitTier != "" {
		req.Tier = explicitTier
	}
}
