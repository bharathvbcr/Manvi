package tui

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/input"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Bounds on what a Stage will do in one call. A size allocates a grid and an
// advance runs a loop, and both may come from a file somebody else wrote.
const (
	MaxStageCols    = 512
	MaxStageRows    = 256
	MaxStageAdvance = 10 * time.Minute
)

// stageStart is when a Stage begins unless told otherwise. It is a fixed moment
// rather than now, so that a recording made twice is the same recording.
var stageStart = time.Date(2026, time.January, 5, 9, 0, 0, 0, time.UTC)

// StageConfig describes a Stage.
type StageConfig struct {
	// Host answers what the UI asks directly: its commands, its settings, a
	// file to view. Required. A Stage never calls the methods that do work.
	Host       Host
	Cols, Rows int
	// Theme is dark, light, terminal or plain. Empty is dark.
	Theme string
	// Start is where the virtual clock begins. Its location is the one
	// transcript times are shown in. Zero is a fixed default, in UTC.
	Start time.Time
	// OpenImage answers /attach and the completion of an image path. A Stage
	// never reads those from disk itself: when this is nil they are refused.
	OpenImage func(path string) (ui.ImageAttachment, error)
	// Animate turns ambient motion on. A live run reads MANVI_FX for this; a
	// Stage does not read the environment.
	Animate bool
}

// Stage drives the real App and the real painter with no terminal, goroutine
// or wall clock, so the same inputs always give the same frames.
//
// It returns effects and performs none of them: whoever holds the Stage decides
// what submitting a prompt or opening a session means there, and dispatches the
// actions that report it. EffectQuit is returned like any other and does not
// stop the Stage. A Stage is not safe for concurrent use.
type Stage struct {
	app     *App
	painter *render.Painter
	secrets *credentials.Scrubber
	decoder inputDecoder

	// now is the virtual clock and nextTick when the next animation tick is
	// due. Only Advance moves either.
	now      time.Time
	nextTick time.Time

	// pending holds a refusal from a call that has no error to return. Render
	// reports it.
	pending error
}

// NewStage builds a Stage.
func NewStage(cfg StageConfig) (*Stage, error) {
	if cfg.Host == nil {
		return nil, errors.New("tui: a stage needs a host")
	}
	if err := validStageSize(cfg.Cols, cfg.Rows); err != nil {
		return nil, err
	}
	start := cfg.Start
	if start.IsZero() {
		start = stageStart
	}
	// Round drops the monotonic reading a time.Now carries, which would
	// otherwise keep comparing by the machine's clock.
	start = start.Round(0)

	s := &Stage{
		app:      newAppFor(Dark(), cfg.Host, render.TrueColor, true),
		painter:  newFramePainter(cfg.Cols, cfg.Rows, render.TrueColor, render.GraphicsNone),
		secrets:  credentials.NewScrubber(),
		now:      start,
		nextTick: start.Add(tickRate),
	}
	s.app.now = s.Now
	s.app.zone = start.Location()
	s.app.fx = cfg.Animate
	s.app.fixedPolarity = true
	s.app.openImage = cfg.OpenImage
	if s.app.openImage == nil {
		s.app.openImage = func(string) (ui.ImageAttachment, error) {
			return ui.ImageAttachment{}, errors.New("a stage opens no files")
		}
	}
	name := cfg.Theme
	if name == "" {
		name = "dark"
	}
	if err := s.SetTheme(name); err != nil {
		return nil, err
	}
	s.app.admit(s.secrets, ActionResize{W: cfg.Cols, H: cfg.Rows})
	return s, nil
}

func validStageSize(cols, rows int) error {
	if cols < 1 || cols > MaxStageCols || rows < 1 || rows > MaxStageRows {
		return fmt.Errorf("tui: stage size %dx%d is outside 1x1..%dx%d", cols, rows, MaxStageCols, MaxStageRows)
	}
	return nil
}

// Input feeds one terminal event through the mapping the live loop uses.
func (s *Stage) Input(ev input.Event) []Effect {
	var effects []Effect
	for _, act := range s.decoder.actions(ev) {
		effects = append(effects, s.Dispatch(act)...)
	}
	return effects
}

// Dispatch feeds one action through the cleaning the live loop uses. An event
// with no time of its own is given the virtual one.
//
// A resize also reshapes the frame, as the live loop does. One outside the
// bounds changes nothing and is reported by the next Render.
func (s *Stage) Dispatch(a Action) []Effect {
	switch t := a.(type) {
	case nil:
		return nil
	case ActionResize:
		s.refuse(s.Resize(t.W, t.H))
		return nil
	case ActionEvent:
		t.Event = stampedEvent(t.Event, s.now)
		a = t
	}
	effects := s.app.admit(s.secrets, a)
	for _, e := range effects {
		if _, ok := e.(EffectRedraw); ok {
			s.Repaint()
		}
	}
	return effects
}

// Advance moves the virtual clock by d, dispatching a tick each time one falls
// due. Part of a tick is carried over, so ten advances of 10ms tick once.
//
// A negative d, or one over MaxStageAdvance, moves nothing and is reported by
// the next Render.
func (s *Stage) Advance(d time.Duration) []Effect {
	if d < 0 || d > MaxStageAdvance {
		s.refuse(fmt.Errorf("tui: stage advance of %s is outside 0s..%s", d, MaxStageAdvance))
		return nil
	}
	end := s.now.Add(d)
	var effects []Effect
	for !s.nextTick.After(end) {
		s.now = s.nextTick
		s.nextTick = s.nextTick.Add(tickRate)
		effects = append(effects, s.Dispatch(ActionTick{})...)
	}
	s.now = end
	return effects
}

// refuse keeps the first refusal for Render to report.
func (s *Stage) refuse(err error) {
	if s.pending == nil {
		s.pending = err
	}
}

// Now is the virtual clock.
func (s *Stage) Now() time.Time { return s.now }

// Resize changes the terminal size. The next Render repaints whole.
func (s *Stage) Resize(cols, rows int) error {
	if err := validStageSize(cols, rows); err != nil {
		return err
	}
	s.painter.Resize(cols, rows)
	s.app.admit(s.secrets, ActionResize{W: cols, H: rows})
	return nil
}

// SetTheme switches palette, as choosing it in the theme picker does.
func (s *Stage) SetTheme(name string) error {
	if !s.app.setTheme(name) {
		return fmt.Errorf("tui: no theme %q; want dark, light, terminal or plain", name)
	}
	return nil
}

// Render draws the frame, writes to ansi what takes a terminal from the
// previous frame to this one, and returns a private copy. An unchanged frame
// writes nothing.
//
// It fails, drawing nothing, when an earlier call was refused and had no error
// to return; the refusal is reported once.
func (s *Stage) Render(ansi io.Writer) (*render.Buffer, render.Cursor, error) {
	if ansi == nil {
		return nil, render.Cursor{}, errors.New("tui: stage render needs a writer; use io.Discard to drop the output")
	}
	if err := s.pending; err != nil {
		s.pending = nil
		return nil, render.Cursor{}, err
	}
	cursor, err := flushFrame(s.app, s.painter, ansi)
	if err != nil {
		// The painter believes the frame arrived. It did not, or not all of it.
		s.Repaint()
		return nil, render.Cursor{}, fmt.Errorf("tui: stage render: %w", err)
	}
	return s.painter.Buffer().Clone(), cursor, nil
}

// Repaint makes the next Render write every cell.
func (s *Stage) Repaint() { s.painter.Invalidate() }

// RemoveSession drops a session, which is what the live loop does once the host
// has released it: the answer to EffectCloseSession. The effects refuse any
// approval the session still held.
func (s *Stage) RemoveSession(id string) []Effect {
	return s.Dispatch(actionRemoveSession{ID: id})
}

// StageState is what the app is showing, without a picture of it.
type StageState struct {
	// Mode is session or dashboard. A screen with no session on it is session
	// mode with Sessions at 0.
	Mode string
	// Overlay is one of OverlayNames, or empty when none is open.
	Overlay string
	// Focus is where keys go, in the words the help overlay uses.
	Focus    string
	Sessions int
	// Session is the current session's id, or empty.
	Session string
	// Busy reports whether the current session has a turn running.
	Busy bool
	// Approvals counts the requests waiting on the operator in every session.
	Approvals  int
	Theme      string
	Cols, Rows int
}

// State reports what the app is showing. It changes nothing.
func (s *Stage) State() StageState {
	a := s.app
	cols, rows := s.painter.Size()
	st := StageState{
		Mode: "session", Focus: ctxName(a.Context()), Sessions: len(a.views),
		Theme: a.Theme.Name, Cols: cols, Rows: rows,
	}
	if a.mode == ModeDashboard {
		st.Mode = "dashboard"
	}
	if a.overlay != nil {
		st.Overlay = a.overlay.Kind.String()
	}
	if v := a.Current(); v != nil {
		st.Session, st.Busy = v.ID, v.Status.Busy
	}
	for _, v := range a.views {
		if v.approval != nil && !v.approval.withdrawn() {
			st.Approvals++
		}
		for _, card := range v.pending {
			if !card.withdrawn() {
				st.Approvals++
			}
		}
	}
	return st
}

// Colors is the theme's background and foreground. Either is render.Default
// where the theme leaves it to the terminal, as terminal and plain do.
func (s *Stage) Colors() (bg, fg render.Color) { return s.app.Theme.Bg, s.app.Theme.Fg }

// BuiltinCommands lists the slash commands the UI answers itself.
func BuiltinCommands() []CommandSpec {
	out := slices.Clone(uiCommands)
	for i := range out {
		out[i].Aliases = slices.Clone(out[i].Aliases)
	}
	return out
}

// Bindings lists every key binding.
func Bindings() []Binding {
	out := slices.Clone(bindings)
	for i := range out {
		out[i].Keys = slices.Clone(out[i].Keys)
	}
	return out
}

// OverlayNames lists every overlay, as StageState.Overlay spells them.
func OverlayNames() []string {
	names := make([]string, 0, int(overlayKinds)-1)
	for k := OverlayNone + 1; k < overlayKinds; k++ {
		names = append(names, k.String())
	}
	return names
}
