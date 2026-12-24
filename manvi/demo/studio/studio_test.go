package studio

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"hash/maphash"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// hostSource is parsed once: every studio the tests open asks for it.
var hostSource = sync.OnceValues(func() (*ast.File, error) {
	return parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", "cmd", "manvi", "tui.go"), nil, 0)
})

// hostCommandsFromSource reads the names in cmd/manvi's own table, which a test
// here cannot import, so a command added there fails here until it has a scene.
func hostCommandsFromSource(t *testing.T) []tui.CommandSpec {
	t.Helper()
	f, err := hostSource()
	if err != nil {
		t.Fatal(err)
	}
	var out []tui.CommandSpec
	ast.Inspect(f, func(n ast.Node) bool {
		decl, ok := n.(*ast.ValueSpec)
		if !ok || decl.Names[0].Name != "hostSlashCommands" {
			return true
		}
		ast.Inspect(decl, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			var c tui.CommandSpec
			for _, e := range lit.Elts {
				kv, ok := e.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				if sel, ok := kv.Value.(*ast.SelectorExpr); ok && sel.Sel.Name == "ArgsNone" {
					c.ArgPolicy = tui.ArgsNone
				}
				if _, ok := kv.Value.(*ast.CallExpr); ok && key.Name == "Args" {
					// The one call the table makes: the usage of the command
					// whose name was just read.
					c.Args = clidocs.FormatCommandArgs(c.Name)
				}
				val, ok := kv.Value.(*ast.BasicLit)
				if !ok || val.Kind != token.STRING {
					continue
				}
				text, err := strconv.Unquote(val.Value)
				if err != nil {
					t.Fatal(err)
				}
				switch key.Name {
				case "Name":
					c.Name = text
				case "Args":
					c.Args = text
				case "Summary":
					c.Summary = text
				}
			}
			if c.Name != "" {
				out = append(out, c)
			}
			return true
		})
		return false
	})
	if len(out) < 20 {
		t.Fatalf("read only %d host commands; the table has moved or changed shape", len(out))
	}
	return out
}

func testCatalog(t *testing.T) Catalog {
	return Catalog{
		HostCommands: hostCommandsFromSource(t),
		Settings:     []tui.SettingSpec{{Key: "harness.posture", Value: "strict", Origin: "default", Mutable: "startup", Choices: []string{"strict", "advisory"}}},
	}
}

func newStudio(t *testing.T, opts Options) *Studio {
	t.Helper()
	if opts.Catalog.HostCommands == nil {
		opts.Catalog = testCatalog(t)
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustStep(t *testing.T, s *Studio, step spec.Step) spec.Receipt {
	t.Helper()
	r := s.Step(t.Context(), step)
	if !r.OK {
		t.Fatalf("%+v: %s: %s\n%s", step, r.Code, r.Message, s.Text())
	}
	return r
}

// restart empties the recording and leaves the screen as it is, so a sweep over
// every segment neither meets the limits nor holds frames nothing will read.
func restart(s *Studio) *Studio {
	s.frames, s.marks, s.receipts, s.cells, s.start = nil, nil, nil, 0, s.now
	return s
}

// Every segment opens from the screen the one before it left, forwards and
// backwards, and from the two that are hardest to leave.
func TestGotoOpensEverySegmentFromAnyScreen(t *testing.T) {
	s := newStudio(t, Options{})
	segs := s.Segments()
	order := slices.Clone(segs)
	slices.Reverse(order)
	order = append(order, segs...)
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "event:approval.request"})
	for _, seg := range order {
		s = restart(s)
		r := s.Step(t.Context(), spec.Step{Do: spec.VerbGoto, Segment: seg.ID})
		if !r.OK {
			t.Errorf("%s: %s: %s\n%s", seg.ID, r.Code, r.Message, s.Text())
		}
		if r.State.Segment != seg.ID {
			t.Errorf("after %s the state names %q", seg.ID, r.State.Segment)
		}
	}
	for _, trap := range []string{"event:approval.request", "event:question", "overlay:help", "overlay:file", "view:turn", "view:dashboard"} {
		for _, to := range []string{"view:launch", "view:session", "policy:blocked", "event:approval.request"} {
			s := newStudio(t, Options{})
			mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: trap})
			mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: to})
		}
	}
}

// "manvi demo play" records at the size of the terminal it runs in.
func TestSegmentsOpenAtOtherSizes(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {200, 60}} {
		s := newStudio(t, Options{Cols: size[0], Rows: size[1]})
		for _, seg := range s.Segments() {
			s = restart(s)
			if r := s.Step(t.Context(), spec.Step{Do: spec.VerbGoto, Segment: seg.ID}); !r.OK {
				t.Errorf("%s at %dx%d: %s\n%s", seg.ID, size[0], size[1], r.Message, s.Text())
			}
		}
		for _, tour := range mustTours(t) {
			tour.Cols, tour.Rows = size[0], size[1]
			if _, err := Record(t.Context(), Options{Catalog: testCatalog(t)}, tour); err != nil {
				t.Errorf("at %dx%d: %v", size[0], size[1], err)
			}
		}
	}
}

func mustTours(t *testing.T) []spec.Tour {
	t.Helper()
	tours, err := Tours()
	if err != nil {
		t.Fatal(err)
	}
	return tours
}

func TestSegmentsAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, seg := range newStudio(t, Options{}).Segments() {
		if seen[seg.ID] {
			t.Errorf("%s is listed twice", seg.ID)
		}
		seen[seg.ID] = true
		if seg.Title == "" || seg.Summary == "" || !seg.Fictional || !strings.HasPrefix(seg.ID, string(seg.Kind)+":") {
			t.Errorf("badly described: %+v", seg)
		}
		if seg.Labs != (seg.Kind == spec.SegmentLabs) || seg.Labs && (!strings.HasPrefix(seg.Title, "Labs:") || !strings.Contains(seg.Summary, "Scripted data")) {
			t.Errorf("%s does not say plainly that it is Labs: %+v", seg.ID, seg)
		}
		if err := (spec.Step{Do: spec.VerbMark, Name: MarkName(seg.ID)}).Validate(); err != nil {
			t.Errorf("MarkName(%s): %v", seg.ID, err)
		}
	}
	for _, id := range sceneOrder() {
		if !seen[id] {
			t.Errorf("scene %s is offered by no segment", id)
		}
	}
	if len(scenes()) != len(sceneOrder()) {
		t.Errorf("%d scenes under %d ids", len(sceneOrder()), len(scenes()))
	}
}

func TestLabsCaptionsSayTheDataIsScripted(t *testing.T) {
	s := newStudio(t, Options{})
	for _, seg := range s.Segments() {
		if !seg.Labs {
			continue
		}
		mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: seg.ID})
		mustStep(t, s, spec.Step{Do: spec.VerbCaption, Text: "A Labs session."})
		if !strings.Contains(strings.ToLower(s.caption), "scripted data") {
			t.Errorf("%s: caption %q", seg.ID, s.caption)
		}
	}
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:session"})
	if s.caption != "" {
		t.Errorf("the Labs caption %q outlived the Labs segment", s.caption)
	}
	for _, f := range s.Recording(spec.Tour{}).Frames {
		if strings.Contains(spec.PlainText(f.Buffer), "labs-vm") && !strings.Contains(strings.ToLower(f.Caption), "scripted data") {
			t.Fatalf("the frame at %s shows Labs under the caption %q", f.At, f.Caption)
		}
	}
}

func TestUncoveredIsDerivedFromTheCatalogues(t *testing.T) {
	cat := testCatalog(t)
	if got := Uncovered(cat); len(got) != 0 {
		t.Fatalf("no segment shows %v", got)
	}
	more := cat
	more.HostCommands = append(slices.Clone(cat.HostCommands), tui.CommandSpec{Name: "teleport"})
	if got := Uncovered(more); !slices.Equal(got, []string{"slash:teleport"}) {
		t.Errorf("a new command: %v", got)
	}
	noSettings := cat
	noSettings.Settings = nil
	if got := Uncovered(noSettings); !slices.Contains(got, "overlay:settings") {
		t.Errorf("with no settings the picker cannot open, but Uncovered says %v", got)
	}
	for id, add := range map[string]func(*features){
		"overlay:minimap":    func(f *features) { f.overlays = append(f.overlays, "minimap") },
		"event:hologram":     func(f *features) { f.kinds = append(f.kinds, "hologram") },
		"policy:shrugged":    func(f *features) { f.outcomes = append(f.outcomes, "shrugged") },
		"view:theme-sepia":   func(f *features) { f.themes = append(f.themes, "sepia") },
		"slash:ui-only-verb": func(f *features) { f.commands = append(f.commands, "ui-only-verb") },
	} {
		f := featuresOf(cat)
		add(&f)
		if got := uncovered(f, stageSegments(f, scenes(), cat)); !slices.Equal(got, []string{id}) {
			t.Errorf("adding %s: uncovered = %v", id, got)
		}
	}
}

func TestEventKindsMatchTheirSource(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "..", "ui", "event.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []ui.Kind
	for _, d := range f.Decls {
		gen, ok := d.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, sp := range gen.Specs {
			vs, ok := sp.(*ast.ValueSpec)
			if !ok || len(vs.Values) != 1 || !strings.HasPrefix(vs.Names[0].Name, "Kind") {
				continue
			}
			if lit, ok := vs.Values[0].(*ast.BasicLit); ok {
				text, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				declared = append(declared, ui.Kind(text))
			}
		}
	}
	listed := eventKinds()
	slices.Sort(declared)
	slices.Sort(listed)
	if len(declared) == 0 || !slices.Equal(declared, listed) {
		t.Errorf("ui/event.go declares %v\nthe studio lists    %v", declared, listed)
	}
}

// A segment that shows a palette must not leave it behind, and a theme step must.
func TestOnlyAThemeStepOutlivesItsSegment(t *testing.T) {
	s := newStudio(t, Options{})
	if r := mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:theme-plain"}); r.State.Theme != "plain" {
		t.Errorf("the plain segment is %s", r.State.Theme)
	}
	if r := mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:session"}); r.State.Theme != "dark" {
		t.Errorf("after the plain segment the screen is %s", r.State.Theme)
	}
	mustStep(t, s, spec.Step{Do: spec.VerbTheme, Name: "light"})
	if r := mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:dashboard"}); r.State.Theme != "light" {
		t.Errorf("after a theme step the next segment is %s", r.State.Theme)
	}
}

func TestThemesMatchTheStage(t *testing.T) {
	s := newStudio(t, Options{})
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "overlay:theme"})
	text := strings.ToLower(s.Text())
	for _, name := range themeNames() {
		if !strings.Contains(text, name) {
			t.Errorf("the picker does not offer %s", name)
		}
	}
}

func TestEveryBindingKeyParses(t *testing.T) {
	n := 0
	for _, b := range tui.Bindings() {
		for _, name := range b.Keys {
			n++
			if _, ok := parseKey(name); !ok {
				t.Errorf("binding %q uses %q, which does not parse", b.Label, name)
			}
		}
	}
	if n == 0 {
		t.Fatal("there are no bindings")
	}
	for _, name := range []string{"", "ctrl+", "hyper+q", "ctrl+ctrl+a", strings.Repeat("a", 60), "\x1b[A"} {
		if _, ok := parseKey(name); ok {
			t.Errorf("%q parsed as a key", name)
		}
	}
}

// hashSeed is shared by the runs being compared.
var hashSeed = maphash.MakeSeed()

func recordingHash(t *testing.T, rec spec.Recording) [32]byte {
	t.Helper()
	h := sha256.New()
	var cells maphash.Hash
	cells.SetSeed(hashSeed)
	for _, f := range rec.Frames {
		_, _ = fmt.Fprintf(h, "%d %+v %q %d\n", f.At, f.Cursor, f.Caption, len(f.ANSI))
		h.Write(f.ANSI)
		for y := range f.Buffer.H {
			for x := range f.Buffer.W {
				maphash.WriteComparable(&cells, f.Buffer.Cell(x, y))
			}
		}
	}
	_, _ = fmt.Fprintf(h, "%d\n", cells.Sum64())
	rest, err := json.Marshal([]any{rec.Receipts, fmt.Sprintf("%+v %d", rec.Marks, rec.Duration)}, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	h.Write(rest)
	return [32]byte(h.Sum(nil))
}

func TestToursPlayWholeAndTheSameTwice(t *testing.T) {
	opts := Options{Catalog: testCatalog(t), Shell: fakeShell{}, Animate: true}
	tours, err := newStudio(t, opts).Tours()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, tour := range tours {
		ids = append(ids, tour.ID)
		t.Run(tour.ID, func(t *testing.T) {
			play := func() [32]byte {
				rec, err := Record(t.Context(), opts, tour)
				if err != nil {
					t.Fatal(err)
				}
				if len(rec.Receipts) != len(tour.Steps) {
					t.Fatalf("%d receipts for %d steps", len(rec.Receipts), len(tour.Steps))
				}
				if rec.Duration <= 0 || rec.Duration > spec.MaxRecording {
					t.Fatalf("runs %s", rec.Duration)
				}
				last, cells := time.Duration(-1), 0
				for i, f := range rec.Frames {
					if f.At <= last || f.At >= rec.Duration {
						t.Fatalf("frame %d is at %s, after %s, in %s", i, f.At, last, rec.Duration)
					}
					last = f.At
					cells += f.Buffer.W * f.Buffer.H
				}
				if cells > MaxRecordedCells {
					t.Fatalf("keeps %d cells", cells)
				}
				for _, m := range rec.Marks {
					if m.Frame < 0 || m.Frame >= len(rec.Frames) || rec.Frames[m.Frame].At > m.At ||
						m.Frame+1 < len(rec.Frames) && rec.Frames[m.Frame+1].At <= m.At {
						t.Errorf("mark %s at %s names frame %d, which was not on screen", m.Name, m.At, m.Frame)
					}
				}
				t.Logf("%s, %d frames, %d cells, about %d MB, %d marks", rec.Duration, len(rec.Frames), cells, cells*40>>20, len(rec.Marks))
				return recordingHash(t, rec)
			}
			first, second := play(), play()
			if first != second {
				t.Error("two runs differ")
			}
		})
	}
	if want := append(embeddedTours(), "cli", "all"); !slices.Equal(ids, want) {
		t.Errorf("tours are %v, want %v", ids, want)
	}
}

func TestTheAllTourOpensAndMarksEverySegment(t *testing.T) {
	s := newStudio(t, Options{Shell: fakeShell{}})
	tours, err := s.Tours()
	if err != nil {
		t.Fatal(err)
	}
	all := tours[len(tours)-1]
	marked, at := map[string]string{}, ""
	for _, step := range all.Steps {
		switch step.Do {
		case spec.VerbGoto:
			at = step.Segment
		case spec.VerbMark:
			if was, twice := marked[step.Name]; twice {
				t.Errorf("%s and %s share the mark %s", was, at, step.Name)
			}
			marked[step.Name] = at
		}
	}
	for _, seg := range s.Segments() {
		if marked[MarkName(seg.ID)] != seg.ID {
			t.Errorf("all does not open %s and mark it %s", seg.ID, MarkName(seg.ID))
		}
	}
	if _, err := ToursFor([]spec.Segment{{ID: "cli:a.b", Kind: spec.SegmentCLI, Title: "x", Summary: "x"}, {ID: "cli:a-b", Kind: spec.SegmentCLI, Title: "x", Summary: "x"}}); err == nil {
		t.Error("two segments with one mark name were given one still between them")
	}
	if !all.Labs {
		t.Error("all shows Labs segments and is not marked as showing them")
	}
	many := make([]spec.Segment, spec.MaxSteps)
	for i := range many {
		many[i] = spec.Segment{ID: "cli:x" + strconv.Itoa(i), Kind: spec.SegmentCLI, Title: "x", Summary: "x"}
	}
	if _, err := ToursFor(many); err == nil {
		t.Error("a tour past the step limit was built")
	}
}

func TestStepsThatDoNothingAreNotOK(t *testing.T) {
	s := newStudio(t, Options{Shell: fakeShell{}})
	at := func(seg string) { mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: seg}) }
	at("view:session")
	for _, c := range []struct {
		from string
		step spec.Step
		code string
	}{
		{"", spec.Step{Do: "dance"}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbGoto, Segment: "view:nowhere"}, spec.CodeUnknownSegment},
		{"", spec.Step{Do: spec.VerbKey, Key: "hyper+q"}, spec.CodeUnknownKey},
		{"", spec.Step{Do: spec.VerbType, Text: "a\x1b[2Jb"}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbType, Text: strings.Repeat("a", spec.MaxStepText+1)}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbExpect, Text: "no such words"}, spec.CodeExpectFailed},
		{"", spec.Step{Do: spec.VerbResize, Cols: 1, Rows: 1}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbResize, Cols: 1 << 30, Rows: 1 << 30}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbTheme, Name: "sepia"}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbMark, Name: "../escape"}, spec.CodeBadStep},
		{"", spec.Step{Do: spec.VerbWait, MS: -1}, spec.CodeBadStep},
		{"cli:fake", spec.Step{Do: spec.VerbKey, Key: "enter"}, spec.CodeUnavailable},
		{"cli:fake", spec.Step{Do: spec.VerbType, Text: "x"}, spec.CodeUnavailable},
		{"cli:fake", spec.Step{Do: spec.VerbTheme, Name: "light"}, spec.CodeUnavailable},
	} {
		if c.from != "" {
			at(c.from)
		}
		if r := s.Step(t.Context(), c.step); r.OK || r.Code != c.code || r.Message == "" {
			t.Errorf("%.60v: %+v, want %s", c.step, r, c.code)
		}
	}
	at("view:session")
	mustStep(t, s, spec.Step{Do: spec.VerbMark, Name: "one"})
	if r := s.Step(t.Context(), spec.Step{Do: spec.VerbMark, Name: "one"}); r.OK {
		t.Error("the same mark was accepted twice")
	}
}

// A tour may come from a stranger. However a path reaches the composer, the file
// it names on this machine is not opened.
func TestNoPathReachesTheRealDisk(t *testing.T) {
	img, err := demoImage()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "private.png")
	if err := os.WriteFile(path, img.Data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ui.LoadImageFile(path); err != nil {
		t.Fatalf("the bait is not an image the TUI would attach: %v", err)
	}
	typed := func(text string) spec.Step { return spec.Step{Do: spec.VerbType, Text: text} }
	key := func(name string) spec.Step { return spec.Step{Do: spec.VerbKey, Key: name} }
	for name, c := range map[string]struct {
		from  string
		steps []spec.Step
	}{
		"typed":     {"view:session", []spec.Step{typed("/attach " + path), key("enter")}},
		"quoted":    {"view:session", []spec.Step{typed("/ATTACH \"" + path + "\""), key("enter")}},
		"ctrl+j":    {"view:session", []spec.Step{typed("/attach " + path), key("ctrl+j")}},
		"completed": {"view:session", []spec.Step{typed("/att"), key("enter"), typed(path), key("enter")}},
		"mention":   {"view:session", []spec.Step{typed("look at @" + path), key("tab"), key("enter")}},
		"busy":      {"view:turn", []spec.Step{typed("/attach " + path), key("enter")}},
		"history":   {"view:session", []spec.Step{typed("/attach " + path), key("enter"), key("up"), key("enter")}},
		"narrow":    {"view:session", []spec.Step{{Do: spec.VerbResize, Cols: spec.MinCols, Rows: 30}, typed("/attach " + path), key("enter")}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStudio(t, Options{Cols: 200, Rows: 40})
			mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: c.from})
			for _, step := range append(c.steps, spec.Step{Do: spec.VerbWait, MS: 500}) {
				// A step may be refused: what matters is what is never shown.
				s.Step(t.Context(), step)
			}
			for _, f := range s.Recording(spec.Tour{}).Frames {
				text := spec.PlainText(f.Buffer)
				if strings.Contains(text, "[image:") || strings.Contains(text, "/4 attached") || len(f.Buffer.Images()) != 0 {
					t.Fatalf("the file was attached:\n%s", text)
				}
			}
		})
	}
	// A paste reaches the stage only from a script, and is held to the same.
	s := newStudio(t, Options{Cols: 200, Rows: 40})
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:session"})
	for _, text := range []string{path, "file://" + path, "/attach " + path} {
		if err := s.dispatch(t.Context(), tui.ActionPaste{Text: text}); err != nil {
			t.Fatal(err)
		}
		s.Step(t.Context(), key("enter"))
		if screen := s.Text(); strings.Contains(screen, "[image:") || strings.Contains(screen, "/4 attached") {
			t.Fatalf("pasting %q attached the file:\n%s", text, screen)
		}
	}
	// The image the project does have can be attached, so the refusals above are
	// about the path.
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "slash:attach"})
	mustStep(t, s, spec.Step{Do: spec.VerbExpect, Text: "[image: lamp.png"})
}

func TestAnswersContinueTheScript(t *testing.T) {
	for _, c := range []struct {
		segment string
		steps   []spec.Step
		want    string
	}{
		{"event:approval.request", []spec.Step{{Do: spec.VerbKey, Key: "esc"}}, "stays local"},
		{"event:question", []spec.Step{{Do: spec.VerbType, Text: "2"}}, "cap the delay at 2 minutes"},
	} {
		s := newStudio(t, Options{})
		mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: c.segment})
		mustStep(t, s, spec.Step{Do: spec.VerbWait, MS: 500})
		for _, step := range c.steps {
			mustStep(t, s, step)
		}
		mustStep(t, s, spec.Step{Do: spec.VerbWait, MS: 3000})
		r := mustStep(t, s, spec.Step{Do: spec.VerbExpect, Text: c.want})
		if r.State.Approvals != 0 || r.State.Busy {
			t.Errorf("%s: after the answer the state is %+v", c.segment, r.State)
		}
	}
}

func TestSessionsOpenAndClose(t *testing.T) {
	s := newStudio(t, Options{})
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:dashboard"})
	before := mustStep(t, s, spec.Step{Do: spec.VerbWait, MS: 6000}).State.Sessions
	mustStep(t, s, spec.Step{Do: spec.VerbKey, Key: "ctrl+n"})
	if got := s.state().Sessions; got != before+1 {
		t.Errorf("ctrl+n left %d sessions, from %d", got, before)
	}
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "view:dashboard"})
	mustStep(t, s, spec.Step{Do: spec.VerbKey, Key: "ctrl+x"})
	if got := s.state().Sessions; got != before-1 {
		t.Errorf("ctrl+x left %d sessions, from %d", got, before)
	}
}

func TestLimitsAreRefusedAndTheRecordingSurvives(t *testing.T) {
	s := newStudio(t, Options{})
	var last spec.Receipt
	for range 30 {
		if last = s.Step(t.Context(), spec.Step{Do: spec.VerbWait, MS: 30_000}); !last.OK {
			break
		}
	}
	if last.Code != spec.CodeTooLong {
		t.Fatalf("waiting past the limit answered %+v", last)
	}
	if rec := s.Recording(spec.Tour{}); rec.Duration > spec.MaxRecording || len(rec.Frames) == 0 {
		t.Errorf("%d frames in %s", len(rec.Frames), rec.Duration)
	}

	s = newStudio(t, Options{})
	mustStep(t, s, spec.Step{Do: spec.VerbCaption, Text: "first"})
	s.cells = MaxRecordedCells - 1
	n := len(s.frames)
	r := s.Step(t.Context(), spec.Step{Do: spec.VerbCaption, Text: "second"})
	if r.Code != spec.CodeTooLong || len(s.frames) != n {
		t.Errorf("past the cell budget: %+v, %d frames from %d", r, len(s.frames), n)
	}

	s = newStudio(t, Options{})
	for range maxReceipts {
		s.Step(t.Context(), spec.Step{Do: "dance"})
	}
	if r := s.Step(t.Context(), spec.Step{Do: spec.VerbWait, MS: 1}); r.Code != spec.CodeTooLong || len(s.receipts) != maxReceipts {
		t.Errorf("past the step limit: %+v with %d receipts", r, len(s.receipts))
	}
}

// Text and State answer from the last drawing when nothing has happened since,
// and never when something has.
func TestTheScreenIsNeverStale(t *testing.T) {
	s := newStudio(t, Options{Shell: fakeShell{}})
	for _, step := range []spec.Step{
		{Do: spec.VerbGoto, Segment: "view:session"},
		{Do: spec.VerbType, Text: "hello"},
		{Do: spec.VerbTheme, Name: "light"},
		{Do: spec.VerbResize, Cols: 90, Rows: 28},
		{Do: spec.VerbKey, Key: "ctrl+p"},
		{Do: spec.VerbGoto, Segment: "view:turn"},
		{Do: spec.VerbWait, MS: 1230},
		{Do: spec.VerbGoto, Segment: "view:theme-plain"},
		{Do: spec.VerbGoto, Segment: "cli:fake"},
	} {
		mustStep(t, s, step)
		if err := s.probe(); err != nil {
			t.Fatal(err)
		}
		kept := s.screen
		s.drawn = false
		if err := s.probe(); err != nil {
			t.Fatal(err)
		}
		if !sameCells(kept, s.screen) {
			t.Errorf("after %+v the screen kept is not the one the stage draws", step)
		}
	}
}

func TestUnchangedFramesAreNotKept(t *testing.T) {
	s := newStudio(t, Options{Shell: fakeShell{}})
	mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: "cli:fake"})
	n := len(s.frames)
	mustStep(t, s, spec.Step{Do: spec.VerbWait, MS: 10_000})
	mustStep(t, s, spec.Step{Do: spec.VerbMark, Name: "still"})
	rec := s.Recording(spec.Tour{})
	if len(rec.Frames) != n || rec.Marks[0].Frame != n-1 {
		t.Errorf("a still picture went from %d frames to %d, mark %+v", n, len(rec.Frames), rec.Marks[0])
	}
	// The snapshot is the caller's own.
	rec.Frames[0].Caption = "changed"
	if s.frames[0].Caption == "changed" {
		t.Error("a recording shares its frame list with the studio")
	}
}

func TestACancelledContextStopsEverything(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s := newStudio(t, Options{})
	for _, step := range []spec.Step{{Do: spec.VerbWait, MS: 100}, {Do: spec.VerbGoto, Segment: "view:session"}, {Do: spec.VerbExpect, Text: "x"}} {
		if r := s.Step(ctx, step); r.OK {
			t.Errorf("%s succeeded after cancellation", step.Do)
		}
	}
}

func TestRecordReturnsWhatPlayedBeforeAFailure(t *testing.T) {
	tour := spec.Tour{Version: spec.Version, ID: "broken", Title: "Broken", Cols: 100, Rows: 30, Steps: []spec.Step{
		{Do: spec.VerbGoto, Segment: "view:session"}, {Do: spec.VerbExpect, Text: "no such words"}, {Do: spec.VerbWait, MS: 100},
	}}
	rec, err := Record(t.Context(), Options{Catalog: testCatalog(t)}, tour)
	if err == nil || len(rec.Receipts) != 2 || rec.Receipts[1].Code != spec.CodeExpectFailed || len(rec.Frames) == 0 {
		t.Errorf("err %v, receipts %+v, %d frames", err, rec.Receipts, len(rec.Frames))
	}
	tour.Steps[0].Segment = "view:nowhere"
	if _, err := Record(t.Context(), Options{Catalog: testCatalog(t)}, tour); err == nil {
		t.Error("a tour of an unknown segment was recorded")
	}
}

func TestBadOptionsAreRefused(t *testing.T) {
	for _, o := range []Options{{Cols: 1, Rows: 1}, {Cols: 100000, Rows: 30}, {FPS: -1}, {FPS: MaxFPS + 1}, {Theme: "sepia"}, {Shell: clashingShell{}}} {
		if _, err := New(o); err == nil {
			t.Errorf("%+v was accepted", o)
		}
	}
}

func TestABadShellFrameIsReported(t *testing.T) {
	s := newStudio(t, Options{Shell: fakeShell{}})
	for _, id := range []string{"cli:nil", "cli:small", "cli:fails"} {
		if r := s.Step(t.Context(), spec.Step{Do: spec.VerbGoto, Segment: id}); r.OK || r.State.Segment == id {
			t.Errorf("%s: %+v", id, r)
		}
	}
}

func TestResizeAndThemeHold(t *testing.T) {
	s := newStudio(t, Options{Shell: fakeShell{}})
	for _, seg := range []string{"view:session", "event:approval.request", "cli:fake"} {
		mustStep(t, s, spec.Step{Do: spec.VerbGoto, Segment: seg})
		for _, size := range [][2]int{{spec.MinCols, spec.MinRows}, {spec.MaxCols, spec.MaxRows}, {80, 24}} {
			r := mustStep(t, s, spec.Step{Do: spec.VerbResize, Cols: size[0], Rows: size[1]})
			f := s.frames[len(s.frames)-1]
			if r.State.Cols != size[0] || r.State.Rows != size[1] || f.Buffer.W != size[0] || f.Buffer.H != size[1] {
				t.Errorf("%s at %v: state %+v, frame %dx%d", seg, size, r.State, f.Buffer.W, f.Buffer.H)
			}
		}
	}
}

// The organisation refusal is shown from constants, because the path gate reads
// the repository it judges for. This holds them to what that gate says.
func TestOrgRefusalIsWhatTheGateSays(t *testing.T) {
	root := t.TempDir()
	gate := policy.FileGate{Root: root, HardRules: true, OrgForbiddenChanges: []string{orgForbiddenPath}}
	d := gate.EvaluateFileChange(orgForbiddenPath, bundleTask(), dc.OpModify, false)
	if d.Rule != policy.RuleOrgForbiddenChange || d.Reason != orgForbiddenText || d.Severity != policy.Hard {
		t.Errorf("the gate says %+v", d)
	}
}

// fakeShell is a CLI with one good segment and three broken ones.
type fakeShell struct{}

func (fakeShell) Segments() []spec.Segment {
	return []spec.Segment{{ID: "cli:fake", Kind: spec.SegmentCLI, Title: "manvi version", Summary: "The build."}}
}

func (fakeShell) Frame(_ context.Context, id string, cols, rows int) (*render.Buffer, error) {
	if id != "cli:fake" {
		return nil, errors.New("no such segment")
	}
	b := render.NewBuffer(cols, rows)
	b.SetCell(0, 0, render.Cell{R: '$'})
	return b, nil
}

type clashingShell struct{ fakeShell }

func (clashingShell) Segments() []spec.Segment {
	return []spec.Segment{{ID: "view:session", Kind: spec.SegmentView, Title: "x", Summary: "x"}}
}
