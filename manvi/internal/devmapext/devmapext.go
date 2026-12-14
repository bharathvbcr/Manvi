// Package devmapext consolidates argument validation, CLI flag construction,
// and bounded subprocess execution for the extended DevMap operations beyond
// DevCouncil's dc/devmap.Client.Advanced kinds.
package devmapext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/proc"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

// Extended DevMap query kinds passed through alongside the 5 kinds in
// DevCouncil's dc/devmap.Client.Advanced (explore, impact, trace, affected,
// ask_evidence).
const (
	QueryBlast     devmap.QueryKind = "blast"
	QuerySuspects  devmap.QueryKind = "suspects"
	QuerySkeleton  devmap.QueryKind = "skeleton"
	QueryLiterals  devmap.QueryKind = "literals"
	QueryDocDrift  devmap.QueryKind = "doc_drift"
	QueryRoutes    devmap.QueryKind = "routes"
	QueryAPIImpact devmap.QueryKind = "api_impact"
	QueryCypher    devmap.QueryKind = "cypher"
	QueryPreview   devmap.QueryKind = "preview"
	QueryAccess    devmap.QueryKind = "access"
	QueryWriters   devmap.QueryKind = "writers"

	DefaultMaxOutputBytes  = 1 << 20
	DefaultMaxStderrBytes  = 32 << 10
	DefaultMaxPreviewBytes = 512 << 10
	DefaultTimeout         = 30 * time.Second
	DefaultProbeTimeout    = 5 * time.Second
	DefaultMaxDepth        = 64
	DefaultMaxBudget       = 100000
	DefaultMaxLimit        = 500
	DefaultMaxTargets      = 64
	procWaitDelay          = 5 * time.Second
)

// ErrSubcommandUnsupported is returned when the installed devmap binary does
// not support an additive extended subcommand (such as access or writers).
var ErrSubcommandUnsupported = errors.New("devmap binary does not support subcommand")

// Query carries arguments for the 9 extended DevMap operations beyond
// dc/devmap's core AdvancedQuery kinds.
type Query struct {
	Kind          devmap.QueryKind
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

// Bounds configures validation limits for Validate. Zero values fall back to
// package defaults (except DefaultBudget, where 0 leaves Budget optional).
type Bounds struct {
	MaxDepth        int
	DefaultBudget   int
	MaxBudget       int
	MaxLimit        int
	MaxTargets      int
	MaxPreviewBytes int
}

func (b Bounds) withDefaults() Bounds {
	if b.MaxDepth <= 0 {
		b.MaxDepth = DefaultMaxDepth
	}
	if b.MaxBudget <= 0 {
		b.MaxBudget = DefaultMaxBudget
	}
	if b.MaxLimit <= 0 {
		b.MaxLimit = DefaultMaxLimit
	}
	if b.MaxTargets <= 0 {
		b.MaxTargets = DefaultMaxTargets
	}
	if b.MaxPreviewBytes <= 0 {
		b.MaxPreviewBytes = DefaultMaxPreviewBytes
	}
	return b
}

// IsExtendedKind reports whether kind is one of the extended DevMap
// operations executed via CLI.
func IsExtendedKind(kind devmap.QueryKind) bool {
	switch kind {
	case QueryBlast, QuerySuspects, QuerySkeleton, QueryLiterals,
		QueryDocDrift, QueryRoutes, QueryAPIImpact, QueryCypher, QueryPreview,
		QueryAccess, QueryWriters:
		return true
	default:
		return false
	}
}

func safeToken(name, value string, allowLeadingDash bool) (string, error) {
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

// Validate normalizes and validates an extended DevMap query against bounds.
func Validate(in Query, bounds Bounds) (Query, error) {
	b := bounds.withDefaults()

	if in.Depth < 0 || in.Depth > b.MaxDepth {
		return Query{}, fmt.Errorf("depth must be between 0 and %d", b.MaxDepth)
	}
	budget := in.Budget
	if budget == 0 && b.DefaultBudget > 0 {
		budget = b.DefaultBudget
	}
	if budget < 0 || budget > b.MaxBudget {
		return Query{}, fmt.Errorf("budget must be between 0 and %d", b.MaxBudget)
	}
	if in.Limit < 0 || in.Limit > b.MaxLimit {
		return Query{}, fmt.Errorf("limit must be between 0 and %d", b.MaxLimit)
	}
	if in.MinConfidence < 0 || in.MinConfidence > 1 {
		return Query{}, errors.New("min_confidence must be between 0 and 1")
	}
	if len(in.Targets) > b.MaxTargets {
		return Query{}, fmt.Errorf("at most %d targets may be given", b.MaxTargets)
	}

	q := Query{
		Kind:          in.Kind,
		Depth:         in.Depth,
		Budget:        budget,
		MinConfidence: in.MinConfidence,
		Exact:         in.Exact,
		Limit:         in.Limit,
	}
	var err error
	allowDashQuery := in.Kind == QueryLiterals
	if q.Query, err = safeToken("query", in.Query, allowDashQuery); err != nil {
		return Query{}, err
	}
	if q.Since, err = safeToken("since", in.Since, false); err != nil {
		return Query{}, err
	}
	if q.At, err = safeToken("at", in.At, false); err != nil {
		return Query{}, err
	}
	if q.File, err = safeToken("file", in.File, false); err != nil {
		return Query{}, err
	}
	if q.Route, err = safeToken("route", in.Route, false); err != nil {
		return Query{}, err
	}
	if q.Filter, err = safeToken("filter", in.Filter, false); err != nil {
		return Query{}, err
	}
	for _, target := range in.Targets {
		tok, err := safeToken("targets", target, false)
		if err != nil {
			return Query{}, err
		}
		if tok != "" {
			q.Targets = append(q.Targets, tok)
		}
	}
	if in.Content != "" {
		if !utf8.ValidString(in.Content) || strings.ContainsRune(in.Content, 0) {
			return Query{}, errors.New("content contains invalid Unicode or NUL")
		}
		if len(in.Content) > b.MaxPreviewBytes {
			return Query{}, fmt.Errorf("content exceeds %d bytes", b.MaxPreviewBytes)
		}
		q.Content = in.Content
	}

	switch q.Kind {
	case QueryBlast:
		if q.Since == "" && q.At == "" {
			return Query{}, errors.New("blast requires since or at")
		}
		if q.Since != "" && q.At != "" {
			return Query{}, errors.New("blast accepts either since or at, not both")
		}
	case QuerySuspects:
		if q.Query == "" {
			return Query{}, errors.New("suspects requires query (symptom)")
		}
		if q.Since == "" {
			return Query{}, errors.New("suspects requires since")
		}
	case QuerySkeleton:
		if q.File == "" {
			q.File = q.Query
		}
		if q.File == "" {
			return Query{}, errors.New("skeleton requires file (or query)")
		}
	case QueryLiterals:
		if q.Query == "" {
			return Query{}, errors.New("literals requires query")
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
			return Query{}, errors.New("api_impact requires route (or query)")
		}
	case QueryCypher:
		if q.Query == "" {
			return Query{}, errors.New("cypher requires query")
		}
	case QueryPreview:
		if q.File == "" {
			return Query{}, errors.New("preview requires file")
		}
		if q.Content == "" {
			return Query{}, errors.New("preview requires candidate content")
		}
	case QueryAccess:
		if q.Query == "" {
			q.Query = q.File
		}
		if q.Query == "" {
			return Query{}, errors.New("access requires query (symbol or file)")
		}
	case QueryWriters:
		if q.Query == "" {
			q.Query = q.File
		}
		if q.Query == "" {
			return Query{}, errors.New("writers requires query (symbol or field)")
		}
	default:
		return Query{}, fmt.Errorf("unsupported extended query kind %q", q.Kind)
	}
	return q, nil
}

// Args builds the devmap CLI argument vector for a validated extended query.
func Args(root string, q Query) []string {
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
	case QueryAccess:
		args := append([]string{"access"}, base...)
		if q.Depth > 0 {
			args = append(args, "--depth", strconv.Itoa(q.Depth))
		}
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		if q.Limit > 0 {
			args = append(args, "--limit", strconv.Itoa(q.Limit))
		}
		return append(args, q.Query)
	case QueryWriters:
		args := append([]string{"writers"}, base...)
		if q.Depth > 0 {
			args = append(args, "--depth", strconv.Itoa(q.Depth))
		}
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		if q.Limit > 0 {
			args = append(args, "--limit", strconv.Itoa(q.Limit))
		}
		return append(args, q.Query)
	default:
		return nil
	}
}

// qualifyStatus reads the index status the way dc/devmap.Client.Advanced does
// and refuses one that cannot qualify an answer: see ValidateStatus.
func qualifyStatus(ctx context.Context, client *devmap.Client, kind string) (*devmap.Status, error) {
	status, err := client.Status(ctx)
	if err != nil {
		return nil, err
	}
	if status == nil || status.HostContractVersion <= 0 {
		// Warm MCP devmap_status omits host_contract_version; qualify against
		// the CLI status endpoint the same way dc/devmap.Client.Advanced does.
		cliStatus, cliErr := devmap.New(client.Binary, client.Root).Status(ctx)
		if cliErr != nil {
			return nil, cliErr
		}
		status = cliStatus
	}
	if err := ValidateStatus(status, kind); err != nil {
		return nil, err
	}
	return status, nil
}

// ValidateStatus refuses a status that cannot qualify an answer of this kind: a
// missing or contract-less one, an index whose reader or query side is not
// ready, one that names no concrete snapshot (database path and generation),
// or one that explicitly disables the kind's capability. A capability key that
// is absent is not a refusal: older devmaps do not advertise the extended kinds.
func ValidateStatus(status *devmap.Status, kind string) error {
	if status == nil || status.HostContractVersion <= 0 {
		return errors.New("devmap returned no usable index status")
	}
	if !status.ReaderReady || !status.QueryReady {
		return fmt.Errorf("devmap query is not ready (schema_relation=%q reader_ready=%t query_ready=%t)",
			status.SchemaRelation, status.ReaderReady, status.QueryReady)
	}
	if strings.TrimSpace(status.DBPath) == "" || status.GenerationID <= 0 {
		return fmt.Errorf("devmap status lacks a concrete snapshot identity (db_path=%q generation_id=%d)",
			status.DBPath, status.GenerationID)
	}
	if raw, exists := status.Capabilities[kind]; exists {
		if available, ok := raw.(bool); !ok || !available {
			if kind == string(QueryAccess) || kind == string(QueryWriters) {
				return fmt.Errorf("%w: devmap capability %q is disabled; this operation is unavailable", ErrSubcommandUnsupported, kind)
			}
			return fmt.Errorf("devmap capability %q is disabled; this operation is unavailable", kind)
		}
	}
	return nil
}

type subcmdCacheKey struct {
	binary string
	subcmd string
}

var (
	subcmdCacheMu sync.Mutex
	subcmdCache   = map[subcmdCacheKey]bool{}
)

// binaryIdentity names the devmap executable by path, size, and modification
// time so binary upgrades invalidate cached subcommand probes automatically.
func binaryIdentity(binary string) string {
	info, err := os.Stat(binary)
	if err != nil {
		return binary
	}
	return fmt.Sprintf("%s|%d|%d", binary, info.Size(), info.ModTime().UnixNano())
}

// CapabilitySupported reports whether status.Capabilities explicitly advertises
// kind. known is false when the key is absent (older devmap binaries).
func CapabilitySupported(status *devmap.Status, kind devmap.QueryKind) (supported, known bool) {
	if status == nil || status.Capabilities == nil {
		return false, false
	}
	raw, exists := status.Capabilities[string(kind)]
	if !exists {
		return false, false
	}
	available, ok := raw.(bool)
	return ok && available, true
}

// CachedSubcommandSupport returns a cached fallback probe result for
// (client.Binary, subcmd), keyed by binary identity (path, size, mtime).
func CachedSubcommandSupport(client *devmap.Client, subcmd string) (supported, ok bool) {
	if client == nil || strings.TrimSpace(client.Binary) == "" || strings.TrimSpace(subcmd) == "" {
		return false, false
	}
	key := subcmdCacheKey{binary: binaryIdentity(client.Binary), subcmd: subcmd}
	subcmdCacheMu.Lock()
	supported, ok = subcmdCache[key]
	subcmdCacheMu.Unlock()
	return supported, ok
}

// SupportsSubcommand probes whether client.Binary supports subcmd by running
// `<devmap> <subcmd> --help` with bounded output and timeout, caching definitive
// results per binary identity (path, size, and modification time).
func SupportsSubcommand(ctx context.Context, client *devmap.Client, subcmd string) bool {
	if client == nil || strings.TrimSpace(client.Binary) == "" || strings.TrimSpace(subcmd) == "" {
		return false
	}
	key := subcmdCacheKey{binary: binaryIdentity(client.Binary), subcmd: subcmd}
	subcmdCacheMu.Lock()
	if cached, ok := subcmdCache[key]; ok {
		subcmdCacheMu.Unlock()
		return cached
	}
	subcmdCacheMu.Unlock()

	timeout := DefaultProbeTimeout
	if client.Timeout > 0 && client.Timeout < timeout {
		timeout = client.Timeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// #nosec G204 -- client.Binary is the operator-configured devmap binary; subcmd is a fixed constant.
	cmd := exec.CommandContext(runCtx, client.Binary, subcmd, "--help")
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = procWaitDelay
	cmd.Dir = client.Root
	cmd.Env = childenv.Inherit()
	stdout := NewLimitedBuffer(DefaultMaxStderrBytes)
	stderr := NewLimitedBuffer(DefaultMaxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr, timedOut := proc.RunBounded(runCtx, func() error {
		err := cmd.Run()
		if cmd.Process != nil {
			proc.KillGroup(cmd.Process.Pid)
		}
		return err
	})
	if timedOut || ctx.Err() != nil {
		return false
	}
	supported := runErr == nil || errors.Is(runErr, exec.ErrWaitDelay)
	subcmdCacheMu.Lock()
	subcmdCache[key] = supported
	subcmdCacheMu.Unlock()
	return supported
}

func isUnsupportedSubcommandDetail(detail string) bool {
	low := strings.ToLower(detail)
	return strings.Contains(low, "unrecognized subcommand") ||
		strings.Contains(low, "unknown subcommand") ||
		strings.Contains(low, "unknown command")
}

// Run executes a validated extended DevMap CLI query with bounded stdout/stderr
// buffers and process-group timeout enforcement, qualified against the current
// index status.
func Run(ctx context.Context, client *devmap.Client, q Query) (devmap.AdvancedResult, error) {
	if client == nil {
		return devmap.AdvancedResult{}, errors.New("devmap client is nil")
	}
	status, err := qualifyStatus(devmap.WithCall(ctx), client, string(q.Kind))
	if err != nil {
		return devmap.AdvancedResult{}, err
	}
	args := Args(client.Root, q)
	if len(args) == 0 {
		return devmap.AdvancedResult{}, fmt.Errorf("unsupported extended devmap kind %q", q.Kind)
	}
	if q.Kind == QueryAccess || q.Kind == QueryWriters {
		if supported, known := CapabilitySupported(status, q.Kind); known {
			if !supported {
				return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", ErrSubcommandUnsupported, q.Kind)
			}
		} else if !SupportsSubcommand(ctx, client, args[0]) {
			// A cancelled or expired call never learned whether the
			// subcommand exists; report that, not "unsupported".
			if err := ctx.Err(); err != nil {
				return devmap.AdvancedResult{}, err
			}
			return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", ErrSubcommandUnsupported, q.Kind)
		}
	}
	timeout := client.Timeout
	if timeout <= 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			timeout = DefaultTimeout
		}
	}
	runCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		runCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	// #nosec G204 -- client.Binary is the operator-configured devmap binary; args are validated above.
	cmd := exec.CommandContext(runCtx, client.Binary, args...)
	proc.ConfigureGroup(cmd)
	cmd.WaitDelay = procWaitDelay
	cmd.Dir = client.Root
	cmd.Env = childenv.Inherit()
	if q.Kind == QueryPreview {
		cmd.Stdin = strings.NewReader(q.Content)
	}
	stdout := NewLimitedBuffer(DefaultMaxOutputBytes)
	stderr := NewLimitedBuffer(DefaultMaxStderrBytes)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr, timedOut := proc.RunBounded(runCtx, func() error {
		err := cmd.Run()
		if cmd.Process != nil {
			proc.KillGroup(cmd.Process.Pid)
		}
		return err
	})
	if timedOut {
		return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w", q.Kind, runCtx.Err())
	}
	if runErr != nil && !errors.Is(runErr, exec.ErrWaitDelay) {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if (q.Kind == QueryAccess || q.Kind == QueryWriters) && isUnsupportedSubcommandDetail(detail) {
			return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", ErrSubcommandUnsupported, q.Kind)
		}
		if detail != "" {
			return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w: %s", q.Kind, runErr, detail)
		}
		return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w", q.Kind, runErr)
	}
	if stdout.Overflow() {
		return devmap.AdvancedResult{}, fmt.Errorf("devmap %s output exceeded %d bytes", q.Kind, DefaultMaxOutputBytes)
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 || !json.Valid(raw) {
		return devmap.AdvancedResult{}, fmt.Errorf("devmap %s returned non-JSON output", q.Kind)
	}
	// The status above qualifies the answer only if the index it described is the
	// one the query read. Read it again, outside the call memo that served the
	// first read, and refuse an answer whose snapshot moved underneath it.
	after, err := qualifyStatus(ctx, client, string(q.Kind))
	if err != nil {
		return devmap.AdvancedResult{}, fmt.Errorf("qualify %s result with index status: %w", q.Kind, err)
	}
	if after.DBPath != status.DBPath || after.GenerationID != status.GenerationID {
		return devmap.AdvancedResult{}, fmt.Errorf(
			"devmap index changed during %s (before db=%q generation=%d; after db=%q generation=%d); the answer cannot be qualified atomically",
			q.Kind, status.DBPath, status.GenerationID, after.DBPath, after.GenerationID)
	}
	return devmap.AdvancedResult{
		Data:  json.RawMessage(append([]byte(nil), raw...)),
		Index: status,
	}, nil
}

// LimitedBuffer captures up to limit bytes and discards any excess while
// recording overflow. All methods are safe for concurrent use so a caller
// reading after a timeout never races with an abandoned copy goroutine.
type LimitedBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	limit    int
	overflow bool
}

// NewLimitedBuffer returns a LimitedBuffer capped at limit bytes.
func NewLimitedBuffer(limit int) *LimitedBuffer {
	return &LimitedBuffer{limit: limit}
}

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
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

// Bytes returns a copy of the captured bytes.
func (b *LimitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// String returns the captured bytes as a string.
func (b *LimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Overflow reports whether more than limit bytes were written.
func (b *LimitedBuffer) Overflow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.overflow
}

var _ io.Writer = (*LimitedBuffer)(nil)
