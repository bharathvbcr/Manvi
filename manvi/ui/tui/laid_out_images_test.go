package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// drawPlacements draws a and checks that each picture lies on its own
// half-blocks and on nothing else.
func drawPlacements(t *testing.T, a *App) []render.ImagePlacement {
	t.Helper()
	buf := render.NewBuffer(80, 30)
	a.Draw(buf)
	for _, p := range buf.Images() {
		for y := p.Y; y < p.Y+p.Rows; y++ {
			for x := p.X; x < p.X+p.Cols; x++ {
				if r := buf.Cell(x, y).R; r != '▀' {
					t.Fatalf("placement %+v covers %q at %d,%d, not its half-blocks", p.Rect(), r, x, y)
				}
			}
		}
	}
	return buf.Images()
}

// A paragraph said before a tool call collapses to one row, which has no
// picture in it, so none may stay behind over the text that follows.
func TestCollapsedProgressLeavesNoPicture(t *testing.T) {
	th := colourTheme(render.GraphicsKitty)
	th.WorkspaceRoot = t.TempDir()
	if err := os.WriteFile(filepath.Join(th.WorkspaceRoot, "d.png"), makeMultimodalTestPNG(t, 24, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	a := NewApp(th, &stubHost{})
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("no session")
	}
	v.Scroll.StackWork = true
	v.Apply(ui.Event{Kind: ui.KindText, Text: strings.Repeat("Some words on what comes next. ", 8) + "Here is the diagram. ![a](d.png)\n"})
	if got := drawPlacements(t, a); len(got) != 1 {
		t.Fatalf("%d placements before the call, want 1", len(got))
	}
	v.Apply(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", CallID: "1", Arguments: json.RawMessage(`{"path":"a.go"}`)})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "read_file", CallID: "1", Text: "x"})
	v.Apply(ui.Event{Kind: ui.KindText, Text: "The build passes.\n\nAll the tests pass too.\n\nNothing else is left to do."})
	if got := drawPlacements(t, a); len(got) != 0 {
		t.Fatalf("%d placements for a paragraph drawn as one row", len(got))
	}
}

// The rows of a whole command stand in for its one-row label, and move the
// picture under them down.
func TestPictureUnderAMultiLineCommand(t *testing.T) {
	a := NewApp(colourTheme(render.GraphicsKitty), &stubHost{})
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("no session")
	}
	v.Scroll.StackWork = true
	v.Apply(ui.Event{Kind: ui.KindToolStart, Tool: "exec_command", CallID: "1", Arguments: json.RawMessage(`{"command":"echo a\necho b\necho c"}`)})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "exec_command", CallID: "1", Text: "shot", Images: []ui.ImageAttachment{
		{MediaType: "image/png", Width: 24, Height: 8, Data: makeMultimodalTestPNG(t, 24, 8)},
	}})
	if got := drawPlacements(t, a); len(got) != 1 {
		t.Fatalf("%d placements, want 1", len(got))
	}
}
