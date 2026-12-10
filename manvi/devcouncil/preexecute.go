package devcouncil

import (
	"context"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

type preExecCheck uint8

const (
	preExecNone preExecCheck = iota
	preExecDynamicRoles
	preExecSpawnDepth
	preExecLeaseValid
	preExecInheritedLease
)

type preExecRule struct {
	check preExecCheck
	verb  string
}

// markPreExec records a pre-execute policy rule for t using t.Schema.Name so
// Extended tool names are never repeated as string literals outside schema(...).
func markPreExec(policies map[string]preExecRule, check preExecCheck, verb string, t tools.Tool) tools.Tool {
	if policies != nil && check != preExecNone {
		policies[t.Schema.Name] = preExecRule{check: check, verb: verb}
	}
	return t
}

// cachedAuthTask carries the task already validated by the PreExecute lease
// listener so the handler's authorisingTask call reuses it without repeating
// SQLite Store.Valid / currentTask lookups.
type cachedAuthTask struct {
	taskID string
	token  string
	task   *dc.Task
}

type cachedAuthTaskKey struct{}

func withCachedAuthTask(ctx context.Context, taskID, token string, task *dc.Task) context.Context {
	return context.WithValue(ctx, cachedAuthTaskKey{}, cachedAuthTask{
		taskID: taskID,
		token:  token,
		task:   task,
	})
}

func cachedAuthTaskFrom(ctx context.Context) (cachedAuthTask, bool) {
	if ctx == nil {
		return cachedAuthTask{}, false
	}
	c, ok := ctx.Value(cachedAuthTaskKey{}).(cachedAuthTask)
	return c, ok
}

// registerPreExecute installs the pre-handler policy checks on reg's event bus.
// Because Registry.Run promotes any PreExecute short-circuit carrying a Rule
// and IsError to Result.Blocked = true, every refusal enforced here is logged
// as session.PolicyDenied automatically.
func (r *Registry) registerPreExecute(reg *tools.Registry, policies map[string]preExecRule) error {
	if len(policies) == 0 {
		return nil
	}
	return reg.OnPreExecuteOnce("devcouncil.policy", func(e tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
		rule, ok := policies[e.Call.Name]
		if !ok {
			return next(e)
		}
		switch rule.check {
		case preExecDynamicRoles:
			if refusal := r.refuseDynamicRoles(); refusal != nil {
				e.Decided = refusal
				return e
			}
		case preExecSpawnDepth:
			if _, refusal := r.delegationBounds(); refusal != nil {
				e.Decided = refusal
				return e
			}
		case preExecInheritedLease:
			state := r.sessionFor(e.Ctx).State()
			if err := held(state); err == nil {
				if refusal := refuseInherited(state, rule.verb); refusal != nil {
					e.Decided = refusal
					return e
				}
			}
		case preExecLeaseValid:
			state := r.sessionFor(e.Ctx).State()
			if state.TaskID != "" && state.Token != "" {
				task, refusal := r.authorisingTask(e.Ctx, rule.verb)
				if refusal != nil {
					e.Decided = refusal
					return e
				}
				e.Ctx = withCachedAuthTask(e.Ctx, state.TaskID, state.Token, task)
			}
		}
		return next(e)
	})
}
