package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestRecordPolicyUsesPolicyReasonNotToolStdout(t *testing.T) {
	hugeStdout := `{"schema_version":45,"blob":"` + strings.Repeat("x", 16384) + `"}`
	h := build(t, []replay.Turn{
		toolTurn("call-1", "exec_like", `{}`),
		textTurn("done"),
	}, nil)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "exec_like"},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{
				Text:         hugeStdout + "\n[command.no_lease would have blocked this: Shell commands require a lease — allowed by policy.command.mode=advisory]",
				Rule:         "command.no_lease",
				Severity:     "soft",
				Demoted:      "policy.command.mode=advisory",
				PolicyReason: "Shell commands require a lease",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("run")); err != nil {
		t.Fatalf("run: %v", err)
	}

	var found bool
	for _, ev := range h.log.Events() {
		if ev.Type != session.PolicyQualified {
			continue
		}
		found = true
		var q session.QualificationData
		if err := json.Unmarshal(ev.Data, &q); err != nil {
			t.Fatal(err)
		}
		if q.Reason != "Shell commands require a lease" {
			t.Fatalf("QualificationData.Reason = %q, want PolicyReason", q.Reason)
		}
		if strings.Contains(q.Reason, "schema_version") {
			t.Fatalf("tool stdout leaked into QualificationData.Reason")
		}
	}
	if !found {
		t.Fatal("expected PolicyQualified event")
	}
}

func TestRecordPolicyRefusalUsesPolicyReasonNotRawJSON(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "blocked_cmd", `{}`),
		textTurn("done"),
	}, nil)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "blocked_cmd"},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.RefuseJSON("command.operand.unverifiable", "hard", map[string]any{
				"action":   "deny",
				"allowed":  false,
				"rule":     "command.operand.unverifiable",
				"severity": "hard",
				"reason":   "awk is handed a path outside the repository",
			})
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("run")); err != nil {
		t.Fatalf("run: %v", err)
	}

	var deniedFound, resultFound bool
	for _, ev := range h.log.Events() {
		switch ev.Type {
		case session.PolicyDenied:
			deniedFound = true
			var d session.DenialData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			if d.Reason != "awk is handed a path outside the repository" {
				t.Fatalf("DenialData.Reason = %q, want human reason", d.Reason)
			}
		case session.ToolResult:
			resultFound = true
			var r session.ToolResultData
			if err := json.Unmarshal(ev.Data, &r); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(r.Text, "{") || !strings.Contains(r.Text, `"action":"deny"`) {
				t.Fatalf("model-facing ToolResult should preserve refusal JSON, got %q", r.Text)
			}
		}
	}
	if !deniedFound || !resultFound {
		t.Fatalf("expected both PolicyDenied (%v) and ToolResult (%v)", deniedFound, resultFound)
	}
}

func TestRecordPolicyQualifiedWithoutPolicyReasonDoesNotDumpToolStdout(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "noisy_tool", `{}`),
		textTurn("done"),
	}, nil)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "noisy_tool"},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{
				Text:     "giant tool stdout that must not enter PolicyQualified",
				Rule:     "command.no_lease",
				Severity: "soft",
				Demoted:  "posture=dev",
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("run")); err != nil {
		t.Fatalf("run: %v", err)
	}

	for _, ev := range h.log.Events() {
		if ev.Type == session.PolicyQualified {
			var q session.QualificationData
			if err := json.Unmarshal(ev.Data, &q); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(q.Reason, "giant tool stdout") {
				t.Fatalf("QualificationData.Reason leaked raw tool stdout: %q", q.Reason)
			}
		}
	}
}
