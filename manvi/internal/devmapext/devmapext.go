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
	"path/filepath"
	"slices"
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
	// QueryClones reports duplicated symbol bodies, optionally only the
	// groups holding a symbol from one repository-relative file.
	QueryClones devmap.QueryKind = "clones"
	// QueryRepoMap builds a token-budgeted PageRank-ranked whole-repository
	// symbol map, optionally boosted by focus paths (Targets).
	QueryRepoMap devmap.QueryKind = "repo_map"
	// QueryNeighbors is direct callers and callees of up to 16 symbols in one
	// answer. It is for callers inside Manvi and always runs the CLI: the
	// warm server's answer is bounded at 64 KiB, which one much-used symbol
	// exceeds. It is not in extendedKinds, which is what agents are offered.
	QueryNeighbors devmap.QueryKind = "neighbors"
	// QueryDiffCheck is every caller of the declarations a range changed or
	// removed. Like QueryNeighbors it is for callers inside Manvi, and CLI only.
	QueryDiffCheck devmap.QueryKind = "diff_check"

	DefaultMaxOutputBytes  = 1 << 20
	DefaultMaxStderrBytes  = 32 << 10
	DefaultMaxPreviewBytes = 512 << 10
	DefaultTimeout         = 30 * time.Second
	DefaultProbeTimeout    = 5 * time.Second
	DefaultMaxDepth        = 64
	DefaultMaxBudget       = 100000
	DefaultMaxLimit        = 500
	DefaultMaxTargets      = 64
	MaxNeighborTargets     = 16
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

// extendedKinds is every extended DevMap operation executed via CLI, in the
// order devcouncil_code_extended advertises them. It is the one list: the
// tool's schema enum, its refusal text and IsExtendedKind all read it, so a
// new kind is added here and nowhere else.
var extendedKinds = []devmap.QueryKind{
	QueryBlast, QuerySuspects, QuerySkeleton, QueryLiterals,
	QueryDocDrift, QueryRoutes, QueryAPIImpact, QueryCypher, QueryPreview,
	QueryAccess, QueryWriters, QueryClones, QueryRepoMap,
}

// ExtendedKinds returns the extended DevMap operations, in advertised order.
func ExtendedKinds() []devmap.QueryKind { return slices.Clone(extendedKinds) }

// IsExtendedKind reports whether kind is one of the extended DevMap
// operations executed via CLI.
func IsExtendedKind(kind devmap.QueryKind) bool {
	return slices.Contains(extendedKinds, kind)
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
	case QueryClones:
		// file is an optional path filter; a clones answer without one
		// covers the whole repository.
		if q.File == "" {
			q.File = q.Query
		}
	case QueryNeighbors:
		if len(q.Targets) == 0 || len(q.Targets) > MaxNeighborTargets || q.Depth < 1 || q.Budget < 1 {
			return Query{}, fmt.Errorf("neighbors requires 1..%d targets, a depth and a budget", MaxNeighborTargets)
		}
	case QueryDiffCheck:
		if q.Since == "" {
			return Query{}, errors.New("diff_check requires since")
		}
	case QueryRepoMap:
		// Optional budget, targets (focus_paths), and min_confidence; no required args.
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
		// devmap cuts an answer at 256 KiB unless told what its reader holds.
		return append(args, "--max-json-bytes="+strconv.Itoa(DefaultMaxOutputBytes-1))
	case QueryNeighbors:
		args := append([]string{"neighbors"}, base...)
		args = append(args, "--budget", strconv.Itoa(q.Budget), "--depth", strconv.Itoa(q.Depth),
			"--max-json-bytes="+strconv.Itoa(DefaultMaxOutputBytes-1), "--")
		return append(args, q.Targets...)
	case QueryDiffCheck:
		args := append([]string{"diff-check"}, base...)
		return append(args, "--since="+q.Since, "--max-json-bytes="+strconv.Itoa(DefaultMaxOutputBytes-1))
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
	case QueryClones:
		args := append([]string{"clones"}, base...)
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		if q.File != "" {
			args = append(args, "--path", q.File)
		}
		return args
	case QueryRepoMap:
		args := append([]string{"repo-map"}, base...)
		if q.Budget > 0 {
			args = append(args, "--budget", strconv.Itoa(q.Budget))
		}
		for _, focus := range q.Targets {
			args = append(args, "--focus-path", focus)
		}
		if q.MinConfidence > 0 {
			args = append(args, "--min-confidence", strconv.FormatFloat(q.MinConfidence, 'f', -1, 64))
		}
		return args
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

// statusQualifiesWarm reports whether a status response carries all
// host-contract fields needed to qualify a query directly without spawning a
// cold CLI `devmap --json status` process.
func statusQualifiesWarm(status *devmap.Status) bool {
	return devmap.QualifiesWarmStatus(status)
}

// qualifyStatus reads the index status the way dc/devmap.Client.Advanced does
// and refuses one that cannot qualify an answer: see ValidateStatus.
func qualifyStatus(ctx context.Context, client *devmap.Client, kind string) (*devmap.Status, error) {
	status, err := client.Status(ctx)
	if err != nil {
		return nil, err
	}
	if !devmap.QualifiesWarmStatus(status) && (status == nil || !devmap.IsSupportedHostContractVersion(status.HostContractVersion) || strings.TrimSpace(status.DBPath) == "") {
		// Warm MCP devmap_status omitted required host-contract fields;
		// qualify against the CLI status endpoint.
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
// missing or contract-mismatched one, an index whose reader or query side is not
// ready, one that names no concrete snapshot (database path and generation),
// or one that explicitly disables the kind's capability. A capability key that
// is absent is not a refusal: older devmaps do not advertise the extended kinds.
func ValidateStatus(status *devmap.Status, kind string) error {
	if err := devmap.ValidateHostContractStatus(status); err != nil {
		if status != nil && !devmap.IsSupportedHostContractVersion(status.HostContractVersion) {
			return fmt.Errorf("%w (rebuild devmap from DevCouncil or run `bash scripts/install.sh --with-components`)", err)
		}
		return err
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

type probeCacheKey struct {
	binaryPath string
	size       int64
	modTimeNS  int64
	subcmd     string
}

type subcommandProbe struct {
	supported bool
	hasDepth  bool
	hasBudget bool
	hasLimit  bool
}

const maxProbeCacheEntries = 256

var (
	probeCacheMu sync.RWMutex
	probeCache   = make(map[probeCacheKey]subcommandProbe)
)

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
// (client.Binary, subcmd), keyed by resolved binary identity (path, size, mtime).
func CachedSubcommandSupport(client *devmap.Client, subcmd string) (supported, ok bool) {
	if client == nil || strings.TrimSpace(client.Binary) == "" || strings.TrimSpace(subcmd) == "" {
		return false, false
	}
	key, cacheable := probeKeyFor(client.Binary, client.Root, subcmd)
	if !cacheable {
		return false, false
	}
	probeCacheMu.RLock()
	cached, ok := probeCache[key]
	probeCacheMu.RUnlock()
	if !ok {
		return false, false
	}
	return cached.supported, true
}

// probeKeyFor names the file a probe of binary run from dir executes. It
// resolves binary the way exec.Cmd does (a bare name through PATH, a path
// as given), and a relative result is
// taken from dir, since the probe and the query run with Dir set to the
// repository root: keying on the process's working directory instead would
// cache one file's answer under another file's identity, and a change to the
// binary that runs would then never invalidate it.
func probeKeyFor(binary, dir, subcmd string) (probeCacheKey, bool) {
	resolved := binary
	if !strings.ContainsRune(binary, filepath.Separator) && !strings.ContainsRune(binary, '/') {
		// A bare name goes through PATH exactly as exec.Cmd resolves it
		// (including its refusal of a relative PATH entry). A path with a
		// separator is used as given, as exec.Cmd does, and is not checked
		// against this process's working directory.
		found, err := exec.LookPath(binary)
		if err != nil {
			return probeCacheKey{}, false
		}
		resolved = found
	}
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(dir, resolved)
	}
	if abs, err := filepath.Abs(resolved); err == nil {
		resolved = abs
	}
	if realPath, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = realPath
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return probeCacheKey{}, false
	}
	return probeCacheKey{
		binaryPath: resolved,
		size:       info.Size(),
		modTimeNS:  info.ModTime().UnixNano(),
		subcmd:     subcmd,
	}, true
}

func isFlagBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', ',', '=', '[', ']', '(', ')', '|', '<', '>':
		return true
	default:
		return false
	}
}

func helpAdvertisesFlag(helpText, flag string) bool {
	if flag == "" || helpText == "" {
		return false
	}
	search := helpText
	for {
		idx := strings.Index(search, flag)
		if idx < 0 {
			return false
		}
		beforeOK := idx == 0 || isFlagBoundary(search[idx-1])
		afterIdx := idx + len(flag)
		afterOK := afterIdx == len(search) || isFlagBoundary(search[afterIdx])
		if beforeOK && afterOK {
			return true
		}
		search = search[afterIdx:]
	}
}

func probeSubcommand(ctx context.Context, client *devmap.Client, subcmd string) subcommandProbe {
	if client == nil || strings.TrimSpace(client.Binary) == "" || strings.TrimSpace(subcmd) == "" {
		return subcommandProbe{}
	}
	key, cacheable := probeKeyFor(client.Binary, client.Root, subcmd)
	if cacheable {
		probeCacheMu.RLock()
		cached, ok := probeCache[key]
		probeCacheMu.RUnlock()
		if ok {
			return cached
		}
	}
	if ctx.Err() != nil {
		return subcommandProbe{}
	}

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
	if timedOut || ctx.Err() != nil || runCtx.Err() != nil {
		return subcommandProbe{}
	}

	var result subcommandProbe
	if runErr == nil || errors.Is(runErr, exec.ErrWaitDelay) {
		helpText := stdout.String() + "\n" + stderr.String()
		result = subcommandProbe{
			supported: true,
			hasDepth:  helpAdvertisesFlag(helpText, "--depth"),
			hasBudget: helpAdvertisesFlag(helpText, "--budget"),
			hasLimit:  helpAdvertisesFlag(helpText, "--limit"),
		}
	}
	if cacheable {
		probeCacheMu.Lock()
		if len(probeCache) >= maxProbeCacheEntries {
			clear(probeCache)
		}
		probeCache[key] = result
		probeCacheMu.Unlock()
	}
	return result
}

// SupportsSubcommand probes whether client.Binary supports subcmd by running
// `<devmap> <subcmd> --help` with bounded output and timeout, caching the
// result per resolved binary identity.
func SupportsSubcommand(ctx context.Context, client *devmap.Client, subcmd string) bool {
	return probeSubcommand(ctx, client, subcmd).supported
}

func isUnsupportedSubcommandDetail(detail string) bool {
	low := strings.ToLower(detail)
	return strings.Contains(low, "unrecognized subcommand") ||
		strings.Contains(low, "unknown subcommand") ||
		strings.Contains(low, "unknown command")
}

func isUnexpectedArgumentDetail(detail string) bool {
	low := strings.ToLower(detail)
	return strings.Contains(low, "unexpected argument") ||
		strings.Contains(low, "which wasn't expected") ||
		strings.Contains(low, "unknown flag") ||
		strings.Contains(low, "unrecognized option") ||
		strings.Contains(low, "flag provided but not defined")
}

func execDevmapCommand(runCtx context.Context, client *devmap.Client, q Query, args []string) (*LimitedBuffer, *LimitedBuffer, error, bool) {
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
	return stdout, stderr, runErr, timedOut
}

func isUnsupportedAdvancedQueryError(detail string) bool {
	return strings.Contains(strings.ToLower(detail), "unsupported advanced query")
}

// IsIndexNotReady reports whether err is DevMap saying it has no index it can
// answer from: none was built yet, or its schema is not one this devmap reads.
// The pinned DevCouncil returns no typed error for it, only this text, so the
// match lives here and nowhere else.
func IsIndexNotReady(err error) bool {
	return err != nil && strings.Contains(err.Error(), "devmap query is not ready")
}

func shouldFallbackToExtendedCLI(kind devmap.QueryKind, err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	// The warm server refuses a blast over 64 KiB, which a change of some fifty
	// kilobytes already is. The CLI has no such bound.
	if kind == QueryBlast && strings.Contains(msg, " byte budget") {
		return true
	}
	if strings.Contains(msg, "index changed during") ||
		strings.Contains(msg, "host contract") ||
		IsIndexNotReady(err) ||
		strings.Contains(msg, "exceeded") {
		return false
	}
	if isUnexpectedArgumentDetail(msg) || isUnsupportedSubcommandDetail(msg) || isUnsupportedAdvancedQueryError(msg) {
		return true
	}
	switch kind {
	case QueryAccess, QueryWriters, QueryClones, QueryRepoMap:
		return strings.Contains(msg, "did not advertise capability") ||
			strings.Contains(msg, "depth must be in 1..64, got 0") ||
			strings.Contains(msg, "exit status ")
	default:
		return false
	}
}

// toAdvancedQuery converts a devmapext.Query into a dc/devmap.AdvancedQuery
// when the kind is supported by dc/devmap.Client.Advanced (and therefore by
// Client's persistent warm `devmap mcp` session, with bounded CLI fallback).
func toAdvancedQuery(q Query) (devmap.AdvancedQuery, bool) {
	switch q.Kind {
	case QueryBlast, QuerySuspects, QuerySkeleton, QueryLiterals,
		QueryDocDrift, QueryRoutes, QueryAPIImpact, QueryCypher, QueryPreview,
		QueryAccess, QueryWriters, QueryClones, QueryRepoMap:
		return devmap.AdvancedQuery{
			Kind:          q.Kind,
			Query:         q.Query,
			Targets:       q.Targets,
			Depth:         q.Depth,
			Budget:        q.Budget,
			MinConfidence: q.MinConfidence,
			Since:         q.Since,
			At:            q.At,
			File:          q.File,
			Content:       q.Content,
			Route:         q.Route,
			Filter:        q.Filter,
			Exact:         q.Exact,
			Limit:         q.Limit,
		}, true
	default:
		return devmap.AdvancedQuery{}, false
	}
}

func clientWarmEnabled(client *devmap.Client) bool {
	if w, ok := any(client).(interface{ WarmEnabled() bool }); ok {
		return w.WarmEnabled()
	}
	return false
}

func isAdditiveWarmOnlyKind(kind devmap.QueryKind) bool {
	switch kind {
	case QueryAccess, QueryWriters, QueryClones, QueryRepoMap:
		return true
	default:
		return false
	}
}

// Run executes a validated extended DevMap query qualified against the current
// index status. Extended kinds are routed through client.Advanced so clients
// with warm MCP enabled reuse their persistent `devmap mcp` session (falling
// back transparently to bounded CLI subprocesses when warm mode is off, when
// the server does not support the tool, or when CLI flags differ).
func Run(ctx context.Context, client *devmap.Client, q Query) (devmap.AdvancedResult, error) {
	if client == nil {
		return devmap.AdvancedResult{}, errors.New("devmap client is nil")
	}
	if advQ, ok := toAdvancedQuery(q); ok && (!isAdditiveWarmOnlyKind(q.Kind) || clientWarmEnabled(client)) {
		if advQ.Budget == 0 && client.Budget == 0 {
			advQ.Budget = 2000
		}
		res, err := client.Advanced(ctx, advQ)
		if err == nil {
			if len(res.Data) > DefaultMaxOutputBytes {
				return devmap.AdvancedResult{}, fmt.Errorf("devmap %s output exceeded %d bytes", q.Kind, DefaultMaxOutputBytes)
			}
			return res, nil
		}
		// dc/devmap.Client.Advanced may fall back to CLI flags or fail on older
		// binaries / older dc/devmap pins. Fall through to devmapext's bounded
		// CLI path, which probes subcommand support, strips unsupported flags,
		// and classifies ErrSubcommandUnsupported.
		if ctx.Err() != nil || !shouldFallbackToExtendedCLI(q.Kind, err) {
			return devmap.AdvancedResult{}, err
		}
	}
	status, err := qualifyStatus(devmap.WithCall(ctx), client, string(q.Kind))
	if err != nil {
		return devmap.AdvancedResult{}, err
	}
	filtered := q
	args := Args(client.Root, filtered)
	if len(args) == 0 {
		return devmap.AdvancedResult{}, fmt.Errorf("unsupported extended devmap kind %q", q.Kind)
	}
	if q.Kind == QueryAccess || q.Kind == QueryWriters || q.Kind == QueryClones {
		if supported, known := CapabilitySupported(status, q.Kind); known {
			if !supported {
				return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", ErrSubcommandUnsupported, q.Kind)
			}
		} else {
			probe := probeSubcommand(ctx, client, args[0])
			if !probe.supported {
				// A cancelled or expired call never learned whether the
				// subcommand exists; report that, not "unsupported".
				if err := ctx.Err(); err != nil {
					return devmap.AdvancedResult{}, err
				}
				return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", ErrSubcommandUnsupported, q.Kind)
			}
			if !probe.hasDepth {
				filtered.Depth = 0
			}
			if !probe.hasBudget {
				filtered.Budget = 0
			}
			if !probe.hasLimit {
				filtered.Limit = 0
			}
			args = Args(client.Root, filtered)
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

	stdout, stderr, runErr, timedOut := execDevmapCommand(runCtx, client, filtered, args)
	if timedOut {
		return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w", q.Kind, runCtx.Err())
	}
	if runErr != nil && !errors.Is(runErr, exec.ErrWaitDelay) {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		hasOptionalFlags := filtered.Depth > 0 || filtered.Budget > 0 || filtered.Limit > 0
		if (q.Kind == QueryAccess || q.Kind == QueryWriters || q.Kind == QueryClones) && hasOptionalFlags && isUnexpectedArgumentDetail(detail) {
			bare := filtered
			bare.Depth = 0
			bare.Budget = 0
			bare.Limit = 0
			stdout, stderr, runErr, timedOut = execDevmapCommand(runCtx, client, bare, Args(client.Root, bare))
			if timedOut {
				return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w", q.Kind, runCtx.Err())
			}
			if runErr != nil && !errors.Is(runErr, exec.ErrWaitDelay) {
				detail = strings.TrimSpace(stderr.String())
				if detail == "" {
					detail = strings.TrimSpace(stdout.String())
				}
			}
		}
		if runErr != nil && !errors.Is(runErr, exec.ErrWaitDelay) {
			if (q.Kind == QueryAccess || q.Kind == QueryWriters || q.Kind == QueryClones) && isUnsupportedSubcommandDetail(detail) {
				return devmap.AdvancedResult{}, fmt.Errorf("%w: %s", ErrSubcommandUnsupported, q.Kind)
			}
			if detail != "" {
				return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w: %s", q.Kind, runErr, detail)
			}
			return devmap.AdvancedResult{}, fmt.Errorf("devmap %s: %w", q.Kind, runErr)
		}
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

// DeadForPathsArgs validates repository-relative path prefixes and constructs
// the `devmap dead --root <root> --json [--budget N] --path <p>...` argument
// vector. At least one non-empty path is required.
func DeadForPathsArgs(root string, paths []string, budget int) ([]string, error) {
	if budget < 0 || budget > DefaultMaxBudget {
		return nil, fmt.Errorf("budget must be between 0 and %d", DefaultMaxBudget)
	}
	if len(paths) > DefaultMaxTargets {
		return nil, fmt.Errorf("at most %d paths may be given", DefaultMaxTargets)
	}
	var cleanPaths []string
	for _, p := range paths {
		tok, err := safeToken("path", p, false)
		if err != nil {
			return nil, err
		}
		if tok != "" {
			cleanPaths = append(cleanPaths, tok)
		}
	}
	if len(cleanPaths) == 0 {
		return nil, errors.New("dead requires at least one path")
	}
	args := []string{"dead", "--root", root, "--json"}
	if budget > 0 {
		args = append(args, "--budget", strconv.Itoa(budget))
	}
	for _, p := range cleanPaths {
		args = append(args, "--path", p)
	}
	return args, nil
}

type deadForPathsWire struct {
	Items                  []devmap.DeadSymbol        `json:"items"`
	Hidden                 int                        `json:"hidden"`
	Truncated              bool                       `json:"truncated"`
	Note                   string                     `json:"note"`
	WalkIncomplete         string                     `json:"walk_incomplete"`
	Resolution             json.RawMessage            `json:"resolution"`
	DeadClusters           []devmap.DeadCluster       `json:"dead_clusters"`
	DeadClustersTruncated  int                        `json:"dead_clusters_truncated"`
	DeadClustersIncomplete *string                    `json:"dead_clusters_incomplete"`
	Excluded               *devmap.ExcludedPopulation `json:"excluded"`
}

// DeadForPaths runs `devmap dead --path <file>...` scoped to the given
// repository-relative path prefixes, qualified atomically against the current
// DevMap index snapshot.
func DeadForPaths(ctx context.Context, client *devmap.Client, paths []string, budget int) (devmap.DeadResult, error) {
	if client == nil {
		return devmap.DeadResult{}, errors.New("devmap client is nil")
	}
	if budget == 0 && client.Budget > 0 {
		budget = client.Budget
	}
	args, err := DeadForPathsArgs(client.Root, paths, budget)
	if err != nil {
		return devmap.DeadResult{}, err
	}
	status, err := qualifyStatus(devmap.WithCall(ctx), client, "dead")
	if err != nil {
		return devmap.DeadResult{}, err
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

	stdout, stderr, runErr, timedOut := execDevmapCommand(runCtx, client, Query{}, args)
	if timedOut {
		return devmap.DeadResult{}, fmt.Errorf("devmap dead: %w", runCtx.Err())
	}
	if runErr != nil && !errors.Is(runErr, exec.ErrWaitDelay) {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		if isUnexpectedArgumentDetail(detail) && strings.Contains(strings.ToLower(detail), "--path") {
			res, fallbackErr := client.Dead(ctx)
			if fallbackErr != nil {
				return devmap.DeadResult{}, fallbackErr
			}
			res.Degraded = append(res.Degraded, "devmap binary does not support --path on dead; fell back to repo-wide query")
			return res, nil
		}
		if detail != "" {
			return devmap.DeadResult{}, fmt.Errorf("devmap dead: %w: %s", runErr, detail)
		}
		return devmap.DeadResult{}, fmt.Errorf("devmap dead: %w", runErr)
	}
	if stdout.Overflow() {
		return devmap.DeadResult{}, fmt.Errorf("devmap dead output exceeded %d bytes", DefaultMaxOutputBytes)
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if len(raw) == 0 || !json.Valid(raw) {
		return devmap.DeadResult{}, errors.New("devmap dead returned non-JSON output")
	}

	var wire deadForPathsWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return devmap.DeadResult{}, fmt.Errorf("decode devmap dead: %w", err)
	}

	after, err := qualifyStatus(ctx, client, "dead")
	if err != nil {
		return devmap.DeadResult{}, fmt.Errorf("qualify dead result with index status: %w", err)
	}
	if after.DBPath != status.DBPath || after.GenerationID != status.GenerationID {
		return devmap.DeadResult{}, fmt.Errorf(
			"devmap index changed during dead (before db=%q generation=%d; after db=%q generation=%d); the answer cannot be qualified atomically",
			status.DBPath, status.GenerationID, after.DBPath, after.GenerationID)
	}

	res := devmap.DeadResult{
		Result: devmap.Result[devmap.DeadSymbol]{
			Items:  wire.Items,
			Hidden: wire.Hidden,
			Note:   wire.Note,
		},
		DeadClusters:          wire.DeadClusters,
		DeadClustersTruncated: wire.DeadClustersTruncated,
		Excluded:              wire.Excluded,
		Index:                 status,
	}
	if wire.Truncated && wire.Hidden == 0 {
		res.Degraded = append(res.Degraded, "dead symbol results were truncated by budget")
	}
	if wire.WalkIncomplete != "" {
		res.Degraded = append(res.Degraded, "devmap says the answer is partial: "+wire.WalkIncomplete)
	}
	if wire.DeadClustersIncomplete != nil && *wire.DeadClustersIncomplete != "" {
		res.DeadClustersIncomplete = *wire.DeadClustersIncomplete
		res.Degraded = append(res.Degraded, "dead cluster scan incomplete: "+res.DeadClustersIncomplete)
	}
	if wire.DeadClustersTruncated > 0 {
		res.Degraded = append(res.Degraded,
			fmt.Sprintf("%d dead cluster(s) were omitted by the cluster cap", wire.DeadClustersTruncated))
	}
	if resReason := deadResolutionUnavailableReason(wire.Resolution); resReason != "" {
		res.Degraded = append(res.Degraded, "dead resolution unavailable: "+resReason)
	}
	if !status.IsFresh {
		res.Stale = true
		res.Degraded = append(res.Degraded,
			"the index is older than the working tree; these answers describe code as it was at the last build")
	}
	if status.PendingCount > 0 {
		res.Degraded = append(res.Degraded,
			fmt.Sprintf("%d file(s) are pending indexing", status.PendingCount))
	}
	if status.Quarantined > 0 {
		res.Degraded = append(res.Degraded,
			fmt.Sprintf("%d file(s) are quarantined and are not represented", status.Quarantined))
	}
	if wire.Hidden > 0 {
		res.Degraded = append(res.Degraded,
			fmt.Sprintf("%d result(s) were suppressed by the budget; this is a sample, not the whole answer", wire.Hidden))
	}
	return res, nil
}

func deadResolutionUnavailableReason(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == `"Available"` {
		return ""
	}
	var unavailable struct {
		Unavailable *struct {
			Reason string `json:"reason"`
		} `json:"Unavailable"`
	}
	if err := json.Unmarshal(raw, &unavailable); err == nil && unavailable.Unavailable != nil {
		if r := strings.TrimSpace(unavailable.Unavailable.Reason); r != "" {
			return r
		}
		return "Unavailable"
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if strings.EqualFold(strings.TrimSpace(s), "available") || strings.TrimSpace(s) == "" {
			return ""
		}
		return strings.TrimSpace(s)
	}
	return "Unavailable"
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
