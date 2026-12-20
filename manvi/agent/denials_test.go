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

func TestRecordPolicyLogsMultipleDenialsAndPreservesQualification(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "mcp_list_tools", `{}`),
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_list_tools"},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{
				Text:     `{"servers":[{"server":"ok","tools":[]},{"server":"b","error":"denied"},{"server":"c","error":"denied"}]}`,
				Rule:     "command.unlisted",
				Severity: "soft",
				Demoted:  "escalation approved",
				Denials: []tools.Denial{
					{Rule: "command.unlisted", Severity: "soft", Reason: "denied b", Target: "mcp_list_tools b"},
					{Rule: "command.unlisted", Severity: "soft", Reason: "denied c", Target: "mcp_list_tools c"},
				},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("list mcp tools"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Denied != 2 {
		t.Fatalf("Outcome.Denied = %d, want 2", out.Denied)
	}
	if out.Qualified != 1 {
		t.Fatalf("Outcome.Qualified = %d, want 1", out.Qualified)
	}

	var denials []session.DenialData
	qualified := 0
	for _, ev := range h.log.Events() {
		switch ev.Type {
		case session.PolicyDenied:
			var d session.DenialData
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			denials = append(denials, d)
		case session.PolicyQualified:
			qualified++
		}
	}
	if len(denials) != 2 {
		t.Fatalf("PolicyDenied events = %d, want 2", len(denials))
	}
	if denials[0].Reason != "denied b" || denials[1].Reason != "denied c" {
		t.Fatalf("unexpected denial reasons: %+v", denials)
	}
	if qualified != 1 {
		t.Fatalf("PolicyQualified events = %d, want 1", qualified)
	}
}

func TestRecordPolicyDoesNotDoubleCountBlockedWithDenials(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "mcp_list_tools", `{}`),
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_list_tools"},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{
				Text:     `{"servers":[{"server":"b","error":"denied"},{"server":"c","error":"denied"}]}`,
				IsError:  true,
				Blocked:  true,
				Rule:     "command.unlisted",
				Severity: "soft",
				Degraded: []string{"policy.hard_rules.disabled"},
				Denials: []tools.Denial{
					{Rule: "command.unlisted", Severity: "soft", Reason: "denied b", Target: "mcp_list_tools b"},
					{Rule: "command.unlisted", Severity: "soft", Reason: "denied c", Target: "mcp_list_tools c"},
				},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("list mcp tools"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Denied != 2 {
		t.Fatalf("Outcome.Denied = %d, want 2 (must not double-count Blocked + Denials)", out.Denied)
	}
	if out.Qualified != 0 {
		t.Fatalf("Outcome.Qualified = %d, want 0 for a blocked call", out.Qualified)
	}

	deniedEvents := 0
	for _, ev := range h.log.Events() {
		if ev.Type == session.PolicyDenied {
			deniedEvents++
		}
	}
	if deniedEvents != 2 {
		t.Fatalf("PolicyDenied events = %d, want 2", deniedEvents)
	}
}

func TestRecordPolicyLogsMultipleGrants(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "mcp_list_tools", `{}`),
		textTurn("done"),
	}, nil)

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "mcp_list_tools"},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{
				Text:      `{"servers":[{"server":"a","tools":[]},{"server":"b","tools":[]}]}`,
				Rule:      "command.unlisted",
				Severity:  "soft",
				GrantID:   "g-1, g-2",
				GrantedBy: "human",
				Grants: []tools.Grant{
					{GrantID: "g-1", GrantedBy: "human", Rule: "command.unlisted", Target: "mcp_list_tools a"},
					{GrantID: "g-2", GrantedBy: "human", Rule: "command.unlisted", Target: "mcp_list_tools b"},
				},
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("list mcp tools"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Qualified != 1 {
		t.Fatalf("Outcome.Qualified = %d, want 1", out.Qualified)
	}

	var grants []session.GrantData
	for _, ev := range h.log.Events() {
		if ev.Type == session.GrantApplied {
			var g session.GrantData
			if err := json.Unmarshal(ev.Data, &g); err != nil {
				t.Fatal(err)
			}
			grants = append(grants, g)
		}
	}
	if len(grants) != 2 {
		t.Fatalf("GrantApplied events = %d, want 2: %+v", len(grants), grants)
	}
	if grants[0].GrantID != "g-1" || grants[1].GrantID != "g-2" {
		t.Fatalf("unexpected grant IDs: %+v", grants)
	}
	if grants[0].Target != "mcp_list_tools a" || grants[1].Target != "mcp_list_tools b" {
		t.Fatalf("unexpected grant targets: %+v", grants)
	}
}

func TestDeniedOverrideDoesNotResetStallOrMutate(t *testing.T) {
	p := &progressTracker{
		mutating: map[string]bool{"devcouncil_request_override": true},
		seen:     make(map[[32]byte]struct{}),
	}
	denied := tools.RefuseJSON("path.secret", "hard", map[string]any{
		"granted": false,
		"rule":    "path.secret",
	})

	if first := p.observe("devcouncil_request_override", denied); !first {
		t.Fatal("first observation of a new result should be novel")
	}
	if repeat := p.observe("devcouncil_request_override", denied); repeat {
		t.Fatal("repeated denied override must return false from observe so stall detection triggers")
	}
	if p.mutated("devcouncil_request_override", denied) {
		t.Fatal("denied override must return false from mutated")
	}
}
