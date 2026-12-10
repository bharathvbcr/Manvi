package tui

import (
	"bytes"
	"math"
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

// TerminalThemeFor must adapt foreground, status palette, and blended surfaces
// to both light and dark measured host backgrounds while meeting WCAG contrast
// floors against the real host colour.
func TestTerminalThemeAdaptsToHostBackground(t *testing.T) {
	hosts := []struct {
		name  string
		hex   string
		light bool
	}{
		{"white", "#ffffff", true},
		{"solarized-light", "#fdf6e3", true},
		{"github-light", "#f6f8fa", true},
		{"github-dark", "#0d1117", false},
		{"pure-black", "#000000", false},
		{"dracula", "#282a36", false},
	}

	for _, h := range hosts {
		t.Run(h.name, func(t *testing.T) {
			hostBg := render.Hex(h.hex)
			th := TerminalThemeFor(hostBg, true, h.light)
			if th.Name != "terminal" {
				t.Fatalf("Name = %q, want terminal", th.Name)
			}
			if !th.Bg.IsDefault() || !th.BgInset.IsDefault() {
				t.Fatalf("TerminalThemeFor must keep Bg/BgInset Default, got Bg=%+v BgInset=%+v", th.Bg, th.BgInset)
			}
			// Primary text must clear 4.5:1 on the host background and every
			// derived surface (BgRaised, BgOverlay, Selection).
			for surfName, surf := range map[string]render.Color{
				"host":      hostBg,
				"BgRaised":  th.BgRaised,
				"BgOverlay": th.BgOverlay,
				"Selection": th.Selection,
			} {
				if got := contrast(t, th.Fg, surf); got < 4.5 {
					t.Fatalf("%s: Fg contrast on %s is %.2f:1, below 4.5:1", h.name, surfName, got)
				}
			}
			if got := contrast(t, th.Accent, hostBg); got < 3.0 {
				t.Fatalf("%s: Accent contrast on host is %.2f:1, below 3:1", h.name, got)
			}
			// Light hosts must not retain Dark()'s hardcoded #161b22/#1c2128.
			if h.light {
				if th.BgRaised == render.Hex("#161b22") || th.BgOverlay == render.Hex("#1c2128") {
					t.Fatalf("%s: light TerminalThemeFor kept hardcoded dark surfaces", h.name)
				}
			}
		})
	}
}

func TestPickThemeAdaptsToLightHostAndCOLORFGBG(t *testing.T) {
	t.Setenv("MANVI_TUI_THEME", "")
	t.Setenv("COLORFGBG", "")

	if th := PickThemeFor(render.TrueColor, true, render.Hex("#ffffff"), true, true); th.Name != "light" {
		t.Fatalf("light host bg picked %q, want light", th.Name)
	}
	if th := PickThemeFor(render.TrueColor, true, render.Hex("#0d1117"), true, false); th.Name != "dark" {
		t.Fatalf("dark host bg picked %q, want dark", th.Name)
	}
	if th := PickThemeFor(render.NoColor, true, render.Hex("#ffffff"), true, true); th.Name != "plain" {
		t.Fatalf("NoColor profile picked %q, want plain", th.Name)
	}

	t.Setenv("COLORFGBG", "0;15")
	if th := PickTheme(render.TrueColor, true); th.Name != "light" {
		t.Fatalf("COLORFGBG=0;15 picked %q, want light", th.Name)
	}
	t.Setenv("COLORFGBG", "15;0")
	if th := PickTheme(render.TrueColor, true); th.Name != "dark" {
		t.Fatalf("COLORFGBG=15;0 picked %q, want dark", th.Name)
	}
}

func TestNoColorRenderedBuffersPreserveCues(t *testing.T) {
	th := NoColorTheme()
	th.Unicode = false

	t.Run("scrollback search selection and drag highlights", func(t *testing.T) {
		sb := NewScrollback()
		sb.Append(ui.Event{Kind: ui.KindText, Text: "first match alpha"})
		sb.Append(ui.Event{Kind: ui.KindTurnStart, Text: "next"})
		sb.Append(ui.Event{Kind: ui.KindText, Text: "second match beta"})
		sb.searchQuery = "match"
		sb.matches = []int{0, 2}
		sb.selected = 0
		sb.sel = TextSelection{Active: true, AnchorRow: 1, AnchorCol: 0, EndRow: 1, EndCol: 4}

		b := render.NewBuffer(40, 6)
		sb.Draw(b, b.Bounds(), th, true)

		hasReverse := false
		hasUnderline := false
		for y := range b.H {
			for x := range b.W {
				attrs := b.Cell(x, y).Style.Attrs
				if attrs&render.Reverse != 0 {
					hasReverse = true
				}
				if attrs&render.Underline != 0 {
					hasUnderline = true
				}
			}
		}
		if !hasReverse {
			t.Fatal("selected scrollback row / drag span did not emit Reverse under NoColorTheme")
		}
		if !hasUnderline {
			t.Fatal("search match in scrollback did not emit Underline under NoColorTheme")
		}
	})

	t.Run("dashboard selected row has marker and reverse", func(t *testing.T) {
		v1 := NewAgentView("s1", "First Session")
		v2 := NewAgentView("s2", "Second Session")
		var d Dashboard
		d.sel = 1
		b := render.NewBuffer(80, 12)
		d.Draw(b, b.Bounds(), th, []*AgentView{v1, v2}, "s1", 0, false)

		if !strings.Contains(bufferString(b), th.Glyphs().Prompt) {
			t.Fatalf("dashboard did not render selection marker %q under NoColorTheme", th.Glyphs().Prompt)
		}
		hasReverse := false
		for y := range b.H {
			for x := range b.W {
				if b.Cell(x, y).Style.Attrs&render.Reverse != 0 {
					hasReverse = true
				}
			}
		}
		if !hasReverse {
			t.Fatal("dashboard selected row did not emit Reverse under NoColorTheme")
		}
	})

	t.Run("overlay preserves status attrs and draws selection marker", func(t *testing.T) {
		ov := NewOverlay(OverlaySessions, "sessions", []Item{
			{Label: "blocked-item", Detail: "err", Status: StatusBlock},
			{Label: "granted-item", Detail: "ok", Status: StatusGranted},
		}, false)
		b := render.NewBuffer(60, 12)
		ov.Draw(b, b.Bounds(), th)

		text := bufferString(b)
		if !strings.Contains(text, th.Glyphs().Prompt+" blocked-item") {
			t.Fatalf("overlay missing leading selection marker on selected row:\n%s", text)
		}
		hasUnderline := false
		hasReverse := false
		for y := range b.H {
			for x := range b.W {
				attrs := b.Cell(x, y).Style.Attrs
				if attrs&render.Underline != 0 {
					hasUnderline = true
				}
				if attrs&render.Reverse != 0 {
					hasReverse = true
				}
			}
		}
		if !hasUnderline {
			t.Fatal("overlay dropped StatusGranted Underline attribute")
		}
		if !hasReverse {
			t.Fatal("overlay selected row missing Reverse attribute under NoColorTheme")
		}
	})

	t.Run("statusbar PostureYolo emits Reverse under reducedPalette", func(t *testing.T) {
		b := render.NewBuffer(80, 1)
		DrawStatusBar(b, b.Bounds(), th, Status{Posture: flags.PostureYolo, Model: "test"}, 0, nil, false)
		hasReverse := false
		for x := range b.W {
			if b.Cell(x, 0).Style.Attrs&render.Reverse != 0 {
				hasReverse = true
				break
			}
		}
		if !hasReverse {
			t.Fatal("DrawStatusBar PostureYolo did not emit Reverse under NoColorTheme")
		}
	})
}

func TestASCIIModeEmitsPureASCII(t *testing.T) {
	th := Dark()
	th.Unicode = false

	assertASCII := func(t *testing.T, name string, b *render.Buffer) {
		t.Helper()
		for y := range b.H {
			for x := range b.W {
				r := b.Cell(x, y).R
				if r > 127 {
					t.Fatalf("%s emitted non-ASCII rune %q (U+%04X) at (%d,%d)", name, r, r, x, y)
				}
			}
		}
	}

	now := time.Now()
	v := NewAgentView("s1", "Build Feature")
	v.Status.Model = "claude"
	v.Status.InputTokens = 1500
	v.Status.OutputTokens = 400
	v.Status.Grants = 1
	v.Status.Posture = "strict"
	v.Apply(ui.Event{Kind: ui.KindReasoning, Text: "analyzing diff", At: now.Add(-5 * time.Second)})
	v.Apply(ui.Event{Kind: ui.KindToolResult, Agent: "sub1", Tool: "read", IsError: true, Text: "failed", At: now})

	t.Run("statusbar", func(t *testing.T) {
		b := render.NewBuffer(100, 1)
		DrawStatusBar(b, b.Bounds(), th, v.Status, 0, nil, false)
		assertASCII(t, "DrawStatusBar", b)
	})

	t.Run("tabbar", func(t *testing.T) {
		vErr := NewAgentView("s2", "Broken")
		vErr.err = "boom"
		b := render.NewBuffer(100, 1)
		DrawSessionTabBar(b, b.Bounds(), th, []*AgentView{v, vErr}, 0, 0)
		assertASCII(t, "DrawSessionTabBar", b)
	})

	t.Run("dashboard", func(t *testing.T) {
		var d Dashboard
		b := render.NewBuffer(120, 24)
		d.Draw(b, b.Bounds(), th, []*AgentView{v}, v.ID, 0, false)
		assertASCII(t, "Dashboard", b)
	})

	t.Run("sessions-overlay", func(t *testing.T) {
		ov := SessionsOverlayFor([]*AgentView{v}, 0, th)
		b := render.NewBuffer(100, 20)
		ov.Draw(b, b.Bounds(), th)
		assertASCII(t, "SessionsOverlay", b)
	})

	t.Run("help-overlay", func(t *testing.T) {
		ov := HelpOverlay()
		b := render.NewBuffer(100, 20)
		ov.Draw(b, b.Bounds(), th)
		assertASCII(t, "HelpOverlay", b)
	})

	t.Run("approval-diff", func(t *testing.T) {
		card := NewApprovalCard(ui.Request{
			Rule:    "write-gate",
			Subject: "file",
			Path:    "a.go",
			Reason:  "confirm edit",
			Diff:    "@@ -1,2 +1,2 @@\n-old\n+new\n",
		}, make(chan ui.Decision, 1))
		b := render.NewBuffer(100, 24)
		card.Draw(b, b.Bounds(), th, 0, false)
		assertASCII(t, "ApprovalCard", b)
	})

	t.Run("inspector", func(t *testing.T) {
		var ins Inspector
		ins.Open = true
		ins.Tab = TabThink
		b := render.NewBuffer(60, 20)
		ins.Draw(b, b.Bounds(), th, v, false)
		assertASCII(t, "Inspector(Thoughts)", b)

		ins.Tab = TabSteps
		b2 := render.NewBuffer(60, 20)
		ins.Draw(b2, b2.Bounds(), th, v, false)
		assertASCII(t, "Inspector(Steps)", b2)
	})
}
