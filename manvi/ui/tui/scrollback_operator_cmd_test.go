package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func scrollbackText(s *Scrollback) string {
	buf := render.NewBuffer(90, 40)
	s.Draw(buf, render.Rect{X: 0, Y: 0, W: 90, H: 40}, Dark(), true)
	return bufferText(buf)
}

const doctorOut = "doctor-line-1\ndoctor-line-2\ndoctor-line-3\n"

// An operator-typed command's output is what they asked to see.
func TestOperatorCommandResultOpensUnfolded(t *testing.T) {
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "/doctor", Text: doctorOut})
	res := s.entries[len(s.entries)-1]
	if res.Folded {
		t.Fatal("the /doctor result opened folded")
	}
	if !res.Foldable {
		t.Fatal("the /doctor result lost its fold affordance")
	}
	if text := scrollbackText(s); !strings.Contains(text, "doctor-line-3") {
		t.Fatalf("rows do not show the output:\n%s", text)
	}
}

func TestAgentToolResultStillOpensFolded(t *testing.T) {
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: doctorOut})
	if !s.entries[len(s.entries)-1].Folded {
		t.Fatal("an agent tool result opened unfolded")
	}
}

// In stacked mode a command run between agent work must not be swallowed by
// the capsule around it.
func TestOperatorCommandResultVisibleInStackedMode(t *testing.T) {
	s := NewScrollback()
	s.StackWork = true
	s.Append(ui.Event{Kind: ui.KindReasoning, Text: "thinking"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", Text: "x\ny\n"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Tool: "/doctor", Text: doctorOut})
	if text := scrollbackText(s); !strings.Contains(text, "doctor-line-3") {
		t.Fatalf("stacked mode hid the command output:\n%s", text)
	}
}
