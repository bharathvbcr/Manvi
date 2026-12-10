package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// Extended DevMap query kinds passed through alongside the 5 kinds in
// DevCouncil's dc/devmap.Client.Advanced (explore, impact, trace, affected,
// ask_evidence).
const (
	QueryBlast     mapclient.QueryKind = "blast"
	QuerySuspects  mapclient.QueryKind = "suspects"
	QuerySkeleton  mapclient.QueryKind = "skeleton"
	QueryLiterals  mapclient.QueryKind = "literals"
	QueryDocDrift  mapclient.QueryKind = "doc_drift"
	QueryRoutes    mapclient.QueryKind = "routes"
	QueryAPIImpact mapclient.QueryKind = "api_impact"
	QueryCypher    mapclient.QueryKind = "cypher"
	QueryPreview   mapclient.QueryKind = "preview"

	maxExtendedDevmapOutput  = 1 << 20
	maxExtendedPreviewBytes  = 512 << 10
	extendedDevmapTimeout    = 30 * time.Second
	maxExtendedDevmapDepth   = 64
	maxExtendedDevmapBudget  = 100000
	maxExtendedDevmapLimit   = 500
	maxExtendedDevmapTargets = 64
)

// ExtendedDevmapQuery carries validated arguments for the 9 extended DevMap
// operations beyond dc/devmap's core AdvancedQuery kinds.
type ExtendedDevmapQuery struct {
	Kind          mapclient.QueryKind
	Query         string
	Targets       []string
	Depth         int
	Budget        int
	MinConfidence float64
	Since         string
	At            string
	File          string
	Content       string
	Route         string
	Filter        string
	Exact         bool
	Limit         int
}

// DevmapExtendedClient is implemented by adapters (including *PooledDevmap)
// that can execute the 9 extended DevMap CLI operations in addition to Status
// and Advanced.
type DevmapExtendedClient interface {
	ExtendedQuery(context.Context, ExtendedDevmapQuery) (mapclient.AdvancedResult, error)
}

func isExtendedDevmapKind(kind mapclient.QueryKind) bool {
	switch kind {
	case QueryBlast, QuerySuspects, QuerySkeleton, QueryLiterals,
		QueryDocDrift, QueryRoutes, QueryAPIImpact, QueryCypher, QueryPreview:
		return true
	default:
		return false
	}
}

func safeDevmapToken(name, value string, allowLeadingDash bool) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", nil
	}
	if !utf8.ValidString(trimmed) || strings.ContainsRune(trimmed, 0) {
		return "", fmt.Errorf("%s contains invalid Unicode or NUL", name)
	}
	if !allowLeadingDash && strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%s must not start with '-'", name)
	}
	return trimmed, nil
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
	if p.MinConfidence < 0 || p.MinConfidence > 1 {
		return ExtendedDevmapQuery{}, errors.New("min_confidence must be between 0 and 1")
	}
	if len(p.Targets) > maxExtendedDevmapTargets {
		return ExtendedDevmapQuery{}, fmt.Errorf("at most %d targets may be given", maxExtendedDevmapTargets)
	}

	q := ExtendedDevmapQuery{
		Kind:          p.Kind,
		Depth:         p.Depth,
		Budget:        p.Budget,
		MinConfidence: p.MinConfidence,
		Exact:         p.Exact,
		Limit:         p.Limit,
	}
	var err error
	allowDashQuery := p.Kind == QueryLiterals
	if q.Query, err = safeDevmapToken("query", p.Query, allowDashQuery); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	if q.Since, err = safeDevmapToken("since", p.Since, false); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	if q.At, err = safeDevmapToken("at", p.At, false); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	if q.File, err = safeDevmapToken("file", p.File, false); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	if q.Route, err = safeDevmapToken("route", p.Route, false); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	if q.Filter, err = safeDevmapToken("filter", p.Filter, false); err != nil {
		return ExtendedDevmapQuery{}, err
	}
	for _, target := range p.Targets {
		tok, err := safeDevmapToken("targets", target, false)
		if err != nil {
			return ExtendedDevmapQuery{}, err
		}
		if tok != "" {
			q.Targets = append(q.Targets, tok)
		}
	}
	if p.Content != "" {
		if !utf8.ValidString(p.Content) || strings.ContainsRune(p.Content, 0) {
			return ExtendedDevmapQuery{}, errors.New("content contains invalid Unicode or NUL")
		}
		if len(p.Content) > maxExtendedPreviewBytes {
			return ExtendedDevmapQuery{}, fmt.Errorf("content exceeds %d bytes", maxExtendedPreviewBytes)
		}
		q.Content = p.Content
	}

	switch q.Kind {
	case QueryBlast:
		if q.Since == "" && q.At == "" {
			return ExtendedDevmapQuery{}, errors.New("blast requires since or at")
		}
		if q.Since != "" && q.At != "" {
			return ExtendedDevmapQuery{}, errors.New("blast accepts either since or at, not both")
		}
	case QuerySuspects:
		if q.Query == "" {
			return ExtendedDevmapQuery{}, errors.New("suspects requires query (symptom)")
		}
		if q.Since == "" {
			return ExtendedDevmapQuery{}, errors.New("suspects requires since")
		}
	case QuerySkeleton:
		if q.File == "" {
			q.File = q.Query
		}
		if q.File == "" {
			return ExtendedDevmapQuery{}, errors.New("skeleton requires file (or query)")
		}
	case QueryLiterals:
		if q.Query == "" {
			return ExtendedDevmapQuery{}, errors.New("literals requires query")
		}
	case QueryDocDrift:
		// Optional targets (paths) and budget; no required arguments.
	case QueryRoutes:
		if q.Filter == "" {
			q.Filter = q.Query
		}
	case QueryAPIImpact:
		if q.Route == "" {
			q.Route = q.Query
		}
		if q.Route == "" {
			return ExtendedDevmapQuery{}, errors.New("api_impact requires route (or query)")
		}
	case QueryCypher:
		if q.Query == "" {
			return ExtendedDevmapQuery{}, errors.New("cypher requires query")
		}
	case QueryPreview:
		if q.File == "" {
			return ExtendedDevmapQuery{}, errors.New("preview requires file")
		}
		if p.Content == "" {
			return ExtendedDevmapQuery{}, errors.New("preview requires candidate content")
		}
	default:
		return ExtendedDevmapQuery{}, fmt.Errorf("unsupported extended query kind %q", q.Kind)
	}
	return q, nil
}

func extendedDevmapArgs(root string, q ExtendedDevmapQuery) []string {
	base := []string{"--root", root, "--json"}
	switch q.Kind {
	case QueryBlast:
		args := append([]string{"blast"}, base...)
		if q.Since != "" {
			args = append(args, "--since", q.Since)
		}
		if q.At != "" {
			args = append(args, "--at", q.At)
		}
		if q.Depth > 0 {
			args = append(args, "--depth", strconv.Itoa(q.Depth))
		}
		return args
	case QuerySuspects:
		args := append([]string{"suspects"}, base...)
		args = append(args, "--since", q.Since)
		if q.Depth > 0 {
			args = append(args, "--depth", strconv.Itoa(q.Depth))
		}
		return append(args, q.Query)
	case QuerySkeleton:
		args := append([]string{"skeleton"}, base...)
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		return append(args, q.File)
	case QueryLiterals:
		args := append([]string{"literals"}, base...)
		if q.Exact {
			args = append(args, "--exact")
		}
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		return append(args, "--", q.Query)
	case QueryDocDrift:
		args := append([]string{"doc-drift"}, base...)
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		return append(args, q.Targets...)
	case QueryRoutes:
		args := append([]string{"routes"}, base...)
		if q.Filter != "" {
			args = append(args, "--filter", q.Filter)
		}
		return args
	case QueryAPIImpact:
		args := append([]string{"api-impact"}, base...)
		return append(args, q.Route)
	case QueryCypher:
		args := append([]string{"cypher"}, base...)
		if q.Limit > 0 {
			args = append(args, "--limit", strconv.Itoa(q.Limit))
		}
		return append(args, q.Query)
	case QueryPreview:
		args := append([]string{"preview"}, base...)
		args = append(args, "--file", q.File, "--content", "-")
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		if q.MinConfidence > 0 {
			args = append(args, "--min-confidence", strconv.FormatFloat(q.MinConfidence, 'f', -1, 64))
		}
		return args
	default:
		return nil
	}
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
	status, err := c.Status(ctx)
	if err != nil {
		return mapclient.AdvancedResult{}, err
	}
	if status == nil || status.HostContractVersion <= 0 {
		// Warm MCP devmap_status omits host_contract_version; qualify against
		// the CLI status endpoint the same way dc/devmap.Client.Advanced does.
		cliStatus, cliErr := mapclient.New(c.Binary, c.Root).Status(ctx)
		if cliErr != nil {
			return mapclient.AdvancedResult{}, cliErr
		}
		status = cliStatus
	}
	if status == nil || status.HostContractVersion <= 0 {
		return mapclient.AdvancedResult{}, errors.New("devmap returned no usable index status")
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, extendedDevmapTimeout)
		defer cancel()
	}
	args := extendedDevmapArgs(c.Root, q)
	if len(args) == 0 {
		return mapclient.AdvancedResult{}, fmt.Errorf("unsupported extended devmap kind %q", q.Kind)
	}
	// #nosec G204 -- c.Binary is operator-configured devmap binary; args are validated above.
	cmd := exec.CommandContext(runCtx, c.Binary, args...)
	cmd.Dir = c.Root
	cmd.Env = childenv.Inherit()
	if q.Kind == QueryPreview {
		cmd.Stdin = strings.NewReader(q.Content)
	}
	var stdout, stderr limitedBuffer
	stdout.limit = maxExtendedDevmapOutput
	stderr.limit = 32 << 10
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if detail != "" {
			return mapclient.AdvancedResult{}, fmt.Errorf("devmap %s: %w: %s", q.Kind, err, detail)
		}
		return mapclient.AdvancedResult{}, fmt.Errorf("devmap %s: %w", q.Kind, err)
	}
	if stdout.overflow {
		return mapclient.AdvancedResult{}, fmt.Errorf("devmap %s output exceeded %d bytes", q.Kind, maxExtendedDevmapOutput)
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if !json.Valid(raw) {
		return mapclient.AdvancedResult{}, fmt.Errorf("devmap %s returned non-JSON output", q.Kind)
	}
	return mapclient.AdvancedResult{
		Data:  json.RawMessage(append([]byte(nil), raw...)),
		Index: status,
	}, nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.overflow = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.overflow = true
		_, _ = b.buf.Write(p[:remaining])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *limitedBuffer) String() string { return b.buf.String() }

var _ io.Writer = (*limitedBuffer)(nil)
