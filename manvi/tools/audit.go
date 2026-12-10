package tools

import (
	"context"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// PolicyDenial is a single policy refusal emitted during tool execution.
//
// PreExecute listeners short-circuit with a Result that Registry.Run marks
// Blocked. Handlers that perform multiple policy checks inside one call (such
// as a multi-server MCP survey) or return structured guidance payloads on
// refusal (work-board refusals, denied override requests) record each denial
// here so the agent loop logs every PolicyDenied event and increments
// Outcome.Denied without relying on Result.Blocked alone.
type PolicyDenial struct {
	ToolCallID llm.CallID
	Tool       string
	Rule       string
	Severity   string
	Reason     string
}

// PolicyAudit collects policy denials for one tool invocation. It is safe for
// concurrent use so a handler that fans out sub-operations can record from
// worker goroutines while the agent loop flushes the collected denials
// serially in call order.
type PolicyAudit struct {
	callID llm.CallID
	tool   string

	mu      sync.Mutex
	denials []PolicyDenial
}

// NewPolicyAudit creates a per-call policy audit collector stamped with the
// call's ID (including derived batch/script IDs) and tool name.
func NewPolicyAudit(callID llm.CallID, tool string) *PolicyAudit {
	return &PolicyAudit{callID: callID, tool: tool}
}

// Record appends a policy denial attributed to this audit's call ID and tool.
// Calls with an empty rule are ignored because only policy decisions carry a
// rule identifier.
func (a *PolicyAudit) Record(rule, severity, reason string) {
	if a == nil || rule == "" {
		return
	}
	a.mu.Lock()
	a.denials = append(a.denials, PolicyDenial{
		ToolCallID: a.callID,
		Tool:       a.tool,
		Rule:       rule,
		Severity:   severity,
		Reason:     reason,
	})
	a.mu.Unlock()
}

// Denials returns a snapshot of the denials recorded for this call.
func (a *PolicyAudit) Denials() []PolicyDenial {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.denials) == 0 {
		return nil
	}
	out := make([]PolicyDenial, len(a.denials))
	copy(out, a.denials)
	return out
}

// sanitize applies third-party escaping and credential scrubbing to every
// recorded denial reason so audit log entries receive the same hygiene as
// Result.Text.
func (a *PolicyAudit) sanitize(thirdParty bool, scrub func(string) string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.denials {
		reason := a.denials[i].Reason
		if thirdParty {
			reason = hygiene.EscapeResult(reason)
		}
		if scrub != nil {
			reason = scrub(reason)
		}
		a.denials[i].Reason = reason
	}
}

type policyAuditKey struct{}

// WithPolicyAudit attaches a per-call PolicyAudit collector to ctx.
func WithPolicyAudit(ctx context.Context, audit *PolicyAudit) context.Context {
	if audit == nil {
		return ctx
	}
	return context.WithValue(ctx, policyAuditKey{}, audit)
}

// PolicyAuditFrom returns the PolicyAudit attached to ctx, or nil if none.
func PolicyAuditFrom(ctx context.Context) *PolicyAudit {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(policyAuditKey{}).(*PolicyAudit)
	return a
}

// RecordPolicyDenial emits a policy denial to the PolicyAudit on ctx, if one
// is attached. It is a safe no-op when called outside a loop-managed context.
func RecordPolicyDenial(ctx context.Context, rule, severity, reason string) {
	if a := PolicyAuditFrom(ctx); a != nil {
		a.Record(rule, severity, reason)
	}
}
