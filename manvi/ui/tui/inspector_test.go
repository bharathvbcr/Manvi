package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestFileLinkURLRelativePathWithWorkspaceRoot(t *testing.T) {
	wsRoot := filepath.Join(t.TempDir(), "repo")
	wantClean := filepath.ToSlash(filepath.Clean(filepath.Join(wsRoot, "pkg", "foo.go")))
	if vol := filepath.VolumeName(wsRoot); len(vol) == 2 && vol[1] == ':' {
		wantClean = "/" + wantClean
	}
	wantURL := "file://" + wantClean

	if got := fileLinkURL("pkg/foo.go", wsRoot); got != wantURL {
		t.Fatalf("fileLinkURL(relative, wsRoot) = %q, want %q", got, wantURL)
	}
	if got := fileLinkURL("./pkg/../pkg/foo.go", wsRoot); got != wantURL {
		t.Fatalf("fileLinkURL(dirty relative, wsRoot) = %q, want %q", got, wantURL)
	}
	// Empty workspace root still refuses relative paths.
	if got := fileLinkURL("pkg/foo.go", ""); got != "" {
		t.Fatalf("fileLinkURL(relative, \"\") = %q, want empty", got)
	}
	// URL schemes, UNC prefixes, and control characters remain rejected even when workspaceRoot is set.
	for _, bad := range []string{
		"file://host/share",
		"https://example.com/a.go",
		"javascript:alert(1)",
		"//host/share/a.go",
		`\\host\share\a.go`,
		"pkg/bad\x1bfile.go",
		string([]byte{0xff, 0xfe}),
	} {
		if got := fileLinkURL(bad, wsRoot); got != "" {
			t.Fatalf("fileLinkURL(%q, wsRoot) = %q, want empty (refused)", bad, got)
		}
	}

	// Verify Diffs tab emits an OSC 8 file:// hyperlink for a relative edit path using Status.WorkspaceRoot.
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{
		Kind:          ui.KindSessionStart,
		Posture:       "strict",
		WorkspaceRoot: wsRoot,
	})
	args, _ := json.Marshal(map[string]any{
		"path":                "pkg/foo.go",
		"target_content":      "old",
		"replacement_content": "new",
	})
	v.Apply(ui.Event{Kind: ui.KindToolStart, CallID: "c1", Tool: "patch_file", Arguments: args})
	v.Apply(ui.Event{Kind: ui.KindToolResult, CallID: "c1", Tool: "patch_file", Text: "ok"})

	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabDiffs
	p := render.NewPainter(70, 20, render.TrueColor)
	ins.Draw(p.Buffer(), render.Rect{X: 0, Y: 0, W: 70, H: 20}, Dark(), v, true)

	var wire bytes.Buffer
	if err := p.Flush(&wire, render.Cursor{}); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if !strings.Contains(wire.String(), "\x1b]8;;"+wantURL+"\x1b\\") {
		t.Fatalf("Diffs tab did not emit OSC 8 file:// link %q for relative path:\n%q", wantURL, wire.String())
	}
}

func TestInspectorOverflowIndicators(t *testing.T) {
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "strict"})

	// Add 6 file edits (> 4 header cap) with a long diff body (> viewport height).
	var longOld, longNew strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&longOld, "line %d before\n", i)
		fmt.Fprintf(&longNew, "line %d after\n", i)
	}
	for i := 1; i <= 6; i++ {
		args, _ := json.Marshal(map[string]any{
			"path":                fmt.Sprintf("file_%d.go", i),
			"target_content":      longOld.String(),
			"replacement_content": longNew.String(),
		})
		cid := fmt.Sprintf("c%d", i)
		v.Apply(ui.Event{Kind: ui.KindToolStart, CallID: cid, Tool: "patch_file", Arguments: args})
		v.Apply(ui.Event{Kind: ui.KindToolResult, CallID: cid, Tool: "patch_file", Text: "ok"})
	}

	th := Dark()
	th.Unicode = true
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabDiffs
	drawRect := render.Rect{X: 0, Y: 0, W: 60, H: 18}
	buf := render.NewBuffer(60, 18)
	ins.Draw(buf, drawRect, th, v, true)

	frame := rectString(buf, drawRect)
	if !strings.Contains(frame, "+2 more") {
		t.Errorf("drawDiffsTab with 6 edits missing '+2 more' overflow indicator:\n%s", frame)
	}
	if !strings.Contains(frame, "┃") {
		t.Errorf("drawDiffsTab with overflowing diff body missing right-edge scrollbar thumb:\n%s", frame)
	}

	// Directly verify drawLines paints a right-edge scrollbar when len(lines) > r.H and omits it when not.
	shortLines := []render.Line{
		render.Styled("one", th.Base()),
		render.Styled("two", th.Base()),
	}
	bufShort := render.NewBuffer(20, 5)
	ins.drawLines(bufShort, render.Rect{X: 0, Y: 0, W: 20, H: 5}, th, shortLines, 0)
	for y := 0; y < 5; y++ {
		if bufShort.Cell(19, y).R == '┃' {
			t.Fatalf("drawLines drew scrollbar when content fit viewport")
		}
	}

	tallLines := make([]render.Line, 20)
	for i := range tallLines {
		tallLines[i] = render.Styled(fmt.Sprintf("row %d", i+1), th.Base())
	}
	bufTall := render.NewBuffer(20, 5)
	ins.drawLines(bufTall, render.Rect{X: 0, Y: 0, W: 20, H: 5}, th, tallLines, 0)
	foundThumb := false
	for y := 0; y < 5; y++ {
		if bufTall.Cell(19, y).R == '┃' {
			foundThumb = true
			break
		}
	}
	if !foundThumb {
		t.Fatal("drawLines did not paint right-edge scrollbar thumb when len(lines) > r.H")
	}
}
