package tui

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// TestANoticeCarryingAModelMovesTheStatusBar. A provider switched mid-session
// (/use, /flags set llm.provider.default) is announced by a notice; the chip
// that names the model has to move with it rather than wait for a session
// banner that a running session never gets again.
func TestANoticeCarryingAModelMovesTheStatusBar(t *testing.T) {
	v := NewAgentView("S1", "session S1")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "dev", Model: "claude-sonnet-5-5"})
	v.Apply(ui.Event{Kind: ui.KindNotice, Text: "llm.provider.default is now local", Model: "qwen3:0.6b"})
	if v.Status.Model != "qwen3:0.6b" {
		t.Fatalf("status model = %q after the switch notice, want qwen3:0.6b", v.Status.Model)
	}
	v.Apply(ui.Event{Kind: ui.KindNotice, Text: "an unrelated notice"})
	if v.Status.Model != "qwen3:0.6b" {
		t.Fatalf("a notice with no model cleared the chip: %q", v.Status.Model)
	}
}

// TestAToolResultCarryingAModelMovesTheStatusBar verifies that a single
// KindToolResult confirmation in the originating session updates Model,
// Posture, and Weakened without needing a separate KindNotice, and that a
// KindToolResult with no model leaves the status model intact.
func TestAToolResultCarryingAModelMovesTheStatusBar(t *testing.T) {
	v := NewAgentView("S1", "session S1")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "strict", Model: "claude-sonnet-5-5"})
	v.Apply(ui.Event{
		Kind:     ui.KindToolResult,
		Tool:     "/use",
		Text:     "manvi runs on local: local (from user config)",
		Posture:  "yolo",
		Weakened: []string{"harness.posture=yolo (override)"},
		Model:    "qwen3:0.6b",
	})
	if v.Status.Model != "qwen3:0.6b" {
		t.Fatalf("status model = %q after KindToolResult, want qwen3:0.6b", v.Status.Model)
	}
	if v.Status.Posture != "yolo" {
		t.Fatalf("status posture = %q after KindToolResult, want yolo", v.Status.Posture)
	}
	if len(v.Status.Weakened) != 1 || v.Status.Weakened[0] != "harness.posture=yolo (override)" {
		t.Fatalf("status weakened = %v after KindToolResult", v.Status.Weakened)
	}
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "/flags", Text: "table"})
	if v.Status.Model != "qwen3:0.6b" {
		t.Fatalf("a tool result with no model cleared the chip: %q", v.Status.Model)
	}
}
