package tui

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// styleSequence returns exactly what a terminal at this profile would be sent
// for a style: the real reduction and the real attributes, not a
// re-implementation of either.
func styleSequence(t *testing.T, s render.Style, p render.Profile) string {
	t.Helper()
	var b bytes.Buffer
	if err := render.WriteLines(&b, p, []render.Line{render.Styled("x", s)}); err != nil {
		t.Fatalf("writing a styled line: %v", err)
	}
	return b.String()
}

// sequenceFor is styleSequence for a bare foreground colour.
func sequenceFor(t *testing.T, c render.Color, p render.Profile) string {
	t.Helper()
	return styleSequence(t, render.Style{Fg: c}, p)
}

// The five outcomes the harness exists to keep apart — passed, demoted,
// blocked, granted, degraded — must reach the terminal distinguishable at every
// depth the harness resolves.
//
// This asserts the style, not the colour, and the distinction is the finding
// rather than a convenience. Sixteen colours are six hues and four greys. The
// palette needs more than six hues: Granted is an orange and Degraded a purple,
// and the sixteen contain neither, so those two land on a neighbour's slot no
// matter how good the reduction is. A test that compared only the colours would
// therefore be asserting something unsatisfiable — and, worse, the property that
// actually matters is what the terminal is sent, which is colour and attributes
// together.
//
// Both faults this covers were invisible to a colour-by-colour reading of the
// theme. The reduction collapsed load-bearing colours onto bright black, and the
// attribute fallback that was supposed to catch that was keyed to the plain
// *theme* rather than the resolved *profile*, so it never ran on a real
// 16-colour terminal.
func TestOutcomeStatesStayDistinguishable(t *testing.T) {
	outcomes := []struct {
		name string
		kind StatusKind
	}{
		{"passed", StatusPass},
		{"demoted", StatusWarn},
		{"blocked", StatusBlock},
		{"granted", StatusGranted},
		{"degraded", StatusDegraded},
	}
	profiles := []struct {
		name string
		p    render.Profile
	}{
		{"truecolor", render.TrueColor},
		{"256", render.ANSI256},
		{"16", render.ANSI16},
		{"none", render.NoColor},
	}
	for _, theme := range []string{"dark", "light", "plain"} {
		for _, prof := range profiles {
			t.Run(theme+"/"+prof.name, func(t *testing.T) {
				t.Setenv("MANVI_TUI_THEME", theme)
				th := PickTheme(prof.p, true)
				painted := make(map[string]string, len(outcomes))
				for _, o := range outcomes {
					seq := styleSequence(t, th.Status(o.kind), prof.p)
					if prior, clash := painted[seq]; clash {
						t.Fatalf("%s and %s are both painted as %q; a %s terminal cannot tell them apart",
							prior, o.name, seq, prof.name)
					}
					painted[seq] = o.name
				}
			})
		}
	}
}

// Info is not one of the five outcomes, but it shares Degraded's slot at
// sixteen colours — both are the only blues in the palette — and a note about a
// check that could not run must not read as an ordinary informational line.
func TestDegradedIsNotJustInfo(t *testing.T) {
	for _, theme := range []string{"dark", "light"} {
		t.Run(theme, func(t *testing.T) {
			t.Setenv("MANVI_TUI_THEME", theme)
			th := PickTheme(render.ANSI16, true)
			info := styleSequence(t, th.Status(StatusInfo), render.ANSI16)
			degraded := styleSequence(t, th.Status(StatusDegraded), render.ANSI16)
			if info == degraded {
				t.Fatalf("a degraded check and an informational line are both painted as %q", info)
			}
		})
	}
}

// The brand is a red and Danger is a red, and the whole harness rests on a
// blocked write being unmistakable. Truecolor is the easy case; the one that
// matters is a 16-colour terminal, where two reds that reduce to the same slot
// would make a focus ring and a refusal identical.
//
// This paints both through the real reduction at every profile rather than
// comparing the hexes, because the hexes differing proves nothing about what
// arrives at the terminal.
func TestAccentStaysSeparableFromDanger(t *testing.T) {
	profiles := []struct {
		name string
		p    render.Profile
	}{
		{"truecolor", render.TrueColor},
		{"256", render.ANSI256},
		{"16", render.ANSI16},
	}
	for _, th := range []Theme{Dark(), Light()} {
		for _, prof := range profiles {
			t.Run(th.Name+"/"+prof.name, func(t *testing.T) {
				accent := sequenceFor(t, th.Accent, prof.p)
				for name, other := range map[string]render.Color{
					"danger":  th.Danger,
					"info":    th.Info,
					"success": th.Success,
				} {
					if accent == sequenceFor(t, other, prof.p) {
						t.Fatalf("the accent and %s reduce to the same sequence %q at %s",
							name, accent, prof.name)
					}
				}
			})
		}
	}
}

// relativeLuminance is the WCAG definition, on the components a Color can
// report.
func relativeLuminance(t *testing.T, c render.Color) float64 {
	t.Helper()
	r, g, b, ok := c.RGBA()
	if !ok {
		t.Fatal("a themed colour has no components; it defaulted to the terminal's own")
	}
	channel := func(v uint8) float64 {
		f := float64(v) / 255
		if f <= 0.04045 {
			return f / 12.92
		}
		return math.Pow((f+0.055)/1.055, 2.4)
	}
	return 0.2126*channel(r) + 0.7152*channel(g) + 0.0722*channel(b)
}

func contrast(t *testing.T, a, b render.Color) float64 {
	t.Helper()
	la, lb := relativeLuminance(t, a), relativeLuminance(t, b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// A dark red is easy to pick and easy to pick too dark. The accent carries the
// mark, the focus ring, and the session title, so it is held to the 3:1 floor
// for large and bold text on its own surface — the floor it was chosen against,
// asserted rather than remembered.
func TestAccentIsLegibleOnItsSurface(t *testing.T) {
	for _, th := range []Theme{Dark(), Light()} {
		t.Run(th.Name, func(t *testing.T) {
			if got := contrast(t, th.Accent, th.Bg); got < 3 {
				t.Fatalf("accent on the background is %.2f:1, below the 3:1 floor", got)
			}
			// Body text over a selection is small text, which is the stricter
			// 4.5:1 case.
			if got := contrast(t, th.Fg, th.Selection); got < 4.5 {
				t.Fatalf("foreground on the selection fill is %.2f:1, below the 4.5:1 floor", got)
			}
		})
	}

	// TerminalTheme paints over render.Default, so verify it against simulated
	// host backgrounds for both light (#ffffff) and dark (#0d1117) polarity.
	terminalCases := []struct {
		name      string
		colorfgbg string
		hostBg    render.Color
	}{
		{"terminal/light", "0;15", render.Hex("#ffffff")},
		{"terminal/dark", "15;0", render.Hex("#0d1117")},
	}
	for _, tc := range terminalCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COLORFGBG", tc.colorfgbg)
			th := TerminalTheme()
			if !th.Bg.IsDefault() || !th.BgInset.IsDefault() {
				t.Fatalf("TerminalTheme Bg=%v BgInset=%v, want Default", th.Bg, th.BgInset)
			}
			if got := contrast(t, th.Fg, tc.hostBg); got < 4.5 {
				t.Fatalf("primary foreground on host %v is %.2f:1, below the 4.5:1 floor", tc.hostBg, got)
			}
			if got := contrast(t, th.Accent, tc.hostBg); got < 3.0 {
				t.Fatalf("accent on host %v is %.2f:1, below the 3.0:1 floor", tc.hostBg, got)
			}
			if got := contrast(t, th.Fg, th.Selection); got < 4.5 {
				t.Fatalf("foreground on selection is %.2f:1, below the 4.5:1 floor", got)
			}
			if got := contrast(t, th.Fg, th.BgOverlay); got < 4.5 {
				t.Fatalf("foreground on overlay surface is %.2f:1, below the 4.5:1 floor", got)
			}
		})
	}
}

// The mark's fold is two colours, so the two must still be two after a
// terminal's depth has been applied to them. At sixteen colours both brand reds
// used to land on the same slot, which drew every fold as red on red. The
// comparison is on the escapes actually written, because that is the only
// place the reduction happens.
func TestRibbonFacesStayApartAtEveryDepth(t *testing.T) {
	for _, name := range []string{"dark", "light"} {
		for _, profile := range []render.Profile{render.ANSI16, render.ANSI256, render.TrueColor} {
			c := PickThemeByNameUnchecked(name, profile, true).Logo()
			lit, shade := sequenceFor(t, c.Lit.Fg, profile), sequenceFor(t, c.Shade.Fg, profile)
			if lit == sequenceFor(t, render.Default, profile) {
				t.Fatalf("%s at %v: the lit face was written with no colour: %q", name, profile, lit)
			}
			if lit == shade {
				t.Fatalf("%s at %v: both faces are written as %q", name, profile, lit)
			}

			// The same has to hold while the mark moves. A glint blends each
			// face toward a third colour, and two blends that were apart as
			// colours can reduce to one slot. Every cell holding both faces is
			// checked at every tick of an unfold, a scheduled glint and a
			// nudged one.
			folds := 0
			for tick := range 150 {
				m := logo.Motion{Live: true, Tick: tick, Nudge: 60}
				for _, l := range logo.LinesAt(logo.SizeFull, c, true, "", 200, m) {
					for _, span := range l {
						if span.Style.Bg == c.Lit.Bg || strings.TrimSpace(span.Text) == "" {
							continue
						}
						folds++
						fg, bg := sequenceFor(t, span.Style.Fg, profile), sequenceFor(t, span.Style.Bg, profile)
						if fg == bg {
							t.Fatalf("%s at %v tick %d: a fold is written %q on the same colour", name, profile, tick, fg)
						}
					}
				}
			}
			if folds == 0 {
				t.Fatalf("%s at %v: no fold was drawn in 150 ticks, so nothing was checked", name, profile)
			}
		}
	}
}

// At sixteen colours the theme lends the mark no glint, so once it has
// unfolded it is the still mark at every tick.
func TestSixteenColourMarkHasNoGlint(t *testing.T) {
	c := PickThemeByNameUnchecked("dark", render.ANSI16, true).Logo()
	still := logo.Lines(logo.SizeFull, c, true, "", 200)
	for tick := 12; tick < 150; tick++ {
		got := logo.LinesAt(logo.SizeFull, c, true, "", 200, logo.Motion{Live: true, Tick: tick, Nudge: 60})
		if !reflect.DeepEqual(got, still) {
			t.Fatalf("tick %d: the sixteen-colour mark was recoloured", tick)
		}
	}
	if full := PickThemeByNameUnchecked("dark", render.TrueColor, true).Logo(); full.Glint.IsDefault() {
		t.Fatal("the truecolor theme lends the mark no glint either")
	}
}

// The plain theme is the fallback that makes the status distinctions survive
// NO_COLOR, and the mark must not draw a solid tile of the terminal's own
// foreground into it.
// A polarity the terminal itself reported replaces the environment's guess,
// and an explicit theme still outranks both.
func TestPickThemeForUsesMeasuredPolarity(t *testing.T) {
	t.Setenv("MANVI_TUI_THEME", "")
	t.Setenv("COLORFGBG", "15;0") // the environment says dark
	if th := PickThemeFor(render.TrueColor, true, true); th.Name != "light" {
		t.Fatalf("measured light picked %q, want light", th.Name)
	}
	if th := PickThemeFor(render.TrueColor, true, false); th.Name != "dark" {
		t.Fatalf("measured dark picked %q, want dark", th.Name)
	}
	if th := PickThemeFor(render.NoColor, true, true); th.Name != "plain" {
		t.Fatalf("NoColor picked %q, want plain", th.Name)
	}
	t.Setenv("MANVI_TUI_THEME", "dark")
	if th := PickThemeFor(render.TrueColor, true, true); th.Name != "dark" {
		t.Fatalf("explicit theme lost to measured polarity: %q", th.Name)
	}
}

func TestPlainThemeDrawsNoTile(t *testing.T) {
	if NoColorTheme().LogoBlocks() {
		t.Fatal("the plain theme reports that it can draw the block mark")
	}
	unicode := Dark()
	unicode.Unicode = true
	if !unicode.LogoBlocks() {
		t.Fatal("a unicode dark theme cannot draw the block mark")
	}
}

func TestPickThemeRespectsColorFGBGPolarity(t *testing.T) {
	t.Run("light background auto-selects light", func(t *testing.T) {
		t.Setenv("MANVI_TUI_THEME", "")
		t.Setenv("COLORFGBG", "0;15")
		th := PickTheme(render.TrueColor, true)
		if th.Name != "light" {
			t.Fatalf("PickTheme with COLORFGBG=0;15 returned %q, want light", th.Name)
		}
	})
	t.Run("dark background auto-selects dark", func(t *testing.T) {
		t.Setenv("MANVI_TUI_THEME", "")
		t.Setenv("COLORFGBG", "15;0")
		th := PickTheme(render.TrueColor, true)
		if th.Name != "dark" {
			t.Fatalf("PickTheme with COLORFGBG=15;0 returned %q, want dark", th.Name)
		}
	})
	t.Run("explicit env overrides COLORFGBG", func(t *testing.T) {
		t.Setenv("MANVI_TUI_THEME", "dark")
		t.Setenv("COLORFGBG", "0;15")
		th := PickTheme(render.TrueColor, true)
		if th.Name != "dark" {
			t.Fatalf("PickTheme with explicit dark returned %q, want dark", th.Name)
		}
	})
	t.Run("NoColor profile always picks plain", func(t *testing.T) {
		t.Setenv("MANVI_TUI_THEME", "")
		t.Setenv("COLORFGBG", "0;15")
		th := PickTheme(render.NoColor, true)
		if th.Name != "plain" {
			t.Fatalf("PickTheme with NoColor returned %q, want plain", th.Name)
		}
	})
}

func assertBufferPureASCII(t *testing.T, name string, b *render.Buffer) {
	t.Helper()
	for y := 0; y < b.H; y++ {
		for x := 0; x < b.W; x++ {
			c := b.Cell(x, y)
			if c.R > 0x7F {
				t.Fatalf("%s emitted non-ASCII rune %q (U+%04X) at (%d,%d)", name, c.R, c.R, x, y)
			}
			for _, r := range c.Comb {
				if r > 0x7F {
					t.Fatalf("%s emitted non-ASCII combining rune U+%04X at (%d,%d)", name, r, x, y)
				}
			}
		}
	}
}

func rowHasAttr(b *render.Buffer, y int, attr render.Attr) bool {
	for x := 0; x < b.W; x++ {
		if b.Cell(x, y).Style.Attrs&attr == attr {
			return true
		}
	}
	return false
}

func bufRowText(b *render.Buffer, y int) string {
	var sb strings.Builder
	for x := 0; x < b.W; x++ {
		c := b.Cell(x, y)
		if c.R != 0 {
			sb.WriteRune(c.R)
		}
	}
	return sb.String()
}

func TestMonochromeDashboardSelectionDistinctFromActive(t *testing.T) {
	th := NoColorTheme()
	th.Unicode = true
	g := th.Glyphs()

	v1 := NewAgentView("s1", "active-session")
	v2 := NewAgentView("s2", "selected-session")
	views := []*AgentView{v1, v2}

	var d Dashboard
	d.sel = 1 // s2 selected, s1 active
	b := render.NewBuffer(100, 20)
	d.Draw(b, b.Bounds(), th, views, "s1", 0, false)

	activeRow, selectedRow := -1, -1
	for y := 0; y < b.H; y++ {
		txt := bufRowText(b, y)
		if strings.Contains(txt, "active-session") {
			activeRow = y
		}
		if strings.Contains(txt, "selected-session") {
			selectedRow = y
		}
	}
	if activeRow < 0 || selectedRow < 0 {
		t.Fatalf("could not locate dashboard rows: active=%d selected=%d", activeRow, selectedRow)
	}
	if !strings.Contains(bufRowText(b, activeRow), g.Caret) {
		t.Fatalf("active row %q missing active caret %q", bufRowText(b, activeRow), g.Caret)
	}
	if !strings.Contains(bufRowText(b, selectedRow), g.Prompt) {
		t.Fatalf("selected row %q missing selection marker %q", bufRowText(b, selectedRow), g.Prompt)
	}
	if !rowHasAttr(b, selectedRow, render.Reverse) {
		t.Fatalf("selected dashboard row lacks Reverse attribute under NoColorTheme")
	}
	if rowHasAttr(b, activeRow, render.Reverse) {
		t.Fatalf("unselected active dashboard row unexpectedly has Reverse attribute")
	}
}

func TestMonochromeScrollbackHighlights(t *testing.T) {
	th := NoColorTheme()
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindText, Text: "alpha match line"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file"})
	s.Append(ui.Event{Kind: ui.KindText, Text: "beta match line"})
	s.Append(ui.Event{Kind: ui.KindTurnStart})
	s.Append(ui.Event{Kind: ui.KindText, Text: "gamma drag target"})

	s.SetSearch("match", th)
	// First match is selected by SetSearch; second match is a non-selected search match.
	s.hoverEntry = 1

	b := render.NewBuffer(80, 20)
	s.Draw(b, b.Bounds(), th, true)

	selectedY, matchY, dragY := -1, -1, -1
	for y := 0; y < b.H; y++ {
		txt := bufRowText(b, y)
		switch {
		case strings.Contains(txt, "alpha match line"):
			selectedY = y
		case strings.Contains(txt, "beta match line"):
			matchY = y
		case strings.Contains(txt, "gamma drag target"):
			dragY = y
		}
	}
	if selectedY < 0 || matchY < 0 || dragY < 0 {
		t.Fatalf("missing scrollback rows: selected=%d match=%d drag=%d", selectedY, matchY, dragY)
	}
	if !rowHasAttr(b, selectedY, render.Reverse) {
		t.Fatalf("selected scrollback row lacks Reverse attribute under NoColorTheme")
	}
	if !rowHasAttr(b, matchY, render.Underline) {
		t.Fatalf("non-selected search match row lacks Underline attribute under NoColorTheme")
	}

	// Verify drag span and hover band helpers apply distinct attributes under NoColorTheme.
	dragBand := render.Rect{X: 2, Y: dragY, W: 5, H: 1}
	th.HighlightDragSpan(b, dragBand)
	if b.Cell(2, dragY).Style.Attrs&(render.Reverse|render.Underline) != (render.Reverse | render.Underline) {
		t.Fatalf("drag span cell attrs = %v, want Reverse|Underline", b.Cell(2, dragY).Style.Attrs)
	}
	hoverBand := render.Rect{X: 10, Y: dragY, W: 4, H: 1}
	th.HighlightHoverBand(b, hoverBand)
	if b.Cell(10, dragY).Style.Attrs&render.Underline == 0 {
		t.Fatalf("hover band cell attrs = %v, want Underline", b.Cell(10, dragY).Style.Attrs)
	}
}

func TestMonochromeOverlayPreservesStatusAttrsAndSelectionMarker(t *testing.T) {
	th := NoColorTheme()
	th.Unicode = true
	g := th.Glyphs()

	o := NewOverlay(OverlaySessions, "items", []Item{
		{Label: "first-pass", Status: StatusPass, Value: "1"},
		{Label: "second-blocked", Status: StatusBlock, Value: "2"},
		{Label: "third-granted", Status: StatusGranted, Value: "3"},
		{Label: "fourth-degraded", Status: StatusDegraded, Value: "4"},
	}, false)

	b := render.NewBuffer(70, 12)
	o.Draw(b, b.Bounds(), th)

	findRow := func(needle string) int {
		for y := 0; y < b.H; y++ {
			if strings.Contains(bufRowText(b, y), needle) {
				return y
			}
		}
		t.Fatalf("row containing %q not found in overlay", needle)
		return -1
	}

	yFirst := findRow("first-pass")
	yBlock := findRow("second-blocked")
	yGrant := findRow("third-granted")
	yDeg := findRow("fourth-degraded")

	if !strings.Contains(bufRowText(b, yFirst), g.Prompt+" first-pass") {
		t.Fatalf("selected overlay row %q missing leading marker %q", bufRowText(b, yFirst), g.Prompt)
	}
	if !rowHasAttr(b, yFirst, render.Reverse) {
		t.Fatalf("selected overlay row lacks Reverse attribute under NoColorTheme")
	}
	if !rowHasAttr(b, yBlock, render.Bold|render.Reverse) {
		t.Fatalf("StatusBlock overlay row dropped Bold|Reverse attributes")
	}
	if !rowHasAttr(b, yGrant, render.Underline) {
		t.Fatalf("StatusGranted overlay row dropped Underline attribute")
	}
	if !rowHasAttr(b, yDeg, render.Italic|render.Underline) {
		t.Fatalf("StatusDegraded overlay row dropped Italic|Underline attributes")
	}
}

func TestStatusBarPostureYoloDistinguishableUnderReducedPalettes(t *testing.T) {
	themes := []struct {
		name string
		th   Theme
	}{
		{"nocolor", NoColorTheme()},
		{"ansi16-dark", PickThemeByNameUnchecked("dark", render.ANSI16, true)},
		{"ansi16-light", PickThemeByNameUnchecked("light", render.ANSI16, true)},
	}
	for _, tc := range themes {
		t.Run(tc.name, func(t *testing.T) {
			yoloSeq := styleSequence(t, tc.th.PostureStyle(flags.PostureYolo), tc.th.Profile)
			devSeq := styleSequence(t, tc.th.PostureStyle(flags.PostureDev), tc.th.Profile)
			if yoloSeq == devSeq {
				t.Fatalf("PostureYolo and PostureDev painted identically as %q under %s", yoloSeq, tc.name)
			}

			b := render.NewBuffer(80, 1)
			DrawStatusBar(b, b.Bounds(), tc.th, Status{Posture: flags.PostureYolo}, 0, nil, false)
			if !rowHasAttr(b, 0, render.Reverse) {
				t.Fatalf("DrawStatusBar PostureYolo lacks Reverse under %s", tc.name)
			}
		})
	}
}

func TestASCIIOnlySurfacesEmitNoNonASCII(t *testing.T) {
	th := PickThemeByNameUnchecked("dark", render.TrueColor, false)

	t.Run("ApprovalCard", func(t *testing.T) {
		diff := strings.Join([]string{
			"@@ -1,2 +1,10 @@",
			"-old line",
			"+new line 1",
			"+new line 2",
			"+new line 3",
			"+new line 4",
			"+new line 5",
			"+new line 6",
			"+new line 7",
			"+new line 8",
			"+new line 9",
		}, "\n")
		card := NewApprovalCard(ui.Request{
			Rule:      "write_boundary",
			Path:      "main.go",
			Reason:    "needs review",
			Diff:      diff,
			Grantable: true,
		}, make(chan ui.Decision, 1))
		card.stage = stageReason
		b := render.NewBuffer(80, 26)
		card.Draw(b, b.Bounds(), th, 0, false)
		assertBufferPureASCII(t, "ApprovalCard", b)
	})

	t.Run("DrawSessionTabBar", func(t *testing.T) {
		v1 := NewAgentView("s1", "ok")
		v2 := NewAgentView("s2", "broken")
		v2.err = "boom"
		b := render.NewBuffer(80, 1)
		DrawSessionTabBar(b, b.Bounds(), th, []*AgentView{v1, v2}, 0, 0)
		assertBufferPureASCII(t, "DrawSessionTabBar", b)
	})

	t.Run("DrawStatusBar", func(t *testing.T) {
		b := render.NewBuffer(80, 1)
		DrawStatusBar(b, b.Bounds(), th, Status{
			Posture:      "",
			Model:        "claude-sonnet",
			InputTokens:  1200,
			OutputTokens: 3400,
			Grants:       2,
		}, 0, nil, false)
		assertBufferPureASCII(t, "DrawStatusBar", b)
	})

	t.Run("Dashboard", func(t *testing.T) {
		v1 := NewAgentView("s1", "main-session")
		v1.Status = Status{
			Posture:      "",
			Model:        "",
			InputTokens:  1500,
			OutputTokens: 2500,
			Grants:       1,
			Degraded:     []string{"lint"},
		}
		v1.err = "failed to run"
		var d Dashboard
		b := render.NewBuffer(120, 24)
		d.Draw(b, b.Bounds(), th, []*AgentView{v1}, "s1", 0, false)
		assertBufferPureASCII(t, "Dashboard", b)
	})

	t.Run("SessionsOverlay", func(t *testing.T) {
		v1 := NewAgentView("s1", "main-session")
		v1.Status = Status{Model: "claude", TaskID: "t-1"}
		v1.lastActivity = time.Now().Add(-5 * time.Minute)
		o := SessionsOverlay([]*AgentView{v1}, 0)
		b := render.NewBuffer(80, 12)
		o.Draw(b, b.Bounds(), th)
		assertBufferPureASCII(t, "SessionsOverlay", b)
	})

	t.Run("Inspector", func(t *testing.T) {
		v := NewAgentView("s1", "session")
		v.Status = Status{Posture: "", Model: ""}
		v.Scroll.Append(ui.Event{Kind: ui.KindReasoning, Text: "reasoning step", At: time.Now().Add(-3 * time.Second)})
		v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Agent: "sub1", Tool: "bash", IsError: true, Text: "err"})
		v.Scroll.Append(ui.Event{Kind: ui.KindPolicy, Agent: "sub1", Rule: "r1", GrantID: "g1", GrantedBy: "human"})
		v.Scroll.Append(ui.Event{Kind: ui.KindPolicy, Agent: "sub1", Rule: "r2", Degraded: []string{"offline"}})
		v.Scroll.Append(ui.Event{Kind: ui.KindPolicy, Agent: "sub1", Rule: "r3", Demoted: "dev"})

		ins := NewInspector()
		ins.Open = true
		for _, tab := range []InspectorTab{TabThink, TabSteps, TabInfo} {
			ins.Tab = tab
			b := render.NewBuffer(60, 20)
			ins.Draw(b, b.Bounds(), th, v, true)
			assertBufferPureASCII(t, "Inspector", b)
		}
	})
}

func TestThemeWCAGAAContrast(t *testing.T) {
	for _, th := range []Theme{Dark(), Light()} {
		surfaces := []struct {
			name string
			c    render.Color
		}{
			{"Bg", th.Bg},
			{"BgRaised", th.BgRaised},
			{"BgOverlay", th.BgOverlay},
			{"Selection", th.Selection},
		}
		fgs := []struct {
			name string
			c    render.Color
		}{
			{"Fg", th.Fg},
			{"FgMuted", th.FgMuted},
			{"FgSubtle", th.FgSubtle},
			{"Accent", th.Accent},
		}
		for _, fg := range fgs {
			for _, surf := range surfaces {
				t.Run(th.Name+"/"+fg.name+"_on_"+surf.name, func(t *testing.T) {
					if got := contrast(t, fg.c, surf.c); got < 4.5 {
						t.Fatalf("%s %s on %s is %.2f:1, below WCAG AA 4.5:1", th.Name, fg.name, surf.name, got)
					}
				})
			}
		}
	}
}

func TestMonochromeViewDistinctness(t *testing.T) {
	th := NoColorTheme()
	th.Unicode = true

	t.Run("diffLineStyle", func(t *testing.T) {
		add := diffLineStyle('+', th, th.Bg)
		del := diffLineStyle('-', th, th.Bg)
		ctx := diffLineStyle(' ', th, th.Bg)
		if add.Attrs&render.Bold == 0 {
			t.Fatalf("diffLineStyle('+') attrs = %v, want Bold under NoColorTheme", add.Attrs)
		}
		if del.Attrs&render.Italic == 0 {
			t.Fatalf("diffLineStyle('-') attrs = %v, want Italic under NoColorTheme", del.Attrs)
		}
		if styleSequence(t, add, render.NoColor) == styleSequence(t, del, render.NoColor) {
			t.Fatalf("diffLineStyle('+') and diffLineStyle('-') render identically under NoColorTheme")
		}
		if styleSequence(t, add, render.NoColor) == styleSequence(t, ctx, render.NoColor) {
			t.Fatalf("diffLineStyle('+') and context render identically under NoColorTheme")
		}
	})

	t.Run("entryDiffLine", func(t *testing.T) {
		add := diffLine(mdAdded, "+added", th, th.Bg)
		del := diffLine(mdRemoved, "-removed", th, th.Bg)
		if len(add) == 0 || len(del) == 0 {
			t.Fatal("diffLine returned empty line")
		}
		if add[0].Style.Attrs&render.Bold == 0 {
			t.Fatalf("mdAdded attrs = %v, want Bold under NoColorTheme", add[0].Style.Attrs)
		}
		if del[0].Style.Attrs&render.Italic == 0 {
			t.Fatalf("mdRemoved attrs = %v, want Italic under NoColorTheme", del[0].Style.Attrs)
		}
		if styleSequence(t, add[0].Style, render.NoColor) == styleSequence(t, del[0].Style, render.NoColor) {
			t.Fatalf("mdAdded and mdRemoved render identically under NoColorTheme")
		}
	})

	t.Run("diffTokenStyle", func(t *testing.T) {
		add := diffTokenStyle(tokIdent, '+', th)
		del := diffTokenStyle(tokIdent, '-', th)
		if add.Attrs&render.Bold == 0 {
			t.Fatalf("diffTokenStyle('+') attrs = %v, want Bold under NoColorTheme", add.Attrs)
		}
		if del.Attrs&render.Italic == 0 {
			t.Fatalf("diffTokenStyle('-') attrs = %v, want Italic under NoColorTheme", del.Attrs)
		}
		if styleSequence(t, add, render.NoColor) == styleSequence(t, del, render.NoColor) {
			t.Fatalf("diffTokenStyle('+') and diffTokenStyle('-') render identically under NoColorTheme")
		}
	})

	t.Run("FileViewSearchMatches", func(t *testing.T) {
		fv := &FileViewState{
			Path:     "sample.txt",
			lines:    []string{"needle first needle second"},
			matches:  []fileViewMatch{{line: 0, runeStart: 0, runeEnd: 6}, {line: 0, runeStart: 13, runeEnd: 19}},
			matchIdx: 0,
		}
		b := render.NewBuffer(60, 4)
		fv.drawCodeViewport(b, b.Bounds(), th)
		row := bufRowText(b, 0)
		idx1 := strings.Index(row, "needle")
		idx2 := strings.LastIndex(row, "needle")
		if idx1 < 0 || idx2 <= idx1 {
			t.Fatalf("could not find both matches in rendered FileView row %q", row)
		}
		activeAttrs := b.Cell(idx1, 0).Style.Attrs
		otherAttrs := b.Cell(idx2, 0).Style.Attrs
		if activeAttrs&(render.Reverse|render.Bold) != (render.Reverse | render.Bold) {
			t.Fatalf("active search match attrs = %v, want Reverse|Bold", activeAttrs)
		}
		if otherAttrs&(render.Underline|render.Bold) != (render.Underline | render.Bold) {
			t.Fatalf("non-active search match attrs = %v, want Underline|Bold", otherAttrs)
		}
		if activeAttrs == otherAttrs {
			t.Fatalf("active and non-active search matches have identical attrs %v under NoColorTheme", activeAttrs)
		}
	})

	t.Run("DrawSessionTabBar", func(t *testing.T) {
		v1 := NewAgentView("s1", "alpha")
		v2 := NewAgentView("s2", "beta")
		b := render.NewBuffer(80, 1)
		DrawSessionTabBar(b, b.Bounds(), th, []*AgentView{v1, v2}, 0, 0)
		row := bufRowText(b, 0)
		x1 := strings.Index(row, "alpha")
		x2 := strings.Index(row, "beta")
		if x1 < 0 || x2 < 0 {
			t.Fatalf("tabs missing from row %q", row)
		}
		if b.Cell(x1, 0).Style.Attrs&render.Reverse == 0 {
			t.Fatalf("selected tab lacks Reverse under NoColorTheme")
		}
		if b.Cell(x2, 0).Style.Attrs&render.Reverse != 0 {
			t.Fatalf("unselected tab unexpectedly has Reverse under NoColorTheme")
		}
	})

	t.Run("ApprovalCardSelection", func(t *testing.T) {
		card := NewApprovalCard(ui.Request{
			Rule:      "write_boundary",
			Path:      "main.go",
			Reason:    "needs review",
			Grantable: true,
		}, make(chan ui.Decision, 1))
		card.option = 0
		b := render.NewBuffer(80, 20)
		card.Draw(b, b.Bounds(), th, 0, false)
		selY, otherY := -1, -1
		for y := 0; y < b.H; y++ {
			txt := bufRowText(b, y)
			if strings.Contains(txt, "1. ") {
				selY = y
			}
			if strings.Contains(txt, "2. ") {
				otherY = y
			}
		}
		if selY < 0 || otherY < 0 {
			t.Fatalf("approval options not found: selY=%d otherY=%d", selY, otherY)
		}
		if !rowHasAttr(b, selY, render.Reverse) {
			t.Fatalf("selected approval option lacks Reverse under NoColorTheme")
		}
		if rowHasAttr(b, otherY, render.Reverse) {
			t.Fatalf("unselected approval option unexpectedly has Reverse under NoColorTheme")
		}
	})

	t.Run("InspectorSelection", func(t *testing.T) {
		v := NewAgentView("s1", "session")
		v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Agent: "agent-a", Tool: "bash", Text: "ok"})
		v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Agent: "agent-b", Tool: "bash", Text: "ok"})

		ins := NewInspector()
		ins.Open = true
		ins.Tab = TabSteps
		ins.agentIdx = 0
		b := render.NewBuffer(80, 20)
		ins.Draw(b, b.Bounds(), th, v, true)
		yA, yB := -1, -1
		for y := 0; y < b.H; y++ {
			txt := bufRowText(b, y)
			if strings.Contains(txt, "[agent-a]") && strings.Contains(txt, "events") {
				yA = y
			}
			if strings.Contains(txt, "[agent-b]") && strings.Contains(txt, "events") {
				yB = y
			}
		}
		if yA < 0 || yB < 0 {
			t.Fatalf("agent rows not found: yA=%d yB=%d", yA, yB)
		}
		if !rowHasAttr(b, yA, render.Reverse) {
			t.Fatalf("selected inspector agent row lacks Reverse under NoColorTheme")
		}
		if rowHasAttr(b, yB, render.Reverse) {
			t.Fatalf("unselected inspector agent row unexpectedly has Reverse under NoColorTheme")
		}

		ins.Tab = TabDiffs
		ins.diffIdx = 0
		edits := []inspectorEdit{
			{edit: fileEdit{Path: "a.go", Tool: "patch_file", Added: 2, Removed: 1, Before: "old", After: "new"}},
			{edit: fileEdit{Path: "b.go", Tool: "patch_file", Added: 1, After: "new"}},
		}
		b2 := render.NewBuffer(80, 20)
		ins.drawDiffsTab(b2, b2.Bounds(), th, edits, "")
		yFileA, yFileB := -1, -1
		for y := 0; y < b2.H; y++ {
			txt := bufRowText(b2, y)
			if strings.Contains(txt, "a.go") && yFileA < 0 {
				yFileA = y
			}
			if strings.Contains(txt, "b.go") && yFileB < 0 {
				yFileB = y
			}
		}
		if yFileA < 0 || yFileB < 0 {
			t.Fatalf("diff file rows not found: yFileA=%d yFileB=%d", yFileA, yFileB)
		}
		if !rowHasAttr(b2, yFileA, render.Reverse) {
			t.Fatalf("selected inspector diff row lacks Reverse under NoColorTheme")
		}
		if rowHasAttr(b2, yFileB, render.Reverse) {
			t.Fatalf("unselected inspector diff row unexpectedly has Reverse under NoColorTheme")
		}
	})

	t.Run("DashboardErrorVsBlockedChip", func(t *testing.T) {
		vIdle := NewAgentView("s0", "selected-idle")
		vBlocked := NewAgentView("s1", "blocked-session")
		vBlocked.PushApproval(NewApprovalCard(ui.Request{Rule: "r", Path: "p"}, make(chan ui.Decision, 1)))
		vErr := NewAgentView("s2", "error-session")
		vErr.err = "boom"

		var d Dashboard
		d.sel = 0 // keep both blocked and error rows unselected
		b := render.NewBuffer(100, 20)
		d.Draw(b, b.Bounds(), th, []*AgentView{vIdle, vBlocked, vErr}, "s0", 0, false)

		var blockedAttrs, errAttrs render.Attr
		foundBlocked, foundErr := false, false
		for y := 0; y < b.H; y++ {
			txt := bufRowText(b, y)
			if idx := strings.Index(txt, "blocked"); idx >= 0 && strings.Contains(txt, "blocked-session") {
				blockedAttrs = b.Cell(idx, y).Style.Attrs
				foundBlocked = true
			}
			if idx := strings.Index(txt, "error"); idx >= 0 && strings.Contains(txt, "error-session") {
				errAttrs = b.Cell(idx, y).Style.Attrs
				foundErr = true
			}
		}
		if !foundBlocked || !foundErr {
			t.Fatalf("could not locate dashboard chips: foundBlocked=%v foundErr=%v", foundBlocked, foundErr)
		}
		if errAttrs&(render.Bold|render.Reverse) != (render.Bold | render.Reverse) {
			t.Fatalf("error chip attrs = %v, want Bold|Reverse under NoColorTheme", errAttrs)
		}
		if blockedAttrs == errAttrs {
			t.Fatalf("blocked chip (%v) and error chip (%v) render identically under NoColorTheme", blockedAttrs, errAttrs)
		}
	})
}

func TestMonochromeSemanticHelpers(t *testing.T) {
	th := NoColorTheme()

	t.Run("DiffLineStyle", func(t *testing.T) {
		add := th.DiffLineStyle('+', th.Bg)
		del := th.DiffLineStyle('-', th.Bg)
		hunk := th.DiffLineStyle('@', th.Bg)
		ctx := th.DiffLineStyle(' ', th.Bg)

		if add.Attrs != render.Bold {
			t.Fatalf("DiffLineStyle('+') attrs = %v, want Bold", add.Attrs)
		}
		if del.Attrs != render.Italic {
			t.Fatalf("DiffLineStyle('-') attrs = %v, want Italic", del.Attrs)
		}
		if hunk.Attrs != (render.Bold | render.Underline) {
			t.Fatalf("DiffLineStyle('@') attrs = %v, want Bold|Underline", hunk.Attrs)
		}
		if ctx.Attrs != render.Dim {
			t.Fatalf("DiffLineStyle(' ') attrs = %v, want Dim", ctx.Attrs)
		}

		painted := make(map[string]string, 4)
		for name, st := range map[string]render.Style{
			"add":  add,
			"del":  del,
			"hunk": hunk,
			"ctx":  ctx,
		} {
			seq := styleSequence(t, st, render.NoColor)
			if prior, clash := painted[seq]; clash {
				t.Fatalf("DiffLineStyle %s and %s paint identically as %q under NoColor", prior, name, seq)
			}
			painted[seq] = name
		}
	})

	t.Run("SearchMatchStyle", func(t *testing.T) {
		inactive := th.SearchMatchStyle(false)
		active := th.SearchMatchStyle(true)
		if inactive.Attrs != (render.Underline | render.Bold) {
			t.Fatalf("SearchMatchStyle(false) attrs = %v, want Underline|Bold", inactive.Attrs)
		}
		if active.Attrs != (render.Reverse | render.Bold) {
			t.Fatalf("SearchMatchStyle(true) attrs = %v, want Reverse|Bold", active.Attrs)
		}
		if styleSequence(t, inactive, render.NoColor) == styleSequence(t, active, render.NoColor) {
			t.Fatalf("SearchMatchStyle(false) and SearchMatchStyle(true) paint identically under NoColor")
		}
	})

	t.Run("SelectionStyle", func(t *testing.T) {
		base := th.Base()
		sel := th.SelectionStyle(base)
		if sel.Attrs&render.Reverse == 0 {
			t.Fatalf("SelectionStyle attrs = %v, want Reverse", sel.Attrs)
		}
		if styleSequence(t, base, render.NoColor) == styleSequence(t, sel, render.NoColor) {
			t.Fatalf("SelectionStyle paints identically to Base under NoColor")
		}
	})
}

func TestNoDirectThemeSelectionBypassOutsideTheme(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading tui directory: %v", err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "theme.go" {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(".", name), nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Selection" {
				return true
			}
			pos := fset.Position(sel.Pos())
			t.Errorf("%s:%d: direct Theme.Selection access outside theme.go; use Theme.SelectionStyle or Theme.SearchMatchStyle", pos.Filename, pos.Line)
			return true
		})
	}
}
