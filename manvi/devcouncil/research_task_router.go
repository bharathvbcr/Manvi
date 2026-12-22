//go:build research_task_router

package devcouncil

import (
	"context"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

const (
	preDispatchBlastDepth   = 4
	preDispatchBlastTimeout = 2 * time.Second
)

// taskRouterBlastTimeout bounds pre-dispatch `devmap blast` collection.
// Package-level var so tests can exercise timeout fallback without waiting 2s.
var taskRouterBlastTimeout = preDispatchBlastTimeout

type taskRouterHints struct {
	blast       *agents.BlastSignals
	hasVerifier bool
}

func (r *Registry) hasTaskRouterVerifier() bool {
	if r == nil {
		return false
	}
	return strings.TrimSpace(r.deps.VerifierBinary) != "" || r.deps.Gate != nil
}

func (r *Registry) collectTaskRouterHints(ctx context.Context, roles []resolvedRole, readOnlyFlags []bool) taskRouterHints {
	if !agents.TaskRouterEnabled() {
		return taskRouterHints{}
	}
	needsBlast := false
	for i, role := range roles {
		ro := !role.routeDef().EnableWriteTools
		if i < len(readOnlyFlags) && readOnlyFlags[i] {
			ro = true
		}
		if !ro {
			needsBlast = true
			break
		}
	}
	hints := taskRouterHints{
		hasVerifier: r.hasTaskRouterVerifier(),
	}
	if !needsBlast {
		return hints
	}
	var client *devmap.Client
	if r != nil {
		client = r.deps.Map
	}
	hints.blast = collectPreDispatchBlast(ctx, client)
	return hints
}

// collectPreDispatchBlast runs a bounded `devmap blast --since HEAD --json`
// query through devmapext and decodes it with DevCouncil's devmap.DecodeBlast
// (the same decoder used by manvi/serve/pr_review_devmap.go).
//
// When client is nil, the binary is missing, the query times out, or decoding
// fails, it returns &agents.BlastSignals{TimedOut: true} so RouteWithContext
// falls back cleanly to static agents.Route.
func collectPreDispatchBlast(ctx context.Context, client *devmap.Client) *agents.BlastSignals {
	if client == nil {
		return &agents.BlastSignals{TimedOut: true}
	}
	timeout := taskRouterBlastTimeout
	if timeout <= 0 {
		timeout = preDispatchBlastTimeout
	}
	blastCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	q, err := devmapext.Validate(devmapext.Query{
		Kind:  devmapext.QueryBlast,
		Since: "HEAD",
		Depth: preDispatchBlastDepth,
	}, devmapext.Bounds{})
	if err != nil {
		return &agents.BlastSignals{TimedOut: true}
	}

	res, err := runExtendedCodeCLI(blastCtx, client, q)
	if err != nil {
		return &agents.BlastSignals{TimedOut: true}
	}
	signals, err := blastSignalsFromDevMap(res.Data)
	if err != nil {
		return &agents.BlastSignals{TimedOut: true}
	}
	return signals
}

// blastSignalsFromDevMap decodes raw `devmap blast --json` output via
// devmap.DecodeBlast and summarizes it into agents.BlastSignals.
func blastSignalsFromDevMap(raw []byte) (*agents.BlastSignals, error) {
	b, err := devmap.DecodeBlast(raw)
	if err != nil {
		return nil, err
	}
	files := make(map[string]struct{}, len(b.ChangedFiles)+len(b.Impacted))
	for _, cf := range b.ChangedFiles {
		if p := strings.TrimSpace(cf.Path); p != "" {
			files[p] = struct{}{}
		}
	}
	maxDist := 0
	for _, imp := range b.Impacted {
		if p := strings.TrimSpace(imp.FilePath); p != "" {
			files[p] = struct{}{}
		}
		if imp.Distance > maxDist {
			maxDist = imp.Distance
		}
	}
	return &agents.BlastSignals{
		ImpactedFiles:    len(files),
		ImpactedSymbols:  len(b.Impacted),
		AffectedTests:    len(b.Tests),
		MaxDistance:      maxDist,
		Complete:         b.Complete,
		UnavailableCount: len(b.Unavailable),
		TimedOut:         false,
	}, nil
}

func routeChildWithTaskRouter(req *SubAgentRequest, def agents.Definition, explicitTier agents.Tier, width int, hints taskRouterHints) {
	if !agents.TaskRouterEnabled() {
		req.Tier = agents.Route(def, req.ReadOnly, false, width)
		if explicitTier != "" {
			req.Tier = explicitTier
		}
		return
	}
	dctx := agents.DispatchContext{
		Role:        def,
		ReadOnly:    req.ReadOnly,
		Verdict:     false,
		Width:       width,
		Blast:       hints.blast,
		HasVerifier: hints.hasVerifier,
	}
	decision := agents.RouteWithContext(dctx)
	fanoutN := agents.SelectiveFanoutWidth(dctx, agents.DefaultTaskRouterPolicy())

	req.Tier = decision.Tier
	req.Mechanical = decision.Mechanical
	req.FanoutN = fanoutN
	if explicitTier != "" {
		req.Tier = explicitTier
		req.Mechanical = false
	}
}
