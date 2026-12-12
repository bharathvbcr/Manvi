package agent

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestDeniedOverrideDoesNotCountAsProgressOrMutation verifies that a denied
// devcouncil_request_override result (IsError: true, Blocked: true) does not
// mark the turn as mutated and does not reset stall tracking when repeated.
func TestDeniedOverrideDoesNotCountAsProgressOrMutation(t *testing.T) {
	reg := tools.NewRegistry(bus.New())
	if err := reg.Register(tools.Tool{
		Schema:  llm.ToolSchema{Name: "devcouncil_request_override"},
		Handler: func(context.Context, tools.Call) tools.Result { return tools.Result{} },
	}); err != nil {
		t.Fatal(err)
	}
	tracker := newProgressTracker(reg)
	denied := tools.Result{
		Text:     `{"error":"hard rule","granted":false,"rule":"path.secret","severity":"hard","suggested_action":"never grantable"}`,
		IsError:  true,
		Blocked:  true,
		Rule:     "path.secret",
		Severity: "hard",
	}

	if tracker.mutated("devcouncil_request_override", denied) {
		t.Fatal("denied devcouncil_request_override must not count as a mutation")
	}
	// First observation is novel (seen for the first time); repeating the exact
	// same denied override must not count as progress even though the tool is mutating.
	_ = tracker.observe("devcouncil_request_override", denied)
	if tracker.observe("devcouncil_request_override", denied) {
		t.Fatal("repeated denied devcouncil_request_override must not count as progress")
	}
}
