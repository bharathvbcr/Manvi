package devcouncil

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	prWorktreeEnvBinary = "MANVI_WAYLODE_WORKTREE_BINARY"
	prToolTimeout       = 2 * time.Minute
)

func (r *Registry) prTools() []tools.Tool {
	return []tools.Tool{
		{
			Schema: schema("devcouncil_pr_sync",
				"Fetch pull request head refs (refs/pull/<n>/head) locally via `waylode-worktree pr sync --json` "+
					"so diff inspection, patch-ID clustering, and dry-run planning run offline without serial `gh` loops.",
				`{"type":"object","properties":{"remote":{"type":"string","description":"optional git remote name (default: origin)"},"pr_numbers":{"type":"array","items":{"type":"integer","minimum":1},"description":"optional PR numbers to fetch"},"offline":{"type":"boolean","description":"inspect locally fetched PR refs without contacting the remote"}},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Extended: true,
			// Not Batchable (nor are cluster or plan): sync writes refs/pull/<n>/head,
			// which cluster and plan read next, and each tool runs an external
			// CLI for up to prToolTimeout, so none is an instant independent lookup.
			Handler: r.prSync,
		},
		{
			Schema: schema("devcouncil_pr_cluster",
				"Cluster locally fetched pull requests deterministically by canonical `git patch-id --stable` "+
					"via `waylode-worktree pr cluster --json` with zero forge API calls.",
				`{"type":"object","properties":{"base_ref":{"type":"string","description":"optional base ref to diff against"},"locked_branches":{"type":"array","items":{"type":"string"},"description":"optional locked-in branch names"}},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Extended: true,
			Handler:  r.prCluster,
		},
		{
			Schema: schema("devcouncil_pr_plan",
				"Build a deterministic, hash-pinned dry-run merge and duplicate-closure plan locally via "+
					"`waylode-worktree pr dry-run --json` (topological stack ordering, local merge-tree conflict check, locked-in branch protection).",
				`{"type":"object","properties":{"base_ref":{"type":"string","description":"optional base ref"},"merge_method":{"type":"string","enum":["squash","merge","rebase"],"description":"merge strategy (default: squash)"},"delete_branch":{"type":"boolean","description":"request branch deletion for non-locked merged PRs"},"locked_branches":{"type":"array","items":{"type":"string"},"description":"optional locked-in branch names"}},"additionalProperties":false}`),
			ReadOnly: true,
			Group:    tools.GroupCore,
			Extended: true,
			Handler:  r.prPlan,
		},
		{
			Schema: schema("devcouncil_pr_execute",
				"Execute an approval-gated PR merge and duplicate-closure plan via `waylode-worktree pr apply --json`. "+
					"Fails closed unless both a verified `plan_hash` and an explicit `approval_receipt` (from owner confirmation or `work.decisions.decide`) are provided. Never uses `--admin` or force-pushes.",
				`{"type":"object","required":["plan_hash","approval_receipt"],"properties":{"plan_hash":{"type":"string","description":"verified SHA-256 plan_hash returned by the PR plan tool"},"approval_receipt":{"type":"string","description":"explicit owner approval receipt or work.decisions receipt"},"approved_by":{"type":"string","description":"optional approver identifier"},"base_ref":{"type":"string","description":"optional base ref matching the plan"},"merge_method":{"type":"string","enum":["squash","merge","rebase"],"description":"merge strategy matching the plan"},"delete_branch":{"type":"boolean","description":"request branch deletion for non-locked merged PRs"},"locked_branches":{"type":"array","items":{"type":"string"},"description":"optional locked-in branch names"},"expected_head_shas":{"type":"array","items":{"type":"string"},"description":"optional '<pr_number>=<sha>' pinned head SHA assertions"},"rate_limit_delay_ms":{"type":"integer","minimum":0,"description":"delay in ms between remote mutations"}},"additionalProperties":false}`),
			ReadOnly: false,
			Group:    tools.GroupCore,
			Extended: true,
			Handler:  r.prExecute,
		},
	}
}

func (r *Registry) runWaylodePR(ctx context.Context, args []string) tools.Result {
	bin := strings.TrimSpace(os.Getenv(prWorktreeEnvBinary))
	if bin == "" {
		bin = "waylode-worktree"
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return unavailable("waylode-worktree CLI", err)
	}
	// cmd.Dir is the repository the agent can write to, so a relative path
	// (an operator value or a PATH entry such as ".") would run an agent-written
	// file. Only an absolute resolution is executed.
	if !filepath.IsAbs(resolved) {
		return unavailable("waylode-worktree CLI", fmt.Errorf("%q resolved to the relative path %q; set %s to an absolute path", bin, resolved, prWorktreeEnvBinary))
	}
	root := r.deps.Root
	if root == "" {
		root = "."
	}
	fullArgs := append([]string{"pr"}, args...)
	fullArgs = append(fullArgs, "--repo", root, "--json")

	runCtx, cancel := context.WithTimeout(ctx, prToolTimeout)
	defer cancel()

	// #nosec G204 -- operator-installed waylode-worktree CLI invoked with fixed argv.
	cmd := exec.CommandContext(runCtx, resolved, fullArgs...)
	cmd.Dir = root
	cmd.Env = childenv.Inherit()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = err.Error()
		}
		return tools.Errorf("waylode-worktree pr failed: %s", msg)
	}
	return tools.Result{Text: strings.TrimSpace(stdout.String())}
}

func (r *Registry) prSync(ctx context.Context, call tools.Call) tools.Result {
	var in struct {
		Remote    string   `json:"remote"`
		PRNumbers []uint64 `json:"pr_numbers"`
		Offline   bool     `json:"offline"`
	}
	if err := decode(call, &in); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	args := []string{"sync"}
	if rem := strings.TrimSpace(in.Remote); rem != "" {
		args = append(args, "--remote", rem)
	}
	if len(in.PRNumbers) > 0 {
		parts := make([]string, 0, len(in.PRNumbers))
		for _, n := range in.PRNumbers {
			parts = append(parts, strconv.FormatUint(n, 10))
		}
		args = append(args, "--pr", strings.Join(parts, ","))
	}
	if in.Offline {
		args = append(args, "--offline")
	}
	return r.runWaylodePR(ctx, args)
}

func (r *Registry) prCluster(ctx context.Context, call tools.Call) tools.Result {
	var in struct {
		BaseRef        string   `json:"base_ref"`
		LockedBranches []string `json:"locked_branches"`
	}
	if err := decode(call, &in); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	args := []string{"cluster"}
	if b := strings.TrimSpace(in.BaseRef); b != "" {
		args = append(args, "--base", b)
	}
	if len(in.LockedBranches) > 0 {
		args = append(args, "--locked-branch", strings.Join(in.LockedBranches, ","))
	}
	return r.runWaylodePR(ctx, args)
}

func (r *Registry) prPlan(ctx context.Context, call tools.Call) tools.Result {
	var in struct {
		BaseRef        string   `json:"base_ref"`
		MergeMethod    string   `json:"merge_method"`
		DeleteBranch   bool     `json:"delete_branch"`
		LockedBranches []string `json:"locked_branches"`
	}
	if err := decode(call, &in); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	args := []string{"dry-run"}
	if b := strings.TrimSpace(in.BaseRef); b != "" {
		args = append(args, "--base", b)
	}
	if mm := strings.TrimSpace(in.MergeMethod); mm != "" {
		args = append(args, "--method", mm)
	}
	if in.DeleteBranch {
		args = append(args, "--delete-branch")
	}
	if len(in.LockedBranches) > 0 {
		args = append(args, "--locked-branch", strings.Join(in.LockedBranches, ","))
	}
	return r.runWaylodePR(ctx, args)
}

func (r *Registry) prExecute(ctx context.Context, call tools.Call) tools.Result {
	var in struct {
		PlanHash         string   `json:"plan_hash"`
		ApprovalReceipt  string   `json:"approval_receipt"`
		ApprovedBy       string   `json:"approved_by"`
		BaseRef          string   `json:"base_ref"`
		MergeMethod      string   `json:"merge_method"`
		DeleteBranch     bool     `json:"delete_branch"`
		LockedBranches   []string `json:"locked_branches"`
		ExpectedHeadSHAs []string `json:"expected_head_shas"`
		RateLimitDelayMs *uint64  `json:"rate_limit_delay_ms"`
	}
	if err := decode(call, &in); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	planHash := strings.TrimSpace(in.PlanHash)
	receipt := strings.TrimSpace(in.ApprovalReceipt)
	if planHash == "" {
		return tools.Result{Text: `{"ok":false,"refusal":{"code":"missing_plan_hash","message":"Refused: plan_hash is required."}}`}
	}
	if receipt == "" {
		return tools.Result{Text: `{"ok":false,"refusal":{"code":"missing_approval_receipt","message":"Refused: explicit approval_receipt is required before remote PR mutations."}}`}
	}
	args := []string{
		"apply",
		"--plan-hash", planHash,
		"--approval-receipt", receipt,
	}
	if by := strings.TrimSpace(in.ApprovedBy); by != "" {
		args = append(args, "--approved-by", by)
	}
	if b := strings.TrimSpace(in.BaseRef); b != "" {
		args = append(args, "--base", b)
	}
	if mm := strings.TrimSpace(in.MergeMethod); mm != "" {
		args = append(args, "--method", mm)
	}
	if in.DeleteBranch {
		args = append(args, "--delete-branch")
	}
	if len(in.LockedBranches) > 0 {
		args = append(args, "--locked-branch", strings.Join(in.LockedBranches, ","))
	}
	for _, pair := range in.ExpectedHeadSHAs {
		if trimmed := strings.TrimSpace(pair); trimmed != "" {
			args = append(args, "--expect-head-sha", trimmed)
		}
	}
	if in.RateLimitDelayMs != nil {
		args = append(args, "--rate-limit-delay-ms", strconv.FormatUint(*in.RateLimitDelayMs, 10))
	}
	return r.runWaylodePR(ctx, args)
}
