package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// callScope distinguishes top-level tool calls issued directly by the model
// from inner calls executed inside a container such as devcouncil_batch.
type callScope int

const (
	scopeTopLevel callScope = iota
	scopeBatchInner
)

// containerBreaker counts consecutive container failures per turn and trips
// after NoProgressLimit failures so a model stuck on broken container calls is
// steered back to direct lookups even when individual inner calls returned new
// output before the container failed.
type containerBreaker struct {
	streak int
}

func newContainerBreaker() *containerBreaker {
	return &containerBreaker{}
}

func (b *containerBreaker) observeFailure() {
	if b != nil {
		b.streak++
	}
}

func (b *containerBreaker) tripped() bool {
	return b != nil && b.streak >= NoProgressLimit
}

// interrupted clears the failure streak after the breaker issues one refusal
// so the model gets a clean chance to recover.
func (b *containerBreaker) interrupted() {
	if b != nil {
		b.streak = 0
	}
}

// reset clears the failure streak when a container succeeds with observable
// progress.
func (b *containerBreaker) reset() {
	if b != nil {
		b.streak = 0
	}
}

// admitCall is the single admission and accounting gate shared by top-level
// tool calls and inner container calls. It enforces offered-set checks, repeat
// limits, container breaker and stall refusals (top-level), and updates
// Outcome.Repeated, Outcome.Stalled, and stepTally.circling identically across
// scopes.
//
// It returns the normalized arguments to execute with, a refusal message when
// rejected, and whether the call is admitted.
func (l *Loop) admitCall(ctx context.Context, out *Outcome, tally *stepTally, scope callScope, where, name string, args []byte) ([]byte, string, bool) {
	normalized, refusal, _, ok := l.admitCallDetailed(ctx, out, tally, scope, where, name, args)
	return normalized, refusal, ok
}

func (l *Loop) admitCallDetailed(ctx context.Context, out *Outcome, tally *stepTally, scope callScope, where, name string, args []byte) ([]byte, string, bool, bool) {
	if scope == scopeBatchInner {
		switch {
		case name == "":
			return args, "a call needs a tool name", true, false
		case name == tools.BatchToolName:
			return args, fmt.Sprintf("%s cannot contain a batch", where), false, false
		case l.tools == nil || !l.tools.Has(name):
			// A model that read a short name somewhere sends it here; saying "not
			// batchable" sent it off to make every lookup on its own.
			if full := "devcouncil_" + name; l.tools != nil && l.tools.Batchable(full) && l.allows(ctx, full) {
				return args, fmt.Sprintf("no tool is named %s; the lookup is %s", boundField(name), full), false, false
			}
			return args, fmt.Sprintf("no tool is named %s", boundField(name)), false, false
		case !l.tools.Batchable(name):
			return args, fmt.Sprintf("%s cannot run inside %s: only read-only lookups can. Call it on its own.", boundField(name), where), false, false
		}
	}

	// Offered-set check applies identically across top-level and inner calls.
	// Circling is set only when the model names an unoffered tool again: the
	// first mistake is a mistake, while re-naming a tool it was just told was
	// not offered is the turn going round.
	if !l.allows(ctx, name) {
		if l.repeats.seen(name, args) > 1 && tally != nil {
			tally.circling = true
		}
		return args, l.notOfferedText(name), false, false
	}

	// Normalize arguments before entering the repeat ledger so top-level and
	// inner batch calls share one ledger key across schema-normalized variants.
	// Inner calls reject invalid arguments before consuming repeat budget;
	// top-level calls fall back to raw arguments so l.tools.Run still reports
	// SchemaError with the real ctx and call.ID.
	switch scope {
	case scopeBatchInner:
		normalized, refusal := l.normalizeAndValidateInnerArgs(name, jsontext.Value(args))
		if refusal != "" {
			return args, refusal, true, false
		}
		args = []byte(normalized)
	case scopeTopLevel:
		args = l.normalizeTopLevelArgs(name, args)
	}

	// Container failure breaker (top-level only): when a container tool has
	// failed NoProgressLimit consecutive times, refuse the container before
	// repeat/progress checks so the model is explicitly steered to direct
	// lookups.
	if scope == scopeTopLevel && name == tools.BatchToolName && l.containerBreaker.tripped() {
		if out != nil {
			out.Stalled++
		}
		if tally != nil {
			tally.circling = true
			tally.forceNoProgress = true
		}
		l.containerBreaker.interrupted()
		l.progress.interrupted()
		return args, fmt.Sprintf(
			"%s failed %d consecutive times without making progress, so it was not run. "+
				"Stop wrapping calls in %s and call the read-only lookup tools directly instead.",
			name, NoProgressLimit, name), false, false
	}

	// Shared repeat ledger across top-level and inner calls.
	if repeat := l.repeats.seen(name, args); repeat > RepeatLimit {
		if out != nil {
			out.Repeated++
		}
		if tally != nil {
			tally.circling = true
		}
		return args, fmt.Sprintf(
			"this exact call to %s was already made %d times since the last workspace change "+
				"with the same arguments, so it was not run again — an identical call cannot "+
				"return a different answer. Use what the earlier result told you, call it with "+
				"different arguments, or take the next action the task actually needs.",
			name, repeat-1), false, false
	}

	if scope == scopeTopLevel && l.progress.stalled() {
		if out != nil {
			out.Stalled++
		}
		if tally != nil {
			tally.circling = true
		}
		l.progress.interrupted()
		return args, fmt.Sprintf(
			"the last %d steps changed nothing and returned nothing this turn had not "+
				"already been told, so %s was not run. Varying the arguments of a search "+
				"that keeps coming back the same is not progress. Act on what you already "+
				"have: make the edit, run the command that would change something, or say "+
				"what is blocking you.",
			NoProgressLimit, name), false, false
	}

	return args, "", false, true
}

func (l *Loop) normalizeAndValidateInnerArgs(name string, args jsontext.Value) (jsontext.Value, string) {
	trimmed := strings.TrimSpace(string(args))
	if trimmed == "" {
		args = jsontext.Value("{}")
	} else {
		if trimmed[0] == '"' {
			var inner string
			if err := json.Unmarshal([]byte(trimmed), &inner); err != nil {
				return args, l.formatNonObjectArgsRefusal(name)
			}
			trimmed = strings.TrimSpace(inner)
		}
		v := jsontext.Value(trimmed)
		if !v.IsValid() || v.Kind() != '{' {
			return args, l.formatNonObjectArgsRefusal(name)
		}
		args = v
	}
	if l.tools != nil {
		normalized, res := l.tools.NormalizeAndValidateCall(name, []byte(args))
		if res != nil {
			return args, res.Text
		}
		args = normalized
	}
	return args, ""
}

// normalizeTopLevelArgs schema-normalizes valid top-level arguments for repeat
// ledger keying and wave splitting. On validation failure it returns the raw
// args untouched so l.tools.Run still handles SchemaError and OnValidationError
// with the real context and call ID.
func (l *Loop) normalizeTopLevelArgs(name string, args []byte) []byte {
	if l.tools == nil {
		return args
	}
	normalized, res := l.tools.NormalizeAndValidateCall(name, args)
	if res != nil {
		return args
	}
	return normalized
}

// recordCallOutcome is the single durable call recorder shared by top-level
// and inner container calls. It always persists gate policy decisions via
// recordPolicy and returns any session log append error directly so
// dispatchCalls aborts fail-closed.
//
// Inner calls never emit top-level session.ToolCall or session.ToolResult
// events because the provider never issued those call IDs.
func (l *Loop) recordCallOutcome(out *Outcome, scope callScope, id llm.CallID, name string, result tools.Result) error {
	if err := l.recordPolicy(out, id, name, result); err != nil {
		return err
	}
	if scope != scopeTopLevel {
		return nil
	}

	ev, err := l.log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID:    id,
		Text:          result.Text,
		Content:       result.Content,
		IsError:       result.IsError,
		ExecPlacement: result.ExecPlacement,
	})
	if err != nil {
		return err
	}
	if !result.IsError && result.OnShown != nil {
		l.pendingShown = append(l.pendingShown, pendingShown{
			callID: id,
			seq:    ev.Seq,
			fn:     result.OnShown,
		})
	}
	l.answered(id)
	return nil
}
