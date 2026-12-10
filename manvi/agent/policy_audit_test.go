package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func collectDenials(t *testing.T, log *session.Log) []session.DenialData {
	t.Helper()
	var out []session.DenialData
	for _, ev := range log.Events() {
		if ev.Type != session.PolicyDenied {
			continue
		}
		var d session.DenialData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("unmarshal PolicyDenied: %v", err)
		}
		out = append(out, d)
	}
	return out
}

// TestPolicyAuditMultiDenialAndDeduplication verifies that:
//   - a handler recording multiple sub-operation denials (such as an empty
//     mcp_list_tools survey across blocked servers) emits one PolicyDenied per
//     refused server; and
//   - a handler that both emits to the context audit recorder and returns
//     Blocked: true does NOT produce duplicate PolicyDenied entries or
//     double-counted Outcome.Denied.
func TestPolicyAuditMultiDenialAndDeduplication(t *testing.T) {
	h := build(t, []replay.Turn{
		{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: "c-survey", Name: "mcp_survey", Arguments: json.RawMessage(`{}`)},
					llm.ToolCallBlock{ID: "c-single", Name: "mcp_single", Arguments: json.RawMessage(`{"server":"alpha"}`)},
				},
			},
			StopReason: llm.StopToolUse,
		},
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "mcp_survey"},
		ReadOnly: true,
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			tools.RecordPolicyDenial(ctx, "command.unlisted", "soft", "refused alpha")
			tools.RecordPolicyDenial(ctx, "command.unlisted", "soft", "refused beta")
			return tools.Result{Text: `{"servers":[{"server":"alpha","error":"refused alpha"},{"server":"beta","error":"refused beta"}]}`}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "mcp_single"},
		ReadOnly: true,
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			tools.RecordPolicyDenial(ctx, "command.unlisted", "soft", "refused alpha")
			return tools.Result{
				Text:     "refused alpha",
				IsError:  true,
				Blocked:  true,
				Rule:     "command.unlisted",
				Severity: "soft",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("survey"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Denied != 3 {
		t.Fatalf("Outcome.Denied = %d, want 3 (2 from survey + 1 deduplicated from single)", out.Denied)
	}
	denials := collectDenials(t, h.log)
	if len(denials) != 3 {
		t.Fatalf("got %d PolicyDenied events, want 3: %+v", len(denials), denials)
	}
	if denials[0].ToolCallID != "c-survey" || denials[0].Reason != "refused alpha" {
		t.Errorf("denials[0] = %+v, want c-survey / refused alpha", denials[0])
	}
	if denials[1].ToolCallID != "c-survey" || denials[1].Reason != "refused beta" {
		t.Errorf("denials[1] = %+v, want c-survey / refused beta", denials[1])
	}
	if denials[2].ToolCallID != "c-single" || denials[2].Reason != "refused alpha" {
		t.Errorf("denials[2] = %+v, want c-single / refused alpha", denials[2])
	}
}

// TestDeniedOverrideDoesNotResetStallOrMutate verifies that a denied
// devcouncil_request_override returning IsError: true and emitting to the
// context PolicyAudit logs PolicyDenied, increments Outcome.Denied, does not
// mark Outcome.Mutated, and does not reset progressTracker's stall streak.
func TestDeniedOverrideDoesNotResetStallOrMutate(t *testing.T) {
	turns := make([]replay.Turn, 0, NoProgressLimit+2)
	for i := range NoProgressLimit + 1 {
		turns = append(turns, toolTurn(
			"c-ov-"+string(rune('a'+i)),
			"devcouncil_request_override",
			`{"path":".env","rule":"path.secret","reason":"attempt `+string(rune('a'+i))+`"}`,
		))
	}
	turns = append(turns, textTurn("stopped"))

	h := build(t, turns, nil)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "devcouncil_request_override"},
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			payload := `{"granted":false,"rule":"path.secret","severity":"hard","error":"hard rule"}`
			tools.RecordPolicyDenial(ctx, "path.secret", "hard", payload)
			return tools.Result{
				Text:     payload,
				IsError:  true,
				Rule:     "path.secret",
				Severity: "hard",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("request overrides"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Mutated {
		t.Fatal("denied override must not mark Outcome.Mutated")
	}
	if out.NoProgressSteps == 0 {
		t.Fatalf("repeated identical denied overrides must count as no-progress steps, got %+v", out)
	}
	if out.Denied == 0 {
		t.Fatalf("denied overrides must increment Outcome.Denied, got %+v", out)
	}
	if denials := collectDenials(t, h.log); len(denials) != out.Denied {
		t.Fatalf("logged %d PolicyDenied events, Outcome.Denied = %d", len(denials), out.Denied)
	}
}

// TestBatchAndScriptAttributePolicyAuditToDerivedCallIDs verifies that inner
// calls inside devcouncil_batch and devcouncil_script attribute every direct
// audit denial to the derived ToolCallID (<call>#<n>) with no duplicates.
func TestBatchAndScriptAttributePolicyAuditToDerivedCallIDs(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("c-batch", tools.BatchToolName, `{"calls":[{"tool":"lookup_audit","args":{"k":"a"}},{"tool":"lookup_both","args":{"k":"b"}}]}`),
		toolTurn("c-script", tools.ScriptToolName, `{"script":"r1 = lookup_audit(k=\"c\")\nr2 = lookup_both(k=\"d\")\nprint(r1.text, r2.text)"}`),
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.BatchTool("lookup_audit", "lookup_both")); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.ScriptTool("lookup_audit", "lookup_both")); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:    llm.ToolSchema{Name: "lookup_audit"},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			tools.RecordPolicyDenial(ctx, "work.not_found", "hard", "audit-only refusal")
			return tools.Result{Text: `{"error":"not_found"}`, IsError: true, Rule: "work.not_found", Severity: "hard"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.tools.Register(tools.Tool{
		Schema:    llm.ToolSchema{Name: "lookup_both"},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			tools.RecordPolicyDenial(ctx, "command.unlisted", "soft", "both audit and blocked")
			return tools.Result{Text: "both audit and blocked", IsError: true, Blocked: true, Rule: "command.unlisted", Severity: "soft"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("run batch and script"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Denied != 4 {
		t.Fatalf("Outcome.Denied = %d, want 4 (2 batch + 2 script, no duplicates)", out.Denied)
	}
	denials := collectDenials(t, h.log)
	if len(denials) != 4 {
		t.Fatalf("got %d PolicyDenied events, want 4: %+v", len(denials), denials)
	}
	wantIDs := []llm.CallID{"c-batch#1", "c-batch#2", "c-script#1", "c-script#2"}
	for i, want := range wantIDs {
		if denials[i].ToolCallID != want {
			t.Errorf("denials[%d].ToolCallID = %q, want %q", i, denials[i].ToolCallID, want)
		}
	}
}

// TestYoloDemotedNonZeroCommandNeverEmitsPolicyDenied verifies that an allowed
// command under --yolo demotion that exits non-zero (IsError: true, Rule set,
// Demoted set, Blocked: false) emits PolicyQualified and never PolicyDenied.
func TestYoloDemotedNonZeroCommandNeverEmitsPolicyDenied(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("c-cmd", "exec_cmd", `{"command":"false"}`),
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "exec_cmd"},
		Handler: func(ctx context.Context, call tools.Call) tools.Result {
			return tools.Result{
				Text:     "exit status 1",
				IsError:  true,
				Blocked:  false,
				Rule:     "command.unlisted",
				Severity: "soft",
				Demoted:  "harness.posture=yolo",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("run failing command under yolo"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Denied != 0 {
		t.Fatalf("Outcome.Denied = %d, want 0 under yolo demotion", out.Denied)
	}
	if out.Qualified != 1 {
		t.Fatalf("Outcome.Qualified = %d, want 1", out.Qualified)
	}
	if denials := collectDenials(t, h.log); len(denials) != 0 {
		t.Fatalf("unexpected PolicyDenied events under yolo demotion: %+v", denials)
	}
}
