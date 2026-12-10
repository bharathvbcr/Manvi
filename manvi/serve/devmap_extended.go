package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// Extended DevMap query kinds passed through alongside the 5 kinds in
// DevCouncil's dc/devmap.Client.Advanced (explore, impact, trace, affected,
// ask_evidence).
const (
	QueryBlast     = devmapext.QueryBlast
	QuerySuspects  = devmapext.QuerySuspects
	QuerySkeleton  = devmapext.QuerySkeleton
	QueryLiterals  = devmapext.QueryLiterals
	QueryDocDrift  = devmapext.QueryDocDrift
	QueryRoutes    = devmapext.QueryRoutes
	QueryAPIImpact = devmapext.QueryAPIImpact
	QueryCypher    = devmapext.QueryCypher
	QueryPreview   = devmapext.QueryPreview
)

// ExtendedDevmapQuery carries validated arguments for the 9 extended DevMap
// operations beyond dc/devmap's core AdvancedQuery kinds.
type ExtendedDevmapQuery = devmapext.Query

// DevmapExtendedClient is implemented by adapters (including *PooledDevmap)
// that can execute the 9 extended DevMap CLI operations in addition to Status
// and Advanced.
type DevmapExtendedClient interface {
	ExtendedQuery(context.Context, ExtendedDevmapQuery) (mapclient.AdvancedResult, error)
}

func isExtendedDevmapKind(kind mapclient.QueryKind) bool {
	return devmapext.IsExtendedKind(kind)
}

func buildExtendedDevmapQuery(p devmapQueryParams) (ExtendedDevmapQuery, error) {
	return devmapext.Validate(ExtendedDevmapQuery{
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
	}, devmapext.Bounds{})
}

func extendedDevmapArgs(root string, q ExtendedDevmapQuery) []string {
	return devmapext.Args(root, q)
}

func validateExtendedDevmapResult(res mapclient.AdvancedResult) error {
	if res.Index == nil || res.Index.HostContractVersion <= 0 {
		return errors.New("devmap returned no index status")
	}
	if len(bytes.TrimSpace(res.Data)) == 0 || !json.Valid(res.Data) {
		return errors.New("devmap returned invalid JSON data")
	}
	return nil
}

// ExtendedQuery executes one of the 9 extended DevMap operations through the
// pooled binary, qualified against the current index status.
func (w *PooledDevmap) ExtendedQuery(ctx context.Context, q ExtendedDevmapQuery) (mapclient.AdvancedResult, error) {
	c, done, err := w.open()
	if err != nil {
		return mapclient.AdvancedResult{}, err
	}
	defer done()
	// devmapext.Run qualifies against index status and falls back to the CLI
	// status endpoint when warm MCP status omits host_contract_version.
	return devmapext.Run(ctx, c, q)
}
