package tui

import (
	"bytes"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

type fileStubHost struct {
	stubHost
	files []string
}

func (f *fileStubHost) Files(query string) []string {
	q := strings.ToLower(strings.TrimSpace(query))
	var out []string
	for _, p := range f.files {
		if q == "" || strings.Contains(strings.ToLower(p), q) {
			out = append(out, p)
		}
	}
	return out
}

func TestWorkCapsuleStacksTurnWorkAndPinsSafetyOutcomes(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true
	at := time.Date(2026, 11, 23, 14, 0, 0, 0, time.UTC)

	s.Append(ui.Event{Kind: ui.KindTurnStart, At: at, Text: "fix approval gate"})
	s.Append(ui.Event{Kind: ui.KindReasoning, At: at.Add(1 * time.Second), Text: "checking approval.go"})
	s.Append(ui.Event{Kind: ui.KindToolStart, At: at.Add(2 * time.Second), Tool: "read_file", Arguments: []byte(`{"path":"approval.go"}`)})
	s.Append(ui.Event{Kind: ui.KindToolResult, At: at.Add(3 * time.Second), Tool: "read_file", Text: "line1\nline2\n"})
	s.Append(ui.Event{
		Kind: ui.KindToolStart, At: at.Add(4 * time.Second), Tool: "patch_file",
		Arguments: []byte(`{"path":"approval.go","target_content":"old","replacement_content":"new1\nnew2"}`),
	})
	s.Append(ui.Event{
		Kind: ui.KindToolResult, At: at.Add(5 * time.Second), Tool: "patch_file",
		Text: "patched approval.go (12 bytes)", GrantID: "G-1", GrantedBy: "human",
	})
	s.Append(ui.Event{Kind: ui.KindText, At: at.Add(6 * time.Second), Text: "Fixed approval.go."})

	rows := s.rows(th, 100)
	joined := ""
	capsuleRowIdx := -1
	for i, r := range rows {
		joined += r.line.Text() + "\n"
		if r.capsuleStart >= 0 {
			capsuleRowIdx = i
		}
	}
	if capsuleRowIdx < 0 {
		t.Fatalf("expected a stacked work capsule header row, got:\n%s", joined)
	}
	hdr := rows[capsuleRowIdx].line.Text()
	for _, want := range []string{"Worked 4s", "1 thought", "1 read", "1 edit", "+2", "-1"} {
		if !strings.Contains(hdr, want) {
			t.Fatalf("capsule header %q missing %q", hdr, want)
		}
	}
	// Safety invariant: the granted edit MUST remain visible even while collapsed.
	if !strings.Contains(joined, "cleared by G-1") {
		t.Fatalf("collapsed capsule hid a human grant:\n%s", joined)
	}
	// Routine read row should be tucked inside the collapsed capsule.
	if strings.Contains(joined, "Read approval.go") {
		t.Fatalf("collapsed capsule should hide routine reads:\n%s", joined)
	}

	// Expanding the capsule reveals the routine read row.
	s.ToggleCapsule(rows[capsuleRowIdx].capsuleStart)
	expanded := ""
	for _, r := range s.rows(th, 100) {
		expanded += r.line.Text() + "\n"
	}
	if !strings.Contains(expanded, "Read approval.go") {
		t.Fatalf("expanded capsule did not reveal Read approval.go:\n%s", expanded)
	}
}

func TestDragSelectionExtractsCleanTextAndCopiesOnRelease(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindText, Text: "alpha line one\nbeta line two"},
	})
	drawAt(a, 80, 20)

	sb := currentView(t, a).Scroll
	lastY := sb.view.Bottom() - 1
	prevY := lastY - 1

	a.Dispatch(ActionClick{X: sb.view.X + 1, Y: prevY, Button: 1})
	a.Dispatch(ActionMotion{X: sb.view.X + 20, Y: lastY, Button: 1})
	effects := a.Dispatch(ActionRelease{X: sb.view.X + 20, Y: lastY, Button: 1})

	if len(effects) != 1 {
		t.Fatalf("expected EffectCopy on drag release, got %#v", effects)
	}
	cp, ok := effects[0].(EffectCopy)
	if !ok {
		t.Fatalf("expected EffectCopy, got %T", effects[0])
	}
	if !strings.Contains(cp.Text, "alpha line one") || !strings.Contains(cp.Text, "beta line two") {
		t.Fatalf("drag extracted %q, want both lines", cp.Text)
	}
}

func TestOSC52WrapsForTmuxAndScreen(t *testing.T) {
	raw, trunc := osc52Sequence("hello", func(string) string { return "" })
	if trunc || !strings.HasPrefix(raw, "\x1b]52;c;") || !strings.HasSuffix(raw, "\x07") {
		t.Fatalf("plain OSC 52 = %q trunc=%v", raw, trunc)
	}
	tmuxSeq, _ := osc52Sequence("hello", func(k string) string {
		if k == "TMUX" {
			return "/tmp/tmux-1000/default,123,0"
		}
		return ""
	})
	if !strings.HasPrefix(tmuxSeq, "\x1bPtmux;\x1b\x1b]52;c;") || !strings.HasSuffix(tmuxSeq, "\x07\x1b\\") {
		t.Fatalf("tmux DCS wrap = %q", tmuxSeq)
	}
	screenSeq, _ := osc52Sequence("hello", func(k string) string {
		if k == "STY" {
			return "1234.pts-0.host"
		}
		return ""
	})
	if !strings.HasPrefix(screenSeq, "\x1bP\x1b]52;c;") || !strings.HasSuffix(screenSeq, "\x07\x1b\\") {
		t.Fatalf("screen DCS wrap = %q", screenSeq)
	}
}

func TestInspectorDrawerTabsThinkingStepsDiffsAndInfo(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindReasoning, Text: "step one thought"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "patch_file",
		Arguments: []byte(`{"path":"foo.go","target_content":"a := 1","replacement_content":"a := 2"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindToolResult, Tool: "patch_file", Text: "patched foo.go (6 bytes)"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindReasoning, Text: "step two thought"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "Done."}})

	// Toggle inspector open with Ctrl+B and draw wide enough for split pane.
	a.Dispatch(ActionResize{W: 160, H: 30})
	key(a, "ctrl+b")
	if !currentView(t, a).Inspector.Open {
		t.Fatal("ctrl+b did not open inspector")
	}
	buf := drawAt(a, 160, 30)
	frame := bufferString(buf)
	if !strings.Contains(frame, "Think") || !strings.Contains(frame, "step two thought") {
		t.Fatalf("Think tab did not render latest regenerating thought:\n%s", frame)
	}

	// Switch to Diffs tab and verify synthesized diff renders.
	currentView(t, a).Inspector.SetTab(TabDiffs)
	diffFrame := bufferString(drawAt(a, 160, 30))
	if !strings.Contains(diffFrame, "foo.go") || !strings.Contains(diffFrame, "a := 2") {
		t.Fatalf("Diffs tab did not render synthesized edit diff:\n%s", diffFrame)
	}

	// Shrinking below inspectorMinWidth hides the side-by-side drawer without
	// auto-opening the modal overlay.
	a.Dispatch(ActionResize{W: 80, H: 24})
	narrow := drawAt(a, 80, 24)
	if !a.overlayRect.Empty() || !currentView(t, a).Inspector.rect.Empty() {
		t.Fatalf("shrinking from 160 to 80 cols must not auto-open modal, overlay=%+v rect=%+v", a.overlayRect, a.Current().Inspector.rect)
	}
	// Explicitly pressing Ctrl+B at 80 columns opens the centered modal overlay.
	key(a, "ctrl+b")
	narrow = drawAt(a, 80, 24)
	if a.overlayRect.Empty() || currentView(t, a).Inspector.rect.Empty() {
		t.Fatalf("explicit ctrl+b should render modal overlay on 80-col terminal, overlay=%+v rect=%+v", a.overlayRect, a.Current().Inspector.rect)
	}
	// Below 28 columns it cannot fit even as a modal overlay.
	a.Dispatch(ActionResize{W: 24, H: 24})
	_ = drawAt(a, 24, 24)
	if !currentView(t, a).Inspector.rect.Empty() {
		t.Fatalf("inspector should stay hidden below 28 cols, rect=%+v", a.Current().Inspector.rect)
	}
	_ = narrow
}

func TestSmartCopyMenuExtractsMultipleCodeBlocksAndDiffs(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event: ui.Event{
			Kind: ui.KindText,
			Text: "First:\n```go\nfmt.Println(1)\n```\nSecond:\n```bash\ngo test ./...\n```",
		},
	})
	a.Dispatch(ActionEvent{
		SessionID: "S1",
		Event:     ui.Event{Kind: ui.KindReasoning, Text: "deep thought"},
	})
	ov := CopyOverlay(a.Current())
	if ov == nil {
		t.Fatal("CopyOverlay returned nil")
	}
	labels := make([]string, 0, len(ov.items))
	for _, it := range ov.items {
		labels = append(labels, it.Label)
	}
	joined := strings.Join(labels, " | ")
	for _, want := range []string{"Last reply", "Code block #1 (go)", "Code block #2 (bash)", "Latest thinking"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("CopyOverlay missing %q in %q", want, joined)
		}
	}
}

func TestAtMentionFileCompletionWorks(t *testing.T) {
	h := &fileStubHost{
		files: []string{"manvi/ui/tui/approval.go", "manvi/ui/tui/app.go", "README.md"},
	}
	a := NewApp(Dark(), h)
	_ = a.AddSession("S1", "session one")

	for _, r := range "check @appr" {
		a.Dispatch(ActionRune{Runes: []rune{r}})
	}
	if a.overlay == nil || a.overlay.Kind != OverlayComplete {
		t.Fatalf("expected OverlayComplete for @ trigger, got %+v", a.overlay)
	}
	item, ok := a.overlay.Selected()
	if !ok || item.Value != "manvi/ui/tui/approval.go" {
		t.Fatalf("expected approval.go match, got %+v (ok=%v)", item, ok)
	}
	key(a, "tab")
	if got := currentView(t, a).Prompt.Value(); got != "check @manvi/ui/tui/approval.go " {
		t.Fatalf("prompt after @ completion = %q", got)
	}
}

func TestMultilinePromptUpDownMovesLinesBeforeHistory(t *testing.T) {
	a, _ := newTestApp()
	p := currentView(t, a).Prompt
	p.SetValue("older prompt")
	p.Submit()

	p.SetValue("line one\nline two")
	// Cursor is at end of line two; Up should move to line one, NOT jump to history.
	key(a, "up")
	if got := p.Value(); got != "line one\nline two" {
		t.Fatalf("Up inside multi-line draft clobbered buffer with history: %q", got)
	}
	if p.cursor > len([]rune("line one")) {
		t.Fatalf("cursor stayed on line two: %d", p.cursor)
	}
	// Up again from line one now walks history.
	key(a, "up")
	if got := p.Value(); got != "older prompt" {
		t.Fatalf("second Up from line one did not walk history: %q", got)
	}
}

func TestSyntaxHighlightingPreservesKeywordsWithStringsAndTablesRender(t *testing.T) {
	th := unicodeDark()
	hl := highlightCodeLine(`func greet() string { return "hello" }`, th, "go")
	foundFuncKeyword := false
	for _, sp := range hl {
		if sp.Text == "func" && sp.Style.Fg == th.Info && sp.Style.Has(render.Bold) {
			foundFuncKeyword = true
		}
	}
	if !foundFuncKeyword {
		t.Fatalf("keyword highlighting was suppressed on a line containing quotes: %+v", hl)
	}

	md := renderMarkdown("See *italic*, ~~old~~, and [docs](https://example.com).\n| Col A | Col B |\n|---|---|\n| 1 | 2 |", th, 80, false)
	var txt []string
	for _, l := range md {
		txt = append(txt, l.Text())
	}
	joined := strings.Join(txt, "\n")
	if !strings.Contains(joined, "Col A │ Col B") || !strings.Contains(joined, "───") {
		t.Fatalf("GFM table did not render cleanly:\n%s", joined)
	}
	if strings.Contains(joined, "https://example.com") {
		t.Fatalf("markdown link did not condense to label:\n%s", joined)
	}
}

func TestApprovalDiffExpandAndOverflowTabWarning(t *testing.T) {
	th := unicodeDark()
	var lines []string
	for i := 1; i <= 20; i++ {
		lines = append(lines, "+added line "+itoa(i))
	}
	card := NewApprovalCard(ui.Request{
		ID:        "A1",
		Rule:      "policy.file.scope",
		Severity:  "soft",
		Path:      "approval.go",
		Reason:    "out of scope",
		Grantable: true,
		Diff:      strings.Join(lines, "\n"),
	}, make(chan ui.Decision, 1))

	shortLines, _, _ := card.content(th, 80)
	card.ToggleDiff()
	expandedLines, _, _ := card.content(th, 80)
	if len(expandedLines) <= len(shortLines)+8 {
		t.Fatalf("ToggleDiff did not expand preview: before=%d after=%d", len(shortLines), len(expandedLines))
	}

	// Tab strip overflow must surface +N and hidden approval alert.
	views := make([]*AgentView, 8)
	for i := range views {
		views[i] = NewAgentView("S"+itoa(i+1), "session-long-name-"+itoa(i+1))
	}
	views[7].PushApproval(card)
	b := render.NewBuffer(70, 1)
	DrawSessionTabBar(b, b.Bounds(), th, views, 0, 0)
	row := bufferString(b)
	if !strings.Contains(row, "+") || !strings.Contains(row, th.Glyphs().Warn) {
		t.Fatalf("overflow tab strip did not surface hidden count and approval alert: %q", row)
	}
}

func TestTerminalThemeBlendsBackgroundAndPreservesStatusContrast(t *testing.T) {
	th, ok := PickThemeByName("terminal", render.TrueColor, true)
	if !ok || th.Name != "terminal" || !th.Bg.IsDefault() {
		t.Fatalf("terminal theme = %+v ok=%v, want Default Bg", th, ok)
	}
	seen := map[string]string{}
	for name, kind := range map[string]StatusKind{
		"pass": StatusPass, "warn": StatusWarn, "block": StatusBlock,
		"granted": StatusGranted, "degraded": StatusDegraded,
	} {
		seq := styleSequence(t, th.Status(kind), render.ANSI16)
		if prev, clash := seen[seq]; clash {
			t.Fatalf("terminal theme ANSI-16 clash between %s and %s: %q", prev, name, seq)
		}
		seen[seq] = name
	}
}

func rectString(b *render.Buffer, r render.Rect) string {
	var out []string
	for y := r.Y; y < r.Bottom(); y++ {
		var row strings.Builder
		for x := r.X; x < r.Right(); x++ {
			c := b.Cell(x, y)
			if c.R == 0 {
				continue
			}
			row.WriteRune(c.R)
		}
		out = append(out, row.String())
	}
	return strings.Join(out, "\n")
}

func TestInspectorDiffsLinksHonestyAndSanitization(t *testing.T) {
	a, _ := newTestApp()
	// An absolute path of this platform and the file URL it links to:
	// /repo/... on unix, C:\repo\... (file:///C:/repo/...) on Windows.
	granted, grantedURL := "/repo/granted file.go", "file:///repo/granted%20file.go"
	cleaned, cleanedURL := "/repo/sub/../clean file.go", "file:///repo/clean%20file.go"
	if runtime.GOOS == "windows" {
		granted, grantedURL = `C:\repo\granted file.go`, "file:///C:/repo/granted%20file.go"
		cleaned, cleanedURL = `C:\repo\sub\..\clean file.go`, "file:///C:/repo/clean%20file.go"
	}
	grantedArgs, err := json.Marshal(map[string]string{"path": granted, "target_content": "a := 1", "replacement_content": "a := 2"})
	if err != nil {
		t.Fatal(err)
	}
	// 1. Granted edit with absolute path: must carry granted glyph + [granted] and OSC 8 file:// link.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "patch_file",
		Arguments: grantedArgs,
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "patch_file", Text: "patched granted file.go",
		GrantID: "G-42", GrantedBy: "human",
	}})
	// 2. Clean edit with hostile control char in path: must strip controls and refuse OSC 8 link.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "write_file",
		Arguments: []byte(`{"path":"/repo/evil\u001b]52;c;YQ==\u0007.go","content":"package main\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "write_file", Text: "wrote file",
	}})
	// 3. Pending edit (no ToolResult yet): must NOT show as applied "M".
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "patch_file",
		Arguments: []byte(`{"path":"pending.go","target_content":"old","replacement_content":"new"}`),
	}})

	// editsOf (used by CopyOverlay/keys) must exclude the pending edit.
	applied := editsOf(currentView(t, a).Scroll.Entries())
	if len(applied) != 2 {
		t.Fatalf("editsOf returned %d edits, want 2 (excluding pending)", len(applied))
	}

	currentView(t, a).Inspector.Toggle()
	currentView(t, a).Inspector.SetTab(TabDiffs)
	p := render.NewPainter(160, 32, render.TrueColor)
	a.Draw(p.Buffer())
	var wire bytes.Buffer
	if err := p.Flush(&wire, render.Cursor{}); err != nil {
		t.Fatalf("flush: %v", err)
	}
	wireStr := wire.String()
	frame := rectString(p.Buffer(), currentView(t, a).Inspector.rect)

	if !strings.Contains(frame, "pending.go (pending)") {
		t.Fatalf("pending edit not marked as pending:\n%s", frame)
	}
	if strings.Contains(frame, "M pending.go") {
		t.Fatalf("pending edit must never be labeled as applied M:\n%s", frame)
	}
	if !strings.Contains(frame, "[granted]") {
		t.Fatalf("granted edit missing [granted] qualifier:\n%s", frame)
	}
	// Absolute path must emit percent-encoded OSC 8 file:/// link.
	if !strings.Contains(wireStr, "\x1b]8;;"+grantedURL+"\x1b\\") {
		t.Fatalf("Diffs tab did not emit percent-encoded OSC 8 file:// link:\n%q", wireStr)
	}
	// Hostile path must NOT inject OSC 52 or emit an OSC 8 link for that path.
	if strings.Contains(wireStr, "\x1b]52;") {
		t.Fatalf("hostile path injected OSC 52 into painter output: %q", wireStr)
	}

	for _, bad := range []string{
		"/repo/bad\x1bpath.go",
		"file://host/share",
		"file:///etc/passwd",
		"https://example.com/a.go",
		"javascript:alert(1)",
		"//host/share/a.go",
		"relative/foo.go",
	} {
		if got := fileLinkURL(bad, ""); got != "" {
			t.Fatalf("fileLinkURL(%q, \"\") = %q, want empty (refused)", bad, got)
		}
	}
	if got := fileLinkURL(cleaned, ""); got != cleanedURL {
		t.Fatalf("fileLinkURL clean absolute = %q, want %q", got, cleanedURL)
	}
}

func TestInspectorStepsCollapsibleSubagentsPreservePinnedOutcomes(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "inspect subagents"}})
	// Subagent "reader": 1 routine read + 1 failed/error tool result.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Agent: "reader", Tool: "read_file",
		Arguments: []byte(`{"path":"alpha.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Agent: "reader", Tool: "read_file", Text: "alpha-ok",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Agent: "reader", Tool: "read_file",
		Arguments: []byte(`{"path":"missing.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Agent: "reader", Tool: "read_file", IsError: true, Text: "not found",
	}})
	// Subagent "builder": 1 clean edit.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Agent: "builder", Tool: "write_file",
		Arguments: []byte(`{"path":"beta.go","content":"ok\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Agent: "builder", Tool: "write_file", Text: "wrote beta.go",
	}})

	ins := currentView(t, a).Inspector
	ins.Toggle()
	ins.SetTab(TabSteps)
	buf := drawAt(a, 160, 32)
	frame := rectString(buf, ins.rect)

	if !strings.Contains(frame, "[reader]") || !strings.Contains(frame, "alpha-ok") || !strings.Contains(frame, "not found") {
		t.Fatalf("expanded Steps tab missing reader events:\n%s", frame)
	}
	if !strings.Contains(frame, "[builder]") || !strings.Contains(frame, "wrote beta.go") {
		t.Fatalf("expanded Steps tab missing builder events:\n%s", frame)
	}
	if !strings.Contains(frame, "1 failed") {
		t.Fatalf("subagent header missing failure count:\n%s", frame)
	}

	// Find recorded hit rect for [reader] and click it via App dispatch.
	var readerRect render.Rect
	for _, ar := range ins.agentRects {
		if ar.agent == "reader" {
			readerRect = ar.rect
			break
		}
	}
	if readerRect.Empty() {
		t.Fatalf("no hit rect recorded for [reader] subagent header: %+v", ins.agentRects)
	}
	a.Dispatch(ActionClick{X: readerRect.X + 1, Y: readerRect.Y, Button: 1})
	collapsed := rectString(drawAt(a, 160, 32), ins.rect)

	// Routine read alpha-ok should now be hidden in the Inspector, while builder
	// remains expanded, AND the failed "not found" row MUST remain pinned visibly.
	if strings.Contains(collapsed, "alpha-ok") {
		t.Fatalf("collapsed [reader] section still showed routine alpha-ok:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "not found") {
		t.Fatalf("collapsed [reader] section hid failed row:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "wrote beta.go") {
		t.Fatalf("collapsing [reader] affected [builder] section:\n%s", collapsed)
	}

	// Click again to re-expand [reader].
	a.Dispatch(ActionClick{X: readerRect.X + 1, Y: readerRect.Y, Button: 1})
	reexpanded := rectString(drawAt(a, 160, 32), ins.rect)
	if !strings.Contains(reexpanded, "alpha-ok") {
		t.Fatalf("second click did not re-expand [reader]:\n%s", reexpanded)
	}
}

func TestWideDashboardShowsSplitLivePreviewPaneAndFallsBackNarrow(t *testing.T) {
	a := NewApp(unicodeDark(), &stubHost{})
	v1 := a.AddSession("S1", "session one")
	v1.Title = "alpha-session"
	v1.Status.Posture = "strict"
	v1.Status.Model = "claude-sonnet-4"
	v1.Status.TaskID = "T-101"
	v1.Status.Grants = 2
	for i := 1; i <= 12; i++ {
		v1.Apply(ui.Event{Kind: ui.KindNotice, Text: "transcript row " + itoa(i)})
	}

	_ = a.AddSession("S2", "blocked-session")
	v2 := a.views[1]
	v2.Status.Posture = "dev"
	v2.Status.Model = "gpt-5"
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S2",
		Request: ui.Request{
			ID:       "REQ-9",
			Rule:     "policy.shell.exec",
			Severity: "soft",
			Subject:  "command",
			Path:     "rm -rf build/",
			Reason:   "clean build directory",
		},
		Reply: make(chan ui.Decision, 1),
	})
	// Switch back to S1 (unblocked) so Ctrl+G is not gated by S2's modal approval card.
	a.setActive(0)

	key(a, "ctrl+g")
	if a.mode != ModeDashboard {
		t.Fatal("ctrl+g did not open dashboard")
	}

	// Highlight session 0 (unblocked, 12 transcript rows -> last 8 shown).
	a.dashboard.Select(0)
	wideFrame := bufferString(drawAt(a, 132, 36))
	for _, want := range []string{"│", "Posture", "strict", "claude-sonnet-4", "T-101", "2 granted", "Recent Transcript", "transcript row 12", "transcript row 5"} {
		if !strings.Contains(wideFrame, want) {
			t.Fatalf("wide dashboard missing %q:\n%s", want, wideFrame)
		}
	}
	if strings.Contains(wideFrame, "transcript row 1\n") || strings.Contains(wideFrame, "transcript row 4") {
		t.Fatalf("wide dashboard preview showed more than last 8 transcript rows:\n%s", wideFrame)
	}

	// Highlight session 1 (blocked -> pending approval details shown).
	a.dashboard.Select(1)
	blockedFrame := bufferString(drawAt(a, 132, 36))
	for _, want := range []string{"Pending Approval", "policy.shell.exec", "Command", "rm -rf build/", "clean build directory"} {
		if !strings.Contains(blockedFrame, want) {
			t.Fatalf("wide dashboard blocked preview missing %q:\n%s", want, blockedFrame)
		}
	}
	if strings.Contains(blockedFrame, "Press Enter to open session and answer") {
		t.Fatalf("wide dashboard blocked preview should not duplicate footer enter hint:\n%s", blockedFrame)
	}

	// Narrow width (< 116) falls back to single column without preview pane.
	narrowFrame := bufferString(drawAt(a, 100, 30))
	if strings.Contains(narrowFrame, "Recent Transcript") || strings.Contains(narrowFrame, "Pending Approval") {
		t.Fatalf("narrow dashboard (<116) should not render split preview pane:\n%s", narrowFrame)
	}
}

func TestInspectorKeyboardDiffSteppingVisitsPendingEdits(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "patch_file",
		Arguments: []byte(`{"path":"applied.go","target_content":"oldA","replacement_content":"newA"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "patch_file", Text: "patched applied.go",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "patch_file",
		Arguments: []byte(`{"path":"pending.go","target_content":"oldP","replacement_content":"newP"}`),
	}})

	ins := currentView(t, a).Inspector
	ins.Toggle()
	ins.SetTab(TabDiffs)
	drawAt(a, 160, 32)
	currentView(t, a).Focus = CtxInspector

	// Initially at latest edit (pending.go).
	frame := rectString(drawAt(a, 160, 32), ins.rect)
	if !strings.Contains(frame, "Pending approval") || !strings.Contains(frame, "newP") {
		t.Fatalf("expected initial diff to show pending.go:\n%s", frame)
	}

	// Step left to applied.go.
	key(a, "left")
	frame = rectString(drawAt(a, 160, 32), ins.rect)
	if strings.Contains(frame, "Pending approval") || !strings.Contains(frame, "newA") {
		t.Fatalf("left did not step to applied.go:\n%s", frame)
	}

	// Step right back to pending.go (previously skipped by editsOf).
	key(a, "right")
	frame = rectString(drawAt(a, 160, 32), ins.rect)
	if !strings.Contains(frame, "Pending approval") || !strings.Contains(frame, "newP") {
		t.Fatalf("right did not step back to pending.go:\n%s", frame)
	}

	// Complete the pending edit: diff header must immediately drop the pending banner.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "patch_file", Text: "patched pending.go",
	}})
	frame = rectString(drawAt(a, 160, 32), ins.rect)
	if strings.Contains(frame, "Pending approval") {
		t.Fatalf("completed edit still showed stale pending banner:\n%s", frame)
	}
	if !strings.Contains(frame, "newP") {
		t.Fatalf("completed edit lost diff body:\n%s", frame)
	}
}

func TestInspectorStepsKeyboardNavigationAndFolding(t *testing.T) {
	a, _ := newTestApp()
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "subagent turn"}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Agent: "reader", Tool: "read_file",
		Arguments: []byte(`{"path":"alpha.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Agent: "reader", Tool: "read_file", Text: "alpha-ok",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Agent: "reader", Tool: "read_file",
		Arguments: []byte(`{"path":"missing.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Agent: "reader", Tool: "read_file", IsError: true, Text: "not found",
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Agent: "builder", Tool: "write_file",
		Arguments: []byte(`{"path":"beta.go","content":"ok\n"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Agent: "builder", Tool: "write_file", Text: "wrote beta.go",
	}})

	ins := currentView(t, a).Inspector
	ins.Toggle()
	ins.SetTab(TabSteps)
	drawAt(a, 160, 32)
	currentView(t, a).Focus = CtxInspector

	// Fold focused sub-agent ([reader]) with 'e': routine row hides, failed row stays pinned.
	key(a, "e")
	frame := rectString(drawAt(a, 160, 32), ins.rect)
	if strings.Contains(frame, "alpha-ok") {
		t.Fatalf("'e' did not collapse focused [reader] routine row:\n%s", frame)
	}
	if !strings.Contains(frame, "not found") {
		t.Fatalf("collapsing [reader] via keyboard hid pinned failure:\n%s", frame)
	}
	if !strings.Contains(frame, "wrote beta.go") {
		t.Fatalf("collapsing [reader] affected [builder]:\n%s", frame)
	}

	// Move to [builder] with 'l' and fold with 'enter'.
	key(a, "l")
	if ins.agentIdx != 1 {
		t.Fatalf("agentIdx after 'l' = %d, want 1", ins.agentIdx)
	}
	key(a, "enter")
	frame = rectString(drawAt(a, 160, 32), ins.rect)
	if strings.Contains(frame, "wrote beta.go") {
		t.Fatalf("'enter' did not collapse focused [builder]:\n%s", frame)
	}

	// Move back to [reader] with 'h' and re-expand with 'enter'.
	key(a, "h")
	if ins.agentIdx != 0 {
		t.Fatalf("agentIdx after 'h' = %d, want 0", ins.agentIdx)
	}
	key(a, "enter")
	frame = rectString(drawAt(a, 160, 32), ins.rect)
	if !strings.Contains(frame, "alpha-ok") {
		t.Fatalf("'enter' did not re-expand [reader]:\n%s", frame)
	}

	// Start a new turn with zero sub-agents: agentIdx clamps safely and fold is a no-op.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "empty turn"}})
	key(a, "l")
	key(a, "e")
	key(a, "enter")
	drawAt(a, 160, 32)
	if ins.agentIdx != 0 {
		t.Fatalf("agentIdx on turn with zero sub-agents = %d, want 0", ins.agentIdx)
	}
}

func TestInspectorLiveThinkScrollPausesAndResumesFollow(t *testing.T) {
	a, _ := newTestApp()
	var sb strings.Builder
	for i := 1; i <= 40; i++ {
		sb.WriteString("thought-line-" + itoa(i) + "\n")
	}
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning, Text: sb.String(),
	}})

	ins := currentView(t, a).Inspector
	ins.Toggle()
	ins.SetTab(TabThink)
	frame := rectString(drawAt(a, 160, 20), ins.rect)
	currentView(t, a).Focus = CtxInspector

	if !ins.followThink {
		t.Fatal("followThink should default to true")
	}
	if !strings.Contains(frame, "thought-line-40") {
		t.Fatalf("live thinking did not auto-scroll to bottom:\n%s", frame)
	}

	// Scroll up: followThink pauses and view moves up from the bottom.
	key(a, "pgup")
	if ins.followThink {
		t.Fatal("scrolling up in live TabThink did not pause followThink")
	}
	scrolledPos := ins.scroll
	// Stream more live lines: scroll position must stay put.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning, Text: "thought-line-41\nthought-line-42\n",
	}})
	frame = rectString(drawAt(a, 160, 20), ins.rect)
	if ins.scroll != scrolledPos {
		t.Fatalf("live delta overwrote manual scroll: got %d, want %d", ins.scroll, scrolledPos)
	}
	if strings.Contains(frame, "thought-line-42") {
		t.Fatalf("live delta yanked scrolled-up view to bottom:\n%s", frame)
	}

	// Scroll back down to bottom: followThink re-enables.
	for i := 0; i < 5; i++ {
		key(a, "pgdn")
	}
	if !ins.followThink {
		t.Fatal("scrolling back to bottom did not re-enable followThink")
	}
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning, Text: "thought-line-43\n",
	}})
	frame = rectString(drawAt(a, 160, 20), ins.rect)
	if !strings.Contains(frame, "thought-line-43") {
		t.Fatalf("re-enabled followThink did not follow new live delta:\n%s", frame)
	}

	// SetTab and StepThought also restore followThink.
	key(a, "up")
	if ins.followThink {
		t.Fatal("up should disable followThink")
	}
	ins.SetTab(TabThink)
	if !ins.followThink {
		t.Fatal("SetTab should re-enable followThink")
	}
	key(a, "up")
	ins.StepThought(0, 1)
	if !ins.followThink {
		t.Fatal("StepThought should re-enable followThink")
	}
}

func TestInspectorLiveThinkSingleRowScrollAndStepBackToLatest(t *testing.T) {
	a, _ := newTestApp()
	var step1 strings.Builder
	for i := 1; i <= 30; i++ {
		step1.WriteString("step1-line-" + itoa(i) + "\n")
	}
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning, Text: step1.String(),
	}})
	// Settle step 1 with a tool call so a second reasoning step starts.
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`),
	}})
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindToolResult, Tool: "read_file", Text: "ok",
	}})

	var step2 strings.Builder
	for i := 1; i <= 40; i++ {
		step2.WriteString("step2-line-" + itoa(i) + "\n")
	}
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
		Kind: ui.KindReasoning, Text: step2.String(),
	}})

	ins := currentView(t, a).Inspector
	ins.Toggle()
	ins.SetTab(TabThink)
	drawAt(a, 160, 20)

	wantMax := ins.thinkMaxScroll
	if wantMax <= 1 {
		t.Fatalf("expected scrollable live think body, thinkMaxScroll=%d", wantMax)
	}
	if !ins.followThink || ins.scroll != wantMax {
		t.Fatalf("expected follow at bottom %d, got scroll=%d follow=%v", wantMax, ins.scroll, ins.followThink)
	}

	// Scrolling down past the bottom must clamp at thinkMaxScroll so a single
	// upward row immediately moves up by 1 row from the bottom.
	ins.ScrollBy(5)
	if ins.scroll != wantMax || !ins.followThink {
		t.Fatalf("downward scroll at bottom should clamp at %d and stay following, got scroll=%d follow=%v", wantMax, ins.scroll, ins.followThink)
	}
	ins.ScrollBy(-1)
	if ins.followThink || ins.scroll != wantMax-1 {
		t.Fatalf("single upward scroll should pause follow at %d, got scroll=%d follow=%v", wantMax-1, ins.scroll, ins.followThink)
	}

	// Stream more live reasoning lines across redraws: offset stays pinned.
	for i := 41; i <= 45; i++ {
		a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{
			Kind: ui.KindReasoning, Text: "step2-line-" + itoa(i) + "\n",
		}})
		drawAt(a, 160, 20)
		if ins.scroll != wantMax-1 || ins.followThink {
			t.Fatalf("delta %d snapped scroll: got scroll=%d follow=%v, want scroll=%d follow=false", i, ins.scroll, ins.followThink, wantMax-1)
		}
	}

	// Step to older thought: displays from top (scroll == 0) without follow.
	ins.StepThought(-1, 2)
	if ins.thoughtIdx != 0 || ins.scroll != 0 || ins.followThink {
		t.Fatalf("expected older thought at top, got idx=%d scroll=%d follow=%v", ins.thoughtIdx, ins.scroll, ins.followThink)
	}
	frame := rectString(drawAt(a, 160, 20), ins.rect)
	if !strings.Contains(frame, "step1-line-1") {
		t.Fatalf("older thought did not start at top:\n%s", frame)
	}

	// Step back to latest live thought: restores bottom following cleanly.
	ins.StepThought(1, 2)
	if ins.thoughtIdx != -1 || !ins.followThink {
		t.Fatalf("expected return to latest thought with followThink=true, got idx=%d follow=%v", ins.thoughtIdx, ins.followThink)
	}
	frame = rectString(drawAt(a, 160, 20), ins.rect)
	if !strings.Contains(frame, "step2-line-45") {
		t.Fatalf("stepping back to latest live thought did not resume bottom follow:\n%s", frame)
	}
}

func TestNarrowInspectorModalOpenDismissResizeAndApprovalPrecedence(t *testing.T) {
	a, _ := newTestApp()
	a.adaptiveWork = true
	a.Dispatch(ActionResize{W: 160, H: 24})
	v := a.AddSession("S2", "wide-session")
	if !v.Inspector.Open || v.Inspector.modal {
		t.Fatalf("AddSession at 160 cols: open=%v modal=%v, want open=true modal=false", v.Inspector.Open, v.Inspector.modal)
	}
	a.Dispatch(ActionTurnStarted{SessionID: "S2"})
	a.Dispatch(ActionEvent{
		SessionID: "S2",
		Event:     ui.Event{Kind: ui.KindReasoning, Text: strings.Repeat("line\n", 15) + "narrow-live-thought"},
	})

	// 1. Shrinking from 160 -> 80 hides drawer without auto-opening modal and
	// renders liveThoughtPreview() above the working row.
	a.Dispatch(ActionResize{W: 80, H: 24})
	buf := drawAt(a, 80, 24)
	frame := bufferString(buf)
	if v.Inspector.modal || !a.overlayRect.Empty() || !v.Inspector.rect.Empty() {
		t.Fatalf("resize 160->80 must not auto-open modal: modal=%v overlay=%+v ins=%+v", v.Inspector.modal, a.overlayRect, v.Inspector.rect)
	}
	if !strings.Contains(frame, "narrow-live-thought") {
		t.Fatalf("resize 160->80 missing compact liveThoughtPreview:\n%s", frame)
	}

	// 2. Explicit Ctrl+B at 80 cols opens centered modal and sets v.Focus = CtxInspector.
	key(a, "ctrl+b")
	if !v.Inspector.Open || !v.Inspector.modal || v.Focus != CtxInspector {
		t.Fatalf("ctrl+b at 80 cols: open=%v modal=%v focus=%v, want true/true/CtxInspector", v.Inspector.Open, v.Inspector.modal, v.Focus)
	}
	buf = drawAt(a, 80, 24)
	if a.overlayRect.Empty() || v.Inspector.rect.Empty() || v.Focus != CtxInspector {
		t.Fatalf("modal draw failed or clobbered focus: overlay=%+v ins=%+v focus=%v", a.overlayRect, v.Inspector.rect, v.Focus)
	}

	// Wheel inside Inspector.rect scrolls modal; wheel outside is ignored.
	beforeScroll := v.Inspector.scroll
	a.Dispatch(ActionScroll{X: 0, Y: 0, Delta: -3})
	if v.Inspector.scroll != beforeScroll {
		t.Fatalf("wheel outside modal scrolled inspector from %d to %d", beforeScroll, v.Inspector.scroll)
	}
	a.Dispatch(ActionScroll{X: v.Inspector.rect.X + 2, Y: v.Inspector.rect.Y + 3, Delta: -3})
	if v.Inspector.scroll == beforeScroll {
		t.Fatalf("wheel inside modal Inspector.rect did not scroll (still %d)", v.Inspector.scroll)
	}

	// Copy with 'y' emits EffectCopy.
	effs := a.Dispatch(ActionRune{Runes: []rune{'y'}})
	var copied bool
	for _, e := range effs {
		if c, ok := e.(EffectCopy); ok && strings.Contains(c.Text, "narrow-live-thought") {
			copied = true
		}
	}
	if !copied {
		t.Fatalf("'y' in modal Inspector did not emit EffectCopy, got %#v", effs)
	}

	// 3. Blocking approval card takes visual and input precedence over open modal.
	reply := make(chan ui.Decision, 1)
	a.Dispatch(ActionApprovalRequest{
		SessionID: "S2",
		Request:   ui.Request{ID: "req-1", Rule: "exec.write", Reason: "allow write?"},
		Reply:     reply,
	})
	if a.inspectorModalOpen() {
		t.Fatal("inspectorModalOpen must be false while an approval card is active")
	}
	if a.Context() != CtxApproval {
		t.Fatalf("approval must take precedence over modal: context=%v, want CtxApproval", a.Context())
	}
	approvalBuf := drawAt(a, 80, 24)
	if !a.overlayRect.Empty() || !v.Inspector.rect.Empty() {
		t.Fatalf("modal Inspector painted over blocking approval card: overlay=%+v ins=%+v", a.overlayRect, v.Inspector.rect)
	}
	if !strings.Contains(bufferString(approvalBuf), "allow write?") {
		t.Fatalf("approval card not visible over modal:\n%s", bufferString(approvalBuf))
	}
	// Retire approval and verify modal can be dismissed by Esc, Ctrl+B, and outside click.
	v.PopApproval()
	key(a, "esc")
	if v.Inspector.Open || v.Inspector.modal || v.Focus != CtxPrompt {
		t.Fatalf("Esc did not dismiss modal and restore CtxPrompt: open=%v modal=%v focus=%v", v.Inspector.Open, v.Inspector.modal, v.Focus)
	}

	// Re-open via /inspector and dismiss via outside click.
	a.runCommand("inspector", "")
	if !v.Inspector.Open || !v.Inspector.modal || v.Focus != CtxInspector {
		t.Fatalf("/inspector at 80 cols failed: open=%v modal=%v focus=%v", v.Inspector.Open, v.Inspector.modal, v.Focus)
	}
	_ = drawAt(a, 80, 24)
	a.Dispatch(ActionClick{X: 0, Y: 0, Button: 1})
	if v.Inspector.Open || v.Inspector.modal || v.Focus != CtxPrompt {
		t.Fatalf("outside click did not dismiss modal: open=%v modal=%v focus=%v", v.Inspector.Open, v.Inspector.modal, v.Focus)
	}

	// Re-open modal at 80 cols, widen to 120 cols (clears modal, transitions to
	// drawer), then shrink back to 80 cols (hides drawer without popping modal).
	key(a, "ctrl+b")
	if !v.Inspector.modal {
		t.Fatal("expected modal open at 80 cols")
	}
	a.Dispatch(ActionResize{W: 120, H: 24})
	if v.Inspector.modal || !v.Inspector.Open {
		t.Fatalf("widening to 120 cols should clear modal and keep drawer open: open=%v modal=%v", v.Inspector.Open, v.Inspector.modal)
	}
	_ = drawAt(a, 120, 24)
	if v.Inspector.rect.Empty() || !a.overlayRect.Empty() {
		t.Fatalf("expected side-by-side drawer at 120 cols: ins=%+v overlay=%+v", v.Inspector.rect, a.overlayRect)
	}
	a.Dispatch(ActionResize{W: 80, H: 24})
	_ = drawAt(a, 80, 24)
	if v.Inspector.modal || !a.overlayRect.Empty() || !v.Inspector.rect.Empty() {
		t.Fatalf("shrinking back 120->80 must not re-open modal: modal=%v overlay=%+v ins=%+v", v.Inspector.modal, a.overlayRect, v.Inspector.rect)
	}
}
