package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// runProxy dispatches devcouncil_call_tool to an active tool through the same
// Loop.allows checks, repeat ledger, registry pipeline (policy gates, panic
// recovery, scrubbing), progress/mutation accounting, and policy audit trail
// as a direct top-level call.
func (l *Loop) runProxy(ctx context.Context, out *Outcome, tally *stepTally, call tools.Call) tools.Result {
	if invalid := l.tools.ValidateCall(tools.CallToolName, call.Arguments); invalid != nil {
		return *invalid
	}
	var args struct {
		Name      string         `json:"name"`
		Arguments jsontext.Value `json:"arguments"`
	}
	if err := decodeStrictArgs(call.Arguments, &args); err != nil {
		return tools.Errorf("bad arguments to %s: %v", tools.CallToolName, err)
	}
	switch {
	case args.Name == "":
		return tools.Errorf("bad arguments to %s: name is required", tools.CallToolName)
	case args.Name == tools.CallToolName:
		return tools.Errorf("%s cannot invoke itself", tools.CallToolName)
	case args.Name == tools.BatchToolName:
		return tools.Errorf("%s cannot invoke %s; call %s directly", tools.CallToolName, tools.BatchToolName, tools.BatchToolName)
	}

	innerArgs, argErr := normalizeProxyArgs(args.Arguments)
	if argErr != "" {
		return tools.Errorf("bad arguments to %s: %s", tools.CallToolName, argErr)
	}

	repeat := l.repeats.seen(args.Name, []byte(innerArgs))
	if !l.allows(args.Name) {
		if repeat > 1 {
			tally.circling = true
		}
		return tools.Result{IsError: true, Text: l.notOfferedText(args.Name)}
	}
	if repeat > RepeatLimit {
		out.Repeated++
		tally.circling = true
		return tools.Result{
			IsError: true,
			Text: fmt.Sprintf(
				"this exact call to %s was already made %d times in this turn with the same "+
					"arguments, so it was not run again — an identical call cannot return a "+
					"different answer. Use what the earlier result told you, call it with "+
					"different arguments, or take the next action the task actually needs.",
				args.Name, repeat-1),
		}
	}

	callCtx := tools.WithView(ctx, tools.View{MaxBytes: l.toolResultCapBytes()})
	innerResult := l.tools.Run(tools.WithDeferredShown(callCtx), tools.Call{
		ID:        call.ID,
		Name:      args.Name,
		Arguments: []byte(innerArgs),
	})
	l.account(out, tally, args.Name, innerResult)
	if err := l.recordPolicy(out, call.ID, args.Name, innerResult); err != nil {
		return tools.Errorf("recording proxied call %s: %v", args.Name, err)
	}
	// Return only the model-facing fields so the outer recordCall appends the
	// ToolResult and deferred OnShown without double-recording policy events
	// already logged above under args.Name.
	return tools.Result{
		Text:    innerResult.Text,
		Content: innerResult.Content,
		IsError: innerResult.IsError,
		OnShown: innerResult.OnShown,
	}
}

func normalizeProxyArgs(raw jsontext.Value) (jsontext.Value, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return jsontext.Value("{}"), ""
	}
	if trimmed[0] == '"' {
		var inner string
		if err := json.Unmarshal([]byte(trimmed), &inner); err != nil {
			return raw, "arguments must be a JSON object"
		}
		trimmed = strings.TrimSpace(inner)
	}
	if len(trimmed) == 0 || trimmed[0] != '{' || !jsontext.Value(trimmed).IsValid() {
		return raw, "arguments must be a JSON object"
	}
	return jsontext.Value(trimmed), ""
}
