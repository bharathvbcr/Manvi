package serve

import (
	"context"
	"fmt"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
)

// Extended DevMap query kinds re-exported from DevCouncil's shared dc/devmap
// package alongside the 5 core kinds in Client.Advanced.
const (
	QueryBlast     = mapclient.QueryBlast
	QuerySuspects  = mapclient.QuerySuspects
	QuerySkeleton  = mapclient.QuerySkeleton
	QueryLiterals  = mapclient.QueryLiterals
	QueryDocDrift  = mapclient.QueryDocDrift
	QueryRoutes    = mapclient.QueryRoutes
	QueryAPIImpact = mapclient.QueryAPIImpact
	QueryCypher    = mapclient.QueryCypher
	QueryPreview   = mapclient.QueryPreview

	maxExtendedDevmapDepth   = 64
	maxExtendedDevmapBudget  = 100000
	maxExtendedDevmapLimit   = 500
	maxExtendedDevmapTargets = 64
)

// ExtendedDevmapQuery aliases DevCouncil's shared ExtendedQuery type so serve
// and devcouncil share one contract and one CLI argument builder.
type ExtendedDevmapQuery = mapclient.ExtendedQuery

// DevmapExtendedClient is implemented by adapters (including *PooledDevmap)
// that can execute the 9 extended DevMap CLI operations in addition to Status
// and Advanced.
type DevmapExtendedClient interface {
	ExtendedQuery(context.Context, ExtendedDevmapQuery) (mapclient.AdvancedResult, error)
}

func isExtendedDevmapKind(kind mapclient.QueryKind) bool {
	return mapclient.IsExtendedQueryKind(kind)
}

func buildExtendedDevmapQuery(p devmapQueryParams) (ExtendedDevmapQuery, error) {
	if p.Depth < 0 || p.Depth > maxExtendedDevmapDepth {
		return ExtendedDevmapQuery{}, fmt.Errorf("depth must be between 0 and %d", maxExtendedDevmapDepth)
	}
	if p.Budget < 0 || p.Budget > maxExtendedDevmapBudget {
		return ExtendedDevmapQuery{}, fmt.Errorf("budget must be between 0 and %d", maxExtendedDevmapBudget)
	}
	if p.Limit < 0 || p.Limit > maxExtendedDevmapLimit {
		return ExtendedDevmapQuery{}, fmt.Errorf("limit must be between 0 and %d", maxExtendedDevmapLimit)
	}
	if len(p.Targets) > maxExtendedDevmapTargets {
		return ExtendedDevmapQuery{}, fmt.Errorf("at most %d targets may be given", maxExtendedDevmapTargets)
	}

	q := ExtendedDevmapQuery{
		Kind:          p.Kind,
		Query:         p.Query,
		Targets:       p.Targets,
		Depth:         p.Depth,
		Budget:        p.Budget,
		MinConfidence: p.MinConfidence,
		Since:         p.Since,
		At:            p.At,
		File:          p.File,
		Content:       p.Content,
		Route:         p.Route,
		Filter:        p.Filter,
		Exact:         p.Exact,
		Limit:         p.Limit,
	}
	if err := mapclient.ValidateExtendedQuery(q); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	return q, nil
}

func validateExtendedDevmapResult(kind mapclient.QueryKind, res mapclient.AdvancedResult) error {
	return mapclient.ValidateExtendedResult(kind, res)
}

// ExtendedQuery delegates to DevCouncil's shared dc/devmap.Client.Extended,
// which verifies kernel_capabilities() before spawning devmap and qualifies
// the result atomically against the index generation.
func (w *PooledDevmap) ExtendedQuery(ctx context.Context, q ExtendedDevmapQuery) (mapclient.AdvancedResult, error) {
	c, done, err := w.open()
	if err != nil {
		return mapclient.AdvancedResult{}, err
	}
	defer done()
	return c.Extended(ctx, q)
}
