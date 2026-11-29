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
