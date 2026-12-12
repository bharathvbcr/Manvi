package devcouncil

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// --- task lifecycle ---

func (r *Registry) nextTask(ctx context.Context, call tools.Call) tools.Result {
	// ReadyEnforce is the store's required gate mode. This tool does not carry a
	// separate verification-mode snapshot, and the store refuses a caller that
	// guesses the permissive one: a task with a blocking gap is not offered.
	ids, unreadable, err := r.deps.Store.ReadyReport(ctx, store.ReadyEnforce)
	if err != nil {
		return unavailable("ready tasks", err)
	}
	// A task whose lease the store could not judge is missing from ids, and it
	// is named here so the absence is explained: a lease with an unreadable
	// expiry fails closed for its own task, which is a different fact from the
	// task not existing or not being ready.
	var picked *store.ReadyTask
	for i := range ids {
		if ids[i].ReadyToCheckout {
			picked = &ids[i]
			break
		}
	}
	if picked == nil {
		payload := map[string]any{
			"task_id": nil,
			"message": "no unheld ready tasks",
		}
		if len(unreadable) > 0 {
			payload["message"] = "no unheld ready tasks; some tasks are held by a lease the store could not read"
			payload["unreadable_leases"] = unreadable
		}
		return ok(payload)
	}
	task, err := r.deps.Store.Task(ctx, picked.ID)
	if err != nil {
		return unavailable("task scope", err)
	}
	readyCount := 0
	for _, item := range ids {
		if item.ReadyToCheckout {
			readyCount++
		}
	}
	payload := map[string]any{"task_id": picked.ID, "task": task, "ready_count": readyCount}
	if len(unreadable) > 0 {
		payload["unreadable_leases"] = unreadable
	}
	return ok(payload)
}

func (r *Registry) getTask(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		TaskID string `json:"task_id"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.TaskID) == "" {
		return tools.Errorf("task_id is required")
	}
	task, err := r.deps.Store.Task(ctx, args.TaskID)
	if err != nil {
		return unavailable("task", err)
	}
	if task == nil {
		return tools.Errorf("no task %q", args.TaskID)
	}
	return ok(task)
}

// maxLeaseLabel bounds a caller-supplied lease label.
const maxLeaseLabel = 48

// leaseLabel reduces a caller-supplied lease label to a short, printable token:
// letters, digits, dot, underscore and hyphen, with anything else (colons,
// spaces, controls) replaced by an underscore. It returns "" for a label with
// nothing in it.
func leaseLabel(raw string) string {
	raw = strings.TrimSpace(raw)
	var b strings.Builder
	n := 0
	for _, r := range raw {
		if n == maxLeaseLabel {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		n++
	}
	return b.String()
}

// agentLeaseOwner is the lease owner recorded for a lease whose label an agent
// chose: "agent:" plus the sanitised, bounded label. The prefix says an agent
// chose the name, so a model that typed "human:operator" cannot read as the
// operator in the lease and watch faces. An empty label yields "", and the
// caller picks the owner it would have used without one. Every place that
// stores a model-chosen label as a lease owner goes through here.
func agentLeaseOwner(raw string) string {
	if label := leaseLabel(raw); label != "" {
		return "agent:" + label
	}
	return ""
}

func (r *Registry) checkout(ctx context.Context, call tools.Call) tools.Result {
	var args struct {
		TaskID string `json:"task_id"`
		Owner  string `json:"owner"`
	}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("bad arguments: %v", err)
	}
	if strings.TrimSpace(args.TaskID) == "" {
		return tools.Errorf("task_id is required")
	}
	sess := r.sessionFor(ctx)
	// The identity this agent is known by to the policy ledger comes from the
	// harness: the session's own, or "manvi". It is never taken from an argument,
	// because the same name is recorded as the grantor of every override the
	// agent issues to itself, and a model that could name its own grantor could
	// make a grant read as another agent's. The caller's owner string only
	// labels the lease in the store.
	identity := sess.State().Owner
	if identity == "" {
		identity = defaultIdentity
	}
	// The label is shown as who holds the task by `manvi lease` and the watch
	// face, so it is stored with a prefix that says an agent chose it: a model
	// that typed "human:operator" must not read as the operator.
	owner := identity
	if labelled := agentLeaseOwner(args.Owner); labelled != "" {
		owner = labelled
	}

	lease, err := r.deps.Store.Acquire(ctx, store.AcquireRequest{
		TaskID: args.TaskID, Owner: owner, TTL: r.deps.LeaseTTL,
	})
	var conflict *store.Conflict
	if errors.As(err, &conflict) {
		// Contention is routable, not fatal: the agent takes another task.
		return ok(map[string]any{
			"acquired":         false,
			"code":             string(conflict.Code()),
			"holder":           conflict.Holder,
			"suggested_action": "pick_other_task",
			"suggested_tool":   "devcouncil_next_task",
		})
	}
	if err != nil {
		return unavailable("lease", err)
	}

	task, err := r.deps.Store.Task(ctx, lease.TaskID)
	if err != nil {
		// The lease is already taken at this point, and a checkout that cannot
		// report its scope must not leave one behind holding the task against
		// every other builder until the TTL lapses.
		r.releaseQuietly(ctx, lease.TaskID, lease.Token)
		return unavailable("task scope after checkout", err)
	}
	if task == nil {
		// The store leases any id, including one no task was ever planned
		// under, because a lease is a mutex and a mutex does not ask what it is
		// protecting. That is right for `manvi lease acquire`, which a human
		// runs deliberately. It is wrong here, and the wrongness was not
		// theoretical: a model asked to edit one file invented a task id from
		// the prompt, checked it out successfully, was refused by every write
		// with "held but has no record", released, invented it again, and spent
		// its entire step budget in that loop while its context grew to 77k
		// tokens. The checkout said yes to something nothing else would honour.
		//
		// So it fails closed and gives back what it took, and the refusal names
		// the tool that lists real work.
		r.releaseQuietly(ctx, lease.TaskID, lease.Token)
		return ok(map[string]any{
			"acquired":         false,
			"task_id":          lease.TaskID,
			"reason":           fmt.Sprintf("no task %q exists; a task id cannot be invented", lease.TaskID),
			"suggested_action": "list_real_tasks",
			"suggested_tool":   "devcouncil_next_task",
			"note": "if this work belongs to no planned task, do not check one out — " +
				"work directly, and the policy gate will decide each write on its own",
		})
	}

	// Recorded through the session rather than on it, so the lease is handed
	// to whatever is watching this agent's holdings before the agent gets to
	// do anything under it. A fan-out's cleanup can only give back a lease it
	// was told about, and a child that took one and then died is exactly the
	// case that has nobody left to tell it.
	sess.adopt(lease.TaskID, lease.Token, identity)
	r.invalidateVerifyCache()

	// The token is deliberately absent from the payload: it is a credential,
	// and the model does not need it to work. The harness holds it.
	return ok(map[string]any{
		"acquired":   true,
		"task_id":    lease.TaskID,
		"expires_at": lease.ExpiresAt,
		"task":       task,
	})
}

func (r *Registry) renew(ctx context.Context, call tools.Call) tools.Result {
	sess := r.sessionFor(ctx)
	state := sess.State()
	if err := held(state); err != nil {
		return tools.Errorf("%v", err)
	}
	if refusal := refuseInherited(state, "renew"); refusal != nil {
		return *refusal
	}
	lease, err := r.deps.Store.Renew(ctx, state.TaskID, state.Token, r.deps.LeaseTTL)
	if err != nil {
		return unavailable("lease renewal", err)
	}
	if lease == nil {
		return ok(map[string]any{
			"renewed":          false,
			"code":             string(dc.LeaseExpired),
			"suggested_action": "checkout_again",
			"suggested_tool":   "devcouncil_checkout_task",
		})
	}
	return ok(map[string]any{"renewed": true, "expires_at": lease.ExpiresAt})
}

func (r *Registry) release(ctx context.Context, call tools.Call) tools.Result {
	sess := r.sessionFor(ctx)
	state := sess.State()
	if err := held(state); err != nil {
		return tools.Errorf("%v", err)
	}
	if refusal := refuseInherited(state, "release"); refusal != nil {
		return *refusal
	}
	released, err := r.deps.Store.Release(ctx, state.TaskID, state.Token)
	if err != nil {
		return unavailable("lease release", err)
	}
	sess.clear()
	r.invalidateVerifyCache()
	return ok(map[string]any{"released": released})
}

// refuseInherited stops a dispatched sub-agent giving away or extending the
// lease its parent took.
//
// A child inherits the parent's task so its writes are judged against the
// parent's scope, which means it also inherits a token the store will honour.
// Acting on that token is not a scope question the posture can soften: the
// parent's own record would go on saying it holds a task the store has already
// released, and the next sibling's write would be judged against a lease
// nobody holds.
func refuseInherited(state SessionState, verb string) *tools.Result {
	if !state.Inherited {
		return nil
	}
	res := tools.Refuse("lease.not_owned", "hard",
		"this sub-agent did not check %s out — it inherited that lease from the agent that dispatched it, "+
			"and cannot %s a lease it does not own. Report what you found and let the dispatching agent "+
			"decide; or check out a task of your own if this work belongs to a different one",
		state.TaskID, verb)
	return &res
}
