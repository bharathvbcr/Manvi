package tui

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

type fileViewTestHost struct {
	stubHost
	files     map[string]FileReadResult
	fileErrs  map[string]error
	artifacts map[string]FileReadResult
	artErrs   map[string]error
	fileList  []string
}

func (h *fileViewTestHost) Files(query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []string
	for _, f := range h.fileList {
		if q == "" || strings.Contains(strings.ToLower(f), q) {
			out = append(out, f)
		}
	}
	return out
}

func (h *fileViewTestHost) ReadWorkspaceFile(path string, _ int64) (FileReadResult, error) {
	if err, ok := h.fileErrs[path]; ok {
		return FileReadResult{}, err
	}
	if res, ok := h.files[path]; ok {
		return res, nil
	}
	return FileReadResult{}, fmt.Errorf("not found: %s", path)
}

func (h *fileViewTestHost) ReadArtifact(name string, _ int64) (FileReadResult, error) {
	if err, ok := h.artErrs[name]; ok {
		return FileReadResult{}, err
	}
	if res, ok := h.artifacts[name]; ok {
		return res, nil
	}
	return FileReadResult{}, fmt.Errorf("artifact not found: %s", name)
}

func newFileViewTestApp(t *testing.T, h *fileViewTestHost) *App {
	t.Helper()
	a := NewApp(Dark(), h)
	a.Dispatch(ActionResize{W: 120, H: 36})
	if v := a.AddSession("S1", "session one"); v == nil {
		t.Fatal("AddSession returned nil")
	}
	return a
}

func mustCurrentView(t *testing.T, a *App) *AgentView {
	t.Helper()
	v := a.Current()
	if v == nil {
		t.Fatal("App.Current returned nil")
	}
	return v
}

func mustFileView(t *testing.T, a *App) *FileViewState {
	t.Helper()
	if a.overlay == nil || a.overlay.Kind != OverlayFileView {
		t.Fatalf("expected OverlayFileView, got %v (notice=%q)", a.overlay, a.notice)
	}
	fv := a.overlay.FileView()
	if fv == nil {
		t.Fatal("OverlayFileView has nil FileViewState")
	}
	return fv
}

func renderAppText(a *App, w, h int) (*render.Buffer, string) {
	buf := render.NewBuffer(w, h)
	a.Draw(buf)
	var b strings.Builder
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r := buf.Cell(x, y).R
			if r == 0 {
				r = ' '
			}
			b.WriteRune(r)
		}
		b.WriteByte('\n')
	}
	return buf, b.String()
}

func makeNumberedGoSource(n int) string {
	var b strings.Builder
	b.WriteString("package demo\n")
	b.WriteString("// target comment alpha\n")
	for i := 3; i <= n; i++ {
		fmt.Fprintf(&b, "func fn%02d() string { return \"value-%02d-long-horizontal-token-XYZ\" }\n", i, i)
	}
	return b.String()
}

func TestFileViewSlashCommandAndLineJump(t *testing.T) {
	src := makeNumberedGoSource(60)
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"manvi/ui/tui/overlay.go": {
				Path:    "manvi/ui/tui/overlay.go",
				Content: src,
				Size:    int64(len(src)),
			},
		},
	}
	a := newFileViewTestApp(t, h)

	// Open via /view PATH:LINE.
	a.Current().Prompt.SetValue("/view manvi/ui/tui/overlay.go:42")
	a.Dispatch(ActionKey{Binding: "enter"})

	fv := mustFileView(t, a)
	if fv.cursor != 41 {
		t.Fatalf("cursor = %d, want 41 (line 42)", fv.cursor)
	}
	if fv.Lang != "go" {
		t.Fatalf("Lang = %q, want go", fv.Lang)
	}

	buf, frame := renderAppText(a, 120, 36)
	for _, want := range []string{"manvi/ui/tui/overlay.go", "go", "42", "fn42"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("rendered OverlayFileView missing %q:\n%s", want, frame)
		}
	}

	// Verify lexical syntax highlighting colored the `func` keyword with th.Info + Bold.
	foundKeyword := false
	for y := 0; y < buf.H; y++ {
		for x := 0; x+4 < buf.W; x++ {
			if buf.Cell(x, y).R == 'f' && buf.Cell(x+1, y).R == 'u' &&
				buf.Cell(x+2, y).R == 'n' && buf.Cell(x+3, y).R == 'c' {
				st := buf.Cell(x, y).Style
				if st.Fg == a.Theme.Info && st.Attrs&render.Bold != 0 {
					foundKeyword = true
					break
				}
			}
		}
		if foundKeyword {
			break
		}
	}
	if !foundKeyword {
		t.Fatal("expected Go keyword 'func' to be syntax-highlighted with Theme.Info+Bold")
	}

	// Dismiss with Esc, then reopen via /open alias.
	a.Dispatch(ActionKey{Binding: "esc"})
	if a.overlay != nil {
		t.Fatal("expected Esc to dismiss OverlayFileView")
	}
	a.Current().Prompt.SetValue("/open manvi/ui/tui/overlay.go")
	a.Dispatch(ActionKey{Binding: "enter"})
	fv = mustFileView(t, a)
	if fv.cursor != 0 {
		t.Fatalf("expected cursor 0 when line omitted, got %d", fv.cursor)
	}
}

func TestFileViewSlashCompletion(t *testing.T) {
	h := &fileViewTestHost{
		fileList: []string{"manvi/ui/tui/overlay.go", "manvi/ui/tui/commands.go"},
		files: map[string]FileReadResult{
			"manvi/ui/tui/overlay.go": {
				Path:    "manvi/ui/tui/overlay.go",
				Content: "package tui\n",
				Size:    12,
			},
		},
	}
	a := newFileViewTestApp(t, h)

	for _, r := range "/view over" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatalf("expected OverlayComplete for /view arg, got %v", a.overlay)
	}
	item, ok := a.overlay.Selected()
	if !ok || item.Value != "manvi/ui/tui/overlay.go" {
		t.Fatalf("expected overlay.go completion, got %+v (ok=%v)", item, ok)
	}

	// Tab completes into prompt without submitting so operator can append :LINE.
	a.Dispatch(ActionKey{Binding: "tab"})
	if a.overlay != nil {
		t.Fatalf("expected Tab to close completion dropdown, got %v", a.overlay.Kind)
	}
	if got := a.Current().Prompt.Value(); got != "/view manvi/ui/tui/overlay.go " {
		t.Fatalf("prompt after Tab = %q, want %q", got, "/view manvi/ui/tui/overlay.go ")
	}

	// Enter on a completion directly opens OverlayFileView.
	a.Current().Prompt.Clear()
	for _, r := range "/view over" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	a.Dispatch(ActionKey{Binding: "enter"})
	if a.overlay == nil || a.overlay.Kind != OverlayFileView {
		t.Fatalf("expected Enter on /view completion to open OverlayFileView, got %v", a.overlay)
	}
}

func TestFileViewNavigationSearchJumpCopyDismiss(t *testing.T) {
	src := makeNumberedGoSource(80)
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"demo.go": {Path: "demo.go", Content: src, Size: int64(len(src))},
		},
	}
	a := newFileViewTestApp(t, h)
	a.Current().Prompt.SetValue("/view demo.go")
	a.Dispatch(ActionKey{Binding: "enter"})
	renderAppText(a, 100, 24)

	fv := mustFileView(t, a)

	// Vertical navigation.
	a.Dispatch(ActionRune{Runes: []rune{'j'}})
	if fv.cursor != 1 {
		t.Fatalf("after j: cursor=%d, want 1", fv.cursor)
	}
	a.Dispatch(ActionRune{Runes: []rune{'k'}})
	if fv.cursor != 0 {
		t.Fatalf("after k: cursor=%d, want 0", fv.cursor)
	}
	a.Dispatch(ActionKey{Binding: "pgdn"})
	if fv.cursor == 0 {
		t.Fatal("expected pgdn to advance cursor")
	}
	afterPgDn := fv.cursor
	a.Dispatch(ActionKey{Binding: "pgup"})
	if fv.cursor >= afterPgDn {
		t.Fatalf("expected pgup to move up from %d, got %d", afterPgDn, fv.cursor)
	}
	a.Dispatch(ActionKey{Binding: "ctrl+d"})
	afterHalf := fv.cursor
	if afterHalf == 0 {
		t.Fatal("expected ctrl+d to advance cursor")
	}
	a.Dispatch(ActionKey{Binding: "ctrl+u"})
	if fv.cursor >= afterHalf {
		t.Fatalf("expected ctrl+u to move up from %d, got %d", afterHalf, fv.cursor)
	}
	a.Dispatch(ActionRune{Runes: []rune{'G'}})
	if fv.cursor != len(fv.lines)-1 {
		t.Fatalf("after G: cursor=%d, want %d", fv.cursor, len(fv.lines)-1)
	}
	a.Dispatch(ActionRune{Runes: []rune{'g'}})
	if fv.cursor != 0 {
		t.Fatalf("after g: cursor=%d, want 0", fv.cursor)
	}

	// Horizontal pan.
	a.Dispatch(ActionRune{Runes: []rune{'l'}})
	if fv.colOffset != 4 {
		t.Fatalf("after l: colOffset=%d, want 4", fv.colOffset)
	}
	a.Dispatch(ActionKey{Binding: "right"})
	if fv.colOffset != 8 {
		t.Fatalf("after right: colOffset=%d, want 8", fv.colOffset)
	}
	a.Dispatch(ActionRune{Runes: []rune{'h'}})
	if fv.colOffset != 4 {
		t.Fatalf("after h: colOffset=%d, want 4", fv.colOffset)
	}
	a.Dispatch(ActionKey{Binding: "left"})
	if fv.colOffset != 0 {
		t.Fatalf("after left: colOffset=%d, want 0", fv.colOffset)
	}

	// `/` incremental case-insensitive search + n/N stepping.
	a.Dispatch(ActionRune{Runes: []rune{'/'}})
	for _, r := range "VALUE-15" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	if len(fv.matches) != 1 || fv.matches[0].line != 14 {
		t.Fatalf("incremental search for VALUE-15 got %+v, want line 14", fv.matches)
	}
	// Esc closes search prompt without dismissing viewer.
	a.Dispatch(ActionKey{Binding: "esc"})
	if a.overlay == nil || fv.mode != fileViewNormal {
		t.Fatal("expected Esc in search prompt to return to viewer normal mode")
	}

	// Search for a token that appears on multiple lines, commit with Enter, step with n/N.
	a.Dispatch(ActionRune{Runes: []rune{'/'}})
	a.Dispatch(ActionKey{Binding: "ctrl+u"})
	for _, r := range "xyz" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	a.Dispatch(ActionKey{Binding: "enter"})
	if len(fv.matches) < 2 {
		t.Fatalf("expected multiple matches for xyz, got %d", len(fv.matches))
	}
	firstIdx := fv.matchIdx
	a.Dispatch(ActionRune{Runes: []rune{'n'}})
	if fv.matchIdx != (firstIdx+1)%len(fv.matches) {
		t.Fatalf("after n: matchIdx=%d, want %d", fv.matchIdx, (firstIdx+1)%len(fv.matches))
	}
	a.Dispatch(ActionRune{Runes: []rune{'N'}})
	if fv.matchIdx != firstIdx {
		t.Fatalf("after N: matchIdx=%d, want %d", fv.matchIdx, firstIdx)
	}

	// `:` jump-to-line prompt.
	a.Dispatch(ActionRune{Runes: []rune{':'}})
	for _, r := range "30" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	a.Dispatch(ActionKey{Binding: "enter"})
	if fv.cursor != 29 {
		t.Fatalf("after :30: cursor=%d, want 29", fv.cursor)
	}

	// `y` copies current line via EffectCopy. Neither key says it is copied: a
	// clipboard may refuse, and only ActionCopyResult knows.
	a.notice = ""
	fx := a.Dispatch(ActionRune{Runes: []rune{'y'}})
	if len(fx) != 1 {
		t.Fatalf("expected 1 EffectCopy from y, got %v", fx)
	}
	cp, ok := fx[0].(EffectCopy)
	if !ok || !strings.Contains(cp.Text, "fn30") || cp.Label != "line 30" || a.notice != "" {
		t.Fatalf("unexpected EffectCopy payload: %+v, notice %q", fx[0], a.notice)
	}

	// `Y` copies full file via EffectCopy.
	fx = a.Dispatch(ActionRune{Runes: []rune{'Y'}})
	if len(fx) != 1 {
		t.Fatalf("expected 1 EffectCopy from Y, got %v", fx)
	}
	cp, ok = fx[0].(EffectCopy)
	if !ok || !strings.Contains(cp.Text, "package demo") || !strings.Contains(cp.Text, "fn80") || cp.Label != fv.Path || a.notice != "" {
		t.Fatalf("unexpected full-file EffectCopy payload length=%d label=%q, notice %q", len(cp.Text), cp.Label, a.notice)
	}

	// Mouse wheel scrolls and `q` dismisses.
	prevTop := fv.top
	a.Dispatch(ActionScroll{X: 20, Y: 10, Delta: 3})
	if fv.top == prevTop {
		t.Fatal("expected mouse wheel to scroll OverlayFileView")
	}
	a.Dispatch(ActionRune{Runes: []rune{'q'}})
	if a.overlay != nil {
		t.Fatal("expected q to dismiss OverlayFileView")
	}
}

func TestFileViewDirectOpenFromScrollbackAndVerbosityPreserved(t *testing.T) {
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"src/app.go": {Path: "src/app.go", Content: "line1\nline2\nline3\n", Size: 18},
		},
		artifacts: map[string]FileReadResult{
			"plan.md": {Path: "plan.md", Content: "# Plan\nstep 1\n", Size: 14, IsArtifact: true, ArtifactMeta: "rev 2"},
		},
	}
	a := newFileViewTestApp(t, h)
	v := mustCurrentView(t, a)
	v.Apply(ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "devcouncil_read_file",
		CallID:    "c1",
		Arguments: []byte(`{"path":"src/app.go","offset":2}`),
	})
	v.Apply(ui.Event{
		Kind:   ui.KindToolResult,
		Tool:   "devcouncil_read_file",
		CallID: "c1",
		Text:   "line1\nline2\nline3\n",
	})
	v.Apply(ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "devcouncil_create_artifact",
		CallID:    "c2",
		Arguments: []byte(`{"name":"plan.md"}`),
	})
	v.Apply(ui.Event{
		Kind:   ui.KindToolResult,
		Tool:   "devcouncil_create_artifact",
		CallID: "c2",
		Text:   "created plan.md",
	})

	// Focus scrollback and verify `v` still toggles verbosity.
	v.Focus = CtxScrollback
	beforeVerb := v.Scroll.Verbosity
	a.Dispatch(ActionRune{Runes: []rune{'v'}})
	if v.Scroll.Verbosity == beforeVerb {
		t.Fatal("expected v in CtxScrollback to preserve CmdToggleTranscriptVerbosity")
	}

	// Select the read_file KindToolResult entry (index 1) and press `o`.
	v.Scroll.selected = 1
	a.Dispatch(ActionRune{Runes: []rune{'o'}})
	fv := mustFileView(t, a)
	if fv.Path != "src/app.go" || fv.cursor != 1 {
		t.Fatalf("unexpected file view state: path=%q cursor=%d", fv.Path, fv.cursor)
	}
	// Esc closes viewer and preserves CtxScrollback focus.
	a.Dispatch(ActionKey{Binding: "esc"})
	if a.overlay != nil || v.Focus != CtxScrollback {
		t.Fatalf("expected Esc to close viewer and keep CtxScrollback, overlay=%v focus=%v", a.overlay, v.Focus)
	}

	// Select the create_artifact KindToolResult entry (index 3) and press `o`.
	v.Scroll.selected = 3
	a.Dispatch(ActionRune{Runes: []rune{'o'}})
	fv = mustFileView(t, a)
	if !fv.IsArtifact || fv.Path != "plan.md" {
		t.Fatalf("expected artifact plan.md, got %+v", fv)
	}
}

func TestFileViewDirectOpenFromInspectorTabDiffs(t *testing.T) {
	src := makeNumberedGoSource(40)
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"edited.go": {Path: "edited.go", Content: src, Size: int64(len(src))},
		},
	}
	a := newFileViewTestApp(t, h)
	v := mustCurrentView(t, a)
	v.Apply(ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      "devcouncil_patch_file",
		CallID:    "p1",
		Arguments: []byte(`{"path":"edited.go","start_line":18,"target_content":"old","replacement_content":"new"}`),
	})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Tool: "devcouncil_patch_file", CallID: "p1", Text: "ok"})

	v.Inspector.Open = true
	v.Inspector.SetTab(TabDiffs)
	v.Focus = CtxInspector

	// Press `v` in CtxInspector on TabDiffs.
	a.Dispatch(ActionRune{Runes: []rune{'v'}})
	fv := mustFileView(t, a)
	if fv.Path != "edited.go" || fv.cursor != 17 {
		t.Fatalf("expected edited.go at line 18 (cursor 17), got path=%q cursor=%d", fv.Path, fv.cursor)
	}

	// Pressing Esc returns focus to CtxInspector.
	a.Dispatch(ActionKey{Binding: "esc"})
	if a.overlay != nil {
		t.Fatal("expected Esc to close OverlayFileView")
	}
	if v.Focus != CtxInspector {
		t.Fatalf("expected focus to remain CtxInspector, got %v", v.Focus)
	}
}

func TestFileViewBinaryTruncatedRefusalAndSanitization(t *testing.T) {
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"bin.dat": {
				Path:   "bin.dat",
				Size:   4096,
				Binary: true,
			},
			"big.log": {
				Path:      "big.log",
				Content:   "first line\nsecond line\n",
				Size:      2 * 1024 * 1024,
				Truncated: true,
			},
			"dirty.txt": {
				Path:    "dirty\x1b[31m.txt",
				Content: "hello \x1b[2Jworld\n",
				Size:    16,
			},
		},
		fileErrs: map[string]error{
			"../secret.txt": errors.New("refused: leaves the workspace"),
		},
	}
	a := newFileViewTestApp(t, h)

	// Binary file displays metadata notice.
	a.Current().Prompt.SetValue("/view bin.dat")
	a.Dispatch(ActionKey{Binding: "enter"})
	_, frame := renderAppText(a, 100, 24)
	if !strings.Contains(frame, "Binary file") || !strings.Contains(frame, "4.0 KiB") {
		t.Fatalf("expected binary metadata notice in frame:\n%s", frame)
	}
	a.Dispatch(ActionKey{Binding: "esc"})

	// Truncated file displays truncation banner.
	a.Current().Prompt.SetValue("/view big.log")
	a.Dispatch(ActionKey{Binding: "enter"})
	_, frame = renderAppText(a, 100, 24)
	if !strings.Contains(frame, "Truncated:") || !strings.Contains(frame, "2.0 MiB") {
		t.Fatalf("expected truncation banner in frame:\n%s", frame)
	}
	a.Dispatch(ActionKey{Binding: "esc"})

	// Refusal shows inline warning notice and does not open viewer.
	a.Current().Prompt.SetValue("/view ../secret.txt")
	a.Dispatch(ActionKey{Binding: "enter"})
	if a.overlay != nil {
		t.Fatal("expected refused path not to open OverlayFileView")
	}
	msg, kind := a.Notice()
	if kind != StatusWarn || !strings.Contains(msg, "refused") {
		t.Fatalf("expected StatusWarn refusal notice, got (%q, %v)", msg, kind)
	}

	// Terminal control sequences are stripped before rendering.
	a.Current().Prompt.SetValue("/view dirty.txt")
	a.Dispatch(ActionKey{Binding: "enter"})
	_, frame = renderAppText(a, 100, 24)
	if strings.Contains(frame, "\x1b") {
		t.Fatal("escape sequence leaked into rendered buffer")
	}
	if !strings.Contains(frame, `hello \e[2Jworld`) {
		t.Fatalf("expected sanitized content 'hello \\e[2Jworld' in frame:\n%s", frame)
	}

	// Binary sample detection unit checks.
	if !IsBinarySample([]byte("abc\x00def"), false) {
		t.Fatal("expected NUL byte payload to be detected as binary")
	}
	if !IsBinarySample([]byte{0xff, 0xfe, 0xfd}, false) {
		t.Fatal("expected invalid UTF-8 payload to be detected as binary")
	}
	// Truncated valid UTF-8 cut mid-rune must NOT be misclassified as binary.
	utf8Sample := append([]byte("hello "), 0xe2, 0x9c) // truncated '✓' (e2 9c 93)
	if IsBinarySample(utf8Sample, true) {
		t.Fatal("truncated valid UTF-8 rune at chunk boundary was misclassified as binary")
	}
}

func TestFileViewPathRenderedOnceAndHeaderStartsWithMetadata(t *testing.T) {
	src := makeNumberedGoSource(20)
	const path = "manvi/ui/tui/unique_target_file.go"
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			path: {
				Path:    path,
				Content: src,
				Size:    int64(len(src)),
			},
		},
	}
	a := newFileViewTestApp(t, h)
	a.Current().Prompt.SetValue("/view " + path)
	a.Dispatch(ActionKey{Binding: "enter"})

	_, frame := renderAppText(a, 100, 24)
	if got := strings.Count(frame, path); got != 1 {
		t.Fatalf("expected path %q to appear once (in modal border title), got %d occurrences:\n%s", path, got, frame)
	}
	lines := strings.Split(frame, "\n")
	// Header row is immediately below the overlay's top border.
	headerRow := lines[a.overlayRect.Y+1]
	if strings.Contains(headerRow, path) {
		t.Fatalf("expected header row not to repeat path %q, got %q", path, headerRow)
	}
	if !strings.Contains(headerRow, "L1-") || !strings.Contains(headerRow, "go") {
		t.Fatalf("expected header row to show metadata directly, got %q", headerRow)
	}
}

func TestFileViewNoticeVisibleOverOverlayOnShortAndMultiTabScreens(t *testing.T) {
	src := makeNumberedGoSource(30)
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"demo.go": {Path: "demo.go", Content: src, Size: int64(len(src))},
		},
	}

	t.Run("short single-tab screen", func(t *testing.T) {
		a := newFileViewTestApp(t, h)
		a.openFileView("demo.go", 1)
		a.setNotice("copied line 1 (24 B)", StatusInfo)
		_, frame := renderAppText(a, 80, 10)
		if !strings.Contains(frame, "copied line 1 (24 B)") {
			t.Fatalf("expected notice to remain visible over OverlayFileView at H=10:\n%s", frame)
		}
	})

	t.Run("short multi-tab screen", func(t *testing.T) {
		a := newFileViewTestApp(t, h)
		if a.AddSession("S2", "session two") == nil {
			t.Fatal("AddSession S2 returned nil")
		}
		a.openFileView("demo.go", 1)
		a.setNotice("copied line 1 (24 B)", StatusInfo)
		_, frame := renderAppText(a, 80, 14)
		if !strings.Contains(frame, "copied line 1 (24 B)") {
			t.Fatalf("expected notice to remain visible over OverlayFileView on multi-tab H=14:\n%s", frame)
		}
	})

	t.Run("native image preview", func(t *testing.T) {
		pngData := makeMultimodalTestPNG(t, 40, 20)
		imgHost := &fileViewTestHost{
			files: map[string]FileReadResult{
				"s.png": {Path: "s.png", Size: int64(len(pngData)), Binary: true, Image: pngData},
			},
		}
		a := newFileViewTestApp(t, imgHost)
		a.Theme = colourTheme(render.GraphicsKitty)
		a.openFileView("s.png", 1)
		a.setNotice("copied path", StatusInfo)
		buf, frame := renderAppText(a, 80, 10)
		if !strings.Contains(frame, "copied path") {
			t.Fatalf("expected notice visible over native image OverlayFileView:\n%s", frame)
		}
		for _, p := range buf.Images() {
			if p.Rect().Y == 0 {
				t.Fatalf("expected notice row 0 to clear overlapping native image placement %+v", p.Rect())
			}
		}
	})
}

// Every character's style is what looking at all matches would give it, and each
// match is asked for once however long the line.
func TestSearchHighlightsWalkTheMatchesOnce(t *testing.T) {
	match, active := render.Style{Attrs: render.Bold}, render.Style{Attrs: render.Reverse}
	base := []render.Style{{}, {Attrs: render.Dim}, {Attrs: render.Italic}}
	rng := rand.New(rand.NewSource(1))
	for round := range 300 {
		var text strings.Builder
		var line render.Line
		for range 1 + rng.Intn(8) {
			var span strings.Builder
			for range rng.Intn(9) {
				span.WriteString([]string{"a", "b", "é", "世", "\u0301"}[rng.Intn(5)])
			}
			text.WriteString(span.String())
			line = append(line, render.Span{Text: span.String(), Style: base[rng.Intn(len(base))]})
		}
		fv := &FileViewState{lines: []string{"aab", text.String(), "", "ba"}, matchIdx: -1}
		fv.UpdateSearch([]string{"a", "ab", "é", "世a"}[rng.Intn(4)])
		var act fileViewMatch
		if len(fv.matches) > 0 {
			act = fv.matches[rng.Intn(len(fv.matches))]
		}
		var on []fileViewMatch
		for _, m := range fv.matches {
			if m.line == 1 {
				on = append(on, m)
			}
		}
		if got := fv.matchesOn(1); !slices.Equal(got, on) {
			t.Fatalf("round %d: matches on the line %v, want %v", round, got, on)
		}

		asked, next := 0, eachMatch(on)
		got := applyLineMatchHighlights(line, func() (fileViewMatch, bool) { asked++; return next() }, true, act, match, active)
		if asked > len(on)+1 {
			t.Fatalf("round %d: asked for a match %d times, line has %d", round, asked, len(on))
		}
		styles := func(l render.Line) (out []render.Style) {
			for _, sp := range l {
				for range sp.Text {
					out = append(out, sp.Style)
				}
			}
			return out
		}
		want := styles(line)
		for pos := range want {
			for _, m := range on {
				if pos >= m.runeStart && pos < m.runeEnd {
					want[pos] = match
					if m == act {
						want[pos] = active
					}
				}
			}
		}
		if got.Text() != text.String() || !slices.Equal(styles(got), want) {
			t.Fatalf("round %d: %q drawn as %v, want %v", round, text.String(), got, want)
		}
	}
}

// BenchmarkFileViewSearchedLongLine draws a one-line file with a match every
// few characters, which is what minified JSON is.
func BenchmarkFileViewSearchedLongLine(b *testing.B) {
	content := "[" + strings.Repeat(`{"id":1,"name":"a"},`, 512<<10/20) + "]"
	o := FileViewOverlay(FileReadResult{Path: "a.json", Content: content, Size: int64(len(content))}, 1, nil)
	fv, th := o.FileView(), Dark()
	buf := render.NewBuffer(120, 36)
	for _, q := range []string{"", "id"} {
		fv.UpdateSearch(q)
		b.Run(fmt.Sprintf("matches=%d", len(fv.matches)), func(b *testing.B) {
			for b.Loop() {
				fv.drawCodeViewport(buf, render.Rect{W: 120, H: 34}, th)
			}
		})
	}
}

func findTokenStyleInBuffer(buf *render.Buffer, token string) (render.Style, bool) {
	runes := []rune(token)
	for y := 0; y < buf.H; y++ {
		for x := 0; x+len(runes) <= buf.W; x++ {
			match := true
			for i, r := range runes {
				if buf.Cell(x+i, y).R != r {
					match = false
					break
				}
			}
			if match {
				return buf.Cell(x, y).Style, true
			}
		}
	}
	return render.Style{}, false
}

func TestFileViewMultilineLexerStates(t *testing.T) {
	th := Dark()

	// Build a Go file with a long block comment and a long raw backtick string so
	// jumping into the middle scrolls the opening delimiter completely off-screen.
	var goSrc strings.Builder
	goSrc.WriteString("package demo\n")
	goSrc.WriteString("/*\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&goSrc, "func commentLine%02d() int { return %d }\n", i, i)
	}
	goSrc.WriteString("*/\n")
	goSrc.WriteString("const rawDoc = `\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&goSrc, "func rawLine%02d() int { return %d }\n", i, i)
	}
	goSrc.WriteString("`\n")
	goSrc.WriteString("func afterRaw() int { return 99 }\n")

	// Build a Python file with a long triple-quoted docstring.
	var pySrc strings.Builder
	pySrc.WriteString("\"\"\"\n")
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&pySrc, "def doc_line_%02d(): return %d\n", i, i)
	}
	pySrc.WriteString("\"\"\"\n")
	pySrc.WriteString("def after_doc(): return 1\n")

	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"multi.go": {Path: "multi.go", Content: goSrc.String(), Size: int64(goSrc.Len())},
			"multi.py": {Path: "multi.py", Content: pySrc.String(), Size: int64(pySrc.Len())},
		},
	}

	// 1. Go block comment interior line when opening `/*` is scrolled off-screen.
	a := newFileViewTestApp(t, h)
	a.openFileView("multi.go", 22) // line 22 is "func commentLine20()..."
	buf, _ := renderAppText(a, 100, 16)
	fv := mustFileView(t, a)
	if fv.top < 2 {
		t.Fatalf("expected opening /* (line 2) to be scrolled off screen, got top=%d", fv.top)
	}
	st, ok := findTokenStyleInBuffer(buf, "commentLine20")
	if !ok {
		t.Fatal("commentLine20 not rendered in viewport")
	}
	if st.Fg != th.FgSubtle || st.Attrs&render.Italic == 0 {
		t.Fatalf("commentLine20 style = %+v, want comment style (Fg=%v, Italic)", st, th.FgSubtle)
	}
	if st.Bg != th.BgRaised {
		t.Fatalf("active cursor line bg = %v, want th.BgRaised (%v)", st.Bg, th.BgRaised)
	}
	// Search highlight must still overlay on top of stateful multiline highlighting.
	fv.UpdateSearch("commentLine20")
	buf, _ = renderAppText(a, 100, 16)
	stMatch, ok := findTokenStyleInBuffer(buf, "commentLine20")
	if !ok {
		t.Fatal("commentLine20 not rendered after search")
	}
	if stMatch.Bg != th.Status(StatusWarn).Fg || stMatch.Attrs&render.Bold == 0 {
		t.Fatalf("active search match style = %+v, want active match highlight", stMatch)
	}

	// 2. Go raw backtick string interior line when opening `` ` `` is scrolled off-screen.
	a.openFileView("multi.go", 55) // inside rawDoc
	fv = mustFileView(t, a)
	buf, _ = renderAppText(a, 100, 16)
	st, ok = findTokenStyleInBuffer(buf, "rawLine20")
	if !ok {
		t.Fatal("rawLine20 not rendered in viewport")
	}
	if st.Fg != th.Accent {
		t.Fatalf("rawLine20 style = %+v, want string style (Fg=%v)", st, th.Accent)
	}
	// Code after the closing backtick must return to normal keyword highlighting.
	fv.JumpToLine(len(fv.lines))
	buf, _ = renderAppText(a, 100, 16)
	stAfter, ok := findTokenStyleInBuffer(buf, "func afterRaw")
	if !ok {
		t.Fatal("afterRaw not rendered in viewport")
	}
	if stAfter.Fg != th.Info || stAfter.Attrs&render.Bold == 0 {
		t.Fatalf("func afterRaw style = %+v, want keyword style (Fg=%v, Bold)", stAfter, th.Info)
	}

	// 3. Python triple-quoted docstring interior line when opening `"""` is scrolled off-screen.
	a.openFileView("multi.py", 22)
	buf, _ = renderAppText(a, 100, 16)
	fv = mustFileView(t, a)
	if fv.top < 1 {
		t.Fatalf("expected opening triple-quote to be scrolled off screen, got top=%d", fv.top)
	}
	stPy, ok := findTokenStyleInBuffer(buf, "doc_line_21")
	if !ok {
		t.Fatal("doc_line_21 not rendered in viewport")
	}
	if stPy.Fg != th.Accent {
		t.Fatalf("doc_line_21 style = %+v, want string style (Fg=%v)", stPy, th.Accent)
	}
}

func findTokenPosInBuffer(buf *render.Buffer, token string) (x, y int, ok bool) {
	runes := []rune(token)
	for py := 0; py < buf.H; py++ {
		for px := 0; px+len(runes) <= buf.W; px++ {
			match := true
			for i, r := range runes {
				if buf.Cell(px+i, py).R != r {
					match = false
					break
				}
			}
			if match {
				return px, py, true
			}
		}
	}
	return 0, 0, false
}

func TestFileViewMouseClickDragCopyAndAutoscroll(t *testing.T) {
	src := makeNumberedGoSource(60)
	h := &fileViewTestHost{
		files: map[string]FileReadResult{
			"demo.go": {Path: "demo.go", Content: src, Size: int64(len(src))},
			"bin.dat": {Path: "bin.dat", Size: 2048, Binary: true},
		},
	}
	a := newFileViewTestApp(t, h)
	a.openFileView("demo.go", 1)
	buf, _ := renderAppText(a, 100, 18)
	fv := mustFileView(t, a)

	// Locate "func fn03" (line 3, 0-based index 2) and "func fn05" (line 5, index 4).
	fn03X, fn03Y, ok := findTokenPosInBuffer(buf, "func fn03")
	if !ok {
		t.Fatal("func fn03 not found in rendered buffer")
	}
	fn05X, fn05Y, ok := findTokenPosInBuffer(buf, "func fn05")
	if !ok {
		t.Fatal("func fn05 not found in rendered buffer")
	}

	// 1. Single left-click inside code area moves cursor and does not emit copy.
	a.Dispatch(ActionClick{X: fn05X + 2, Y: fn05Y, Button: 1})
	fx := a.Dispatch(ActionRelease{X: fn05X + 2, Y: fn05Y, Button: 1})
	if fv.cursor != 4 {
		t.Fatalf("after click on line 5: cursor=%d, want 4", fv.cursor)
	}
	if len(fx) != 0 {
		t.Fatalf("single click without drag emitted effects: %v", fx)
	}

	// 2. Drag across "fn03" on line 3: highlights only code cells (never gutter) and copies on release.
	a.Dispatch(ActionClick{X: fn03X + 5, Y: fn03Y, Button: 1})
	a.Dispatch(ActionMotion{X: fn03X + 8, Y: fn03Y, Button: 1})
	buf, _ = renderAppText(a, 100, 18)
	if gotBg := buf.Cell(fn03X+5, fn03Y).Style.Bg; gotBg == a.Theme.BgRaised || gotBg == a.Theme.BgOverlay {
		t.Fatalf("selected cell bg = %v, expected drag selection highlight distinct from row bg", gotBg)
	}
	if unselBg := buf.Cell(fn03X, fn03Y).Style.Bg; unselBg != a.Theme.BgRaised {
		t.Fatalf("unselected code cell bg = %v, want Theme.BgRaised (%v)", unselBg, a.Theme.BgRaised)
	}
	if gutterBg := buf.Cell(fn03X-2, fn03Y).Style.Bg; gutterBg != a.Theme.BgRaised {
		t.Fatalf("gutter cell bg = %v, want Theme.BgRaised (%v) without selection highlight", gutterBg, a.Theme.BgRaised)
	}
	fx = a.Dispatch(ActionRelease{X: fn03X + 8, Y: fn03Y, Button: 1})
	if len(fx) != 1 {
		t.Fatalf("expected 1 EffectCopy on drag release, got %v", fx)
	}
	cp, ok := fx[0].(EffectCopy)
	if !ok || cp.Text != "fn03" || cp.Label != "1 line" {
		t.Fatalf("unexpected EffectCopy: %+v", fx[0])
	}

	// 3. Clicking border, header, footer, or scrollbar must not close overlay or corrupt selection.
	borderClicks := [][2]int{
		{a.overlayRect.X, a.overlayRect.Y},                // border
		{a.overlayRect.X + 2, a.overlayRect.Y + 1},        // header
		{a.overlayRect.X + 2, a.overlayRect.Bottom() - 2}, // footer
		{a.overlayRect.Right() - 2, fn03Y},                // scrollbar
	}
	for _, pt := range borderClicks {
		a.Dispatch(ActionClick{X: pt[0], Y: pt[1], Button: 1})
		a.Dispatch(ActionRelease{X: pt[0], Y: pt[1], Button: 1})
		if a.overlay == nil {
			t.Fatalf("click at %v unexpectedly closed overlay", pt)
		}
	}
	// `y` copies the active selection when present (still intact after chrome clicks).
	fx = a.Dispatch(ActionRune{Runes: []rune{'y'}})
	if len(fx) != 1 {
		t.Fatalf("expected y to copy active selection, got %v", fx)
	}
	if cp, ok := fx[0].(EffectCopy); !ok || cp.Text != "fn03" {
		t.Fatalf("y with active selection copied %+v, want fn03", fx[0])
	}

	// 4. Horizontal pan (`colOffset > 0`) + multi-line drag + search highlight active.
	fv.UpdateSearch("fn04")
	fv.Pan(5) // shifts "func fn03()..." so "fn03()..." starts at column 0 of text viewport
	buf, _ = renderAppText(a, 100, 18)
	panX, panY, ok := findTokenPosInBuffer(buf, "fn03()")
	if !ok {
		t.Fatal("panned fn03() not found in rendered buffer")
	}
	a.Dispatch(ActionClick{X: panX, Y: panY, Button: 1})
	a.Dispatch(ActionMotion{X: panX + 3, Y: panY + 1, Button: 1})
	fx = a.Dispatch(ActionRelease{X: panX + 3, Y: panY + 1, Button: 1})
	if len(fx) != 1 {
		t.Fatalf("expected EffectCopy after panned multi-line drag, got %v", fx)
	}
	cp, ok = fx[0].(EffectCopy)
	if !ok || !strings.HasPrefix(cp.Text, "fn03()") || !strings.HasSuffix(cp.Text, "func fn04") || strings.Contains(cp.Text, "│") {
		t.Fatalf("panned multi-line copy = %q, want prefix 'fn03()' and suffix 'func fn04' without gutter", cp.Text)
	}

	// 5. Edge autoscroll when dragging below the code viewport.
	fv.Pan(-fv.colOffset)
	fv.JumpToLine(1)
	buf, _ = renderAppText(a, 100, 14)
	startX, startY, ok := findTokenPosInBuffer(buf, "package demo")
	if !ok {
		t.Fatal("package demo not found")
	}
	a.Dispatch(ActionClick{X: startX, Y: startY, Button: 1})
	beforeTop := fv.top
	a.Dispatch(ActionMotion{X: startX + 4, Y: a.overlayRect.Bottom() + 2, Button: 1})
	if fv.top <= beforeTop {
		t.Fatalf("expected drag below viewport to autoscroll top from %d, got %d", beforeTop, fv.top)
	}
	if !a.animating() {
		t.Fatal("expected a.animating() to be true during edge drag")
	}
	topAfterMotion := fv.top
	a.Dispatch(ActionTick{})
	if fv.top <= topAfterMotion || !a.TickMoved() {
		t.Fatalf("expected ActionTick to continue edge autoscroll: top %d -> %d, tickMoved=%v", topAfterMotion, fv.top, a.TickMoved())
	}
	fx = a.Dispatch(ActionRelease{X: startX + 4, Y: a.overlayRect.Bottom() + 2, Button: 1})
	if len(fx) != 1 {
		t.Fatalf("expected EffectCopy after edge-autoscrolled drag, got %v", fx)
	}
	if cp, ok := fx[0].(EffectCopy); !ok || !strings.HasPrefix(cp.Text, "package demo") || strings.Count(cp.Text, "\n") < 5 {
		t.Fatalf("edge-autoscrolled copy too short: %q", cp.Text)
	}

	// 6. Click outside modal still dismisses OverlayFileView.
	a.Dispatch(ActionClick{X: 0, Y: 0, Button: 1})
	if a.overlay != nil {
		t.Fatal("expected left-click outside overlayRect to dismiss OverlayFileView")
	}

	// 7. Binary file must not enable text selection or lexer scanning.
	a.openFileView("bin.dat", 1)
	renderAppText(a, 100, 18)
	bfv := mustFileView(t, a)
	if len(bfv.lineLexStates) != 0 {
		t.Fatalf("binary file should not precompute lexer states, got %d", len(bfv.lineLexStates))
	}
	cx, cy := a.overlayRect.X+10, a.overlayRect.Y+4
	a.Dispatch(ActionClick{X: cx, Y: cy, Button: 1})
	a.Dispatch(ActionMotion{X: cx + 10, Y: cy + 1, Button: 1})
	if fx := a.Dispatch(ActionRelease{X: cx + 10, Y: cy + 1, Button: 1}); len(fx) != 0 {
		t.Fatalf("binary file drag should not emit copy effect, got %v", fx)
	}
}
