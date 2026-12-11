package serve

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	prDefaultRemote       = "origin"
	prDefaultLimit        = 200
	prMaxLimit            = 500
	prDefaultMethod       = "squash"
	prGitOutputLimit      = 4 << 20
	prMaxPatchDiffBytes   = 8 << 20
	prDecisionTTLSeconds  = 7 * 86400
	prDefaultRateLimitMs  = 0
	prDefaultRetryAfter   = 60 * time.Second
	prStateFileName       = "pr-state.json"
	prRunOwnerID          = "manvi-pr-daemon"
	prRunSessionID        = "pr-campaign"
	prZeroOID             = "0000000000000000000000000000000000000000"
	prJobStateQueued      = "queued"
	prJobStateRunning     = "running"
	prJobStateRateLimited = "rate_limited"
	prJobStateCompleted   = "completed"
	prJobStateFailed      = "failed"
)

var (
	prRemoteNameRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	prRefNameRe    = regexp.MustCompile(`^[A-Za-z0-9._/~^:-]+$`)
	prHexOIDRe     = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
)

// PRStore is the slice of store.Client used by PRRunner for durable approval
// decisions (work.decisions.*).
type PRStore interface {
	Workbench(ctx context.Context, method string, input json.RawMessage) (json.RawMessage, error)
}

var _ PRStore = (*store.Client)(nil)

// RateLimitError indicates the remote forge asked the worker to pause until
// RetryAfter elapses.
type RateLimitError struct {
	RetryAfter time.Duration
	Message    string
}

func (e *RateLimitError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("forge rate limit exceeded; retry after %s", e.RetryAfter)
}

// PRForge abstracts remote forge operations (listing PRs, checking pinned head
// SHAs, merging with --match-head-commit, closing duplicates). Tests supply a
// deterministic in-memory fake; production uses ghPRForge.
type PRForge interface {
	ListOpenPRs(ctx context.Context, repoRoot string, limit int) ([]PRRecord, error)
	GetPRHead(ctx context.Context, repoRoot string, number int) (headSHA string, state string, err error)
	MergePR(ctx context.Context, repoRoot string, number int, method string, expectedHeadSHA string) (mergeCommit string, err error)
	ClosePR(ctx context.Context, repoRoot string, number int, reason string) error
}

// PRDeps configures a PRRunner.
type PRDeps struct {
	Client *store.Client
	// Store overrides Client when non-nil (for unit tests with fake stores).
	Store PRStore
	// StateDir is where synced backlogs, cluster snapshots, dry-run plans, and
	// resumable execution jobs are persisted atomically across restarts.
	StateDir string
	// Forge executes remote forge calls. Nil uses the default gh CLI adapter.
	Forge PRForge
	// Now overrides time.Now in tests.
	Now func() time.Time
}

// PRRecord is a normalized open pull request entry persisted by pr.sync.
type PRRecord struct {
	Number            int      `json:"number"`
	Title             string   `json:"title"`
	Author            string   `json:"author,omitempty"`
	HeadRefName       string   `json:"head_ref_name,omitempty"`
	HeadSHA           string   `json:"head_sha"`
	BaseRefName       string   `json:"base_ref_name,omitempty"`
	State             string   `json:"state,omitempty"`
	IsDraft           bool     `json:"is_draft,omitempty"`
	Mergeable         string   `json:"mergeable,omitempty"`
	MergeStateStatus  string   `json:"merge_state_status,omitempty"`
	ReviewDecision    string   `json:"review_decision,omitempty"`
	Labels            []string `json:"labels,omitempty"`
	UpdatedAt         string   `json:"updated_at,omitempty"`
	LocalRef          string   `json:"local_ref,omitempty"`
	Fetched           bool     `json:"fetched,omitempty"`
	Bucket            string   `json:"bucket,omitempty"`
	PatchID           string   `json:"patch_id,omitempty"`
	FilesChanged      []string `json:"files_changed,omitempty"`
}

// PRSyncParams requests syncing open PR metadata and local Git refs.
type PRSyncParams struct {
	RepoRoot  string     `json:"repo_root"`
	Remote    string     `json:"remote,omitempty"`
	Limit     int        `json:"limit,omitempty"`
	FetchRefs *bool      `json:"fetch_refs,omitempty"`
	PRs       []PRRecord `json:"prs,omitempty"`
}

// PRSyncResult reports the synced PR backlog snapshot.
type PRSyncResult struct {
	RepoRoot     string     `json:"repo_root"`
	Remote       string     `json:"remote"`
	SyncedAt     string     `json:"synced_at"`
	Count        int        `json:"count"`
	FetchedRefs  int        `json:"fetched_refs"`
	FetchErrors  []string   `json:"fetch_errors,omitempty"`
	PRs          []PRRecord `json:"prs"`
}

// PRListParams queries the persisted PR backlog snapshot.
type PRListParams struct {
	RepoRoot string `json:"repo_root"`
	State    string `json:"state,omitempty"`
	Bucket   string `json:"bucket,omitempty"`
}

// PRListResult returns the filtered PR backlog snapshot.
type PRListResult struct {
	RepoRoot string     `json:"repo_root"`
	SyncedAt string     `json:"synced_at,omitempty"`
	Count    int        `json:"count"`
	PRs      []PRRecord `json:"prs"`
}

// PRClusterParams requests local patch-ID clustering over synced PR refs.
type PRClusterParams struct {
	RepoRoot  string `json:"repo_root"`
	BaseRef   string `json:"base_ref,omitempty"`
	PRNumbers []int  `json:"pr_numbers,omitempty"`
}

// PRClusterGroup is a group of PRs sharing an identical canonical git patch-id.
type PRClusterGroup struct {
	PatchID         string   `json:"patch_id"`
	CanonicalNumber int      `json:"canonical_number"`
	Members         []int    `json:"members"`
	Duplicates      []int    `json:"duplicates,omitempty"`
	Files           []string `json:"files,omitempty"`
}

// PRClusterResult is the persisted local clustering output.
type PRClusterResult struct {
	ClusterID       string           `json:"cluster_id"`
	RepoRoot        string           `json:"repo_root"`
	BaseRef         string           `json:"base_ref"`
	ComputedAt      string           `json:"computed_at"`
	TotalPRs        int              `json:"total_prs"`
	DuplicateGroups int              `json:"duplicate_groups"`
	Clusters        []PRClusterGroup `json:"clusters"`
	Unclustered     []int            `json:"unclustered,omitempty"`
}

// PRPlanActionInput explicitly requests a merge or close action in a plan.
type PRPlanActionInput struct {
	Number int    `json:"number"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

// PRPlanParams requests building a dry-run verified PR execution plan and
// queuing a durable pending work.decisions.* approval record.
type PRPlanParams struct {
	RepoRoot string              `json:"repo_root"`
	BaseRef  string              `json:"base_ref,omitempty"`
	Method   string              `json:"method,omitempty"`
	Actions  []PRPlanActionInput `json:"actions,omitempty"`
}

// PRPlanAction is one pinned, dry-run-checked mutation in a plan.
type PRPlanAction struct {
	Order        int      `json:"order"`
	Number       int      `json:"number"`
	Title        string   `json:"title,omitempty"`
	Action       string   `json:"action"`
	Method       string   `json:"method,omitempty"`
	HeadSHA      string   `json:"head_sha"`
	BaseRef      string   `json:"base_ref,omitempty"`
	Reason       string   `json:"reason,omitempty"`
	DryRunOK     bool     `json:"dry_run_ok"`
	DryRunDetail string   `json:"dry_run_detail,omitempty"`
	Conflicts    []string `json:"conflicts,omitempty"`
}

// PRPlanResult is the persisted dry-run plan bound to a work.decisions.* record.
type PRPlanResult struct {
	PlanID                string         `json:"plan_id"`
	RepoRoot              string         `json:"repo_root"`
	BaseRef               string         `json:"base_ref"`
	Method                string         `json:"method"`
	PlanDigest            string         `json:"plan_digest"`
	DecisionID            string         `json:"decision_id"`
	DecisionPayloadDigest string         `json:"decision_payload_digest"`
	DecisionRevision      int64          `json:"decision_revision"`
	ApprovalState         string         `json:"approval_state"`
	DryRunOK              bool           `json:"dry_run_ok"`
	CreatedAt             string         `json:"created_at"`
	Actions               []PRPlanAction `json:"actions"`
}

// PRExecuteParams requests executing an approved PR plan.
type PRExecuteParams struct {
	RepoRoot    string `json:"repo_root"`
	PlanID      string `json:"plan_id"`
	PlanDigest  string `json:"plan_digest"`
	DecisionID  string `json:"decision_id"`
	RateLimitMs int    `json:"rate_limit_ms,omitempty"`
}

// PRExecuteItemResult is the outcome of a single PR mutation.
type PRExecuteItemResult struct {
	Number      int    `json:"number"`
	Action      string `json:"action"`
	HeadSHA     string `json:"head_sha"`
	Status      string `json:"status"`
	MergeCommit string `json:"merge_commit,omitempty"`
	Error       string `json:"error,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// PRExecuteResult reports the started or resumed execution job.
type PRExecuteResult struct {
	JobID       string                `json:"job_id"`
	PlanID      string                `json:"plan_id"`
	PlanDigest  string                `json:"plan_digest"`
	DecisionID  string                `json:"decision_id"`
	RepoRoot    string                `json:"repo_root"`
	State       string                `json:"state"`
	RateLimited bool                  `json:"rate_limited,omitempty"`
	ResumeAfter string                `json:"resume_after,omitempty"`
	Completed   int                   `json:"completed"`
	Failed      int                   `json:"failed"`
	Skipped     int                   `json:"skipped"`
	Total       int                   `json:"total"`
	StartedAt   string                `json:"started_at"`
	UpdatedAt   string                `json:"updated_at"`
	Results     []PRExecuteItemResult `json:"results"`
}

// PRStatusParams queries execution job or plan status.
type PRStatusParams struct {
	RepoRoot string `json:"repo_root"`
	JobID    string `json:"job_id,omitempty"`
	PlanID   string `json:"plan_id,omitempty"`
}

// PRStatusResult reports current durable backlog, cluster, plan, and job state.
type PRStatusResult struct {
	RepoRoot      string           `json:"repo_root"`
	SyncedCount   int              `json:"synced_count"`
	SyncedAt      string           `json:"synced_at,omitempty"`
	LatestCluster *PRClusterResult `json:"latest_cluster,omitempty"`
	Plan          *PRPlanResult    `json:"plan,omitempty"`
	Job           *PRExecuteResult `json:"job,omitempty"`
}

// persistedPRState is the durable on-disk state for one repository.
type persistedPRState struct {
	RepoRoot      string                      `json:"repo_root"`
	SyncedAt      string                      `json:"synced_at,omitempty"`
	PRs           []PRRecord                  `json:"prs,omitempty"`
	LatestCluster *PRClusterResult            `json:"latest_cluster,omitempty"`
	Plans         map[string]*PRPlanResult    `json:"plans,omitempty"`
	Jobs          map[string]*PRExecuteResult `json:"jobs,omitempty"`
	LatestPlanID  string                      `json:"latest_plan_id,omitempty"`
	LatestJobID   string                      `json:"latest_job_id,omitempty"`
}

// PRRunner owns PR backlog sync, local patch-ID clustering, dry-run planning,
// work.decisions.* approval verification, and resumable rate-limited execution.
type PRRunner struct {
	client   *store.Client
	store    PRStore
	stateDir string
	forge    PRForge
	now      func() time.Time

	mu      sync.Mutex
	closed  bool
	workers map[string]context.CancelFunc
	wg      sync.WaitGroup
}

// NewPRRunner creates a PRRunner backed by the workbench store and stateDir.
func NewPRRunner(deps PRDeps) (*PRRunner, error) {
	st := deps.Store
	if st == nil && deps.Client != nil {
		st = deps.Client
	}
	if st == nil {
		return nil, errors.New("pr runner requires a workbench store client")
	}
	stateDir := strings.TrimSpace(deps.StateDir)
	if stateDir == "" {
		cacheRoot, err := os.UserCacheDir()
		if err != nil {
			stateDir = filepath.Join(os.TempDir(), "manvi-pr-daemon")
		} else {
			stateDir = filepath.Join(cacheRoot, "manvi", "pr-daemon")
		}
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("pr runner state dir: %w", err)
	}
	forge := deps.Forge
	if forge == nil {
		forge = ghPRForge{}
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &PRRunner{
		client:   deps.Client,
		store:    st,
		stateDir: stateDir,
		forge:    forge,
		now:      nowFn,
		workers:  map[string]context.CancelFunc{},
	}, nil
}

// Close cancels any active execution workers and waits for them to persist state.
func (r *PRRunner) Close() error {
	r.mu.Lock()
	r.closed = true
	for _, cancel := range r.workers {
		cancel()
	}
	r.workers = map[string]context.CancelFunc{}
	r.mu.Unlock()
	r.wg.Wait()
	return nil
}

// Sync fetches open PR metadata and local Git refs, persisting the snapshot.
func (r *PRRunner) Sync(ctx context.Context, raw json.RawMessage) (*PRSyncResult, *Error) {
	var p PRSyncParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("pr.sync params: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
	if e != nil {
		return nil, e
	}
	remote := strings.TrimSpace(p.Remote)
	if remote == "" {
		remote = prDefaultRemote
	}
	if !prRemoteNameRe.MatchString(remote) || strings.HasPrefix(remote, "-") {
		return nil, badRequest("invalid remote name %q", remote)
	}
	limit := p.Limit
	if limit <= 0 {
		limit = prDefaultLimit
	}
	if limit > prMaxLimit {
		limit = prMaxLimit
	}
	fetchRefs := true
	if p.FetchRefs != nil {
		fetchRefs = *p.FetchRefs
	}

	prs := p.PRs
	if len(prs) == 0 {
		listed, err := r.forge.ListOpenPRs(ctx, root, limit)
		if err != nil {
			return nil, dependencyError("pr.sync forge", err)
		}
		prs = listed
	}

	fetchedCount := 0
	var fetchErrors []string
	normalized := make([]PRRecord, 0, len(prs))
	for _, pr := range prs {
		if pr.Number <= 0 {
			continue
		}
		if pr.State == "" {
			pr.State = "OPEN"
		}
		if pr.LocalRef == "" {
			pr.LocalRef = fmt.Sprintf("refs/remotes/pr/%d", pr.Number)
		}
		if fetchRefs {
			if err := fetchPRRef(ctx, root, remote, pr.Number, pr.LocalRef); err != nil {
				fetchErrors = append(fetchErrors, fmt.Sprintf("PR #%d: %v", pr.Number, err))
			} else {
				pr.Fetched = true
				fetchedCount++
				if pr.HeadSHA == "" {
					if sha, shaErr := revParseOID(ctx, root, pr.LocalRef); shaErr == nil {
						pr.HeadSHA = sha
					}
				}
			}
		} else if pr.HeadSHA == "" {
			if sha, shaErr := revParseOID(ctx, root, pr.LocalRef); shaErr == nil {
				pr.HeadSHA = sha
				pr.Fetched = true
			}
		}
		pr.Bucket = classifyPRBucket(pr)
		normalized = append(normalized, pr)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].Number < normalized[j].Number })

	syncedAt := r.now().UTC().Format(time.RFC3339)

	r.mu.Lock()
	state, err := r.loadStateLocked(root)
	if err != nil {
		r.mu.Unlock()
		return nil, internalError("load pr state: %v", err)
	}
	state.RepoRoot = root
	state.SyncedAt = syncedAt
	state.PRs = normalized
	if err := r.saveStateLocked(root, state); err != nil {
		r.mu.Unlock()
		return nil, internalError("save pr state: %v", err)
	}
	r.mu.Unlock()

	return &PRSyncResult{
		RepoRoot:    root,
		Remote:      remote,
		SyncedAt:    syncedAt,
		Count:       len(normalized),
		FetchedRefs: fetchedCount,
		FetchErrors: fetchErrors,
		PRs:         normalized,
	}, nil
}

// List returns the persisted synced PR backlog for repo_root.
func (r *PRRunner) List(ctx context.Context, raw json.RawMessage) (*PRListResult, *Error) {
	var p PRListParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("pr.list params: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
	if e != nil {
		return nil, e
	}

	r.mu.Lock()
	state, err := r.loadStateLocked(root)
	r.mu.Unlock()
	if err != nil {
		return nil, internalError("load pr state: %v", err)
	}

	stateFilter := strings.ToUpper(strings.TrimSpace(p.State))
	bucketFilter := strings.ToLower(strings.TrimSpace(p.Bucket))
	out := make([]PRRecord, 0, len(state.PRs))
	for _, pr := range state.PRs {
		if stateFilter != "" && strings.ToUpper(pr.State) != stateFilter {
			continue
		}
		if bucketFilter != "" && strings.ToLower(pr.Bucket) != bucketFilter {
			continue
		}
		out = append(out, pr)
	}
	return &PRListResult{
		RepoRoot: root,
		SyncedAt: state.SyncedAt,
		Count:    len(out),
		PRs:      out,
	}, nil
}

// Cluster computes canonical local git patch-IDs for synced PRs and groups
// duplicates without leaving the local Git object store.
func (r *PRRunner) Cluster(ctx context.Context, raw json.RawMessage) (*PRClusterResult, *Error) {
	var p PRClusterParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("pr.cluster params: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
	if e != nil {
		return nil, e
	}
	baseRef, e := resolveBaseRef(ctx, root, p.BaseRef)
	if e != nil {
		return nil, e
	}

	r.mu.Lock()
	state, err := r.loadStateLocked(root)
	r.mu.Unlock()
	if err != nil {
		return nil, internalError("load pr state: %v", err)
	}

	filterSet := map[int]bool{}
	for _, n := range p.PRNumbers {
		filterSet[n] = true
	}

	groups := map[string]*PRClusterGroup{}
	var unclustered []int
	updatedPRs := make([]PRRecord, len(state.PRs))
	copy(updatedPRs, state.PRs)
	totalConsidered := 0

	for i := range updatedPRs {
		pr := &updatedPRs[i]
		if len(filterSet) > 0 && !filterSet[pr.Number] {
			continue
		}
		totalConsidered++
		headRef := prLocalObject(ctx, root, *pr)
		if headRef == "" {
			unclustered = append(unclustered, pr.Number)
			continue
		}
		patchID, files, err := computeLocalPatchID(ctx, root, baseRef, headRef)
		if err != nil || patchID == "" {
			unclustered = append(unclustered, pr.Number)
			continue
		}
		pr.PatchID = patchID
		pr.FilesChanged = files
		grp, ok := groups[patchID]
		if !ok {
			grp = &PRClusterGroup{
				PatchID:         patchID,
				CanonicalNumber: pr.Number,
				Files:           files,
			}
			groups[patchID] = grp
		}
		grp.Members = append(grp.Members, pr.Number)
	}

	clusters := make([]PRClusterGroup, 0, len(groups))
	dupGroups := 0
	for _, grp := range groups {
		sort.Ints(grp.Members)
		grp.CanonicalNumber = grp.Members[0]
		if len(grp.Members) > 1 {
			grp.Duplicates = append([]int(nil), grp.Members[1:]...)
			dupGroups++
		}
		clusters = append(clusters, *grp)
	}
	sort.Slice(clusters, func(i, j int) bool {
		if clusters[i].CanonicalNumber != clusters[j].CanonicalNumber {
			return clusters[i].CanonicalNumber < clusters[j].CanonicalNumber
		}
		return clusters[i].PatchID < clusters[j].PatchID
	})
	sort.Ints(unclustered)

	clusterID, err := randomPrefixedID("prc")
	if err != nil {
		return nil, internalError("cluster id: %v", err)
	}
	res := &PRClusterResult{
		ClusterID:       clusterID,
		RepoRoot:        root,
		BaseRef:         baseRef,
		ComputedAt:      r.now().UTC().Format(time.RFC3339),
		TotalPRs:        totalConsidered,
		DuplicateGroups: dupGroups,
		Clusters:        clusters,
		Unclustered:     unclustered,
	}

	r.mu.Lock()
	state, err = r.loadStateLocked(root)
	if err != nil {
		r.mu.Unlock()
		return nil, internalError("load pr state: %v", err)
	}
	state.PRs = updatedPRs
	state.LatestCluster = res
	if err := r.saveStateLocked(root, state); err != nil {
		r.mu.Unlock()
		return nil, internalError("save pr state: %v", err)
	}
	r.mu.Unlock()

	return res, nil
}

// Plan builds a dry-run verified PR execution plan, computes its deterministic
// SHA-256 plan_digest over pinned head SHAs, and creates a pending durable
// work.decisions.* approval record in store.Client.
func (r *PRRunner) Plan(ctx context.Context, raw json.RawMessage) (*PRPlanResult, *Error) {
	var p PRPlanParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("pr.plan params: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
	if e != nil {
		return nil, e
	}
	baseRef, e := resolveBaseRef(ctx, root, p.BaseRef)
	if e != nil {
		return nil, e
	}
	method := strings.ToLower(strings.TrimSpace(p.Method))
	if method == "" {
		method = prDefaultMethod
	}
	if method != "merge" && method != "squash" && method != "rebase" {
		return nil, badRequest("unsupported merge method %q (want merge, squash, or rebase)", method)
	}

	r.mu.Lock()
	state, err := r.loadStateLocked(root)
	r.mu.Unlock()
	if err != nil {
		return nil, internalError("load pr state: %v", err)
	}

	byNum := map[int]PRRecord{}
	for _, pr := range state.PRs {
		byNum[pr.Number] = pr
	}

	requested := p.Actions
	if len(requested) == 0 {
		requested = deriveDefaultPlanActions(state)
	}
	if len(requested) == 0 {
		return nil, badRequest("pr.plan has no actionable pull requests; run pr.sync first or supply explicit actions")
	}

	actions := make([]PRPlanAction, 0, len(requested))
	allDryRunOK := true
	for idx, req := range requested {
		actionKind := strings.ToLower(strings.TrimSpace(req.Action))
		if actionKind != "merge" && actionKind != "close" {
			return nil, badRequest("PR #%d: unsupported action %q (want merge or close)", req.Number, req.Action)
		}
		pr, ok := byNum[req.Number]
		if !ok {
			return nil, badRequest("PR #%d is not in synced backlog; run pr.sync first", req.Number)
		}
		headSHA := strings.ToLower(strings.TrimSpace(pr.HeadSHA))
		if !prHexOIDRe.MatchString(headSHA) {
			if obj := prLocalObject(ctx, root, pr); obj != "" {
				if resolved, revErr := revParseOID(ctx, root, obj); revErr == nil {
					headSHA = resolved
				}
			}
		}
		if !prHexOIDRe.MatchString(headSHA) {
			return nil, badRequest("PR #%d has no valid pinned head SHA", req.Number)
		}

		act := PRPlanAction{
			Order:   idx + 1,
			Number:  pr.Number,
			Title:   pr.Title,
			Action:  actionKind,
			HeadSHA: headSHA,
			BaseRef: baseRef,
			Reason:  req.Reason,
		}
		if actionKind == "merge" {
			act.Method = method
			headObj := prLocalObject(ctx, root, pr)
			if headObj == "" {
				headObj = headSHA
			}
			okMerge, conflicts, detail := dryRunLocalMerge(ctx, root, baseRef, headObj)
			act.DryRunOK = okMerge
			act.Conflicts = conflicts
			act.DryRunDetail = detail
			if !okMerge {
				allDryRunOK = false
			}
		} else {
			act.DryRunOK = true
			act.DryRunDetail = "close action requires no merge-tree check"
		}
		actions = append(actions, act)
	}

	planID, err := randomPrefixedID("prplan")
	if err != nil {
		return nil, internalError("plan id: %v", err)
	}
	planDigest := computePlanDigest(root, baseRef, method, actions)

	baseOID, err := revParseOID(ctx, root, baseRef)
	if err != nil {
		baseOID = prZeroOID
	}
	decisionID, payloadDigest, decisionRev, err := r.createApprovalDecision(ctx, root, planID, planDigest, baseOID, actions)
	if err != nil {
		return nil, workbenchHostError("pr.plan decision creation", err)
	}

	plan := &PRPlanResult{
		PlanID:                planID,
		RepoRoot:              root,
		BaseRef:               baseRef,
		Method:                method,
		PlanDigest:            planDigest,
		DecisionID:            decisionID,
		DecisionPayloadDigest: payloadDigest,
		DecisionRevision:      decisionRev,
		ApprovalState:         "pending",
		DryRunOK:              allDryRunOK,
		CreatedAt:             r.now().UTC().Format(time.RFC3339),
		Actions:               actions,
	}

	r.mu.Lock()
	state, err = r.loadStateLocked(root)
	if err != nil {
		r.mu.Unlock()
		return nil, internalError("load pr state: %v", err)
	}
	if state.Plans == nil {
		state.Plans = map[string]*PRPlanResult{}
	}
	state.Plans[planID] = plan
	state.LatestPlanID = planID
	if err := r.saveStateLocked(root, state); err != nil {
		r.mu.Unlock()
		return nil, internalError("save pr state: %v", err)
	}
	r.mu.Unlock()

	return plan, nil
}

// Execute verifies the linked work.decisions.* approval matches the exact plan
// digest and pinned head SHAs, then runs the bounded rate-limited worker.
func (r *PRRunner) Execute(ctx context.Context, raw json.RawMessage) (*PRExecuteResult, *Error) {
	var p PRExecuteParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("pr.execute params: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
	if e != nil {
		return nil, e
	}
	if strings.TrimSpace(p.PlanID) == "" || strings.TrimSpace(p.PlanDigest) == "" || strings.TrimSpace(p.DecisionID) == "" {
		return nil, &Error{
			Code:    ErrPRApprovalRequired,
			Message: "pr.execute requires plan_id, plan_digest, and an approved work.decisions.* decision_id",
		}
	}

	r.mu.Lock()
	state, err := r.loadStateLocked(root)
	r.mu.Unlock()
	if err != nil {
		return nil, internalError("load pr state: %v", err)
	}

	plan := state.Plans[p.PlanID]
	if plan == nil {
		return nil, &Error{
			Code:    ErrPRApprovalRequired,
			Message: fmt.Sprintf("plan %q not found; create a plan with pr.plan and obtain approval first", p.PlanID),
		}
	}

	recomputedDigest := computePlanDigest(plan.RepoRoot, plan.BaseRef, plan.Method, plan.Actions)
	if p.PlanDigest != plan.PlanDigest || p.PlanDigest != recomputedDigest {
		return nil, &Error{
			Code:    ErrPRApprovalRequired,
			Message: "plan_digest does not match the persisted plan and pinned head SHAs",
		}
	}
	if p.DecisionID != plan.DecisionID {
		return nil, &Error{
			Code:    ErrPRApprovalRequired,
			Message: fmt.Sprintf("decision_id %q does not match plan %q's linked decision %q", p.DecisionID, plan.PlanID, plan.DecisionID),
		}
	}

	// Strictly verify approval in work.decisions.* before ANY remote forge call.
	if refusal := r.verifyDecisionApproval(ctx, p.DecisionID, plan); refusal != nil {
		return nil, refusal
	}

	// Check if a job already exists for this plan (resumable across restarts).
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, &Error{Code: ErrBusy, Message: "pr runner is shutting down", Retryable: true}
	}
	state, err = r.loadStateLocked(root)
	if err != nil {
		r.mu.Unlock()
		return nil, internalError("load pr state: %v", err)
	}
	if state.Jobs == nil {
		state.Jobs = map[string]*PRExecuteResult{}
	}

	var job *PRExecuteResult
	for _, existing := range state.Jobs {
		if existing.PlanID == plan.PlanID {
			job = existing
			break
		}
	}
	nowStr := r.now().UTC().Format(time.RFC3339)
	if job == nil {
		jobID, idErr := randomPrefixedID("prjob")
		if idErr != nil {
			r.mu.Unlock()
			return nil, internalError("job id: %v", idErr)
		}
		items := make([]PRExecuteItemResult, len(plan.Actions))
		for i, act := range plan.Actions {
			items[i] = PRExecuteItemResult{
				Number:  act.Number,
				Action:  act.Action,
				HeadSHA: act.HeadSHA,
				Status:  "pending",
			}
		}
		job = &PRExecuteResult{
			JobID:      jobID,
			PlanID:     plan.PlanID,
			PlanDigest: plan.PlanDigest,
			DecisionID: plan.DecisionID,
			RepoRoot:   root,
			State:      prJobStateQueued,
			Total:      len(items),
			StartedAt:  nowStr,
			UpdatedAt:  nowStr,
			Results:    items,
		}
		state.Jobs[jobID] = job
		state.LatestJobID = jobID
	}
	if planInState := state.Plans[plan.PlanID]; planInState != nil {
		planInState.ApprovalState = "approved"
	}
	if err := r.saveStateLocked(root, state); err != nil {
		r.mu.Unlock()
		return nil, internalError("save pr job state: %v", err)
	}

	alreadyRunning := false
	if _, ok := r.workers[job.JobID]; ok {
		alreadyRunning = true
	}
	shouldStart := !alreadyRunning && job.State != prJobStateCompleted
	jobCopy := cloneExecuteResult(job)
	if shouldStart {
		workerCtx, cancel := context.WithCancel(context.Background())
		r.workers[job.JobID] = cancel
		r.wg.Add(1)
		rateLimitDelay := time.Duration(max(0, p.RateLimitMs)) * time.Millisecond
		go r.runExecutionWorker(workerCtx, root, job.JobID, clonePlan(plan), rateLimitDelay)
	}
	r.mu.Unlock()

	return jobCopy, nil
}

// Status returns the persisted backlog summary, latest cluster, plan, and job status.
func (r *PRRunner) Status(ctx context.Context, raw json.RawMessage) (*PRStatusResult, *Error) {
	var p PRStatusParams
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, badRequest("pr.status params: %v", err)
	}
	root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
	if e != nil {
		return nil, e
	}

	r.mu.Lock()
	state, err := r.loadStateLocked(root)
	r.mu.Unlock()
	if err != nil {
		return nil, internalError("load pr state: %v", err)
	}

	out := &PRStatusResult{
		RepoRoot:      root,
		SyncedCount:   len(state.PRs),
		SyncedAt:      state.SyncedAt,
		LatestCluster: state.LatestCluster,
	}
	if p.PlanID != "" {
		out.Plan = state.Plans[p.PlanID]
	} else if state.LatestPlanID != "" {
		out.Plan = state.Plans[state.LatestPlanID]
	}
	if p.JobID != "" {
		out.Job = state.Jobs[p.JobID]
	} else if p.PlanID != "" {
		for _, j := range state.Jobs {
			if j.PlanID == p.PlanID {
				out.Job = j
				break
			}
		}
	} else if state.LatestJobID != "" {
		out.Job = state.Jobs[state.LatestJobID]
	}
	return out, nil
}

func (r *PRRunner) runExecutionWorker(ctx context.Context, root, jobID string, plan *PRPlanResult, rateLimitDelay time.Duration) {
	defer func() {
		r.mu.Lock()
		delete(r.workers, jobID)
		r.mu.Unlock()
		r.wg.Done()
	}()

	r.updateJob(root, jobID, func(job *PRExecuteResult) {
		job.State = prJobStateRunning
		job.RateLimited = false
		job.ResumeAfter = ""
	})

	for idx, act := range plan.Actions {
		if ctx.Err() != nil {
			return
		}
		if r.isActionDone(root, jobID, idx) {
			continue
		}

		// Re-check pinned head SHA before executing any remote mutation.
		currentSHA, prState, err := r.forge.GetPRHead(ctx, root, act.Number)
		if err != nil {
			if r.handleWorkerError(ctx, root, jobID, idx, err) {
				// Rate-limited and resumed; retry this action.
				if !r.retryActionAfterRateLimit(ctx, root, jobID, idx, act) {
					return
				}
				continue
			}
			continue
		}
		if strings.EqualFold(prState, "MERGED") || strings.EqualFold(prState, "CLOSED") {
			r.recordItemResult(root, jobID, idx, "skipped", "", fmt.Sprintf("PR #%d is already %s", act.Number, prState))
			continue
		}
		if currentSHA != "" && !strings.EqualFold(currentSHA, act.HeadSHA) {
			r.recordItemResult(root, jobID, idx, "skipped", "", fmt.Sprintf("head SHA moved from pinned %s to %s", act.HeadSHA, currentSHA))
			continue
		}

		if !r.executeOneAction(ctx, root, jobID, idx, act) {
			return
		}

		if rateLimitDelay > 0 && idx+1 < len(plan.Actions) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(rateLimitDelay):
			}
		}
	}

	r.updateJob(root, jobID, func(job *PRExecuteResult) {
		recountJob(job)
		job.RateLimited = false
		job.ResumeAfter = ""
		if job.Failed > 0 && job.Completed == 0 {
			job.State = prJobStateFailed
		} else {
			job.State = prJobStateCompleted
		}
	})
}

func (r *PRRunner) executeOneAction(ctx context.Context, root, jobID string, idx int, act PRPlanAction) bool {
	for {
		var mergeCommit string
		var err error
		if act.Action == "merge" {
			mergeCommit, err = r.forge.MergePR(ctx, root, act.Number, act.Method, act.HeadSHA)
		} else {
			err = r.forge.ClosePR(ctx, root, act.Number, act.Reason)
		}
		if err == nil {
			r.recordItemResult(root, jobID, idx, "completed", mergeCommit, "")
			return true
		}
		var rl *RateLimitError
		if errors.As(err, &rl) {
			wait := rl.RetryAfter
			if wait <= 0 {
				wait = prDefaultRetryAfter
			}
			resumeAt := r.now().UTC().Add(wait).Format(time.RFC3339)
			r.updateJob(root, jobID, func(job *PRExecuteResult) {
				job.State = prJobStateRateLimited
				job.RateLimited = true
				job.ResumeAfter = resumeAt
			})
			select {
			case <-ctx.Done():
				return false
			case <-time.After(wait):
			}
			r.updateJob(root, jobID, func(job *PRExecuteResult) {
				job.State = prJobStateRunning
				job.RateLimited = false
				job.ResumeAfter = ""
			})
			continue
		}
		r.recordItemResult(root, jobID, idx, "failed", "", err.Error())
		return true
	}
}

func (r *PRRunner) handleWorkerError(ctx context.Context, root, jobID string, idx int, err error) bool {
	var rl *RateLimitError
	if errors.As(err, &rl) {
		wait := rl.RetryAfter
		if wait <= 0 {
			wait = prDefaultRetryAfter
		}
		resumeAt := r.now().UTC().Add(wait).Format(time.RFC3339)
		r.updateJob(root, jobID, func(job *PRExecuteResult) {
			job.State = prJobStateRateLimited
			job.RateLimited = true
			job.ResumeAfter = resumeAt
		})
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		r.updateJob(root, jobID, func(job *PRExecuteResult) {
			job.State = prJobStateRunning
			job.RateLimited = false
			job.ResumeAfter = ""
		})
		return true
	}
	r.recordItemResult(root, jobID, idx, "failed", "", err.Error())
	return false
}

func (r *PRRunner) retryActionAfterRateLimit(ctx context.Context, root, jobID string, idx int, act PRPlanAction) bool {
	currentSHA, prState, err := r.forge.GetPRHead(ctx, root, act.Number)
	if err != nil {
		r.recordItemResult(root, jobID, idx, "failed", "", err.Error())
		return true
	}
	if strings.EqualFold(prState, "MERGED") || strings.EqualFold(prState, "CLOSED") {
		r.recordItemResult(root, jobID, idx, "skipped", "", fmt.Sprintf("PR #%d is already %s", act.Number, prState))
		return true
	}
	if currentSHA != "" && !strings.EqualFold(currentSHA, act.HeadSHA) {
		r.recordItemResult(root, jobID, idx, "skipped", "", fmt.Sprintf("head SHA moved from pinned %s to %s", act.HeadSHA, currentSHA))
		return true
	}
	return r.executeOneAction(ctx, root, jobID, idx, act)
}

func (r *PRRunner) isActionDone(root, jobID string, idx int) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.loadStateLocked(root)
	if err != nil || state.Jobs == nil || state.Jobs[jobID] == nil {
		return false
	}
	job := state.Jobs[jobID]
	if idx < 0 || idx >= len(job.Results) {
		return true
	}
	st := job.Results[idx].Status
	return st == "completed" || st == "skipped" || st == "failed"
}

func (r *PRRunner) recordItemResult(root, jobID string, idx int, status, mergeCommit, errMsg string) {
	r.updateJob(root, jobID, func(job *PRExecuteResult) {
		if idx >= 0 && idx < len(job.Results) {
			job.Results[idx].Status = status
			job.Results[idx].MergeCommit = mergeCommit
			job.Results[idx].Error = errMsg
			job.Results[idx].UpdatedAt = r.now().UTC().Format(time.RFC3339)
		}
		recountJob(job)
	})
}

func (r *PRRunner) updateJob(root, jobID string, mutate func(job *PRExecuteResult)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, err := r.loadStateLocked(root)
	if err != nil || state.Jobs == nil {
		return
	}
	job := state.Jobs[jobID]
	if job == nil {
		return
	}
	mutate(job)
	job.UpdatedAt = r.now().UTC().Format(time.RFC3339)
	_ = r.saveStateLocked(root, state)
}

func recountJob(job *PRExecuteResult) {
	completed, failed, skipped := 0, 0, 0
	for _, res := range job.Results {
		switch res.Status {
		case "completed":
			completed++
		case "failed":
			failed++
		case "skipped":
			skipped++
		}
	}
	job.Completed = completed
	job.Failed = failed
	job.Skipped = skipped
	job.Total = len(job.Results)
}

// --- work.decisions.* binding ---

func (r *PRRunner) createApprovalDecision(ctx context.Context, root, planID, planDigest, baseOID string, actions []PRPlanAction) (decisionID, payloadDigest string, revision int64, err error) {
	repoHash := shortHash(root)
	repoID := "pr-repo-" + repoHash
	taskID := "pr-task-" + repoHash
	runID := "pr-run-" + planID

	gitDir, gitCommonDir := gitDirPaths(ctx, root)

	// 1. Ensure repository exists in workbench store.
	repoRev, err := r.ensurePRRepository(ctx, repoID, root, gitCommonDir)
	if err != nil {
		return "", "", 0, fmt.Errorf("ensure pr repository: %w", err)
	}
	// 2. Ensure task item exists in workbench store.
	taskRev, err := r.ensurePRTask(ctx, repoID, taskID, planID)
	if err != nil {
		return "", "", 0, fmt.Errorf("ensure pr task: %w", err)
	}
	// 3. Create and finish a host run for this plan so a durable `change_review`
	// decision can be attached to it.
	if err := r.createEndedPlanRun(ctx, runID, repoID, repoRev, taskID, taskRev, root, gitDir, gitCommonDir, baseOID); err != nil {
		return "", "", 0, fmt.Errorf("create plan run: %w", err)
	}

	headOID := actions[0].HeadSHA
	if !prHexOIDRe.MatchString(headOID) {
		headOID = prZeroOID
	}
	if !prHexOIDRe.MatchString(baseOID) {
		baseOID = prZeroOID
	}

	payloadObj := struct {
		RepositoryID string `json:"repository_id"`
		BaseOID      string `json:"base_oid"`
		HeadOID      string `json:"head_oid"`
		Branch       string `json:"branch"`
		FilesChanged int    `json:"files_changed"`
		DiffDigest   string `json:"diff_digest"`
	}{
		RepositoryID: repoID,
		BaseOID:      baseOID,
		HeadOID:      headOID,
		Branch:       "pr-plan/" + planID,
		FilesChanged: len(actions),
		DiffDigest:   planDigest,
	}
	payloadBytes, err := json.Marshal(payloadObj)
	if err != nil {
		return "", "", 0, err
	}
	digestBytes := sha256.Sum256(payloadBytes)
	payloadDigest = hex.EncodeToString(digestBytes[:])
	decisionID = "pr-dec-" + planID

	reqWire := struct {
		ID                string `json:"id"`
		RequestID         string `json:"request_id"`
		ExpectedRevision  int    `json:"expected_revision"`
		RunID             string `json:"run_id"`
		OwnerID           string `json:"owner_id"`
		SessionID         string `json:"session_id"`
		ProviderThreadID  string `json:"provider_thread_id"`
		ProviderTurnID    string `json:"provider_turn_id"`
		ProtocolRequestID string `json:"protocol_request_id"`
		Kind              string `json:"kind"`
		Payload           string `json:"payload"`
		PayloadDigest     string `json:"payload_digest"`
		Deadline          int64  `json:"deadline"`
	}{
		ID:                decisionID,
		RequestID:         "create-" + decisionID,
		ExpectedRevision:  0,
		RunID:             runID,
		OwnerID:           prRunOwnerID,
		SessionID:         prRunSessionID,
		ProviderThreadID:  "host",
		ProviderTurnID:    "change_review",
		ProtocolRequestID: headOID,
		Kind:              "change_review",
		Payload:           string(payloadBytes),
		PayloadDigest:     payloadDigest,
		Deadline:          r.now().Unix() + prDecisionTTLSeconds,
	}
	rawReq, err := json.Marshal(reqWire)
	if err != nil {
		return "", "", 0, err
	}
	rawResp, err := r.store.Workbench(ctx, "decisions.create", rawReq)
	if err != nil {
		return "", "", 0, err
	}
	var resp struct {
		Item struct {
			ID       string `json:"id"`
			Revision int64  `json:"revision"`
		} `json:"item"`
	}
	if err := json.Unmarshal(rawResp, &resp); err == nil && resp.Item.Revision > 0 {
		revision = resp.Item.Revision
	} else {
		revision = 1
	}
	return decisionID, payloadDigest, revision, nil
}

func (r *PRRunner) ensurePRRepository(ctx context.Context, repoID, root, gitCommonDir string) (int64, error) {
	getReq, _ := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: repoID})
	if raw, err := r.store.Workbench(ctx, "repositories.get", getReq); err == nil {
		var row struct {
			Item struct {
				Revision int64 `json:"revision"`
			} `json:"item"`
		}
		if json.Unmarshal(raw, &row) == nil && row.Item.Revision > 0 {
			return row.Item.Revision, nil
		}
	}
	identityKey := "local:" + gitCommonDir
	if gitCommonDir == "" {
		identityKey = "local:" + root
	}
	putReq, _ := json.Marshal(struct {
		ID               string `json:"id"`
		RequestID        string `json:"request_id"`
		ExpectedRevision int    `json:"expected_revision"`
		Name             string `json:"name"`
		IdentityKey      string `json:"identity_key"`
	}{
		ID:               repoID,
		RequestID:        "put-" + repoID,
		ExpectedRevision: 0,
		Name:             filepath.Base(root),
		IdentityKey:      identityKey,
	})
	raw, err := r.store.Workbench(ctx, "repositories.put", putReq)
	if err != nil {
		return 0, err
	}
	var row struct {
		Item struct {
			Revision int64 `json:"revision"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &row) == nil && row.Item.Revision > 0 {
		return row.Item.Revision, nil
	}
	return 1, nil
}

func (r *PRRunner) ensurePRTask(ctx context.Context, repoID, taskID, planID string) (int64, error) {
	getReq, _ := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: taskID})
	if raw, err := r.store.Workbench(ctx, "items.get", getReq); err == nil {
		var row struct {
			Item struct {
				Revision int64 `json:"revision"`
			} `json:"item"`
		}
		if json.Unmarshal(raw, &row) == nil && row.Item.Revision > 0 {
			return row.Item.Revision, nil
		}
	}
	putReq, _ := json.Marshal(struct {
		ID                  string   `json:"id"`
		RequestID           string   `json:"request_id"`
		ExpectedRevision    int      `json:"expected_revision"`
		PrimaryRepositoryID string   `json:"primary_repository_id"`
		RepositoryIDs       []string `json:"repository_ids"`
		Title               string   `json:"title"`
		Description         string   `json:"description"`
		Status              string   `json:"status"`
	}{
		ID:                  taskID,
		RequestID:           "put-" + taskID + "-" + planID,
		ExpectedRevision:    0,
		PrimaryRepositoryID: repoID,
		RepositoryIDs:       []string{repoID},
		Title:               "PR Campaign Approval Queue",
		Description:         "Durable approval anchor for manvi serve PR orchestration plans.",
		Status:              "backlog",
	})
	raw, err := r.store.Workbench(ctx, "items.put", putReq)
	if err != nil {
		return 0, err
	}
	var row struct {
		Item struct {
			Revision int64 `json:"revision"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &row) == nil && row.Item.Revision > 0 {
		return row.Item.Revision, nil
	}
	return 1, nil
}

func (r *PRRunner) createEndedPlanRun(ctx context.Context, runID, repoID string, repoRev int64, taskID string, taskRev int64, root, gitDir, gitCommonDir, headOID string) error {
	var headPtr *string
	if prHexOIDRe.MatchString(headOID) {
		headPtr = &headOID
	}
	prepReq, _ := json.Marshal(struct {
		ID                 string  `json:"id"`
		RequestID          string  `json:"request_id"`
		ExpectedRevision   int     `json:"expected_revision"`
		Kind               string  `json:"kind"`
		TaskID             string  `json:"task_id"`
		SourceRevision     int64   `json:"source_revision"`
		RepositoryID       string  `json:"repository_id"`
		RepositoryRevision int64   `json:"repository_revision"`
		Provider           string  `json:"provider"`
		PermissionMode     string  `json:"permission_mode"`
		Cwd                string  `json:"cwd"`
		GitDir             string  `json:"git_dir"`
		GitCommonDir       string  `json:"git_common_dir"`
		HeadOID            *string `json:"head_oid"`
	}{
		ID:                 runID,
		RequestID:          "prep-" + runID,
		ExpectedRevision:   0,
		Kind:               "external_terminal",
		TaskID:             taskID,
		SourceRevision:     taskRev,
		RepositoryID:       repoID,
		RepositoryRevision: repoRev,
		Provider:           "codex",
		PermissionMode:     "ask",
		Cwd:                root,
		GitDir:             gitDir,
		GitCommonDir:       gitCommonDir,
		HeadOID:            headPtr,
	})
	if _, err := r.store.Workbench(ctx, "runs.prepare", prepReq); err != nil {
		return err
	}
	claimReq, _ := json.Marshal(struct {
		ID               string `json:"id"`
		RequestID        string `json:"request_id"`
		ExpectedRevision int    `json:"expected_revision"`
		OwnerID          string `json:"owner_id"`
		SessionID        string `json:"session_id"`
		Kind             string `json:"kind"`
	}{
		ID:               runID,
		RequestID:        "claim-" + runID,
		ExpectedRevision: 1,
		OwnerID:          prRunOwnerID,
		SessionID:        prRunSessionID,
		Kind:             "external_terminal",
	})
	if _, err := r.store.Workbench(ctx, "runs.claim", claimReq); err != nil {
		return err
	}
	pid := os.Getpid()
	if pid <= 0 {
		pid = 1
	}
	startedReq, _ := json.Marshal(struct {
		ID               string `json:"id"`
		RequestID        string `json:"request_id"`
		ExpectedRevision int    `json:"expected_revision"`
		OwnerID          string `json:"owner_id"`
		SessionID        string `json:"session_id"`
		ProcessID        int    `json:"process_id"`
		ProcessStart     string `json:"process_start"`
	}{
		ID:               runID,
		RequestID:        "start-" + runID,
		ExpectedRevision: 2,
		OwnerID:          prRunOwnerID,
		SessionID:        prRunSessionID,
		ProcessID:        pid,
		ProcessStart:     strconv.FormatInt(r.now().Unix(), 10),
	})
	if _, err := r.store.Workbench(ctx, "runs.started", startedReq); err != nil {
		return err
	}
	exitZero := 0
	finishReq, _ := json.Marshal(struct {
		ID               string  `json:"id"`
		RequestID        string  `json:"request_id"`
		ExpectedRevision int     `json:"expected_revision"`
		OwnerID          string  `json:"owner_id"`
		SessionID        string  `json:"session_id"`
		Outcome          string  `json:"outcome"`
		ExitCode         *int    `json:"exit_code"`
		Reason           string  `json:"reason"`
		ProviderState    *string `json:"provider_state"`
	}{
		ID:               runID,
		RequestID:        "finish-" + runID,
		ExpectedRevision: 3,
		OwnerID:          prRunOwnerID,
		SessionID:        prRunSessionID,
		Outcome:          "exited",
		ExitCode:         &exitZero,
		Reason:           "PR dry-run plan generated and awaiting owner approval",
		ProviderState:    nil,
	})
	_, err := r.store.Workbench(ctx, "runs.finish", finishReq)
	return err
}

func (r *PRRunner) verifyDecisionApproval(ctx context.Context, decisionID string, plan *PRPlanResult) *Error {
	getReq, _ := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: decisionID})
	raw, err := r.store.Workbench(ctx, "decisions.get", getReq)
	if err != nil {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: fmt.Sprintf("approval decision %q could not be verified: %v", decisionID, err),
		}
	}
	var resp struct {
		Item struct {
			ID            string  `json:"id"`
			State         string  `json:"state"`
			Decision      *string `json:"decision"`
			Payload       string  `json:"payload"`
			PayloadDigest string  `json:"payload_digest"`
		} `json:"item"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: fmt.Sprintf("approval decision %q returned an unreadable record", decisionID),
		}
	}
	if resp.Item.State != "decided" && resp.Item.State != "resolved" {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: fmt.Sprintf("approval decision %q is %q, not approved; approve via work.decisions.decide before calling pr.execute", decisionID, resp.Item.State),
		}
	}
	verdict := ""
	if resp.Item.Decision != nil {
		verdict = *resp.Item.Decision
	}
	if verdict != "approve" && verdict != "allow_once" {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: fmt.Sprintf("approval decision %q has verdict %q (must be approve or allow_once)", decisionID, verdict),
		}
	}
	if plan.DecisionPayloadDigest != "" && resp.Item.PayloadDigest != plan.DecisionPayloadDigest {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: "approval decision payload_digest does not match the planned payload",
		}
	}
	var payload struct {
		DiffDigest string `json:"diff_digest"`
		HeadOID    string `json:"head_oid"`
	}
	if err := json.Unmarshal([]byte(resp.Item.Payload), &payload); err != nil {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: "approval decision payload is malformed JSON",
		}
	}
	if payload.DiffDigest != plan.PlanDigest {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: "approval decision diff_digest does not match plan_digest",
		}
	}
	if len(plan.Actions) > 0 && payload.HeadOID != plan.Actions[0].HeadSHA {
		return &Error{
			Code:    ErrPRApprovalRequired,
			Message: "approval decision head_oid does not match pinned plan head SHA",
		}
	}
	return nil
}

// --- Local Git operations (zero cloud relay) ---

func fetchPRRef(ctx context.Context, repoRoot, remote string, prNumber int, localRef string) error {
	refspec := fmt.Sprintf("+pull/%d/head:%s", prNumber, localRef)
	_, _, err := runGit(ctx, repoRoot, prGitOutputLimit, "fetch", "--no-tags", remote, refspec)
	return err
}

func revParseOID(ctx context.Context, repoRoot, rev string) (string, error) {
	if !prRefNameRe.MatchString(rev) || strings.HasPrefix(rev, "-") {
		return "", fmt.Errorf("invalid revision %q", rev)
	}
	out, _, err := runGit(ctx, repoRoot, 256, "rev-parse", "--verify", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	sha := strings.ToLower(strings.TrimSpace(string(out)))
	if !prHexOIDRe.MatchString(sha) {
		return "", fmt.Errorf("unexpected object id %q", sha)
	}
	return sha, nil
}

func resolveBaseRef(ctx context.Context, repoRoot, requested string) (string, *Error) {
	ref := strings.TrimSpace(requested)
	if ref != "" {
		if !prRefNameRe.MatchString(ref) || strings.HasPrefix(ref, "-") {
			return "", badRequest("invalid base_ref %q", ref)
		}
		if _, err := revParseOID(ctx, repoRoot, ref); err != nil {
			return "", badRequest("base_ref %q not found in local repository: %v", ref, err)
		}
		return ref, nil
	}
	for _, candidate := range []string{"refs/remotes/origin/HEAD", "origin/main", "main", "HEAD"} {
		if _, err := revParseOID(ctx, repoRoot, candidate); err == nil {
			return candidate, nil
		}
	}
	return "", badRequest("could not resolve default base_ref in local repository")
}

func prLocalObject(ctx context.Context, repoRoot string, pr PRRecord) string {
	if pr.LocalRef != "" {
		if sha, err := revParseOID(ctx, repoRoot, pr.LocalRef); err == nil {
			return sha
		}
	}
	if pr.HeadSHA != "" {
		if sha, err := revParseOID(ctx, repoRoot, pr.HeadSHA); err == nil {
			return sha
		}
	}
	if pr.HeadRefName != "" {
		if sha, err := revParseOID(ctx, repoRoot, pr.HeadRefName); err == nil {
			return sha
		}
	}
	return ""
}

func computeLocalPatchID(ctx context.Context, repoRoot, baseRef, headRef string) (string, []string, error) {
	baseOID, err := revParseOID(ctx, repoRoot, baseRef)
	if err != nil {
		return "", nil, err
	}
	headOID, err := revParseOID(ctx, repoRoot, headRef)
	if err != nil {
		return "", nil, err
	}
	mbOut, _, err := runGit(ctx, repoRoot, 256, "merge-base", baseOID, headOID)
	if err != nil {
		return "", nil, err
	}
	mergeBase := strings.TrimSpace(string(mbOut))

	diffBytes, _, err := runGit(ctx, repoRoot, prMaxPatchDiffBytes, "diff", "--no-ext-diff", "--no-textconv", "--binary", mergeBase, headOID)
	if err != nil {
		return "", nil, err
	}
	if len(bytes.TrimSpace(diffBytes)) == 0 {
		return "", nil, nil
	}

	// Pipe diff through `git patch-id --stable` locally.
	// #nosec G204 -- literal git binary, no user-controlled argv.
	cmd := exec.CommandContext(ctx, "git", "patch-id", "--stable")
	cmd.Dir = repoRoot
	cmd.Env = childenv.Git("GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C")
	cmd.Stdin = bytes.NewReader(diffBytes)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, left: 1024}
	cmd.Stderr = &limitedWriter{w: &stderr, left: 2048}
	if err := cmd.Run(); err != nil {
		return "", nil, fmt.Errorf("git patch-id: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	fields := strings.Fields(stdout.String())
	if len(fields) == 0 {
		return "", nil, nil
	}
	patchID := strings.ToLower(fields[0])

	nameOut, _, _ := runGit(ctx, repoRoot, prGitOutputLimit, "diff", "--no-ext-diff", "--no-textconv", "--name-only", mergeBase, headOID)
	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(nameOut)), "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	sort.Strings(files)
	return patchID, files, nil
}

func dryRunLocalMerge(ctx context.Context, repoRoot, baseRef, headRef string) (ok bool, conflicts []string, detail string) {
	baseOID, err := revParseOID(ctx, repoRoot, baseRef)
	if err != nil {
		return false, nil, fmt.Sprintf("base ref unavailable locally: %v", err)
	}
	headOID, err := revParseOID(ctx, repoRoot, headRef)
	if err != nil {
		return false, nil, fmt.Sprintf("head ref unavailable locally: %v", err)
	}
	// `git merge-tree --write-tree --name-only` performs an in-memory 3-way
	// merge using only local Git objects (zero working tree changes).
	out, _, err := runGit(ctx, repoRoot, prGitOutputLimit, "merge-tree", "--write-tree", "--name-only", baseOID, headOID)
	if err == nil {
		treeOID := strings.TrimSpace(strings.Split(string(out), "\n")[0])
		return true, nil, "clean merge tree " + treeOID
	}
	// Exit status 1 from `git merge-tree --write-tree` reports conflicts in stdout.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for _, line := range lines[min(1, len(lines)):] {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "CONFLICT ") && !strings.HasPrefix(line, "Auto-merging ") {
			conflicts = append(conflicts, line)
		}
	}
	return false, conflicts, err.Error()
}

func gitDirPaths(ctx context.Context, root string) (gitDir, gitCommonDir string) {
	out, _, err := runGit(ctx, root, 4096, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
	if err != nil {
		return filepath.Join(root, ".git"), filepath.Join(root, ".git")
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) >= 2 {
		return strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	}
	return filepath.Join(root, ".git"), filepath.Join(root, ".git")
}

// --- Planning, classification & digest helpers ---

func classifyPRBucket(pr PRRecord) string {
	switch {
	case pr.IsDraft:
		return "skip:draft"
	case strings.EqualFold(pr.Mergeable, "CONFLICTING") || strings.EqualFold(pr.MergeStateStatus, "DIRTY"):
		return "skip:conflicts"
	case strings.EqualFold(pr.ReviewDecision, "CHANGES_REQUESTED"):
		return "skip:changes_requested"
	case strings.EqualFold(pr.MergeStateStatus, "BEHIND"):
		return "behind"
	case strings.EqualFold(pr.MergeStateStatus, "BLOCKED"):
		return "blocked"
	case strings.EqualFold(pr.MergeStateStatus, "CLEAN") || strings.EqualFold(pr.MergeStateStatus, "HAS_HOOKS") || strings.EqualFold(pr.MergeStateStatus, "UNSTABLE"):
		if strings.EqualFold(pr.ReviewDecision, "APPROVED") {
			return "ready"
		}
		return "needs_review"
	default:
		if strings.EqualFold(pr.ReviewDecision, "APPROVED") {
			return "ready"
		}
		return "needs_review"
	}
}

func deriveDefaultPlanActions(state *persistedPRState) []PRPlanActionInput {
	duplicates := map[int]int{}
	if state.LatestCluster != nil {
		for _, grp := range state.LatestCluster.Clusters {
			for _, dup := range grp.Duplicates {
				duplicates[dup] = grp.CanonicalNumber
			}
		}
	}
	var actions []PRPlanActionInput
	for _, pr := range state.PRs {
		if canonical, isDup := duplicates[pr.Number]; isDup {
			actions = append(actions, PRPlanActionInput{
				Number: pr.Number,
				Action: "close",
				Reason: fmt.Sprintf("duplicate patch-id of PR #%d", canonical),
			})
			continue
		}
		if pr.Bucket == "ready" || pr.Bucket == "needs_review" {
			actions = append(actions, PRPlanActionInput{
				Number: pr.Number,
				Action: "merge",
			})
		}
	}
	return actions
}

func computePlanDigest(repoRoot, baseRef, method string, actions []PRPlanAction) string {
	type canonicalAction struct {
		Order   int    `json:"order"`
		Number  int    `json:"number"`
		Action  string `json:"action"`
		Method  string `json:"method"`
		HeadSHA string `json:"head_sha"`
		BaseRef string `json:"base_ref"`
		Reason  string `json:"reason"`
	}
	payload := struct {
		RepoRoot string            `json:"repo_root"`
		BaseRef  string            `json:"base_ref"`
		Method   string            `json:"method"`
		Actions  []canonicalAction `json:"actions"`
	}{
		RepoRoot: repoRoot,
		BaseRef:  baseRef,
		Method:   method,
		Actions:  make([]canonicalAction, len(actions)),
	}
	for i, a := range actions {
		payload.Actions[i] = canonicalAction{
			Order:   a.Order,
			Number:  a.Number,
			Action:  a.Action,
			Method:  a.Method,
			HeadSHA: strings.ToLower(a.HeadSHA),
			BaseRef: a.BaseRef,
			Reason:  a.Reason,
		}
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// --- Atomic durable state storage ---

func (r *PRRunner) statePath(repoRoot string) string {
	return filepath.Join(r.stateDir, shortHash(repoRoot)+"-"+prStateFileName)
}

func (r *PRRunner) loadStateLocked(repoRoot string) (*persistedPRState, error) {
	path := r.statePath(repoRoot)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &persistedPRState{
			RepoRoot: repoRoot,
			Plans:    map[string]*PRPlanResult{},
			Jobs:     map[string]*PRExecuteResult{},
		}, nil
	}
	if err != nil {
		return nil, err
	}
	var st persistedPRState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	if st.Plans == nil {
		st.Plans = map[string]*PRPlanResult{}
	}
	if st.Jobs == nil {
		st.Jobs = map[string]*PRExecuteResult{}
	}
	return &st, nil
}

func (r *PRRunner) saveStateLocked(repoRoot string, st *persistedPRState) error {
	if err := os.MkdirAll(r.stateDir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	path := r.statePath(repoRoot)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func internalError(format string, args ...any) *Error {
	return &Error{Code: ErrInternal, Message: fmt.Sprintf(format, args...)}
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func randomPrefixedID(prefix string) (string, error) {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}

func clonePlan(p *PRPlanResult) *PRPlanResult {
	if p == nil {
		return nil
	}
	cp := *p
	cp.Actions = slices.Clone(p.Actions)
	return &cp
}

func cloneExecuteResult(j *PRExecuteResult) *PRExecuteResult {
	if j == nil {
		return nil
	}
	cp := *j
	cp.Results = slices.Clone(j.Results)
	return &cp
}

// --- Default gh CLI Forge adapter ---

type ghPRForge struct{}

func (ghPRForge) ListOpenPRs(ctx context.Context, repoRoot string, limit int) ([]PRRecord, error) {
	out, err := runGH(ctx, repoRoot, "pr", "list",
		"--state", "open",
		"--limit", strconv.Itoa(limit),
		"--json", "number,title,author,headRefName,headRefOid,baseRefName,state,isDraft,mergeable,mergeStateStatus,reviewDecision,labels,updatedAt",
	)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Number           int    `json:"number"`
		Title            string `json:"title"`
		Author           struct{ Login string } `json:"author"`
		HeadRefName      string `json:"headRefName"`
		HeadRefOid       string `json:"headRefOid"`
		BaseRefName      string `json:"baseRefName"`
		State            string `json:"state"`
		IsDraft          bool   `json:"isDraft"`
		Mergeable        string `json:"mergeable"`
		MergeStateStatus string `json:"mergeStateStatus"`
		ReviewDecision   string `json:"reviewDecision"`
		Labels           []struct{ Name string } `json:"labels"`
		UpdatedAt        string `json:"updatedAt"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("parse gh pr list: %w", err)
	}
	res := make([]PRRecord, 0, len(rows))
	for _, row := range rows {
		labels := make([]string, 0, len(row.Labels))
		for _, l := range row.Labels {
			if l.Name != "" {
				labels = append(labels, l.Name)
			}
		}
		res = append(res, PRRecord{
			Number:           row.Number,
			Title:            row.Title,
			Author:           row.Author.Login,
			HeadRefName:      row.HeadRefName,
			HeadSHA:          strings.ToLower(row.HeadRefOid),
			BaseRefName:      row.BaseRefName,
			State:            row.State,
			IsDraft:          row.IsDraft,
			Mergeable:        row.Mergeable,
			MergeStateStatus: row.MergeStateStatus,
			ReviewDecision:   row.ReviewDecision,
			Labels:           labels,
			UpdatedAt:        row.UpdatedAt,
		})
	}
	return res, nil
}

func (ghPRForge) GetPRHead(ctx context.Context, repoRoot string, number int) (string, string, error) {
	out, err := runGH(ctx, repoRoot, "pr", "view", strconv.Itoa(number), "--json", "headRefOid,state")
	if err != nil {
		return "", "", err
	}
	var row struct {
		HeadRefOid string `json:"headRefOid"`
		State      string `json:"state"`
	}
	if err := json.Unmarshal(out, &row); err != nil {
		return "", "", fmt.Errorf("parse gh pr view: %w", err)
	}
	return strings.ToLower(row.HeadRefOid), row.State, nil
}

func (ghPRForge) MergePR(ctx context.Context, repoRoot string, number int, method string, expectedHeadSHA string) (string, error) {
	// Guardrail: never pass --admin, never force-push. Always pin head commit.
	flag := "--squash"
	switch method {
	case "merge":
		flag = "--merge"
	case "rebase":
		flag = "--rebase"
	}
	if _, err := runGH(ctx, repoRoot, "pr", "merge", strconv.Itoa(number), flag, "--match-head-commit", expectedHeadSHA); err != nil {
		return "", err
	}
	out, err := runGH(ctx, repoRoot, "pr", "view", strconv.Itoa(number), "--json", "mergeCommit")
	if err != nil {
		return "", nil
	}
	var row struct {
		MergeCommit struct {
			OID string `json:"oid"`
		} `json:"mergeCommit"`
	}
	if json.Unmarshal(out, &row) == nil {
		return row.MergeCommit.OID, nil
	}
	return "", nil
}

func (ghPRForge) ClosePR(ctx context.Context, repoRoot string, number int, reason string) error {
	args := []string{"pr", "close", strconv.Itoa(number)}
	if strings.TrimSpace(reason) != "" {
		args = append(args, "--comment", reason)
	}
	_, err := runGH(ctx, repoRoot, args...)
	return err
}

func runGH(ctx context.Context, dir string, args ...string) ([]byte, error) {
	// #nosec G204 -- literal gh binary; arguments are validated numbers/flags.
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = dir
	cmd.Env = childenv.Git("GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, left: 4096}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out, readErr := io.ReadAll(io.LimitReader(pipe, prGitOutputLimit))
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		errText := strings.TrimSpace(stderr.String())
		lower := strings.ToLower(errText)
		if strings.Contains(lower, "rate limit") || strings.Contains(lower, "secondary rate limit") || strings.Contains(lower, "429") || strings.Contains(lower, "retry-after") {
			return nil, &RateLimitError{RetryAfter: prDefaultRetryAfter, Message: errText}
		}
		return nil, fmt.Errorf("gh %s: %w: %s", args[0], waitErr, errText)
	}
	return out, nil
}
