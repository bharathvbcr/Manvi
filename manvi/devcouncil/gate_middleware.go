package devcouncil

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/mcp"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// DevCouncil namespace constants for special loop-dispatched tools.
const (
	// NamespacePrefix is the tool-name prefix registered with tools.Registry so
	// core packages can resolve short-name hints without hardcoding DevCouncil
	// names.
	NamespacePrefix  = "devcouncil" + "_"
	BatchToolName    = NamespacePrefix + "batch"
	ScriptToolName   = NamespacePrefix + "script"
	ActivateToolName = NamespacePrefix + "activate_tools"
)

// Context keys carrying pre-validated policy decisions and pre-gate state from
// PreExecute into tool handlers and PostExecute.
type (
	settledDecisionKey struct{}
	readFileStateKey   struct{}
	writePinStateKey   struct{}
	patchPinStateKey   struct{}
	mcpListToolsKey    struct{}
	gitStageStateKey   struct{}
	gitCommitStateKey  struct{}
)

type settledDecision struct {
	decision       policy.Decision
	annotate       bool
	annotateErrors bool
}

type readFileState struct {
	rel string
}

type writePinState struct {
	pinned     *pinnedTarget
	normalized string
	outside    bool
	reusePath  string
	creating   bool
}

type patchPinState struct {
	pinned     *pinnedTarget
	normalized string
	outside    bool
}

type mcpListToolsState struct {
	all       bool
	survey    *mcp.Survey
	gated     bool
	names     []string
	refusedBy map[string]string
	surveyed  []string
	decided   map[string]bool
}

type gitStageState struct {
	rel  []string
	argv []string
}

type gitCommitState struct {
	argv        []string
	message     string
	checkedTree string
	prev        string
	scanNotes   []scanNote
}

func decisionFromContext(ctx context.Context) policy.Decision {
	if ctx == nil {
		return policy.Decision{}
	}
	sd, _ := ctx.Value(settledDecisionKey{}).(settledDecision)
	return sd.decision
}

// gatePrep is the result of argument extraction or a pre-gate hook. Either
// decided is non-nil (short-circuit immediately), or the middleware continues
// through lease checking and policy evaluation.
type gatePrep struct {
	ctx             context.Context
	target          string
	op              dc.Operation
	escalateSubject string
	skipGate        bool
	preSettled      *policy.Decision
	decided         *tools.Result
}

func prepError(res tools.Result) gatePrep {
	return gatePrep{decided: &res}
}

// toolGate declares the policy enforcement pipeline for one gated tool.
type toolGate struct {
	// leaseVerb, when non-empty, validates the lease via authorisingTask before
	// preGate and evaluate. When empty (e.g. readFile), currentTask is read
	// without requiring a lease.
	leaseVerb string
	// extract parses and validates call arguments (and runs any pre-lease
	// checks such as MCP manager availability or git secret-path scanning).
	extract func(ctx context.Context, call tools.Call) gatePrep
	// preGate runs after lease validation and before policy evaluation (e.g.
	// TOCTOU target pinning for writeFile and patchFile).
	preGate func(ctx context.Context, call tools.Call, prep gatePrep) gatePrep
	// evaluate runs the policy check for this tool.
	evaluate func(ctx context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result)
	// allowEscalate enables human approval escalation on soft blocks.
	allowEscalate bool
	// postEscalate runs after human escalation clears a block (e.g.
	// execCommand's redirect target evaluation). Returning a non-nil result
	// refuses the call.
	postEscalate func(ctx context.Context, task *dc.Task, prep gatePrep) *tools.Result
	// previewOnly attaches the decision to context without blocking on
	// decision.Blocked() or running PostExecute annotation.
	previewOnly bool
	// annotateErrors controls whether PostExecute annotates error results
	// returned by the handler.
	annotateErrors bool
}

// gated registers spec in the declarative gate registry keyed by tool name and
// returns tl unchanged so tool definitions declare their policy inline.
func (r *Registry) gated(tl tools.Tool, spec toolGate) tools.Tool {
	r.gatesMu.Lock()
	if r.gates == nil {
		r.gates = map[string]toolGate{}
	}
	r.gates[tl.Schema.Name] = spec
	r.gatesMu.Unlock()
	return tl
}

func (r *Registry) gateFor(name string) (toolGate, bool) {
	r.gatesMu.RLock()
	spec, ok := r.gates[name]
	r.gatesMu.RUnlock()
	return spec, ok
}

// mountGateMiddleware attaches DevCouncil's PreExecute policy enforcement and
// PostExecute result annotation listeners to reg's event bus.
func (r *Registry) mountGateMiddleware(reg *tools.Registry) error {
	b := reg.Bus()
	if b == nil {
		return nil
	}
	if _, err := bus.OnWaterfall(b, r.preExecuteGate); err != nil {
		return fmt.Errorf("devcouncil: mount pre-execute gate: %w", err)
	}
	if _, err := bus.OnWaterfall(b, r.postExecuteAnnotate); err != nil {
		return fmt.Errorf("devcouncil: mount post-execute annotator: %w", err)
	}
	return nil
}

func (r *Registry) preExecuteGate(ev tools.PreExecute, next bus.Next[tools.PreExecute]) tools.PreExecute {
	if ev.Decided != nil {
		return next(ev)
	}
	spec, ok := r.gateFor(ev.Call.Name)
	if !ok {
		return next(ev)
	}
	// If the tool is not registered or not active in the dispatching registry
	// (e.g. a narrowed sub-agent Subset or dynamic mode), let dispatch return
	// its standard unknown/inactive message rather than running policy.
	if reg := tools.Dispatcher(ev.Ctx); reg != nil && !reg.IsCallable(ev.Call.Name) {
		return next(ev)
	}

	var prep gatePrep
	if spec.extract != nil {
		prep = spec.extract(ev.Ctx, ev.Call)
		if prep.decided != nil {
			ev.Decided = prep.decided
			return next(ev)
		}
		if prep.ctx != nil {
			ev.Ctx = prep.ctx
		}
	}

	if prep.skipGate {
		if prep.preSettled != nil {
			ev.Ctx = context.WithValue(ev.Ctx, settledDecisionKey{}, settledDecision{
				decision:       *prep.preSettled,
				annotate:       !spec.previewOnly,
				annotateErrors: spec.annotateErrors,
			})
		}
		return next(ev)
	}

	var task *dc.Task
	if spec.leaseVerb != "" {
		var refusal *tools.Result
		task, refusal = r.authorisingTask(ev.Ctx, spec.leaseVerb)
		if refusal != nil {
			ev.Decided = refusal
			return next(ev)
		}
	} else {
		task, _ = r.currentTask(ev.Ctx)
	}

	if spec.preGate != nil {
		prep = spec.preGate(ev.Ctx, ev.Call, prep)
		if prep.decided != nil {
			ev.Decided = prep.decided
			return next(ev)
		}
		if prep.ctx != nil {
			ev.Ctx = prep.ctx
		}
	}

	decision, errRes := spec.evaluate(ev.Ctx, task, prep)
	if errRes != nil {
		ev.Decided = errRes
		return next(ev)
	}

	if !spec.previewOnly && decision.Blocked() {
		if spec.allowEscalate {
			subject := prep.escalateSubject
			if subject == "" {
				subject = decision.Target
			}
			escalated, cleared := r.escalate(ev.Ctx, decision, subject)
			if !cleared {
				ref := r.refusal(decision)
				ev.Decided = &ref
				return next(ev)
			}
			decision = escalated
			if spec.postEscalate != nil {
				if ref := spec.postEscalate(ev.Ctx, task, prep); ref != nil {
					ev.Decided = ref
					return next(ev)
				}
			}
		} else {
			ref := r.refusal(decision)
			ev.Decided = &ref
			return next(ev)
		}
	}

	ev.Ctx = context.WithValue(ev.Ctx, settledDecisionKey{}, settledDecision{
		decision:       decision,
		annotate:       !spec.previewOnly,
		annotateErrors: spec.annotateErrors,
	})
	return next(ev)
}

func (r *Registry) postExecuteAnnotate(ev tools.PostExecute, next bus.Next[tools.PostExecute]) tools.PostExecute {
	if ev.Ctx != nil && !ev.Result.Blocked {
		if sd, ok := ev.Ctx.Value(settledDecisionKey{}).(settledDecision); ok && sd.annotate {
			if !ev.Result.IsError || sd.annotateErrors {
				ev.Result = annotate(ev.Result, sd.decision)
			}
		}
	}
	return next(ev)
}

// --- Declarative gate specs for the 14 gated tools ---

func (r *Registry) policyCheckGate() toolGate {
	return toolGate{
		leaseVerb:   "checking a write",
		previewOnly: true,
		extract: func(ctx context.Context, call tools.Call) gatePrep {
			var args struct {
				Path      string `json:"path"`
				Operation string `json:"operation"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			op := dc.OpWrite
			switch args.Operation {
			case "", "modify":
				op = dc.OpWrite
			case "create":
				op = dc.OpCreate
			case "delete":
				op = dc.OpDelete
			default:
				return prepError(tools.Errorf("invalid operation %q: must be create, modify, or delete", args.Operation))
			}
			return gatePrep{target: args.Path, op: op}
		},
		evaluate: r.evalWriteDecision,
	}
}

func (r *Registry) readFileGate() toolGate {
	return toolGate{
		extract: func(ctx context.Context, call tools.Call) gatePrep {
			var args struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if args.Offset < 0 || args.Limit < 0 {
				return prepError(tools.Errorf("offset and limit must not be negative"))
			}
			rel, contained := r.containedRel(args.Path)
			if !contained {
				return prepError(tools.Errorf("path %q is outside the repository", args.Path))
			}
			return gatePrep{
				ctx:    context.WithValue(ctx, readFileStateKey{}, readFileState{rel: rel}),
				target: rel,
			}
		},
		evaluate: func(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
			decision, err := r.deps.Gate.EvaluateRead(prep.target, task)
			if err != nil {
				res := unavailable("read policy decision", err)
				return policy.Decision{}, &res
			}
			return decision, nil
		},
	}
}

func (r *Registry) writeFileGate() toolGate {
	return toolGate{
		leaseVerb:     "writing",
		allowEscalate: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				Path    string `json:"path"`
				Content string `json:"content"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			return gatePrep{target: args.Path, op: dc.OpWrite}
		},
		preGate: func(ctx context.Context, _ tools.Call, prep gatePrep) gatePrep {
			// Asked before the write, because afterwards every path exists.
			reusePath, creating := r.createdPath(prep.target)
			afterCreatedCheck()
			// The target is pinned BEFORE the ladder runs and before any approval
			// prompt: the identity snapshot has to predate human-scale delays, or a
			// concurrent actor could swap a directory for a symlink while the prompt
			// sat open and the kernel would follow it at open time. See safefs.go.
			normalized, outside := policy.NormalizeRepoPath(r.deps.Root, prep.target)
			var pinned *pinnedTarget
			if !outside {
				var err error
				pinned, err = pinWriteTarget(r.deps.Root, normalized)
				if err != nil {
					return prepError(tools.Errorf("%v", err))
				}
				creating = !pinned.targetExisted
			}
			prep.ctx = context.WithValue(ctx, writePinStateKey{}, writePinState{
				pinned:     pinned,
				normalized: normalized,
				outside:    outside,
				reusePath:  reusePath,
				creating:   creating,
			})
			return prep
		},
		evaluate: r.evalWriteDecision,
	}
}

func (r *Registry) patchFileGate() toolGate {
	return toolGate{
		leaseVerb:     "patching",
		allowEscalate: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				Path          string `json:"path"`
				TargetContent string `json:"target_content"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.Path) == "" {
				return prepError(tools.Errorf("path is required"))
			}
			if args.TargetContent == "" {
				return prepError(tools.Errorf("target_content is required"))
			}
			return gatePrep{target: args.Path, op: dc.OpModify}
		},
		preGate: func(ctx context.Context, _ tools.Call, prep gatePrep) gatePrep {
			// Pinned before evaluation and before any approval prompt: patch is
			// read-modify-write, so both halves must address the same verified file,
			// and a directory swapped mid-deliberation must void the whole operation.
			normalizedPatch, outside := policy.NormalizeRepoPath(r.deps.Root, prep.target)
			var pinned *pinnedTarget
			if !outside {
				var err error
				pinned, err = pinWriteTarget(r.deps.Root, normalizedPatch)
				if err != nil {
					return prepError(tools.Errorf("%v", err))
				}
			}
			prep.ctx = context.WithValue(ctx, patchPinStateKey{}, patchPinState{
				pinned:     pinned,
				normalized: normalizedPatch,
				outside:    outside,
			})
			return prep
		},
		evaluate: r.evalWriteDecision,
	}
}

func (r *Registry) deleteFileGate() toolGate {
	return toolGate{
		leaseVerb:     "deleting",
		allowEscalate: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				Path string `json:"path"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.Path) == "" {
				return prepError(tools.Errorf("path is required"))
			}
			return gatePrep{target: args.Path, op: dc.OpDelete}
		},
		evaluate: r.evalWriteDecision,
	}
}

func (r *Registry) execCommandGate() toolGate {
	return toolGate{
		leaseVerb:      "running commands",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				Command string `json:"command"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.Command) == "" {
				return prepError(tools.Errorf("command is required"))
			}
			return gatePrep{target: args.Command, escalateSubject: args.Command}
		},
		evaluate: r.evalCommandDecision,
		postEscalate: func(_ context.Context, task *dc.Task, prep gatePrep) *tools.Result {
			// Clearing the command is not clearing the write: re-run only the
			// redirect rung so human command grants never bypass file-write
			// scope rules.
			taskID := ""
			if task != nil {
				taskID = task.ID
			}
			refused, err := gate.EvaluateRedirects(prep.target, taskID, task != nil,
				func(target string) (policy.Decision, error) {
					return r.deps.Gate.EvaluateWrite(target, task, dc.OpWrite)
				})
			if err != nil {
				res := unavailable("redirect target policy decision", err)
				return &res
			}
			if refused.Refused {
				res := r.refusal(refused.Decision)
				return &res
			}
			return nil
		},
	}
}

func (r *Registry) mcpListToolsGate() toolGate {
	return toolGate{
		leaseVerb:      "listing MCP tools",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(ctx context.Context, call tools.Call) gatePrep {
			var args struct {
				ServerName string `json:"server_name,omitempty"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			mgr := r.getMCPManager()
			if args.ServerName != "" {
				if err := checkMCPName("server_name", args.ServerName); err != nil {
					return prepError(tools.Errorf("%v", err))
				}
				// Asked before the gate so a missing manager reports the
				// configuration fault rather than a policy refusal.
				if err := mgr.Unavailable(); err != nil {
					return prepError(tools.Errorf("accessing MCP server %q: %v", args.ServerName, err))
				}
				survey := mgr.BeginSurvey()
				gated := survey.CanStart(args.ServerName)
				st := mcpListToolsState{survey: survey, gated: gated}
				target := mcpListToolsTarget(args.ServerName)
				return gatePrep{
					ctx:             context.WithValue(ctx, mcpListToolsKey{}, st),
					target:          target,
					escalateSubject: target,
					skipGate:        !gated,
				}
			}

			if err := mgr.Unavailable(); err != nil {
				return prepError(tools.Errorf("listing MCP tools: %v", err))
			}
			names := mgr.ServerNames()
			survey := mgr.BeginSurvey()
			refusedBy := make(map[string]string)
			surveyed := make([]string, 0, len(names))
			decided := make(map[string]bool, len(names))
			var firstQualified *policy.Decision
			for _, name := range names {
				if survey.NeedsGate(name) {
					decision, refused := r.evaluateMCPAccess(ctx, "listing MCP tools", "MCP resource policy decision", mcpListToolsTarget(name))
					if refused != nil {
						refusedBy[name] = refused.Text
						continue
					}
					decided[name] = true
					if firstQualified == nil && !decision.Clean() {
						d := decision
						firstQualified = &d
					}
				}
				surveyed = append(surveyed, name)
			}
			st := mcpListToolsState{
				all:       true,
				survey:    survey,
				names:     names,
				refusedBy: refusedBy,
				surveyed:  surveyed,
				decided:   decided,
			}
			return gatePrep{
				ctx:        context.WithValue(ctx, mcpListToolsKey{}, st),
				skipGate:   true,
				preSettled: firstQualified,
			}
		},
		evaluate: func(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
			return r.evalMCPDecision("MCP resource policy decision", "this harness was built without a policy gate, so nothing was read", prep.target, task)
		},
	}
}

func (r *Registry) mcpCallToolGate() toolGate {
	return toolGate{
		leaseVerb:      "calling an MCP tool",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				ServerName string         `json:"server_name"`
				ToolName   string         `json:"tool_name"`
				Arguments  map[string]any `json:"arguments"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.ServerName) == "" {
				return prepError(tools.Errorf("server_name is required"))
			}
			if strings.TrimSpace(args.ToolName) == "" {
				return prepError(tools.Errorf("tool_name is required"))
			}
			if err := checkMCPName("server_name", args.ServerName); err != nil {
				return prepError(tools.Errorf("%v", err))
			}
			if err := checkMCPName("tool_name", args.ToolName); err != nil {
				return prepError(tools.Errorf("%v", err))
			}
			mgr := r.getMCPManager()
			if err := mgr.Unavailable(); err != nil {
				return prepError(tools.Errorf("calling MCP tool %s/%s: %v", args.ServerName, args.ToolName, err))
			}
			target := mcpToolTarget(args.ServerName, args.ToolName)
			return gatePrep{target: target, escalateSubject: target}
		},
		evaluate: func(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
			return r.evalMCPDecision("MCP tool policy decision", "this harness was built without a policy gate, so the call was not made", prep.target, task)
		},
	}
}

func (r *Registry) mcpListResourcesGate() toolGate {
	return toolGate{
		leaseVerb:      "listing MCP resources",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				ServerName string `json:"server_name"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.ServerName) == "" {
				return prepError(tools.Errorf("server_name is required"))
			}
			if err := checkMCPName("server_name", args.ServerName); err != nil {
				return prepError(tools.Errorf("%v", err))
			}
			mgr := r.getMCPManager()
			if err := mgr.Unavailable(); err != nil {
				return prepError(tools.Errorf("listing resources on %s: %v", args.ServerName, err))
			}
			target := mcpListResourcesTarget(args.ServerName)
			return gatePrep{target: target, escalateSubject: target}
		},
		evaluate: func(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
			return r.evalMCPDecision("MCP resource policy decision", "this harness was built without a policy gate, so nothing was read", prep.target, task)
		},
	}
}

func (r *Registry) mcpReadResourceGate() toolGate {
	return toolGate{
		leaseVerb:      "reading an MCP resource",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				ServerName string `json:"server_name"`
				URI        string `json:"uri"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.ServerName) == "" {
				return prepError(tools.Errorf("server_name is required"))
			}
			if strings.TrimSpace(args.URI) == "" {
				return prepError(tools.Errorf("uri is required"))
			}
			if err := checkMCPName("server_name", args.ServerName); err != nil {
				return prepError(tools.Errorf("%v", err))
			}
			if err := checkMCPResourceURI(args.URI); err != nil {
				return prepError(tools.Errorf("%v", err))
			}
			mgr := r.getMCPManager()
			if err := mgr.Unavailable(); err != nil {
				return prepError(tools.Errorf("reading resource %s on %s: %v", args.URI, args.ServerName, err))
			}
			target := mcpReadResourceTarget(args.ServerName, args.URI)
			return gatePrep{target: target, escalateSubject: target}
		},
		evaluate: func(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
			return r.evalMCPDecision("MCP resource policy decision", "this harness was built without a policy gate, so nothing was read", prep.target, task)
		},
	}
}

func (r *Registry) gitStageGate() toolGate {
	return toolGate{
		leaseVerb:      "staging",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(ctx context.Context, call tools.Call) gatePrep {
			rel, argv, commandLine, errRes := r.prepareGitStage(ctx, call)
			if errRes != nil {
				return prepError(*errRes)
			}
			return gatePrep{
				ctx:             context.WithValue(ctx, gitStageStateKey{}, gitStageState{rel: rel, argv: argv}),
				target:          commandLine,
				escalateSubject: commandLine,
			}
		},
		evaluate: r.evalCommandDecision,
	}
}

func (r *Registry) gitCommitGate() toolGate {
	return toolGate{
		leaseVerb:      "committing",
		allowEscalate:  true,
		annotateErrors: true,
		extract: func(ctx context.Context, call tools.Call) gatePrep {
			st, commandLine, errRes := r.prepareGitCommit(ctx, call)
			if errRes != nil {
				return prepError(*errRes)
			}
			return gatePrep{
				ctx:             context.WithValue(ctx, gitCommitStateKey{}, st),
				target:          commandLine,
				escalateSubject: commandLine,
			}
		},
		evaluate: r.evalCommandDecision,
	}
}

func (r *Registry) artifactWriteGate(verb string) toolGate {
	return toolGate{
		leaseVerb: verb,
		extract: func(_ context.Context, call tools.Call) gatePrep {
			var args struct {
				Name string `json:"name"`
			}
			if err := decode(call, &args); err != nil {
				return prepError(tools.Errorf("bad arguments: %v", err))
			}
			if strings.TrimSpace(args.Name) == "" {
				return prepError(tools.Errorf("artifact name is required"))
			}
			return gatePrep{}
		},
		evaluate: func(_ context.Context, task *dc.Task, _ gatePrep) (policy.Decision, *tools.Result) {
			return r.evaluateArtifactWrite(task)
		},
	}
}

// --- Shared policy evaluators used by the middleware ---

func (r *Registry) evalWriteDecision(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
	decision, err := r.deps.Gate.EvaluateWrite(prep.target, task, prep.op)
	if err != nil {
		res := unavailable("policy decision", err)
		return policy.Decision{}, &res
	}
	return decision, nil
}

func (r *Registry) evalCommandDecision(_ context.Context, task *dc.Task, prep gatePrep) (policy.Decision, *tools.Result) {
	decision, err := r.deps.Gate.EvaluateCommand(prep.target, task)
	if err != nil {
		res := unavailable("command policy decision", err)
		return policy.Decision{}, &res
	}
	return decision, nil
}

func (r *Registry) evalMCPDecision(what, nilGateMsg, target string, task *dc.Task) (policy.Decision, *tools.Result) {
	if r.deps.Gate == nil {
		res := unavailable(what, errors.New(nilGateMsg))
		return policy.Decision{}, &res
	}
	decision, err := r.deps.Gate.EvaluateCommand(target, task)
	if err != nil {
		res := unavailable(what, err)
		return policy.Decision{}, &res
	}
	return decision, nil
}

func (r *Registry) evaluateMCPAccess(ctx context.Context, verb, what, target string) (policy.Decision, *tools.Result) {
	task, refusal := r.authorisingTask(ctx, verb)
	if refusal != nil {
		return policy.Decision{}, refusal
	}
	decision, errRes := r.evalMCPDecision(what, "this harness was built without a policy gate, so nothing was read", target, task)
	if errRes != nil {
		return policy.Decision{}, errRes
	}
	if decision.Blocked() {
		escalated, ok := r.escalate(ctx, decision, target)
		if !ok {
			res := r.refusal(decision)
			return policy.Decision{}, &res
		}
		decision = escalated
	}
	return decision, nil
}

func (r *Registry) evaluateArtifactWrite(task *dc.Task) (policy.Decision, *tools.Result) {
	if task != nil {
		return policy.Decision{
			Action: policy.Allow, Rule: policy.RuleNone, Severity: policy.None,
			Reason:   "The artifact store confines this write to " + artifactDir + ".",
			Target:   artifactDir,
			TaskID:   task.ID,
			Degraded: []string{artifactStoreScope},
		}, nil
	}

	d := policy.Decision{
		Action: policy.Deny, Rule: policy.RuleNoTask, Severity: policy.SeverityOf(policy.RuleNoTask),
		Reason: "No task is checked out, so an artifact written now records work nothing can attribute. " +
			"Call devcouncil_checkout_task first.",
		Target:   artifactDir,
		Degraded: []string{artifactStoreScope},
	}
	if r.deps.Gate == nil || r.deps.Gate.Flags == nil {
		return d, nil
	}
	mode, origin, err := flags.EffectiveGateMode(r.deps.Gate.Flags, flags.PolicyFileMode)
	if err != nil {
		res := unavailable("the file gate mode", err)
		return d, &res
	}
	switch mode {
	case flags.ModeAdvisory, flags.ModeOff:
		d.Action = policy.Allow
		d.Demoted = fmt.Sprintf("%s=%s (%s)", flags.PolicyFileMode, mode, origin)
	}
	return d, nil
}
