//go:build !research_task_router

package devcouncil

import (
	"context"

	"github.com/bharathvbcr/Manvi/manvi/agents"
)

type taskRouterHints struct{}

func (r *Registry) collectTaskRouterHints(_ context.Context, _ []resolvedRole, _ []bool, _ []string) taskRouterHints {
	return taskRouterHints{}
}

func routeChildWithTaskRouter(req *SubAgentRequest, def agents.Definition, explicitTier agents.Tier, width int, _ taskRouterHints, _ int) {
	req.Tier = agents.Route(def, req.ReadOnly, false, width)
	if explicitTier != "" {
		req.Tier = explicitTier
	}
}

type selectiveFanoutPlan struct{}

func (r *Registry) prepareSelectiveFanout(_ context.Context, _ agents.Bounds, f fanout) (fanout, *selectiveFanoutPlan) {
	return f, nil
}

func (p *selectiveFanoutPlan) settle(_ context.Context, _ *Registry, results []agents.Result) []agents.Result {
	return results
}
