package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/childenv"
)

const (
	// OpPRSync fetches PR head refs locally via `waylode-worktree pr sync --json`.
	OpPRSync = "pr.sync"
	// OpPRCluster clusters fetched PR refs by canonical git patch-id via `waylode-worktree pr cluster --json`.
	OpPRCluster = "pr.cluster"
	// OpPRPlan builds a deterministic hash-pinned dry-run plan via `waylode-worktree pr dry-run --json`.
	OpPRPlan = "pr.plan"
	// OpPRExecute executes an approval-gated PR plan via `waylode-worktree pr apply --json`.
	OpPRExecute = "pr.execute"

	waylodeWorktreeEnvBinary = "MANVI_WAYLODE_WORKTREE_BINARY"
	prCommandTimeout         = 2 * time.Minute
)

// PRRunner invokes `waylode-worktree pr ... --json` and returns raw JSON output.
type PRRunner func(ctx context.Context, root string, args []string) (json.RawMessage, error)

// PRModule exposes thin additive PR orchestration operations on the host serve
// plane (`pr.sync`, `pr.cluster`, `pr.plan`, `pr.execute`). Local computation
// is delegated to `waylode-worktree pr --json`, and remote mutation approvals
// can be verified/recorded through Workbench `work.decisions.*`.
type PRModule struct {
	// Run overrides the `waylode-worktree` subprocess runner (optional; defaults
	// to resolving `MANVI_WAYLODE_WORKTREE_BINARY` or `waylode-worktree` on PATH).
	Run PRRunner
	// Workbench optionally binds the profile store so `pr.execute` can verify
	// a `decision_id` via `decisions.get` and record execution approvals.
	Workbench *store.Client
}

func (m PRModule) Configure(r *Router) error {
	if err := RegisterTypedRaw[PRSyncParams, PRCommandResult](r, OpPRSync, m.sync); err != nil {
		return err
	}
	if err := RegisterTypedRaw[PRClusterParams, PRCommandResult](r, OpPRCluster, m.cluster); err != nil {
		return err
	}
	if err := RegisterTypedRaw[PRPlanParams, PRCommandResult](r, OpPRPlan, m.plan); err != nil {
		return err
	}
	return RegisterTypedRaw[PRExecuteParams, PRCommandResult](r, OpPRExecute, m.execute)
}

// PRSyncParams are the wire parameters for `pr.sync`.
type PRSyncParams struct {
	Root      string   `json:"root"`
	Remote    string   `json:"remote,omitempty"`
	PRNumbers []uint64 `json:"pr_numbers,omitempty"`
	Offline   bool     `json:"offline,omitempty"`
}

// PRClusterParams are the wire parameters for `pr.cluster`.
type PRClusterParams struct {
	Root           string   `json:"root"`
	BaseRef        string   `json:"base_ref,omitempty"`
	LockedBranches []string `json:"locked_branches,omitempty"`
}

// PRPlanParams are the wire parameters for `pr.plan`.
type PRPlanParams struct {
	Root           string   `json:"root"`
	BaseRef        string   `json:"base_ref,omitempty"`
	MergeMethod    string   `json:"merge_method,omitempty"`
	DeleteBranch   bool     `json:"delete_branch,omitempty"`
	LockedBranches []string `json:"locked_branches,omitempty"`
}

// PRExecuteParams are the wire parameters for `pr.execute`.
type PRExecuteParams struct {
	Root             string   `json:"root"`
	PlanHash         string   `json:"plan_hash"`
	ApprovalReceipt  string   `json:"approval_receipt,omitempty"`
	DecisionID       string   `json:"decision_id,omitempty"`
	ApprovedBy       string   `json:"approved_by,omitempty"`
	BaseRef          string   `json:"base_ref,omitempty"`
	MergeMethod      string   `json:"merge_method,omitempty"`
	DeleteBranch     bool     `json:"delete_branch,omitempty"`
	LockedBranches   []string `json:"locked_branches,omitempty"`
	ExpectedHeadSHAs []string `json:"expected_head_shas,omitempty"`
	RateLimitDelayMs *uint64  `json:"rate_limit_delay_ms,omitempty"`
}

// PRCommandResult is the envelope returned by `pr.*` serve operations.
type PRCommandResult struct {
	OK          bool            `json:"ok"`
	Op          string          `json:"op"`
	Root        string          `json:"root"`
	DecisionID  string          `json:"decision_id,omitempty"`
	RefusalCode string          `json:"refusal_code,omitempty"`
	Refusal     string          `json:"refusal,omitempty"`
	Output      json.RawMessage `json:"output,omitempty"`
}

func (m PRModule) runCLI(ctx context.Context, root string, args []string) (json.RawMessage, error) {
	if m.Run != nil {
		return m.Run(ctx, root, args)
	}
	return defaultRunWaylodeWorktree(ctx, root, args)
}

func defaultRunWaylodeWorktree(ctx context.Context, root string, args []string) (json.RawMessage, error) {
	bin := strings.TrimSpace(os.Getenv(waylodeWorktreeEnvBinary))
	if bin == "" {
		bin = "waylode-worktree"
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("waylode-worktree binary not found (%s): %w", bin, err)
	}
	// cmd.Dir is the agent-writable repository root, so a relative resolution
	// (an operator value or a PATH entry such as ".") would run an agent-written
	// file. Only an absolute path is executed.
	if !filepath.IsAbs(resolved) {
		return nil, fmt.Errorf("waylode-worktree binary %q resolved to the relative path %q; set %s to an absolute path", bin, resolved, waylodeWorktreeEnvBinary)
	}
	runCtx, cancel := context.WithTimeout(ctx, prCommandTimeout)
	defer cancel()

	fullArgs := append([]string{"pr"}, args...)
	fullArgs = append(fullArgs, "--repo", root, "--json")

	// #nosec G204 -- resolved binary is an explicit operator-configured tool (`waylode-worktree`) with fixed argv.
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
		return nil, fmt.Errorf("waylode-worktree pr failed: %s", msg)
	}
	raw := bytes.TrimSpace(stdout.Bytes())
	if !json.Valid(raw) {
		return nil, errors.New("waylode-worktree pr returned non-JSON output")
	}
	return json.RawMessage(raw), nil
}

func (m PRModule) sync(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var p PRSyncParams
	if e := scanStrict(raw, &p); e != nil {
		return nil, badRequest("pr.sync params: %v", e.Message)
	}
	root, e := canonicalRepoRoot(ctx, "root", p.Root)
	if e != nil {
		return nil, e
	}
	args := []string{"sync"}
	if r := strings.TrimSpace(p.Remote); r != "" {
		args = append(args, "--remote", r)
	}
	if len(p.PRNumbers) > 0 {
		parts := make([]string, 0, len(p.PRNumbers))
		for _, n := range p.PRNumbers {
			parts = append(parts, strconv.FormatUint(n, 10))
		}
		args = append(args, "--pr", strings.Join(parts, ","))
	}
	if p.Offline {
		args = append(args, "--offline")
	}
	out, err := m.runCLI(ctx, root, args)
	if err != nil {
		return nil, dependencyError(OpPRSync, err)
	}
	return PRCommandResult{OK: true, Op: OpPRSync, Root: root, Output: out}, nil
}

func (m PRModule) cluster(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var p PRClusterParams
	if e := scanStrict(raw, &p); e != nil {
		return nil, badRequest("pr.cluster params: %v", e.Message)
	}
	root, e := canonicalRepoRoot(ctx, "root", p.Root)
	if e != nil {
		return nil, e
	}
	args := []string{"cluster"}
	if b := strings.TrimSpace(p.BaseRef); b != "" {
		args = append(args, "--base", b)
	}
	if len(p.LockedBranches) > 0 {
		args = append(args, "--locked-branch", strings.Join(p.LockedBranches, ","))
	}
	out, err := m.runCLI(ctx, root, args)
	if err != nil {
		return nil, dependencyError(OpPRCluster, err)
	}
	return PRCommandResult{OK: true, Op: OpPRCluster, Root: root, Output: out}, nil
}

func (m PRModule) plan(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var p PRPlanParams
	if e := scanStrict(raw, &p); e != nil {
		return nil, badRequest("pr.plan params: %v", e.Message)
	}
	root, e := canonicalRepoRoot(ctx, "root", p.Root)
	if e != nil {
		return nil, e
	}
	args := []string{"dry-run"}
	if b := strings.TrimSpace(p.BaseRef); b != "" {
		args = append(args, "--base", b)
	}
	if mm := strings.TrimSpace(p.MergeMethod); mm != "" {
		args = append(args, "--method", mm)
	}
	if p.DeleteBranch {
		args = append(args, "--delete-branch")
	}
	if len(p.LockedBranches) > 0 {
		args = append(args, "--locked-branch", strings.Join(p.LockedBranches, ","))
	}
	out, err := m.runCLI(ctx, root, args)
	if err != nil {
		return nil, dependencyError(OpPRPlan, err)
	}
	return PRCommandResult{OK: true, Op: OpPRPlan, Root: root, Output: out}, nil
}

func (m PRModule) execute(ctx context.Context, raw json.RawMessage) (any, *Error) {
	var p PRExecuteParams
	if e := scanStrict(raw, &p); e != nil {
		return nil, badRequest("pr.execute params: %v", e.Message)
	}
	root, e := canonicalRepoRoot(ctx, "root", p.Root)
	if e != nil {
		return nil, e
	}

	planHash := strings.TrimSpace(p.PlanHash)
	if planHash == "" {
		return PRCommandResult{
			OK:          false,
			Op:          OpPRExecute,
			Root:        root,
			RefusalCode: "missing_plan_hash",
			Refusal:     "Refused: plan_hash is required before executing remote PR mutations.",
		}, nil
	}

	receipt := strings.TrimSpace(p.ApprovalReceipt)
	decisionID := strings.TrimSpace(p.DecisionID)
	if receipt == "" && decisionID != "" {
		verifiedReceipt, refusalCode, refusalMsg := m.verifyDecisionApproval(ctx, decisionID, planHash)
		if refusalCode != "" {
			return PRCommandResult{
				OK:          false,
				Op:          OpPRExecute,
				Root:        root,
				DecisionID:  decisionID,
				RefusalCode: refusalCode,
				Refusal:     refusalMsg,
			}, nil
		}
		receipt = verifiedReceipt
	}

	if receipt == "" {
		return PRCommandResult{
			OK:          false,
			Op:          OpPRExecute,
			Root:        root,
			DecisionID:  decisionID,
			RefusalCode: "missing_approval_receipt",
			Refusal:     "Refused: explicit approval_receipt or approved work.decisions decision_id is required.",
		}, nil
	}

	args := []string{
		"apply",
		"--plan-hash", planHash,
		"--approval-receipt", receipt,
	}
	if by := strings.TrimSpace(p.ApprovedBy); by != "" {
		args = append(args, "--approved-by", by)
	}
	if b := strings.TrimSpace(p.BaseRef); b != "" {
		args = append(args, "--base", b)
	}
	if mm := strings.TrimSpace(p.MergeMethod); mm != "" {
		args = append(args, "--method", mm)
	}
	if p.DeleteBranch {
		args = append(args, "--delete-branch")
	}
	if len(p.LockedBranches) > 0 {
		args = append(args, "--locked-branch", strings.Join(p.LockedBranches, ","))
	}
	for _, pair := range p.ExpectedHeadSHAs {
		if trimmed := strings.TrimSpace(pair); trimmed != "" {
			args = append(args, "--expect-head-sha", trimmed)
		}
	}
	if p.RateLimitDelayMs != nil {
		args = append(args, "--rate-limit-delay-ms", strconv.FormatUint(*p.RateLimitDelayMs, 10))
	}

	out, err := m.runCLI(ctx, root, args)
	if err != nil {
		return nil, dependencyError(OpPRExecute, err)
	}
	return PRCommandResult{
		OK:         true,
		Op:         OpPRExecute,
		Root:       root,
		DecisionID: decisionID,
		Output:     out,
	}, nil
}

// verifyDecisionApproval queries `work.decisions.get` on the Workbench store to
// confirm a human owner explicitly approved the remote mutation decision.
func (m PRModule) verifyDecisionApproval(ctx context.Context, decisionID, planHash string) (receipt, refusalCode, refusalMsg string) {
	if m.Workbench == nil {
		return "", "workbench_unavailable", "Refused: cannot verify decision_id without a configured Workbench client."
	}
	reqJSON, err := json.Marshal(map[string]string{"id": decisionID})
	if err != nil {
		return "", "invalid_decision_id", err.Error()
	}
	raw, err := m.Workbench.Workbench(ctx, "decisions.get", reqJSON)
	if err != nil {
		return "", "decision_not_found", fmt.Sprintf("Refused: work.decisions.get failed for %q: %v", decisionID, err)
	}
	var dec struct {
		Status   string `json:"status"`
		Decision string `json:"decision"`
	}
	if err := json.Unmarshal(raw, &dec); err != nil {
		return "", "decision_decode_failed", fmt.Sprintf("Refused: malformed decision record for %q", decisionID)
	}
	if dec.Decision != "allow_once" && dec.Decision != "allow_always" && dec.Decision != "approved" {
		return "", "decision_not_approved", fmt.Sprintf("Refused: decision %q is not approved (status=%q, decision=%q)", decisionID, dec.Status, dec.Decision)
	}
	return fmt.Sprintf("decision:%s:%s", decisionID, planHash), "", ""
}
