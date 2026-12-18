package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestRunSummaryEventContractAndJSONSink(t *testing.T) {
	log := session.NewLog()
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c1", Text: "ok", IsError: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c2", Text: "boom", IsError: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.ToolResult, session.ToolResultData{ToolCallID: "c3", Text: "denied", IsError: true}); err != nil {
		t.Fatal(err)
	}

	toolErrors := countTurnToolErrors(log.Events())
	if toolErrors != 2 {
		t.Fatalf("countTurnToolErrors = %d, want 2", toolErrors)
	}

	own := devcouncil.SubAgentUsage{
		Model:         "anthropic/claude-sonnet-4-6",
		InputTokens:   300,
		OutputTokens:  75,
		CostNanoUSD:   9_000_000,
		UnpricedSteps: 0,
	}
	delegated := []devcouncil.SubAgentUsage{{
		Model:         "anthropic/claude-haiku-4-5",
		InputTokens:   120,
		OutputTokens:  20,
		CostNanoUSD:   3_000_000,
		UnpricedSteps: 1,
	}}
	usageEv := usageEvent(own, delegated)
	outcome := agent.Outcome{Steps: 4, ToolCalls: 3}

	summary := runSummaryEvent(outcome, toolErrors, usageEv, "anthropic/claude-sonnet-4-6")

	var buf bytes.Buffer
	sink := ui.NewJSONSink(&buf, nil)
	sink.Emit(summary)

	line := strings.TrimSpace(buf.String())
	var got ui.Event
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("unmarshal run.summary: %v\nline: %s", err, line)
	}
	if got.Kind != ui.KindRunSummary {
		t.Errorf("Kind = %q, want %q", got.Kind, ui.KindRunSummary)
	}
	if !got.Kind.WireOnly() {
		t.Errorf("KindRunSummary must be WireOnly()")
	}
	if got.SchemaVersion != ui.RunSummarySchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", got.SchemaVersion, ui.RunSummarySchemaVersion)
	}
	if got.Steps != 4 {
		t.Errorf("Steps = %d, want 4", got.Steps)
	}
	if got.ToolCalls != 3 {
		t.Errorf("ToolCalls = %d, want 3", got.ToolCalls)
	}
	if got.ToolErrors != 2 {
		t.Errorf("ToolErrors = %d, want 2", got.ToolErrors)
	}
	if got.InputTokens != 420 {
		t.Errorf("InputTokens = %d, want 420", got.InputTokens)
	}
	if got.OutputTokens != 95 {
		t.Errorf("OutputTokens = %d, want 95", got.OutputTokens)
	}
	if got.CostNanoUSD != 12_000_000 {
		t.Errorf("CostNanoUSD = %d, want 12000000", got.CostNanoUSD)
	}
	if got.UnpricedSteps != 1 {
		t.Errorf("UnpricedSteps = %d, want 1", got.UnpricedSteps)
	}
	if got.Model != "anthropic/claude-sonnet-4-6" {
		t.Errorf("Model = %q, want anthropic/claude-sonnet-4-6", got.Model)
	}
}
