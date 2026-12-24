package tui

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// stageHost is stubHost with a file to view.
type stageHost struct{ *stubHost }

func (stageHost) ReadWorkspaceFile(path string, _ int64) (FileReadResult, error) {
	return FileReadResult{Path: path, Content: "package demo\n\nfunc main() {}\n", Size: 30}, nil
}

func (stageHost) ReadArtifact(name string, _ int64) (FileReadResult, error) {
	return FileReadResult{}, errors.New("no artifact " + name)
}

func newTestStage(t *testing.T, change func(*StageConfig)) *Stage {
	t.Helper()
	cfg := StageConfig{Host: stageHost{&stubHost{}}, Cols: 100, Rows: 30, Animate: true}
	if change != nil {
		change(&cfg)
	}
	s, err := NewStage(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// stageKey is the terminal event for a key spelled as the binding table spells
// it.
func stageKey(t *testing.T, name string) input.Key {
	t.Helper()
	k := input.Key{}
	for prefix, mod := range map[string]input.Mod{"ctrl+": input.ModCtrl, "alt+": input.ModAlt} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			k.Mod, name = mod, rest
			break
		}
	}
	named := map[string]input.KeyType{
		"enter": input.KeyEnter, "esc": input.KeyEscape, "tab": input.KeyTab, "f1": input.KeyF1,
	}
	switch typ, ok := named[name]; {
	case ok:
		k.Type = typ
	case len(name) == 1:
		k.Runes = []rune(name)
	default:
		t.Fatalf("the test does not know the key %q", name)
	}
	return k
}

func press(t *testing.T, s *Stage, names ...string) []Effect {
	t.Helper()
	var effects []Effect
	for _, name := range names {
		effects = append(effects, s.Input(stageKey(t, name))...)
	}
	return effects
}

func typeOn(t *testing.T, s *Stage, text string) {
	t.Helper()
	for _, r := range text {
		s.Input(input.Key{Runes: []rune{r}})
	}
}

func renderStage(t *testing.T, s *Stage, out io.Writer) *render.Buffer {
	t.Helper()
	b, _, err := s.Render(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// populated is a stage with one session holding a prompt, a tool call and a
// reply that suggests a command.
func populated(t *testing.T, change func(*StageConfig)) *Stage {
	t.Helper()
	s := newTestStage(t, change)
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	typeOn(t, s, "how do I test this")
	press(t, s, "enter")
	s.Dispatch(ActionTurnStarted{SessionID: "S1"})
	for _, e := range []ui.Event{
		{Kind: ui.KindToolStart, Tool: "run_command", CallID: "c1", Text: `{"command":"go vet ./ui/tui"}`},
		{Kind: ui.KindToolResult, Tool: "run_command", CallID: "c1", Text: "ok"},
		{Kind: ui.KindText, Text: "Run it like this:\n\n```sh\ngo test ./ui/tui\n```\n"},
	} {
		s.Dispatch(ActionEvent{SessionID: "S1", Event: e})
	}
	s.Dispatch(ActionTurnEnded{SessionID: "S1"})
	return s
}

// overlaySteps opens every overlay the way an operator does. Each starts from a
// populated stage with the composer focused.
var overlaySteps = map[string]func(*testing.T, *Stage){
	"complete":    func(t *testing.T, s *Stage) { typeOn(t, s, "/") },
	"palette":     func(t *testing.T, s *Stage) { press(t, s, "ctrl+p") },
	"help":        func(t *testing.T, s *Stage) { press(t, s, "f1") },
	"sessions":    func(t *testing.T, s *Stage) { press(t, s, "ctrl+s") },
	"theme":       func(t *testing.T, s *Stage) { press(t, s, "ctrl+y") },
	"settings":    func(t *testing.T, s *Stage) { typeOn(t, s, "/settings"); press(t, s, "enter") },
	"search":      func(t *testing.T, s *Stage) { press(t, s, "ctrl+f") },
	"rename":      func(t *testing.T, s *Stage) { press(t, s, "ctrl+g", "r") },
	"copy":        func(t *testing.T, s *Stage) { press(t, s, "tab", "Y") },
	"suggestions": func(t *testing.T, s *Stage) { press(t, s, "alt+r") },
	"commands":    func(t *testing.T, s *Stage) { press(t, s, "alt+x") },
	"history":     func(t *testing.T, s *Stage) { press(t, s, "ctrl+r") },
	"file":        func(t *testing.T, s *Stage) { typeOn(t, s, "/view main.go"); press(t, s, "enter") },
}

func TestStageOpensEveryOverlay(t *testing.T) {
	for _, name := range OverlayNames() {
		t.Run(name, func(t *testing.T) {
			open := overlaySteps[name]
			if open == nil {
				t.Fatalf("no steps open the %q overlay", name)
			}
			s := populated(t, nil)
			before := renderStage(t, s, io.Discard)
			open(t, s)
			if got := s.State().Overlay; got != name {
				t.Fatalf("overlay = %q, want %q", got, name)
			}
			if !framesDiffer(before, renderStage(t, s, io.Discard)) {
				t.Fatal("the overlay changed nothing on screen")
			}
		})
	}
}

func TestOverlayNamesAreDistinctWords(t *testing.T) {
	names := OverlayNames()
	if len(names) != int(OverlayFileView) {
		t.Fatalf("%d names for %d overlays", len(names), int(OverlayFileView))
	}
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || seen[name] || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz") != "" {
			t.Errorf("overlay name %q is empty, repeated or not a word", name)
		}
		seen[name] = true
	}
}

// playEverything exercises what reads a clock: ages, timestamps, notices,
// spinners, an approval, the dashboard, the session picker and countdowns.
func playEverything(t *testing.T, s *Stage, between func()) ([]byte, []*render.Buffer) {
	t.Helper()
	var ansi bytes.Buffer
	var frames []*render.Buffer
	frame := func() {
		between()
		frames = append(frames, renderStage(t, s, &ansi))
		between()
	}
	frame()
	s.Advance(700 * time.Millisecond)
	frame()
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	s.Dispatch(ActionSessionAdded{ID: "S2", Title: "second"})
	s.Dispatch(ActionDaemonSync{Sessions: []DaemonSessionSummary{
		{ScheduleID: "d1", SessionID: "store-1", Prompt: "nightly", Status: "pending", RunAt: s.Now().Add(90 * time.Second)},
	}})
	typeOn(t, s, "hello")
	frame()
	press(t, s, "enter")
	s.Dispatch(ActionTurnStarted{SessionID: "S2"})
	s.Dispatch(ActionEvent{SessionID: "S2", Event: ui.Event{Kind: ui.KindReasoning, Text: "thinking about it"}})
	s.Advance(12 * time.Second)
	frame()
	s.Dispatch(ActionEvent{SessionID: "S2", Event: ui.Event{Kind: ui.KindText, Text: "an answer"}})
	s.Dispatch(ActionNotice{SessionID: "S2", Text: "a notice", Status: StatusWarn})
	frame()
	s.Dispatch(ActionApprovalRequest{SessionID: "S2", Reply: make(chan ui.Decision, 1), Request: ui.Request{
		ID: "A1", Rule: "file.write", Path: "a.go", Reason: "outside the lease", Grantable: true,
	}})
	frame()
	s.Advance(75 * time.Second)
	frame()
	press(t, s, "ctrl+g")
	s.Advance(time.Second)
	frame()
	press(t, s, "esc", "ctrl+s")
	frame()
	press(t, s, "esc", "ctrl+t")
	s.Advance(90 * time.Second)
	frame()
	for _, theme := range []string{"terminal", "light", "plain"} {
		if err := s.SetTheme(theme); err != nil {
			t.Fatal(err)
		}
		frame()
	}
	return ansi.Bytes(), frames
}

// Two stages given the same inputs give the same bytes and the same cells,
// whatever the machine's clock, zone and environment say meanwhile.
func TestStageIsDeterministic(t *testing.T) {
	wantANSI, wantFrames := playEverything(t, newTestStage(t, nil), func() {})

	zone := time.Local
	time.Local = time.FixedZone("elsewhere", 5*3600+1800)
	defer func() { time.Local = zone }()
	t.Setenv("MANVI_FX", "off")
	t.Setenv("COLORFGBG", "0;15")
	t.Setenv("MANVI_TUI_THEME", "light")
	gotANSI, gotFrames := playEverything(t, newTestStage(t, nil), func() { time.Sleep(60 * time.Millisecond) })

	if len(gotFrames) != len(wantFrames) {
		t.Fatalf("%d frames, want %d", len(gotFrames), len(wantFrames))
	}
	for i := range wantFrames {
		if framesDiffer(wantFrames[i], gotFrames[i]) {
			t.Errorf("frame %d differs:\n%s\n--- and ---\n%s", i, renderBufferText(wantFrames[i]), renderBufferText(gotFrames[i]))
		}
	}
	if !bytes.Equal(wantANSI, gotANSI) {
		t.Fatal("the ANSI output differs")
	}
}

// Every age a frame shows is measured on the virtual clock. Measured on the
// machine's, these would read as months.
func TestStageShowsVirtualAges(t *testing.T) {
	s := newTestStage(t, nil)
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	s.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "an answer"}})
	s.Dispatch(ActionApprovalRequest{SessionID: "S1", Reply: make(chan ui.Decision, 1), Request: ui.Request{
		ID: "A1", Rule: "file.write", Path: "a.go", Reason: "outside the lease", Grantable: true,
	}})
	s.Advance(75 * time.Second)
	shows := func(want string) {
		t.Helper()
		if text := renderBufferText(renderStage(t, s, io.Discard)); !strings.Contains(text, want) {
			t.Errorf("no %q on screen:\n%s", want, text)
		}
	}
	age := shortDuration(75 * time.Second)
	shows("blocked " + age)
	s.Advance(approvalQuiet) // the card has only now been seen, and takes no key yet
	press(t, s, "ctrl+g")
	shows(age + " ago")
	if err := s.Resize(160, 30); err != nil {
		t.Fatal(err)
	}
	shows("waiting " + age)

	s = newTestStage(t, nil)
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	s.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "an answer"}})
	s.Advance(75 * time.Second)
	press(t, s, "ctrl+s")
	shows(age + " ago")

	s = newTestStage(t, nil)
	s.Dispatch(ActionNotice{Text: "fades on its own", Status: StatusInfo})
	s.Advance(5 * time.Second)
	shows("fades on its own")
	s.Advance(2 * time.Second)
	if text := renderBufferText(renderStage(t, s, io.Discard)); strings.Contains(text, "fades on its own") {
		t.Error("a notice outlived its six virtual seconds")
	}

	s = newTestStage(t, func(c *StageConfig) {
		c.Start = time.Date(2026, 3, 1, 14, 5, 0, 0, time.FixedZone("there", -7*3600))
	})
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	s.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindTurnStart, Text: "a prompt"}})
	shows("14:05")
}

func TestStageTypingAndSubmitting(t *testing.T) {
	host := &stubHost{}
	s := newTestStage(t, func(c *StageConfig) { c.Host = host })
	if effects := press(t, s, "ctrl+n"); len(effects) != 1 || effects[0] != (EffectNewSession{}) {
		t.Fatalf("ctrl+n asked for %#v", effects)
	}
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	typeOn(t, s, "fix the parser")
	if text := renderBufferText(renderStage(t, s, io.Discard)); !strings.Contains(text, "fix the parser") {
		t.Fatalf("the draft is not on screen:\n%s", text)
	}
	effects := press(t, s, "enter")
	if len(effects) != 1 || effects[0] != (EffectSubmit{SessionID: "S1", Text: "fix the parser"}) {
		t.Fatalf("enter asked for %#v", effects)
	}
	if len(host.submitted) != 0 {
		t.Fatal("the stage performed an effect it should only return")
	}
}

func TestStageAdvanceTicksOnTheVirtualClock(t *testing.T) {
	s := newTestStage(t, nil)
	start := s.Now()
	for range 10 {
		s.Advance(10 * time.Millisecond)
	}
	if s.app.tick != 1 {
		t.Fatalf("ten advances of 10ms ticked %d times, want 1", s.app.tick)
	}
	s.Advance(time.Second)
	if s.app.tick != 11 || s.Now().Sub(start) != 1100*time.Millisecond {
		t.Fatalf("tick %d at %s, want 11 at 1.1s", s.app.tick, s.Now().Sub(start))
	}
	for _, d := range []time.Duration{-1, MaxStageAdvance + 1} {
		s.Advance(d)
		if s.app.tick != 11 || s.Now().Sub(start) != 1100*time.Millisecond {
			t.Fatalf("an advance of %s moved the clock", d)
		}
		if _, _, err := s.Render(io.Discard); err == nil {
			t.Fatalf("an advance of %s was refused in silence", d)
		}
		renderStage(t, s, io.Discard) // reported once
	}
}

func TestStageWithoutAnimationHoldsStill(t *testing.T) {
	for _, animate := range []bool{true, false} {
		s := newTestStage(t, func(c *StageConfig) { c.Animate = animate })
		before := renderStage(t, s, io.Discard)
		s.Advance(3 * time.Second)
		if moved := framesDiffer(before, renderStage(t, s, io.Discard)); moved != animate {
			t.Errorf("Animate %v: the empty screen moved = %v", animate, moved)
		}
	}
}

func TestStageSizeBounds(t *testing.T) {
	for _, size := range [][2]int{{0, 30}, {100, 0}, {-1, 30}, {MaxStageCols + 1, 30}, {100, MaxStageRows + 1}, {1 << 40, 1 << 40}} {
		if _, err := NewStage(StageConfig{Host: &stubHost{}, Cols: size[0], Rows: size[1]}); err == nil {
			t.Errorf("NewStage took %v", size)
		}
		s := populated(t, nil)
		if err := s.Resize(size[0], size[1]); err == nil {
			t.Errorf("Resize took %v", size)
		}
		s.Dispatch(ActionResize{W: size[0], H: size[1]})
		if _, _, err := s.Render(io.Discard); err == nil {
			t.Errorf("a dispatched resize to %v was refused in silence", size)
		}
		if st := s.State(); st.Cols != 100 || st.Rows != 30 || s.app.width != 100 {
			t.Errorf("a refused resize left the stage at %dx%d", st.Cols, st.Rows)
		}
	}
	for _, size := range [][2]int{{1, 1}, {40, 12}, {240, 80}, {MaxStageCols, MaxStageRows}} {
		s := populated(t, nil)
		if effects := s.Input(input.Resize{W: size[0], H: size[1]}); len(effects) != 0 {
			t.Errorf("a resize asked for %#v", effects)
		}
		b := renderStage(t, s, io.Discard)
		if b.W != size[0] || b.H != size[1] {
			t.Errorf("frame is %dx%d, want %v", b.W, b.H, size)
		}
	}
}

func TestStageRefusesABadConfig(t *testing.T) {
	if _, err := NewStage(StageConfig{Cols: 80, Rows: 24}); err == nil {
		t.Error("a stage was built without a host")
	}
	if _, err := NewStage(StageConfig{Host: &stubHost{}, Cols: 80, Rows: 24, Theme: "sepia"}); err == nil {
		t.Error("a stage was built with a theme nobody has")
	}
	s := newTestStage(t, nil)
	if err := s.SetTheme("sepia"); err == nil || s.State().Theme != "dark" {
		t.Errorf("SetTheme(sepia) = %v, theme %q", err, s.State().Theme)
	}
	if _, _, err := s.Render(nil); err == nil {
		t.Error("Render took a nil writer")
	}
}

// Everything the harness, a store or a subprocess can put words into goes
// through the cleaning the live loop does.
func TestStageKeepsEscapeSequencesOutOfTheOutput(t *testing.T) {
	const hostile = "\x1b]0;PWNED\x07\x1b]52;c;cHduZWQ=\x07\x1b[31337m\u009d8;;http://evil\u009c\x1bP1$r\x1b\\visible"
	s := newTestStage(t, nil)
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: hostile})
	s.Dispatch(ActionSessionAdded{ID: "S2", Title: "second"})
	var out bytes.Buffer
	check := func(where string) {
		t.Helper()
		s.Repaint()
		b := renderStage(t, s, &out)
		if !strings.Contains(renderBufferText(b), "visible") {
			t.Fatalf("%s: the text itself is not on screen, so this proves nothing:\n%s", where, renderBufferText(b))
		}
		for _, bad := range []string{"\x1b]0;", "\x1b]52", "\x1b[31337m", "\x1bP", "\x07", "\u009d", "\u009c"} {
			if bytes.Contains(out.Bytes(), []byte(bad)) {
				t.Errorf("%s: %q reached the terminal", where, bad)
			}
		}
		out.Reset()
	}
	check("a title")
	for _, kind := range []ui.Kind{ui.KindText, ui.KindNotice, ui.KindError} {
		s.Dispatch(ActionEvent{SessionID: "S2", Event: ui.Event{Kind: kind, Text: hostile}})
	}
	check("an event")
	s.Dispatch(ActionNotice{Text: hostile, Status: StatusWarn})
	check("a notice")
	s.Dispatch(ActionTurnEnded{SessionID: "S2", Err: errors.New(hostile)})
	check("a turn's error")
	s.Dispatch(ActionApprovalRequest{SessionID: "S2", Request: ui.Request{ID: "A1", Rule: "r", Path: hostile, Reason: hostile, Grantable: true}})
	check("an approval")
}

// The card's type-ahead gate runs on the virtual clock: real time passing does
// not open it, and a script that types too early is refused like an operator.
func TestStageHonoursTheApprovalGate(t *testing.T) {
	s := populated(t, nil)
	reply := make(chan ui.Decision, 1)
	s.Dispatch(ActionApprovalRequest{SessionID: "S1", Reply: reply, Request: ui.Request{
		ID: "A1", Rule: "file.write", Path: "a.go", Reason: "outside the lease", Grantable: true,
	}})
	attempt := func() []Effect {
		typeOn(t, s, "2")
		press(t, s, "enter")
		typeOn(t, s, "reviewed")
		return press(t, s, "enter")
	}
	if s.Advance(time.Minute); grantsIn(attempt()) {
		t.Fatal("a card nobody has seen was answered")
	}
	renderStage(t, s, io.Discard)
	time.Sleep(approvalQuiet + 50*time.Millisecond)
	if grantsIn(attempt()) {
		t.Fatal("real time opened the gate")
	}
	if _, ok := answered(reply); ok || s.State().Approvals != 1 {
		t.Fatal("type-ahead answered the card")
	}
	renderStage(t, s, io.Discard)
	s.Advance(approvalQuiet)
	typeOn(t, s, "2")
	renderStage(t, s, io.Discard)
	press(t, s, "enter")
	renderStage(t, s, io.Discard)
	typeOn(t, s, "reviewed")
	if !grantsIn(press(t, s, "enter")) {
		t.Fatalf("a deliberate answer was not taken:\n%s", renderBufferText(renderStage(t, s, io.Discard)))
	}
	if s.State().Approvals != 0 {
		t.Fatal("the answered card is still waiting")
	}
}

func TestStageFramesAreIndependent(t *testing.T) {
	s := populated(t, nil)
	first := renderStage(t, s, io.Discard)
	kept := first.Clone()
	press(t, s, "f1")
	s.Advance(time.Second)
	second := renderStage(t, s, io.Discard)
	if framesDiffer(first, kept) {
		t.Fatal("a later draw changed a frame already returned")
	}
	keptSecond := second.Clone()
	second.Fill(second.Bounds(), 'X', render.Plain)
	s.Repaint()
	if framesDiffer(keptSecond, renderStage(t, s, io.Discard)) {
		t.Fatal("writing on a returned frame reached the stage")
	}
}

func TestStageWritesDeltasUntilRepaint(t *testing.T) {
	s := populated(t, nil)
	var first, idle, full bytes.Buffer
	renderStage(t, s, &first)
	renderStage(t, s, &idle)
	s.Repaint()
	renderStage(t, s, &full)
	if first.Len() == 0 || idle.Len() != 0 || full.Len() < first.Len()/2 {
		t.Fatalf("first %d bytes, idle %d, repaint %d", first.Len(), idle.Len(), full.Len())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestStageRepaintsAfterAFailedWrite(t *testing.T) {
	s := populated(t, nil)
	if _, _, err := s.Render(failingWriter{}); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("err = %v, want the writer's", err)
	}
	var out bytes.Buffer
	renderStage(t, s, &out)
	if !strings.Contains(out.String(), "first") && out.Len() < 1000 {
		t.Fatalf("the frame after a failed write was a delta of %d bytes", out.Len())
	}
}

func TestStageState(t *testing.T) {
	s := newTestStage(t, func(c *StageConfig) { c.Theme = "light" })
	want := StageState{Mode: "session", Focus: "global", Theme: "light", Cols: 100, Rows: 30}
	if got := s.State(); got != want {
		t.Fatalf("empty stage: %+v, want %+v", got, want)
	}
	if bg, fg := s.Colors(); bg != Light().Bg || fg != Light().Fg {
		t.Fatalf("colours %v %v are not the light theme's", bg, fg)
	}
	s.Dispatch(ActionSessionAdded{ID: "S1", Title: "first"})
	s.Dispatch(ActionSessionAdded{ID: "S2", Title: "second"})
	s.Dispatch(ActionTurnStarted{SessionID: "S2"})
	for _, id := range []string{"A1", "A2"} {
		s.Dispatch(ActionApprovalRequest{SessionID: "S1", Reply: make(chan ui.Decision, 1), Request: ui.Request{ID: id, Rule: "r", Path: "p"}})
	}
	want = StageState{Mode: "session", Focus: "prompt", Sessions: 2, Session: "S2", Busy: true, Approvals: 2, Theme: "light", Cols: 100, Rows: 30}
	if got := s.State(); got != want {
		t.Fatalf("two sessions: %+v, want %+v", got, want)
	}
	press(t, s, "ctrl+g")
	if got := s.State(); got.Mode != "dashboard" || got.Focus != "dashboard" {
		t.Fatalf("dashboard: %+v", got)
	}
	effects := s.RemoveSession("S1")
	if len(effects) != 2 || grantsIn(effects) {
		t.Fatalf("removing a blocked session gave %#v, want two refusals", effects)
	}
	if got := s.State(); got.Sessions != 1 || got.Approvals != 0 {
		t.Fatalf("after removal: %+v", got)
	}
}

func TestStageTablesAreCopies(t *testing.T) {
	cmds, keys := BuiltinCommands(), Bindings()
	if len(cmds) != len(uiCommands) || len(keys) != len(bindings) {
		t.Fatalf("%d commands and %d bindings, want %d and %d", len(cmds), len(keys), len(uiCommands), len(bindings))
	}
	for i := range cmds {
		cmds[i].Name = "gone"
		for j := range cmds[i].Aliases {
			cmds[i].Aliases[j] = "gone"
		}
	}
	for i := range keys {
		keys[i].Keys[0] = "gone"
	}
	if _, ok := uiCommandSpec("gone"); ok || resolve("gone", CtxGlobal) != CmdNone {
		t.Fatal("editing a returned table changed the app's own")
	}
}

// The live loop and a stage given the same actions show the same thing.
func TestStageMatchesTheRunner(t *testing.T) {
	s := newTestStage(t, nil)
	r := &Runner{
		cfg:      Config{Host: stageHost{&stubHost{}}, Scrubber: credentials.NewScrubber()},
		app:      newAppFor(Dark(), stageHost{&stubHost{}}, render.TrueColor, true),
		actions:  make(chan Action, 64),
		sessions: map[string]*sessionCoordinator{},
		done:     make(chan struct{}),
	}
	r.app.now, r.app.zone, r.app.fx = s.Now, time.UTC, true
	r.app.setTheme("dark")
	r.painter = newFramePainter(100, 30, render.TrueColor, render.GraphicsNone)
	for _, act := range []Action{
		ActionResize{W: 100, H: 30},
		ActionSessionAdded{ID: "S1", Title: "first\x1b[2J"},
		ActionTurnStarted{SessionID: "S1"},
		ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, At: s.Now(), Text: "reply \x1b]0;x\x07 done"}},
		ActionSetDraft{SessionID: "S1", Text: "a draft"},
		ActionTick{},
	} {
		s.Dispatch(act)
		r.apply(context.Background(), act)
		var live, staged bytes.Buffer
		if _, err := flushFrame(r.app, r.painter, &live); err != nil {
			t.Fatal(err)
		}
		renderStage(t, s, &staged)
		if !bytes.Equal(live.Bytes(), staged.Bytes()) {
			t.Fatalf("%T: the runner and the stage wrote different frames", act)
		}
	}
}

func TestInputDecoderDropsARepeatedMotion(t *testing.T) {
	var d inputDecoder
	at := func(x int) input.Mouse { return input.Mouse{X: x, Action: input.MouseMotion} }
	var got []int
	for _, x := range []int{0, 0, 1, 1, 0} {
		for _, act := range d.actions(at(x)) {
			motion, ok := act.(ActionMotion)
			if !ok {
				t.Fatalf("a motion decoded to %T", act)
			}
			got = append(got, motion.X)
		}
	}
	if !slices.Equal(got, []int{0, 1, 0}) {
		t.Fatalf("motions = %v, want 0 1 0", got)
	}
}

// wallClockAllowed is every place in this package that may touch the machine's
// clock, and why. Anything that affects state or a frame reads App.clock.
var wallClockAllowed = map[string]string{
	"agentview.go clock clockOr(nil)":                   "a nil view has no clock to ask",
	"approval.go NewApprovalCard clockOr(nil)":          "a card built with no app; the app sets its own arrival time",
	"overlay.go SessionsOverlayWithDaemon clockOr(nil)": "exported for callers with no app; the app uses sessionsOverlay",
	"app.go clockOr Now":                                "the one fallback, for a clock nobody supplied",
	"run.go Sink Now":                                   "stamps live harness events, off the UI loop",
	"run.go waitTurns NewTimer":                         "bounds how long quitting waits for real goroutines",
	"run.go Run NewTicker":                              "the live animation tick",
	"run.go Run NewTimer":                               "paces real frames",
	"run.go Run Now":                                    "paces real frames",
	"run.go Run Since":                                  "paces real frames",
	"run.go runEffect NewTimer":                         "bounds the wait for a real turn to drain",
}

func TestNothingReadsTheWallClockDirectly(t *testing.T) {
	reads := []string{"Now", "Since", "Until", "Sleep", "After", "AfterFunc", "Tick", "NewTimer", "NewTicker"}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	scanned := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanned++
		src, err := os.ReadFile(name) // #nosec G304 -- a source file of this package, from the glob above.
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		local := ""
		for _, imp := range parsed.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); path == "time" {
				local = "time"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		if local == "." {
			t.Errorf("%s dot-imports time, which hides its reads from this test", name)
		}
		for _, decl := range parsed.Decls {
			where := "package-level"
			if fn, ok := decl.(*ast.FuncDecl); ok {
				where = fn.Name.Name
			}
			ast.Inspect(decl, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok && len(call.Args) == 1 {
					// Asking the fallback for no clock is a direct read too.
					fn, isName := call.Fun.(*ast.Ident)
					if arg, ok := call.Args[0].(*ast.Ident); ok && isName && fn.Name == "clockOr" && arg.Name == "nil" {
						key := name + " " + where + " clockOr(nil)"
						used[key] = true
						if wallClockAllowed[key] == "" {
							t.Errorf("%s: clockOr(nil) in %s reads the wall clock", fset.Position(call.Pos()), where)
						}
					}
				}
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || !slices.Contains(reads, sel.Sel.Name) {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); !ok || x.Name != local {
					return true
				}
				key := name + " " + where + " " + sel.Sel.Name
				used[key] = true
				if wallClockAllowed[key] == "" {
					t.Errorf("%s: time.%s in %s; read App.clock instead, or allow it here with a reason",
						fset.Position(sel.Pos()), sel.Sel.Name, where)
				}
				return true
			})
		}
	}
	if scanned < 20 {
		t.Fatalf("scanned %d files; this is not running in the package directory", scanned)
	}
	for key := range wallClockAllowed {
		if !used[key] {
			t.Errorf("%q is allowed and no longer there; remove it", key)
		}
	}
}

// A stage opens no image itself. The path goes to OpenImage, or is refused.
func TestStageNeverOpensAnImageFromDisk(t *testing.T) {
	bait := filepath.Join(t.TempDir(), "private.png")
	if err := os.WriteFile(bait, makeMultimodalTestPNG(t, 16, 16), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ui.LoadImageFile(bait); err != nil {
		t.Fatalf("the bait is not an image a live run would attach: %v", err)
	}
	attach := func(s *Stage) string {
		s.Dispatch(ActionSessionAdded{ID: "s1", Title: "one"})
		s.app.runCommand("attach", bait)
		buf, _, err := s.Render(io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for y := range buf.H {
			for x := range buf.W {
				if r := buf.Cell(x, y).R; r != 0 {
					text.WriteRune(r)
				}
			}
		}
		return text.String()
	}
	if got := attach(newTestStage(t, nil)); strings.Contains(got, "/4 attached") || !strings.Contains(got, "a stage opens no files") {
		t.Errorf("with no OpenImage: %s", got)
	}
	var asked string
	s := newTestStage(t, func(cfg *StageConfig) {
		cfg.OpenImage = func(path string) (ui.ImageAttachment, error) {
			asked = path
			return ui.ImageAttachment{}, errors.New("not in this story")
		}
	})
	if got := attach(s); asked != bait || !strings.Contains(got, "not in this story") || strings.Contains(got, "/4 attached") {
		t.Errorf("OpenImage was asked for %q: %s", asked, got)
	}
}
