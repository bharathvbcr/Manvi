package main

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/harnessrun"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const maxBenchSubAgentSteps = 12

type benchSubAgentConfig struct {
	provider        llm.Provider
	models          *llm.Registry
	model           string
	effort          string
	effortCeiling   string
	tiers           agents.TierProfile
	coreToolsOnly   bool
	assertInvariant bool
	systemPrompt    string
	sessionID       string
	repoPath        string
	native          *devcouncil.Registry
	tools           *tools.Registry
}

// meteredSubAgentRunner implements devcouncil.SubAgentRunner for manvibench,
// recording every sub-agent invocation's steps and usage into SubAgentMeter.
// When delegate is non-nil (e.g. a mock runner in tests), it wraps delegate;
// otherwise it runs a bounded child turn loop via harnessrun.NewTurnLoop once
// attach has been called.
type meteredSubAgentRunner struct {
	mu       sync.RWMutex
	meter    *SubAgentMeter
	delegate devcouncil.SubAgentRunner
	cfg      *benchSubAgentConfig
}

func newMeteredSubAgentRunner(meter *SubAgentMeter, delegate devcouncil.SubAgentRunner) *meteredSubAgentRunner {
	return &meteredSubAgentRunner{
		meter:    meter,
		delegate: delegate,
	}
}

func (r *meteredSubAgentRunner) attach(cfg benchSubAgentConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cfg = &cfg
}

func (r *meteredSubAgentRunner) RunSubAgent(ctx context.Context, req devcouncil.SubAgentRequest) (devcouncil.SubAgentResult, error) {
	r.mu.RLock()
	delegate := r.delegate
	cfg := r.cfg
	meter := r.meter
	r.mu.RUnlock()

	if delegate != nil {
		res, err := delegate.RunSubAgent(ctx, req)
		meter.Record(res)
		return res, err
	}
	if cfg == nil || cfg.provider == nil || cfg.models == nil || cfg.tools == nil {
		return devcouncil.SubAgentResult{}, fmt.Errorf("manvibench: sub-agent runner is not attached")
	}

	// Filter out recursive sub-agent dispatch tools and read-only write tools
	// from the child surface floor.
	floor := func(t tools.Tool) bool {
		if t.Group == tools.GroupSubagent || t.Schema.Name == "devcouncil_spawn_subagents" {
			return false
		}
		if req.ReadOnly && !t.ReadOnly && !req.Surface.PermitsWrite(t.Schema.Name) {
			return false
		}
		return true
	}

	childTools := cfg.tools.Subset(floor)
	if req.Surface.Constrains() {
		// Mirror production: a role's declared surface can only narrow the floor,
		// never re-admit sub-agent dispatch tools or disallowed write tools.
		narrowed := cfg.tools.Subset(func(t tools.Tool) bool {
			return floor(t) && req.Surface.Permits(t.Schema.Name, t.Group)
		})
		if stranded := benchSurfaceDeadEnds(cfg.tools, childTools, narrowed); len(stranded) > 0 {
			return devcouncil.SubAgentResult{}, fmt.Errorf(
				"sub-agent %q cannot run: its role's tool surface strands a tool that can never succeed — %s; "+
					"name the prerequisite in allowed_tools, or drop the tool that needs it",
				req.Label, strings.Join(stranded, "; "))
		}
		if len(narrowed.Schemas()) == 0 {
			return devcouncil.SubAgentResult{}, fmt.Errorf(
				"sub-agent %q cannot run: its role's tool surface removes all permitted tools",
				req.Label)
		}
		childTools = narrowed
	}

	childCtx := ctx
	if cfg.native != nil {
		childCtx = devcouncil.WithSession(ctx, cfg.native.RootSession().NewChildSession(req.Leases))
	}
	if parentCV := cfg.tools.ClaimVerifier(); parentCV != nil {
		childRoot := strings.TrimSpace(req.WorktreePath)
		if childRoot == "" {
			childRoot = parentCV.WorkspaceRoot()
		}
		if childRoot == "" {
			childRoot = cfg.repoPath
		}
		childCV, err := tools.NewClaimVerifier(childRoot)
		if err != nil {
			return devcouncil.SubAgentResult{}, fmt.Errorf("manvibench: initialize sub-agent claim verifier: %w", err)
		}
		childTools.SetClaimVerifier(childCV)
		childCtx = tools.WithClaimVerifier(childCtx, childCV)
	}

	if res, err, handled := r.runWithTaskRouter(childCtx, cfg, req, childTools, meter); handled {
		return res, err
	}

	childLog := session.NewLog()
	loop, err := harnessrun.NewTurnLoop(ctx, harnessrun.TurnFace{
		MaxSteps: maxBenchSubAgentSteps,
	}, harnessrun.TurnDeps{
		Provider:        cfg.provider,
		Models:          cfg.models,
		Model:           cfg.model,
		Effort:          cfg.effort,
		EffortCeiling:   cfg.effortCeiling,
		SystemPrompt:    cfg.systemPrompt,
		CoreToolsOnly:   cfg.coreToolsOnly,
		AssertInvariant: cfg.assertInvariant,
		SessionID:       cfg.sessionID,
		RepoPath:        cfg.repoPath,
		Log:             childLog,
		Tools:           childTools,
	})
	if err != nil {
		return devcouncil.SubAgentResult{}, fmt.Errorf("manvibench: build sub-agent loop: %w", err)
	}

	outcome, runErr := loop.Run(childCtx, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: req.Prompt}},
	})

	usage := subAgentUsageFromOutcome(cfg.provider, cfg.model, outcome)
	res := devcouncil.SubAgentResult{
		Summary:        strings.TrimSpace(outcome.Final.Text()),
		Steps:          outcome.Steps,
		Usage:          usage,
		Wrote:          outcome.Wrote,
		WroteTruncated: outcome.WroteTruncated,
	}
	meter.Record(res)

	if runErr != nil {
		return res, fmt.Errorf("sub-agent %q failed: %w", req.Label, runErr)
	}
	if res.Summary == "" {
		return res, fmt.Errorf("sub-agent %q ran %d step(s) and produced no answer", req.Label, outcome.Steps)
	}
	return res, nil
}

func subAgentUsageFromOutcome(provider llm.Provider, model string, outcome agent.Outcome) devcouncil.SubAgentUsage {
	modelLabel := model
	if provider != nil && provider.Name() != "" {
		modelLabel = provider.Name() + "/" + model
	}
	return devcouncil.SubAgentUsage{
		Model:              modelLabel,
		InputTokens:        outcome.Usage.InputTokens,
		OutputTokens:       outcome.Usage.OutputTokens,
		ReasoningTokens:    outcome.Usage.ReasoningTokens,
		CacheReadTokens:    outcome.Usage.CacheReadTokens,
		CacheWriteTokens:   outcome.Usage.CacheWriteTokens,
		WebSearchRequests:  outcome.Usage.WebSearchRequests,
		CostNanoUSD:        outcome.CostNanoUSD,
		SettledCostNanoUSD: outcome.SettledCostNanoUSD,
		PricingSource:      outcome.PricingSource,
		TaskID:             outcome.TaskID,
		UnpricedSteps:      outcome.UnpricedSteps,
	}
}

// benchSurfaceDeadEnds names tools stranded by a role's surface narrowing:
// offered in narrowed while a prerequisite they require was removed relative
// to floor. Mirrors surfaceDeadEnds in cmd/manvi/subagent.go.
func benchSurfaceDeadEnds(parent, floor, narrowed *tools.Registry) []string {
	inherited := map[string]bool{}
	for _, gap := range parent.UnsatisfiedIn(floor.Schemas()) {
		inherited[gap] = true
	}
	var added []string
	for _, gap := range parent.UnsatisfiedIn(narrowed.Schemas()) {
		if !inherited[gap] {
			added = append(added, gap)
		}
	}
	return added
}
