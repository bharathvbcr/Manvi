package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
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
	hazardous := []string{
		"file://host/share",
		"file:////host/share/a.go",
		"https://example.com/a.go",
		"javascript:alert(1)",
		"//host/share/a.go",
		`\\host\share\a.go`,
		`/\host/share/a.go`,
		`\/host\share\a.go`,
		`\\?\UNC\host\share\a.go`,
		`\\.\pipe\foo`,
		`\??\C:\a.go`,
		"C:foo.go",
		"pkg/bad\x1bfile.go",
		string([]byte{0xff, 0xfe}),
	}
	// A Windows device name is an ordinary file name on every other host.
	deviceNamed := []string{"CON", "pkg/NUL.go"}
	if runtime.GOOS == "windows" {
		hazardous = append(hazardous, deviceNamed...)
	} else {
		for _, name := range deviceNamed {
			want := "file://" + filepath.ToSlash(filepath.Join(wsRoot, filepath.FromSlash(name)))
			if got := fileLinkURL(name, wsRoot); got != want {
				t.Errorf("fileLinkURL(%q, wsRoot) = %q, want %q", name, got, want)
			}
		}
	}
	for _, bad := range hazardous {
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

func TestInspectorThinkEmptyStateAndNoInlineCopyButtons(t *testing.T) {
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "strict"})

	th := Dark()
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabThink

	drawRect := render.Rect{X: 0, Y: 0, W: 64, H: 14}
	buf := render.NewBuffer(64, 14)
	ins.Draw(buf, drawRect, th, v, true)
	emptyFrame := rectString(buf, drawRect)
	if !strings.Contains(emptyFrame, "No thinking trace in this session yet.") {
		t.Fatalf("TabThink empty state missing expected message:\n%s", emptyFrame)
	}
	if strings.Contains(emptyFrame, "Reasoning streams here automatically as turns run.") {
		t.Fatalf("TabThink empty state should be collapsed to one line:\n%s", emptyFrame)
	}

	// With a reasoning entry, TabThink keeps step controls but omits the inline [y] button.
	v.Apply(ui.Event{Kind: ui.KindReasoning, Text: "step one reasoning"})
	buf2 := render.NewBuffer(64, 14)
	ins.Draw(buf2, drawRect, th, v, true)
	thinkFrame := rectString(buf2, drawRect)
	if strings.Contains(thinkFrame, "[y]") {
		t.Fatalf("TabThink should not render inline [y] copy button:\n%s", thinkFrame)
	}
	if ins.prevBtn.Empty() || ins.nextBtn.Empty() {
		t.Fatalf("TabThink lost prev/next step buttons: prev=%+v next=%+v", ins.prevBtn, ins.nextBtn)
	}
}

func TestInspectorDiffsSingleFullFileWriteLabelAndNoInlineCopyButton(t *testing.T) {
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "strict"})

	writeArgs, _ := json.Marshal(map[string]any{
		"path":    "brand_new.go",
		"content": "package main\n\nfunc main() {}\n",
	})
	v.Apply(ui.Event{Kind: ui.KindToolStart, CallID: "w1", Tool: "write_file", Arguments: writeArgs})
	v.Apply(ui.Event{Kind: ui.KindToolResult, CallID: "w1", Tool: "write_file", Text: "ok"})

	th := Dark()
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabDiffs

	drawRect := render.Rect{X: 0, Y: 0, W: 70, H: 18}
	buf := render.NewBuffer(70, 18)
	ins.Draw(buf, drawRect, th, v, true)
	frame := rectString(buf, drawRect)

	if strings.Contains(frame, "[y] copy diff") {
		t.Fatalf("TabDiffs should not render inline [y] copy diff button:\n%s", frame)
	}
	if count := strings.Count(strings.ToLower(frame), "full-file write"); count != 1 {
		t.Fatalf("TabDiffs rendered full-file write label %d times, want 1:\n%s", count, frame)
	}
	if !strings.Contains(frame, "Full-file write") {
		t.Fatalf("TabDiffs missing cachedDiffLines full-file write notice:\n%s", frame)
	}
	if strings.Contains(frame, "─ diff ") || strings.Contains(frame, "- diff ") {
		t.Fatalf("TabDiffs should not repeat hairline diff header:\n%s", frame)
	}
}

func TestInspectorDiffsConsolidatesModeLabelAndSuppressesRepeatedHeader(t *testing.T) {
	v := NewAgentView("S1", "session")
	v.Apply(ui.Event{Kind: ui.KindSessionStart, Posture: "strict"})

	patchArgs, _ := json.Marshal(map[string]any{
		"path":                "pkg/foo.go",
		"target_content":      "oldVal := 1\n",
		"replacement_content": "newVal := 2\n",
	})
	v.Apply(ui.Event{Kind: ui.KindToolStart, CallID: "p1", Tool: "patch_file", Arguments: patchArgs})
	v.Apply(ui.Event{Kind: ui.KindToolResult, CallID: "p1", Tool: "patch_file", Text: "ok"})

	th := Dark()
	th.Unicode = true
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabDiffs

	drawRect := render.Rect{X: 0, Y: 0, W: 70, H: 18}
	buf := render.NewBuffer(70, 18)
	ins.Draw(buf, drawRect, th, v, true)
	frame := rectString(buf, drawRect)

	if strings.Contains(frame, "─ diff ") {
		t.Fatalf("TabDiffs repeated diff header rule:\n%s", frame)
	}
	// Mode label ("snippet lines") should be consolidated onto the selected file row,
	// not rendered on its own standalone line.
	foundConsolidated := false
	for _, row := range strings.Split(frame, "\n") {
		trimmed := strings.TrimSpace(row)
		if trimmed == "snippet lines" {
			t.Fatalf("TabDiffs still renders standalone mode label row:\n%s", frame)
		}
		if strings.Contains(row, "pkg/foo.go") && strings.Contains(row, "snippet lines") {
			foundConsolidated = true
		}
	}
	if !foundConsolidated {
		t.Fatalf("TabDiffs did not consolidate 'snippet lines' into selected file row:\n%s", frame)
	}
	if !strings.Contains(frame, "- oldVal := 1") || !strings.Contains(frame, "+ newVal := 2") {
		t.Fatalf("TabDiffs missing diff body lines:\n%s", frame)
	}
}
