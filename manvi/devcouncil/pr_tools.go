package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// PRClient invokes the `manvi serve` PR orchestration operations (`pr.sync`,
// `pr.list`, `pr.cluster`, `pr.plan`, `pr.execute`, `pr.status`) so Manvi
// agents share the exact same durable backlog, cluster, and approval state as
// MCP and CLI clients.
type PRClient interface {
	CallPR(ctx context.Context, op string, params json.RawMessage) (json.RawMessage, error)
}

func (r *Registry) prTools() []tools.Tool {
	return []tools.Tool{
		{
			Schema: schema("devcouncil_pr_sync",
				"Sync open pull request metadata and fetch PR head refs locally into the repository via manvi serve (pr.sync).",
				`{"type":"object","properties":{"remote":{"type":"string","description":"git remote name (default: origin)"},"limit":{"type":"integer","minimum":1,"maximum":500,"description":"maximum open pull requests to sync (default: 200)"},"fetch_refs":{"type":"boolean","description":"whether to fetch PR head refs locally (default: true)"}}}`),
			Group:    tools.GroupCore,
			Handler:  r.prSync,
			Extended: true,
		},
		{
			Schema: schema("devcouncil_pr_list",
				"List persisted pull requests from the manvi serve backlog snapshot (pr.list). Read-only.",
				`{"type":"object","properties":{"state":{"type":"string","description":"optional PR state filter (e.g. OPEN)"},"bucket":{"type":"string","description":"optional triage bucket filter (e.g. ready, needs_review, skip:draft)"}}}`),
			ReadOnly:  true,
			Group:     tools.GroupCore,
			Handler:   r.prList,
			Batchable: true,
			Extended:  true,
		},
		{
			Schema: schema("devcouncil_pr_cluster",
				"Run local canonical git patch-ID clustering over synced pull requests via manvi serve (pr.cluster) to detect duplicates and file overlap. Read-only.",
				`{"type":"object","properties":{"base_ref":{"type":"string","description":"base git ref for merge-base diff computation (default: repo default branch)"},"pr_numbers":{"type":"array","items":{"type":"integer"},"description":"optional subset of PR numbers to cluster"}}}`),
			ReadOnly:  true,
			Group:     tools.GroupCore,
			Handler:   r.prCluster,
			Batchable: true,
			Extended:  true,
		},
		{
			Schema: schema("devcouncil_pr_plan",
				"Build a dry-run verified PR merge/close plan with pinned head SHAs and queue a pending work.decisions.* approval record in manvi serve (pr.plan).",
				`{"type":"object","properties":{"base_ref":{"type":"string","description":"base git ref for local merge-tree dry-run checks"},"method":{"type":"string","enum":["merge","squash","rebase"],"description":"merge method (default: squash)"},"actions":{"type":"array","items":{"type":"object","properties":{"number":{"type":"integer"},"action":{"type":"string","enum":["merge","close"]},"reason":{"type":"string"}},"required":["number","action"]},"description":"optional explicit ordered actions; omitted auto-derives from backlog and clusters"}}}`),
			Group:    tools.GroupCore,
			Handler:  r.prPlan,
			Extended: true,
		},
		{
			Schema: schema("devcouncil_pr_execute",
				"Execute an approved PR plan in manvi serve (pr.execute). Requires a resolved work.decisions.* approval matching the exact plan_digest and pinned head SHAs.",
				`{"type":"object","properties":{"plan_id":{"type":"string","description":"plan identifier returned by devcouncil_pr_plan"},"plan_digest":{"type":"string","description":"64-hex SHA-256 digest of the approved plan"},"decision_id":{"type":"string","description":"approved work.decisions.* record id"},"rate_limit_ms":{"type":"integer","minimum":0,"description":"optional pacing interval in milliseconds between mutations"}},"required":["plan_id","plan_digest","decision_id"]}`),
			Group:    tools.GroupCore,
			Handler:  r.prExecute,
			Extended: true,
		},
		{
			Schema: schema("devcouncil_pr_status",
				"Read durable PR backlog, cluster, plan, and rate-limited execution job status from manvi serve (pr.status). Read-only.",
				`{"type":"object","properties":{"job_id":{"type":"string","description":"optional execution job id"},"plan_id":{"type":"string","description":"optional plan id"}}}`),
			ReadOnly:  true,
			Group:     tools.GroupCore,
			Handler:   r.prStatus,
			Batchable: true,
			Extended:  true,
		},
	}
}

func (r *Registry) callPRDaemon(ctx context.Context, op string, rawArgs json.RawMessage) tools.Result {
	if r.deps.PR == nil {
		return unavailable(op, errors.New("manvi serve PR daemon client is not configured"))
	}
	payload := map[string]any{}
	if len(rawArgs) > 0 && strings.TrimSpace(string(rawArgs)) != "" && strings.TrimSpace(string(rawArgs)) != "null" {
		if err := json.Unmarshal(rawArgs, &payload); err != nil {
			return failure(map[string]any{"code": "invalid_input"}, fmt.Sprintf("%s arguments: %v", op, err))
		}
	}
	if _, hasRoot := payload["repo_root"]; !hasRoot {
		payload["repo_root"] = r.deps.Root
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return unavailable(op, err)
	}
	reply, err := r.deps.PR.CallPR(ctx, op, encoded)
	if err != nil {
		return unavailable(op, err)
	}
	var decoded any
	if err := json.Unmarshal(reply, &decoded); err != nil {
		return unavailable(op, fmt.Errorf("invalid JSON reply from %s: %w", op, err))
	}
	return ok(decoded)
}

func (r *Registry) prSync(ctx context.Context, call tools.Call) tools.Result {
	return r.callPRDaemon(ctx, "pr.sync", call.Arguments)
}

func (r *Registry) prList(ctx context.Context, call tools.Call) tools.Result {
	return r.callPRDaemon(ctx, "pr.list", call.Arguments)
}

func (r *Registry) prCluster(ctx context.Context, call tools.Call) tools.Result {
	return r.callPRDaemon(ctx, "pr.cluster", call.Arguments)
}

func (r *Registry) prPlan(ctx context.Context, call tools.Call) tools.Result {
	return r.callPRDaemon(ctx, "pr.plan", call.Arguments)
}

func (r *Registry) prExecute(ctx context.Context, call tools.Call) tools.Result {
	return r.callPRDaemon(ctx, "pr.execute", call.Arguments)
}

func (r *Registry) prStatus(ctx context.Context, call tools.Call) tools.Result {
	return r.callPRDaemon(ctx, "pr.status", call.Arguments)
}
