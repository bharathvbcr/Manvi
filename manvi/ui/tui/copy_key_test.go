package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestCopyKeySaysWhenThereIsNothingToCopy(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the test app has no current session")
	}
	v.Scroll.Append(toolStartEvent("shell", "p1", map[string]any{"command": "mkdir -p out"}))
	v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Tool: "shell", CallID: "p1"})
	screen(a, 100, 30)
	v.Focus = CtxScrollback
	v.Scroll.selected = 1
	if fx := key(a, "y"); len(fx) != 0 {
		t.Fatalf("y copied %#v", fx)
	}
	if n, status := a.Notice(); !strings.Contains(n, "Alt+X") || status != StatusWarn {
		t.Errorf("notice = %q (%v), want one that names Alt+X for the command", n, status)
	}
}

func TestInspectorCopyKeySaysWhenThereIsNothingToCopy(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	if v == nil || v.Inspector == nil {
		t.Fatal("the test app has no inspector")
	}
	v.Inspector.SetTab(TabThink)
	v.Inspector.Open = true
	v.Focus = CtxInspector
	screen(a, 140, 30)
	if fx := key(a, "y"); len(fx) != 0 {
		t.Fatalf("y copied %#v", fx)
	}
	if n, _ := a.Notice(); !strings.Contains(n, "nothing to copy") {
		t.Errorf("notice = %q", n)
	}
}
