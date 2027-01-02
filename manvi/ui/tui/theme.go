// Package tui is the harness's full-screen face.
//
// The structure is taken from Grok Build's pager crate, which is the clearest
// public statement of how a coding-agent TUI should be organised: an Elm-style
// loop — input becomes an Action, a dispatcher turns Actions into state changes
// and Effects, Effects run off the loop and feed results back as Actions — with
// an AppView owning global concerns and an AgentView per session owning a
// prompt, a scrollback, panes, and modals.
//
// What is deliberately *not* taken from it is the idea that the TUI is the
// application. Here it is one consumer of the same ui.Event stream the
// newline-delimited-JSON face consumes, and it answers approvals through the
// same ui.Approver seam a headless run answers them through. Anything visible
// here is visible to a CI job, and no permission decision exists that only the
// terminal can make.
//
// The invariant the rest of the harness is built on carries into the rendering:
// a decision that was allowed by a grant, demoted by the posture, or reached
// with a check that could not run is never drawn the way a clean pass is drawn.
// A tick mark is reserved for rules that actually passed.
package tui

import (
	"os"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui/brand"
	"github.com/bharathvbcr/Manvi/manvi/ui/logo"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

// Theme is the semantic palette. Views name roles, never colours, so a
// re-theme is one table and cannot leave a pane referring to a colour that no
// longer means what it did.
type Theme struct {
	Name string

	// secrets is lent by the entry being drawn; see scrub.go.
	secrets *credentials.Scrubber
	// images is lent by an entry still arriving; see image_cache.go.
	images *imageCache

	// Profile is the colour depth this theme was resolved for.
	//
	// A palette does not know what a terminal can show, and the difference is
	// load-bearing rather than cosmetic: the status colours below are chosen to
	// be distinct, and at sixteen colours several of them are not. So the theme
	// carries the depth it was resolved at and Status consults it. The zero
	// value is NoColor, which is the safe end — a theme built without a
	// resolved profile falls back to attributes rather than assuming a terminal
	// that can tell six hues apart.
	Profile render.Profile

	// Surfaces, from furthest back to nearest front.
	Bg        render.Color
	BgRaised  render.Color
	BgOverlay render.Color
	BgInset   render.Color

	// Text, in descending emphasis.
	Fg       render.Color
	FgMuted  render.Color
	FgSubtle render.Color
	FgOn     render.Color // text drawn on an accent fill

	// Brand.
	Accent    render.Color
	AccentDim render.Color

	// The palette, which is small on purpose: the brand's red for the
	// interface itself, Danger for what failed or was refused, Info for what a
	// turn worked on — a tool, a file, code — and the greys above for
	// everything else. Success is the green of a line a diff adds and is used
	// for nothing else; a green tick on every call that worked, a yellow for
	// every caution and an orange and a purple for two more outcomes made a
	// frame of six hues in which none of them meant anything at a glance.
	//
	// The outcomes those colours stood for are still load-bearing, and still
	// never collapsed into pass/fail: a rule that passed, one a grant cleared,
	// one the posture demoted, one that could not run. They are told apart by
	// their mark and by weight, slant and underline, which is the vocabulary a
	// terminal with no colour always had; see Status. theme_test.go paints
	// every outcome through the real reduction at every profile to prove the
	// pairs stay separable.
	Success render.Color
	Danger  render.Color
	Info    render.Color

	Border      render.Color
	BorderFocus render.Color
	Selection   render.Color

	// Unicode reports whether box drawing and block elements are safe.
	Unicode bool
	// Graphics reports the native terminal graphics protocol (Kitty, iTerm2,
	// or none for half-block fallback).
	Graphics render.GraphicsProtocol
	// WorkspaceRoot is the verified local workspace root used to resolve local
	// markdown image previews without fetching remote URLs.
	WorkspaceRoot string
}

// Dark is the default. It is built around a near-black surface rather than pure
// black so that raised panels can sit above it without a border, and around the
// brand's dark red.
//
// The accent is the one colour here that had to be argued for rather than
// picked: Danger is already a red, and a brand red that reduced to the same
// terminal slot would leave a focus ring and a blocked write indistinguishable
// on a 16-colour terminal. The two are kept apart by depth rather than by hue —
// the accent is the deeper crimson, Danger the brighter vermilion — and
// theme_test.go paints both through the real reduction at every profile to
// prove they still differ. Package brand carries the rest of the reasoning.
func Dark() Theme {
	return Theme{
		Name:      "dark",
		Profile:   render.TrueColor,
		Bg:        render.Hex("#0d1117"),
		BgRaised:  render.Hex("#161b22"),
		BgOverlay: render.Hex("#1c2128"),
		BgInset:   render.Hex("#010409"),

		Fg:       render.Hex("#e6edf3"),
		FgMuted:  render.Hex("#9198a1"),
		FgSubtle: render.Hex("#848d97"),
		FgOn:     render.Hex("#0d1117"),

		Accent:    render.Hex(brand.AccentDark),
		AccentDim: render.Hex(brand.AccentDimDark),

		Success: render.Hex("#3fb950"),
		Danger:  render.Hex("#f85149"),
		Info:    render.Hex("#58a6ff"),

		Border:      render.Hex("#30363d"),
		BorderFocus: render.Hex(brand.AccentDark),
		Selection:   render.Hex(brand.SelectionDark),
	}
}

// Light is for terminals with a light background. It is not the dark theme
// inverted: the same hues at the same lightness are illegible on white, so the
// text and status colours are darkened and the surfaces re-ordered.
func Light() Theme {
	return Theme{
		Name:      "light",
		Profile:   render.TrueColor,
		Bg:        render.Hex("#ffffff"),
		BgRaised:  render.Hex("#f6f8fa"),
		BgOverlay: render.Hex("#eaeef2"),
		BgInset:   render.Hex("#f0f3f6"),

		Fg:       render.Hex("#1f2328"),
		FgMuted:  render.Hex("#59636e"),
		FgSubtle: render.Hex("#5f6873"),
		FgOn:     render.Hex("#ffffff"),

		Accent:    render.Hex(brand.AccentLight),
		AccentDim: render.Hex(brand.AccentDimLight),

		Success: render.Hex("#1a7f37"),
		Danger:  render.Hex("#cf222e"),
		Info:    render.Hex("#0969da"),

		Border:      render.Hex("#d1d9e0"),
		BorderFocus: render.Hex(brand.AccentLight),
		Selection:   render.Hex(brand.SelectionLight),
	}
}

// NoColorTheme drops every colour but keeps the attribute vocabulary.
//
// It exists because the status distinctions above are load-bearing, and a theme
// that conveys them only through colour conveys nothing under NO_COLOR or to a
// colour-blind operator. Bold, italic, underline, and reverse carry the same
// five outcomes. Status draws on the same vocabulary for any terminal too
// shallow to keep the colours apart, so this theme is the extreme of a
// fallback rather than a separate mechanism.
func NoColorTheme() Theme {
	t := Theme{Name: "plain", Profile: render.NoColor}
	for _, c := range []*render.Color{
		&t.Bg, &t.BgRaised, &t.BgOverlay, &t.BgInset,
		&t.Fg, &t.FgMuted, &t.FgSubtle, &t.FgOn,
		&t.Accent, &t.AccentDim,
		&t.Success, &t.Danger, &t.Info,
		&t.Border, &t.BorderFocus, &t.Selection,
	} {
		*c = render.Default
	}
	return t
}

// PickTheme resolves the theme from the environment and the colour profile.
func PickTheme(profile render.Profile, unicode bool) Theme {
	return PickThemeFor(profile, unicode, term.DetectLightBackground())
}

// PickThemeFor is PickTheme with the background polarity supplied by the
// caller, which is how a polarity the terminal itself reported (OSC 11) takes
// the place of the environment's guess. An explicit MANVI_TUI_THEME still wins.
func PickThemeFor(profile render.Profile, unicode, light bool) Theme {
	envTheme := os.Getenv("MANVI_TUI_THEME")
	if t, ok := PickThemeByName(envTheme, profile, unicode); ok {
		return t
	}
	if profile == render.NoColor {
		return PickThemeByNameUnchecked("plain", profile, unicode)
	}
	if light {
		return PickThemeByNameUnchecked("light", profile, unicode)
	}
	return PickThemeByNameUnchecked("dark", profile, unicode)
}

// TerminalTheme uses the host terminal's own background colour (render.Default)
// so Manvi blends natively into Ghostty, Kitty, WezTerm, or iTerm2 themes while
// adapting its foreground and raised/overlay surfaces to the detected light or
// dark polarity so primary text never renders light-on-light.
func TerminalTheme() Theme {
	return terminalThemeForPolarity(term.DetectLightBackground())
}

func terminalThemeForPolarity(light bool) Theme {
	var t Theme
	if light {
		t = Light()
	} else {
		t = Dark()
	}
	t.Name = "terminal"
	t.Bg = render.Default
	t.BgInset = render.Default
	return t
}

// PickThemeByName resolves a theme by name ("dark", "light", "terminal", "plain").
func PickThemeByName(name string, profile render.Profile, unicode bool) (Theme, bool) {
	var t Theme
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "light":
		t = Light()
	case "dark":
		t = Dark()
	case "terminal", "transparent", "adaptive":
		t = TerminalTheme()
	case "plain", "none", "mono", "nocolor":
		t = NoColorTheme()
	default:
		return Theme{}, false
	}
	if t.Name != "plain" {
		t.Profile = profile
	}
	t.Unicode = unicode
	return t, true
}

func PickThemeByNameUnchecked(name string, profile render.Profile, unicode bool) Theme {
	t, _ := PickThemeByName(name, profile, unicode)
	return t
}

// monochrome reports whether the terminal will be sent no colour at all, so
// that a role which differs from another only by hue would arrive identical.
func (t Theme) monochrome() bool {
	return t.Name == "plain" || t.Profile == render.NoColor
}

// reducedPalette reports whether the terminal has too few colours to be trusted
// with the status distinctions.
//
// It is deliberately wider than monochrome. A 16-colour terminal shows colour,
// which is exactly what makes it dangerous here: two outcomes reduce to one
// slot and the result reads as a deliberate sameness rather than as a terminal
// limitation. Sixteen is the last depth at which that happens — the 256-colour
// palette separates every status colour in both themes — so the line is drawn
// there, not at NoColor.
func (t Theme) reducedPalette() bool {
	return t.monochrome() || t.Profile <= render.ANSI16
}

// Logo lends the mark this theme's colours.
//
// The ribbon keeps the brand's two reds on both themes rather than following
// the surface: it is a solid shape, and a mark that changed colour with the
// terminal's background would no longer be the same mark as the published
// asset. Only the name and the tagline take the theme's own text colours.
//
// Under the plain theme every colour is Default, which would paint the ribbon
// in the terminal's own foreground with its fold gone. Callers pass
// Theme.LogoBlocks to the renderer for exactly that reason, and it answers no
// there, which drops the mark to its text rung.
//
// At sixteen colours both brand reds reduce to the one red slot, and a cell
// holding both faces becomes red on red. The silhouette survives that but the
// fold does not, so there the faces are named by slot instead: bright red over
// red, the only two reds such a terminal has. It also gets no glint, because
// a colour blended toward the glint reduces back to one of those two slots and
// would draw the shaded face as the lit one for as long as the light was on it.
func (t Theme) Logo() logo.Colors {
	lit, shade, glint := render.Hex(brand.RibbonLit), render.Hex(brand.RibbonShade), render.Hex(brand.RibbonGlint)
	if t.Profile == render.ANSI16 {
		lit, shade, glint = render.ANSI(9), render.ANSI(1), render.Default
	}
	return logo.Colors{
		Glint: glint,
		Lit:   render.Style{Fg: lit, Bg: t.Bg},
		Shade: render.Style{Fg: shade, Bg: t.Bg},
		Word:  t.AccentStyle(),
		Tag:   t.Subtle(),
	}
}

// LogoBlocks reports whether the mark can be drawn as blocks at all: it needs
// both the block elements and a palette to draw them in.
func (t Theme) LogoBlocks() bool { return t.Unicode && !t.monochrome() }

// Base is the background style everything is drawn onto.
func (t Theme) Base() render.Style {
	return render.Style{Fg: t.Fg, Bg: t.Bg}
}

// Muted is secondary text.
func (t Theme) Muted() render.Style {
	s := render.Style{Fg: t.FgMuted, Bg: t.Bg}
	if t.monochrome() {
		s.Attrs |= render.Dim
	}
	return s
}

// Subtle is tertiary text: hints, separators, inactive shortcuts.
func (t Theme) Subtle() render.Style {
	s := render.Style{Fg: t.FgSubtle, Bg: t.Bg}
	if t.monochrome() {
		s.Attrs |= render.Dim
	}
	return s
}

// Strong is emphasised text.
func (t Theme) Strong() render.Style {
	return render.Style{Fg: t.Fg, Bg: t.Bg, Attrs: render.Bold}
}

// ruleColor is the colour of a rule that marks a block — down the edge of a
// code block, beside a quote. The border colour where the terminal can show
// it; at sixteen colours that reduces to the background and the rule would be
// drawn in a colour nobody can see, taking the block's only boundary with it,
// so there it is the tertiary text colour.
func (t Theme) ruleColor() render.Color {
	if t.reducedPalette() && !t.monochrome() {
		return t.FgSubtle
	}
	return t.Border
}

// AccentStyle is brand-coloured text.
func (t Theme) AccentStyle() render.Style {
	return render.Style{Fg: t.Accent, Bg: t.Bg, Attrs: render.Bold}
}

// On returns text drawn on a filled accent background.
func (t Theme) On(fill render.Color) render.Style {
	return render.Style{Fg: t.FgOn, Bg: fill, Attrs: render.Bold}
}

// SelectionStyle adapts a base style for a keyboard-selected row. Under colour
// profiles it applies the theme's Selection fill; under monochrome/NO_COLOR it
// adds Reverse so the selected row stays unmistakable without colour.
func (t Theme) SelectionStyle(base render.Style) render.Style {
	base.Bg = t.Selection
	if t.monochrome() {
		base.Attrs |= render.Reverse
	}
	return base
}

// DiffLineStyle returns the semantic style for a unified diff line on bg.
// Under colour profiles it uses Success, Danger, Info, and FgMuted; under
// monochrome/NO_COLOR it adds Bold for additions, Italic for deletions,
// Underline for hunk headers, and Dim (via Muted) for context lines so diff
// polarity stays unmistakable across wrapped continuation rows.
func (t Theme) DiffLineStyle(kind byte, bg render.Color) render.Style {
	switch kind {
	case '+':
		s := render.Style{Fg: t.Success, Bg: bg}
		if t.monochrome() {
			s.Attrs |= render.Bold
		}
		return s
	case '-':
		s := render.Style{Fg: t.Danger, Bg: bg}
		if t.monochrome() {
			s.Attrs |= render.Italic
		}
		return s
	case '@':
		s := render.Style{Fg: t.Info, Bg: bg, Attrs: render.Bold}
		if t.monochrome() {
			s.Attrs |= render.Underline
		}
		return s
	default:
		s := t.Muted()
		s.Bg = bg
		return s
	}
}

// SearchMatchStyle returns the highlight style for an inline search match.
// Under colour profiles non-active matches use Selection and active matches
// invert Warn foreground; under monochrome/NO_COLOR non-active matches use
// Underline|Bold and active matches use Reverse|Bold.
func (t Theme) SearchMatchStyle(active bool) render.Style {
	if active {
		s := render.Style{Fg: t.Bg, Bg: t.Status(StatusWarn).Fg, Attrs: render.Bold}
		if t.monochrome() {
			s.Attrs |= render.Reverse
		}
		return s
	}
	s := render.Style{Fg: t.Fg, Bg: t.Selection, Attrs: render.Bold}
	if t.monochrome() {
		s.Attrs |= render.Underline
	}
	return s
}

// HoverStyle adapts a base style for a pointer-hovered row. Under colour
// profiles it applies BgInset; under monochrome/NO_COLOR it adds Underline.
func (t Theme) HoverStyle(base render.Style) render.Style {
	base.Bg = t.BgInset
	if t.monochrome() {
		base.Attrs |= render.Underline
	}
	return base
}

// HighlightSearchMatch highlights a non-selected search match band in a buffer.
// Under colour profiles it blends toward Selection; under monochrome it adds
// Underline so matches remain visible when BlendBackground cannot tint Default.
func (t Theme) HighlightSearchMatch(b *render.Buffer, r render.Rect) {
	if t.monochrome() {
		applyRectAttrs(b, r, render.Underline)
		return
	}
	b.BlendBackground(r, t.Selection, 0.3)
}

// HighlightSelectedBand highlights the selected entry band in a buffer. Under
// colour profiles it blends toward Selection; under monochrome it adds Reverse.
func (t Theme) HighlightSelectedBand(b *render.Buffer, r render.Rect) {
	if t.monochrome() {
		applyRectAttrs(b, r, render.Reverse)
		return
	}
	b.BlendBackground(r, t.Selection, 0.65)
}

// HighlightHoverBand highlights a hovered interactive row in a buffer. Under
// colour profiles it blends toward Selection; under monochrome it adds Underline.
func (t Theme) HighlightHoverBand(b *render.Buffer, r render.Rect) {
	if t.monochrome() {
		applyRectAttrs(b, r, render.Underline)
		return
	}
	b.BlendBackground(r, t.Selection, 0.25)
}

// HighlightDragSpan highlights a pointer drag selection span in a buffer. Under
// colour profiles it blends toward Info; under monochrome it adds Reverse and
// Underline so it stays distinct from both plain rows and selected bands.
func (t Theme) HighlightDragSpan(b *render.Buffer, r render.Rect) {
	if t.monochrome() {
		applyRectAttrs(b, r, render.Reverse|render.Underline)
		return
	}
	b.BlendBackground(r, t.Info, 0.45)
}

func applyRectAttrs(b *render.Buffer, r render.Rect, attrs render.Attr) {
	for y := r.Y; y < r.Bottom(); y++ {
		if y < 0 || y >= b.H {
			continue
		}
		for x := r.X; x < r.Right(); x++ {
			if x < 0 || x >= b.W {
				continue
			}
			c := b.Cell(x, y)
			c.Style.Attrs |= attrs
			b.SetCell(x, y, c)
		}
	}
}

// PostureStyle maps a harness posture to its status-bar style. Strict/normal
// postures use muted text; relaxed postures use bold text; PostureYolo uses
// Danger + Bold and adds Reverse under reduced palettes (ANSI16 / NoColor),
// matching StatusBlock so yolo never looks like relaxed dev posture.
func (t Theme) PostureStyle(posture string) render.Style {
	switch {
	case posture == "":
		return render.Style{Fg: t.FgSubtle, Bg: t.Bg}
	case posture == flags.PostureYolo:
		s := render.Style{Fg: t.Danger, Bg: t.Bg, Attrs: render.Bold}
		if t.reducedPalette() {
			s.Attrs |= render.Reverse
		}
		return s
	case flags.DescribePosture(posture).Relaxed:
		return render.Style{Fg: t.Fg, Bg: t.Bg, Attrs: render.Bold}
	default:
		return render.Style{Fg: t.FgMuted, Bg: t.Bg}
	}
}

// Status maps an outcome to its style.
//
// Keep status text readable across wrapped paragraphs. Weight and slant
// separate granted and degraded outcomes. Plain overlays retain their
// non-colour markers for terminals that cannot distinguish hues.
//
// The one fallback left is keyed to the resolved colour depth, not to the plain
// theme. Keying it to the theme was the natural-looking mistake: a dark theme
// on a real 16-colour terminal is still "dark", and its two reds arrive as the
// same escape sequence. What decides whether colour can carry a distinction is
// the terminal, so that is what is asked.
func (t Theme) Status(kind StatusKind) render.Style {
	switch kind {
	case StatusPass:
		// The quietest of them: a call that simply worked is the usual case,
		// and its tick is not news.
		return render.Style{Fg: t.FgMuted, Bg: t.Bg}
	case StatusWarn:
		return render.Style{Fg: t.Fg, Bg: t.Bg, Attrs: render.Bold}
	case StatusBlock:
		s := render.Style{Fg: t.Danger, Bg: t.Bg, Attrs: render.Bold}
		if t.reducedPalette() {
			// Where the brand's red and this one reduce to one slot, or there
			// is no colour at all, a refusal is still unmistakable.
			s.Attrs |= render.Reverse
		}
		return s
	case StatusGranted:
		return render.Style{Fg: t.Fg, Bg: t.Bg, Attrs: render.Italic}
	case StatusDegraded:
		return render.Style{Fg: t.Fg, Bg: t.Bg, Attrs: render.Bold | render.Italic}
	case StatusInfo:
		return render.Style{Fg: t.Info, Bg: t.Bg}
	}
	return t.Base()
}

// StatusKind is the vocabulary of outcomes the UI distinguishes.
//
// The set is closed on purpose, and it has five members rather than two. A pass
// that a grant produced is not a pass; a pass reached without a check running is
// not a pass either. Collapsing them is precisely the failure the harness is
// built to prevent, so the type system is not given the option.
type StatusKind int

// The outcomes.
const (
	StatusNeutral StatusKind = iota
	StatusPass
	StatusWarn
	StatusBlock
	StatusGranted
	StatusDegraded
	StatusInfo
)

// Glyphs are the symbols the UI draws, with an ASCII fallback for terminals
// that cannot render the preferred set.
type Glyphs struct {
	Pass, Block, Warn, Granted, Degraded string
	Tool, Lease, Bullet, Arrow           string
	Collapsed, Expanded                  string
	Spinner                              []string
	VBar, HBar, Caret                    string
	BoxTopLeft, BoxBottomLeft            string
	ArrowDown, ArrowUp                   string
	Prev, Next, Close                    string
	Ellipsis, Dash                       string
	// Prompt marks what the operator typed, in the transcript and in the
	// composer. Thought marks the model's thinking. Dot separates the items of
	// a status row.
	Prompt, Thought, Dot string
}

// OrDash returns s when non-empty, or the theme's ASCII-safe dash glyph.
func (g Glyphs) OrDash(s string) string {
	if s == "" {
		return g.Dash
	}
	return s
}

// TruncateLine cuts l to w columns using this theme's ellipsis glyph ("…" in
// Unicode mode, "..." in ASCII mode) so truncated lines stay pure ASCII when
// Unicode is disabled.
func (t Theme) TruncateLine(l render.Line, w int) render.Line {
	if w <= 0 || len(l) == 0 {
		return nil
	}
	if l.Width() <= w {
		return l
	}
	ell := t.Glyphs().Ellipsis
	ew := render.StringWidth(ell)
	if ew >= w {
		return render.Styled(render.TruncateWidth(ell, w, ""), l[0].Style)
	}
	budget := w - ew
	out := make(render.Line, 0, len(l))
	used := 0
	for _, span := range l {
		sw := render.StringWidth(span.Text)
		if used+sw <= budget {
			out = append(out, span)
			used += sw
			continue
		}
		cut := render.TruncateWidth(span.Text, budget-used, "")
		if cut != "" {
			out = append(out, render.Span{Text: cut, Style: span.Style, Link: span.Link})
		}
		out = append(out, render.Span{Text: ell, Style: span.Style, Link: span.Link})
		return out
	}
	return out
}

// Glyphs returns the symbol set for this theme.
func (t Theme) Glyphs() Glyphs {
	if !t.Unicode {
		return Glyphs{
			Pass: "ok", Block: "XX", Warn: "!!", Granted: "G>", Degraded: "??",
			Tool: ">>", Lease: "#", Bullet: "*", Arrow: "->",
			Collapsed: "+", Expanded: "-",
			Spinner: render.SpinnerASCII, VBar: "|", HBar: "-", Caret: "_",
			BoxTopLeft: "+", BoxBottomLeft: "+",
			ArrowDown: "v", ArrowUp: "^",
			Prev: "<", Next: ">", Close: "x",
			Ellipsis: "...", Dash: "-",
			Prompt: ">", Thought: "~", Dot: "-",
		}
	}
	return Glyphs{
		Pass: "✓", Block: "✕", Warn: "⚠", Granted: "◈", Degraded: "◐",
		Tool: "⚙", Lease: "⌁", Bullet: "•", Arrow: "→",
		Collapsed: "▸", Expanded: "▾",
		Spinner: render.SpinnerDots, VBar: "│", HBar: "─", Caret: "▏",
		BoxTopLeft: "┌", BoxBottomLeft: "└",
		ArrowDown: "↓", ArrowUp: "↑",
		Prev: "◀", Next: "▶", Close: "×",
		Ellipsis: "…", Dash: "—",
		Prompt: "›", Thought: "✻", Dot: "·",
	}
}
