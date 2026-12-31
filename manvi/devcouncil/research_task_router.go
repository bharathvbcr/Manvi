//go:build research_task_router

package devcouncil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
	blasts      []*agents.BlastSignals
	hasVerifier bool
}

func (h taskRouterHints) blastFor(index int) *agents.BlastSignals {
	if index >= 0 && index < len(h.blasts) && h.blasts[index] != nil {
		return h.blasts[index]
	}
	return h.blast
}

func (r *Registry) hasTaskRouterVerifier() bool {
	if r == nil {
		return false
	}
	return strings.TrimSpace(r.deps.VerifierBinary) != "" || r.deps.Gate != nil
}

func (r *Registry) collectTaskRouterHints(ctx context.Context, roles []resolvedRole, readOnlyFlags []bool, prompts []string) taskRouterHints {
	if !agents.TaskRouterEnabled() {
		return taskRouterHints{}
	}
	hints := taskRouterHints{
		hasVerifier: r.hasTaskRouterVerifier(),
		blasts:      make([]*agents.BlastSignals, len(roles)),
	}
	var client *devmap.Client
	var root string
	if r != nil {
		client = r.deps.Map
		root = r.deps.Root
	}
	cache := make(map[string]*agents.BlastSignals)
	var baseRefResolved bool
	var cachedBaseRef string

	for i, role := range roles {
		ro := !role.routeDef().EnableWriteTools
		if i < len(readOnlyFlags) && readOnlyFlags[i] {
			ro = true
		}
		if ro {
			continue
		}
		prompt := ""
		if i < len(prompts) {
			prompt = prompts[i]
		}
		at := extractBlastTarget(root, prompt)
		var q devmapext.Query
		var cacheKey string
		if at != "" {
			q = devmapext.Query{
				Kind:  devmapext.QueryBlast,
				At:    at,
				Depth: preDispatchBlastDepth,
			}
			cacheKey = "at:" + at
		} else {
			if !baseRefResolved {
				cachedBaseRef = resolveBlastBaseRef(ctx, root)
				baseRefResolved = true
			}
			if cachedBaseRef != "" {
				q = devmapext.Query{
					Kind:  devmapext.QueryBlast,
					Since: cachedBaseRef,
					Depth: preDispatchBlastDepth,
				}
				cacheKey = "since:" + cachedBaseRef
			}
		}

		var sig *agents.BlastSignals
		if cacheKey == "" {
			sig = &agents.BlastSignals{TimedOut: true}
		} else if cached, ok := cache[cacheKey]; ok {
			sig = cached
		} else {
			sig = runPreDispatchBlastQuery(ctx, client, q)
			cache[cacheKey] = sig
		}
		hints.blasts[i] = sig
		if hints.blast == nil {
			hints.blast = sig
		}
	}
	return hints
}

// collectPreDispatchBlast runs a bounded `devmap blast` query derived from
// prompt file/location hints (`--at <path[:line]>`) or a non-empty committed
// branch base-ref diff (`--since <base-ref>`).
//
// When client is nil, no target location or base diff is available, the binary
// is missing, the query times out, or decoding fails, it returns
// &agents.BlastSignals{TimedOut: true} so RouteWithContext falls back cleanly
// to static agents.Route.
func collectPreDispatchBlast(ctx context.Context, client *devmap.Client, root, prompt string) *agents.BlastSignals {
	if client == nil {
		return &agents.BlastSignals{TimedOut: true}
	}
	if at := extractBlastTarget(root, prompt); at != "" {
		return runPreDispatchBlastQuery(ctx, client, devmapext.Query{
			Kind:  devmapext.QueryBlast,
			At:    at,
			Depth: preDispatchBlastDepth,
		})
	}
	if baseRef := resolveBlastBaseRef(ctx, root); baseRef != "" {
		return runPreDispatchBlastQuery(ctx, client, devmapext.Query{
			Kind:  devmapext.QueryBlast,
			Since: baseRef,
			Depth: preDispatchBlastDepth,
		})
	}
	return &agents.BlastSignals{TimedOut: true}
}

func runPreDispatchBlastQuery(ctx context.Context, client *devmap.Client, rawQuery devmapext.Query) *agents.BlastSignals {
	if client == nil {
		return &agents.BlastSignals{TimedOut: true}
	}
	timeout := taskRouterBlastTimeout
	if timeout <= 0 {
		timeout = preDispatchBlastTimeout
	}
	blastCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	q, err := devmapext.Validate(rawQuery, devmapext.Bounds{})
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

// extractBlastTarget scans a sub-agent prompt for a file or file:line /
// file:start-end reference that resolves to an existing regular file strictly
// inside root, returning a normalized relative location suitable for
// `devmap blast --at`.
func extractBlastTarget(root, prompt string) string {
	root = strings.TrimSpace(root)
	if root == "" || strings.TrimSpace(prompt) == "" {
		return ""
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(absRoot); err == nil {
		absRoot = resolved
	}

	for _, field := range strings.Fields(prompt) {
		tok := trimPromptToken(field)
		if tok == "" || strings.Contains(tok, "://") {
			continue
		}
		pathPart, lineSuffix := splitLocationSuffix(tok)
		if pathPart == "" {
			continue
		}
		rel, ok := resolveRegularRepoFile(absRoot, pathPart)
		if !ok {
			continue
		}
		if lineSuffix != "" {
			return rel + ":" + lineSuffix
		}
		return rel
	}
	return ""
}

func trimPromptToken(s string) string {
	s = strings.Trim(s, "`'\"()[]{}<>,;!?")
	for strings.HasSuffix(s, ".") || strings.HasSuffix(s, ":") {
		s = strings.TrimRight(s, ".:")
	}
	return strings.TrimSpace(s)
}

func splitLocationSuffix(tok string) (pathPart, lineSuffix string) {
	idx := strings.LastIndexByte(tok, ':')
	if idx <= 0 || idx == len(tok)-1 {
		return tok, ""
	}
	suffix := tok[idx+1:]
	if isValidLineRange(suffix) {
		return tok[:idx], suffix
	}
	return tok, ""
}

func isValidLineRange(s string) bool {
	if s == "" {
		return false
	}
	if startStr, endStr, ok := strings.Cut(s, "-"); ok {
		start, err1 := strconv.Atoi(startStr)
		end, err2 := strconv.Atoi(endStr)
		return err1 == nil && err2 == nil && start >= 1 && end >= start
	}
	line, err := strconv.Atoi(s)
	return err == nil && line >= 1
}

func resolveRegularRepoFile(absRoot, candidate string) (string, bool) {
	cleaned := strings.TrimPrefix(candidate, "./")
	cleaned = strings.TrimPrefix(cleaned, ".\\")
	if cleaned == "" {
		return "", false
	}
	var full string
	if filepath.IsAbs(cleaned) {
		full = filepath.Clean(cleaned)
	} else {
		full = filepath.Join(absRoot, filepath.FromSlash(cleaned))
	}
	// The prompt is model-written: do not stat another volume or a network share.
	if !strings.EqualFold(filepath.VolumeName(full), filepath.VolumeName(absRoot)) {
		return "", false
	}
	info, err := os.Stat(full)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return "", false
	}
	if resolved, err := filepath.EvalSymlinks(full); err == nil {
		full = resolved
	}
	rel, err := filepath.Rel(absRoot, full)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

// resolveBlastBaseRef finds a committed base revision strictly behind HEAD so
// `devmap blast --since <base>` inspects real branch changes instead of an
// empty `HEAD..HEAD` diff.
func resolveBlastBaseRef(ctx context.Context, root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return ""
	}
	timeout := taskRouterBlastTimeout
	if timeout <= 0 {
		timeout = preDispatchBlastTimeout
	}
	gitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	headSHA, ok := runGitLine(gitCtx, root, "rev-parse", "--verify", "HEAD")
	if !ok || headSHA == "" {
		return ""
	}
	for _, ref := range []string{"@{upstream}", "origin/main", "origin/master", "main", "master"} {
		baseSHA, ok := runGitLine(gitCtx, root, "merge-base", ref, "HEAD")
		if ok && baseSHA != "" && baseSHA != headSHA {
			return baseSHA
		}
	}
	return ""
}

func runGitLine(ctx context.Context, root string, args ...string) (string, bool) {
	stdout, _, err := runGitEnv(ctx, root, "", args...)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(stdout), true
}

func isGitRepository(ctx context.Context, root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	out, ok := runGitLine(ctx, root, "rev-parse", "--is-inside-work-tree")
	return ok && out == "true"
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

func routeChildWithTaskRouter(req *SubAgentRequest, def agents.Definition, explicitTier agents.Tier, width int, hints taskRouterHints, index int) {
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
		Blast:       hints.blastFor(index),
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

type selectiveFanoutGroup struct {
	origIndex int
	origLabel string
	candStart int
	candCount int
}

type selectiveFanoutPlan struct {
	coord  WorkspaceCoordinator
	groups []selectiveFanoutGroup

	mu     sync.Mutex
	leases map[int]*WorkspaceLease
}

func (p *selectiveFanoutPlan) recordLease(expandedIdx int, lease *WorkspaceLease) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.leases == nil {
		p.leases = make(map[int]*WorkspaceLease)
	}
	p.leases[expandedIdx] = lease
}

func (p *selectiveFanoutPlan) leaseFor(expandedIdx int) *WorkspaceLease {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.leases[expandedIdx]
}

func (r *Registry) selectiveFanoutWorkspaces(ctx context.Context) WorkspaceCoordinator {
	if r == nil {
		return nil
	}
	if r.deps.Workspaces != nil {
		return r.deps.Workspaces
	}
	if isGitRepository(ctx, r.deps.Root) {
		devmapBin := ""
		if r.deps.Map != nil {
			devmapBin = r.deps.Map.Binary
		}
		return &GitWorktreeCoordinator{
			Root:         r.deps.Root,
			DevmapBinary: devmapBin,
		}
	}
	return nil
}

// prepareSelectiveFanout expands any write child with req.FanoutN == 2 into two
// isolated worktree candidates so both are admitted together by SubAgentAdmitter
// and bounded by agents.Bounds. When worktree isolation is unavailable, it keeps
// N=1 so two writers never collide on the same working tree. So does a child
// that names a task or a team member, which only one child may hold at a time,
// and one whose second candidate would not fit the dispatch's fan-out bound: the
// pool refuses a dispatch wider than that whole, and a second opinion is not
// worth losing the first.
func (r *Registry) prepareSelectiveFanout(ctx context.Context, bounds agents.Bounds, f fanout) (fanout, *selectiveFanoutPlan) {
	if !agents.TaskRouterEnabled() || r == nil || !r.hasTaskRouterVerifier() {
		return f, nil
	}
	maxFanout, _ := agents.FanoutFor(bounds, f.placements)
	room := maxFanout - len(f.requests)
	doubled := make(map[int]bool)
	for i, req := range f.requests {
		if req.FanoutN == 2 && !req.ReadOnly && req.TaskID == "" && req.Member == "" && len(doubled) < room {
			doubled[i] = true
		}
	}
	if len(doubled) == 0 {
		return f, nil
	}
	coord := r.selectiveFanoutWorkspaces(ctx)
	if coord == nil {
		return f, nil
	}

	plan := &selectiveFanoutPlan{
		coord:  coord,
		groups: make([]selectiveFanoutGroup, 0, len(f.requests)),
		leases: make(map[int]*WorkspaceLease),
	}

	type expandedEntry struct {
		origIndex int
		candIndex int
		selective bool
	}
	origTask := f.task
	expandedRequests := make([]SubAgentRequest, 0, len(f.requests)*2)
	entries := make([]expandedEntry, 0, len(f.requests)*2)
	expandedPlacements := make([]string, 0, len(f.placements)*2)

	for i, req := range f.requests {
		start := len(expandedRequests)
		if doubled[i] {
			for c := 0; c < 2; c++ {
				cand := req
				cand.Label = fmt.Sprintf("%s#%d", req.Label, c+1)
				expandedRequests = append(expandedRequests, cand)
				entries = append(entries, expandedEntry{origIndex: i, candIndex: c, selective: true})
				if i < len(f.placements) {
					expandedPlacements = append(expandedPlacements, f.placements[i])
				}
			}
			plan.groups = append(plan.groups, selectiveFanoutGroup{
				origIndex: i,
				origLabel: req.Label,
				candStart: start,
				candCount: 2,
			})
		} else {
			expandedRequests = append(expandedRequests, req)
			entries = append(entries, expandedEntry{origIndex: i, candIndex: 0, selective: false})
			if i < len(f.placements) {
				expandedPlacements = append(expandedPlacements, f.placements[i])
			}
			plan.groups = append(plan.groups, selectiveFanoutGroup{
				origIndex: i,
				origLabel: req.Label,
				candStart: start,
				candCount: 1,
			})
		}
	}

	out := f
	out.requests = expandedRequests
	if len(expandedPlacements) > 0 {
		out.placements = expandedPlacements
	}
	out.task = func(expandedIdx int, req SubAgentRequest) agents.Task {
		entry := entries[expandedIdx]
		if !entry.selective {
			return origTask(entry.origIndex, req)
		}
		return agents.Task{
			Label: req.Label,
			Run: func(childCtx context.Context, holder *agents.Holder) (any, error) {
				lease, err := coord.ProvisionWorktree(childCtx, req.Label)
				if err != nil {
					return nil, fmt.Errorf("sub-agent %q could not provision isolated worktree for selective fan-out: %w", req.Label, err)
				}
				if lease == nil || strings.TrimSpace(lease.Path) == "" {
					return nil, fmt.Errorf("sub-agent %q workspace coordinator returned an empty worktree lease", req.Label)
				}
				plan.recordLease(expandedIdx, lease)
				req.WorktreePath = lease.Path
				inner := origTask(entry.origIndex, req)
				return inner.Run(childCtx, holder)
			},
		}
	}
	return out, plan
}

type fanoutCandidateScore struct {
	rank     int
	findings int
	steps    int
	verdict  string
	report   *PathReport
}

func scoreFanoutCandidate(ctx context.Context, r *Registry, res agents.Result, lease *WorkspaceLease) fanoutCandidateScore {
	if res.NotStarted != "" {
		return fanoutCandidateScore{rank: 0, verdict: "not_started"}
	}
	if res.Err != nil {
		return fanoutCandidateScore{rank: 1, verdict: "failed"}
	}
	// Until a verifier says otherwise nothing about this candidate was checked.
	score := fanoutCandidateScore{rank: 3, verdict: "unverified"}
	val, _ := res.Value.(map[string]any)
	if steps, ok := val["steps"].(int); ok {
		score.steps = steps
	}

	wtPath := ""
	if lease != nil {
		wtPath = strings.TrimSpace(lease.Path)
	}
	var wrote []string
	if w, ok := val["wrote"].([]string); ok && len(w) > 0 {
		wrote = w
	} else if w, ok := val["worktree_wrote"].([]string); ok && len(w) > 0 {
		wrote = w
	}

	if wtPath != "" && len(wrote) > 0 {
		verifierBin := ""
		if r != nil {
			verifierBin = r.deps.VerifierBinary
		}
		verifier, err := NewPathVerifier(wtPath, verifierBin, "")
		if err == nil {
			rep := verifier.VerifyPaths(ctx, wrote, "", Baseline{})
			score.report = &rep
			score.verdict = rep.Verdict
			score.findings = len(rep.Findings)
			switch rep.Verdict {
			case VerdictPassed:
				score.rank = 5
			case VerdictDegraded:
				score.rank = 4
			default:
				score.rank = 2
			}
		}
	} else if val != nil {
		// It finished and changed nothing, so there was nothing to verify: worth
		// less than any change that was, and more than one that was blocked.
		score.verdict = "no_changes"
	}
	return score
}

func betterFanoutScore(a, b fanoutCandidateScore) bool {
	if a.rank != b.rank {
		return a.rank > b.rank
	}
	if a.findings != b.findings {
		return a.findings < b.findings
	}
	if a.steps != b.steps && a.steps > 0 && b.steps > 0 {
		return a.steps < b.steps
	}
	return false
}

// settle scores each N=2 selective fan-out group with the attached verifier,
// picks the winning candidate, merges total SubAgentUsage and escalations from
// both candidates, retains the winner's dirty worktree, and releases the loser.
func (p *selectiveFanoutPlan) settle(ctx context.Context, r *Registry, results []agents.Result) []agents.Result {
	if p == nil {
		return results
	}
	settled := make([]agents.Result, 0, len(p.groups))
	for _, g := range p.groups {
		if g.candCount == 1 {
			if g.candStart < len(results) {
				settled = append(settled, results[g.candStart])
			}
			continue
		}
		cands := results[g.candStart : g.candStart+g.candCount]
		scores := make([]fanoutCandidateScore, g.candCount)
		verdicts := make([]string, g.candCount)
		for c := 0; c < g.candCount; c++ {
			lease := p.leaseFor(g.candStart + c)
			scores[c] = scoreFanoutCandidate(ctx, r, cands[c], lease)
			verdicts[c] = scores[c].verdict
		}

		winIdx := 0
		for c := 1; c < g.candCount; c++ {
			if betterFanoutScore(scores[c], scores[winIdx]) {
				winIdx = c
			}
		}

		// Merge total usage and escalations across all candidates.
		var mergedUsage SubAgentUsage
		var mergedEscalations []Escalation
		for c := 0; c < g.candCount; c++ {
			if m, ok := cands[c].Value.(map[string]any); ok {
				if u, ok := m["usage"].(SubAgentUsage); ok {
					mergedUsage.Add(u)
				}
				if esc, ok := m["escalations"].([]Escalation); ok {
					mergedEscalations = append(mergedEscalations, esc...)
				}
			}
		}

		// Release losing worktrees immediately; settle winning worktree with
		// retainDirty=true so the parent can inspect or apply the verified diff.
		var winRetained bool
		var winReleaseErr, loserReleaseErr error
		var winLease *WorkspaceLease
		for c := 0; c < g.candCount; c++ {
			lease := p.leaseFor(g.candStart + c)
			if lease == nil || p.coord == nil {
				continue
			}
			if c == winIdx {
				winLease = lease
				winRetained, winReleaseErr = p.coord.ReleaseWorktree(context.WithoutCancel(ctx), lease, true)
			} else {
				if _, err := p.coord.ReleaseWorktree(context.WithoutCancel(ctx), lease, false); err != nil {
					loserReleaseErr = err
				}
			}
		}

		winner := cands[winIdx]
		winner.Label = g.origLabel
		m, ok := winner.Value.(map[string]any)
		if !ok && (mergedUsage.Any() || winLease != nil) {
			// A winner that failed with nothing to say still spent, and may have
			// left a worktree the parent has to be told about.
			m = map[string]any{}
			winner.Value = m
		}
		if m != nil {
			if mergedUsage.Any() {
				m["usage"] = mergedUsage
			}
			if len(mergedEscalations) > 0 {
				m["escalations"] = mergedEscalations
			}
			if winLease != nil {
				wtState := &childWorktreeState{
					mode:       WorkspaceWorktree,
					lease:      winLease,
					settled:    true,
					retained:   winRetained,
					releaseErr: winReleaseErr,
				}
				if w, ok := m["wrote"].([]string); ok && len(w) > 0 {
					wtState.wrote = w
					delete(m, "wrote")
				}
				if wt, ok := m["wrote_truncated"].(bool); ok && wt {
					wtState.wroteTrunc = true
					delete(m, "wrote_truncated")
				}
				wtState.annotate(m)
			}
			selective := map[string]any{
				"candidates": g.candCount,
				"selected":   winIdx + 1,
				"verdicts":   verdicts,
			}
			if loserReleaseErr != nil {
				selective["release_error"] = loserReleaseErr.Error()
			}
			m["selective_fanout"] = selective
		}
		settled = append(settled, winner)
	}
	return settled
}
