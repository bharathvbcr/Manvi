// Package term owns the tty: raw mode, the alternate screen, size, and the
// signals that change any of them.
//
// Everything here is about one property — the terminal must be returned to the
// state it was found in, on every exit path there is. Raw mode with ISIG
// cleared means the shell's own Ctrl+C cannot rescue the user, and the
// alternate screen means their scrollback is hidden. A harness that exits
// through a panic, a SIGTERM, or a Ctrl+Z without undoing both leaves an
// operator with a terminal that shows nothing they type.
//
// So restoration is registered three times over: as a deferred call, as a
// signal handler, and as an explicit Stop. All three land on the same
// idempotent teardown.
package term

import (
	"errors"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Terminal is an attached tty in a known state.
type Terminal struct {
	in  *os.File
	out *os.File

	mu      sync.Mutex
	saved   *state
	started bool

	// resize carries a notification, never a size. The size is read at the
	// moment of use: several resizes can arrive during one frame, and acting on
	// a stale one paints a frame for a window that no longer exists.
	resize chan struct{}
	// suspended fires after a Ctrl+Z round trip, so the app can force a repaint.
	suspended chan struct{}
	// stop closes to retire the signal goroutine. It is replaced on each Start
	// rather than guarded by a sync.Once, so a terminal that is stopped and
	// started again is not left deaf to resizes.
	stop chan struct{}

	profile  render.Profile
	unicode  bool
	graphics render.GraphicsProtocol
	// bgLight and bgKnown are the polarity the host terminal reported for its
	// background when Start asked (OSC 11). bgKnown is false when it was not
	// asked or did not answer in time.
	bgLight, bgKnown bool
	// mouse, motion, paste, focus, kitty, and kittyGraphics record what was
	// enabled, so teardown disables and clears exactly what setup turned on.
	mouse         bool
	motion        bool
	paste         bool
	focus         bool
	kitty         bool
	kittyGraphics bool

	// status is the title and progress indicator this run has written, so
	// both can be taken back. See status.go.
	status status
}

// New builds a terminal over the given files, normally os.Stdin and os.Stdout.
func New(in, out *os.File) *Terminal {
	t := &Terminal{
		in:        in,
		out:       out,
		resize:    make(chan struct{}, 1),
		suspended: make(chan struct{}, 1),
	}
	t.profile = detectProfile(out)
	t.unicode = detectUnicode()
	t.graphics = detectGraphics(out, t.profile, os.Getenv)
	return t
}

// ErrNotATerminal reports that the destination cannot host a full-screen UI.
var ErrNotATerminal = errors.New("term: not a terminal")

// IsTerminal reports whether both ends are a tty.
//
// Both, not either: a UI whose output is a pipe cannot be seen, and one whose
// input is a pipe cannot be driven. Checking only the output is the common
// mistake, and it produces a UI that renders beautifully into a file while
// ignoring every keystroke.
func (t *Terminal) IsTerminal() bool {
	return isTTY(t.in) && isTTY(t.out)
}

func isTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// Profile reports the colour depth resolved for this terminal.
func (t *Terminal) Profile() render.Profile { return t.profile }

// Unicode reports whether box-drawing and block glyphs are safe to use.
func (t *Terminal) Unicode() bool { return t.unicode }

// Graphics reports the native inline image protocol supported by this terminal.
func (t *Terminal) Graphics() render.GraphicsProtocol {
	if t == nil {
		return render.GraphicsNone
	}
	return t.graphics
}

// MeasuredLightBackground reports whether the host terminal said its
// background is light, and whether it said anything at all. It is only known
// after Start has asked, and only when the environment had not already
// answered; callers fall back to DetectLightBackground otherwise.
func (t *Terminal) MeasuredLightBackground() (light, known bool) {
	if t == nil {
		return false, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.bgLight, t.bgKnown
}

// Border returns the border set appropriate to this terminal.
func (t *Terminal) Border() render.Border {
	if t.unicode {
		return render.Rounded
	}
	return render.ASCII
}

// Out is the writer frames are painted to, or nil when the terminal has none.
// The nil check is on the concrete file: returning a nil *os.File as an
// io.Writer would make a non-nil interface, and every caller's `out != nil`
// guard would pass and then write through a nil pointer.
func (t *Terminal) Out() io.Writer {
	if t.out == nil {
		return nil
	}
	return t.out
}

// In is the reader keystrokes arrive on, or nil when the terminal has none
// (see Out for why the check is on the concrete file).
func (t *Terminal) In() io.Reader {
	if t.in == nil {
		return nil
	}
	return t.in
}

// Options configures what Start turns on.
type Options struct {
	// AltScreen switches to the alternate buffer, leaving the user's scrollback
	// untouched and restoring it on exit.
	AltScreen bool
	// Mouse enables SGR mouse reporting: clicks, wheel, and drag motion.
	Mouse bool
	// Motion extends Mouse to any-motion tracking (mode 1003 on top of 1002),
	// so a bare hover is reported too — what lets a list highlight follow the
	// pointer before any click. It costs a stream of motion events; the loop
	// coalesces repeats within a cell.
	Motion bool
	// BracketedPaste makes a paste arrive as one delimited event rather than as
	// a burst of keystrokes. Without it, pasted text containing a newline is
	// indistinguishable from the user pressing Enter — which sends a
	// half-pasted prompt to a model.
	BracketedPaste bool
	// Focus enables focus in/out reporting (CSI ?1004h).
	Focus bool
	// KittyKeyboard pushes Kitty keyboard disambiguation mode (CSI >1u) so
	// Shift+Enter, Ctrl+Shift+letter, and Tab vs Ctrl+I arrive unambiguously on
	// modern terminals; terminals that do not support it ignore the sequence.
	KittyKeyboard bool
	// Title, when set, is written to the window title and restored on exit.
	Title string
}

// Started reports whether the terminal is currently owned in raw mode.
func (t *Terminal) Started() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.started
}

// Start puts the terminal into raw mode and applies the options.
func (t *Terminal) Start(opts Options) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started {
		return nil
	}
	if !t.IsTerminal() {
		return ErrNotATerminal
	}

	t.stop = make(chan struct{})
	saved, err := makeRaw(t.in.Fd())
	if err != nil {
		return err
	}
	t.saved = saved
	t.started = true

	// Ask the host for its background while the terminal is raw and before the
	// input reader or any reporting mode exists, so the reply cannot be
	// mistaken for a keystroke. A reply that arrives after the deadline is
	// discarded by the input decoder.
	t.bgLight, t.bgKnown = false, false
	// Start has already required both ends to be a tty.
	if shouldProbeBackground(t.profile) {
		if bg, ok := probeBackground(t.in, t.out, probeTimeout); ok {
			t.bgLight, t.bgKnown = isLightColor(bg)
		}
	}

	var b strings.Builder
	if opts.AltScreen {
		// 1049 saves the cursor, switches to the alternate buffer, and clears
		// it, all in one sequence the terminal undoes on the matching reset.
		b.WriteString("\x1b[?1049h")
	}
	t.status = newStatus(opts.Title, osGetenv)
	if t.status.base != "" {
		b.WriteString("\x1b[22;0t") // push the current title so it can be restored
		b.WriteString(titleSequence(t.status.base))
	}
	t.mouse = opts.Mouse
	t.motion = opts.Mouse && opts.Motion
	t.paste = opts.BracketedPaste
	t.focus = opts.Focus
	t.kitty = opts.KittyKeyboard
	t.kittyGraphics = t.graphics == render.GraphicsKitty
	b.WriteString(t.enableModesLocked())
	b.WriteString("\x1b[?25l") // hide the cursor; the painter places it
	if _, err := io.WriteString(t.out, b.String()); err != nil {
		// A failure here leaves the terminal raw with the UI never drawn, which
		// is the worst of both states. Undo before returning.
		_ = t.restoreLocked()
		return err
	}

	t.watchSignals()
	return nil
}

// enableModesLocked is the sequence that turns on every reporting mode this
// terminal was started with, and nothing else. Start, and the resume after a
// suspend or an external program, all write it (through modesOn), so what is
// turned back on is by construction what was on.
func (t *Terminal) enableModesLocked() string { return modesOn(t.snapshotLocked()) }

// disableModesLocked is the sequence that takes back exactly what
// enableModesLocked turned on, in the reverse order. Stop, Suspend and
// RunExternal all write it (through modesOff): a shell that is handed the
// terminal with focus or any-motion reporting still on receives every focus
// change and pointer move as input.
func (t *Terminal) disableModesLocked() string { return modesOff(t.snapshotLocked()) }

// modesOn is the enable sequence for exactly the modes the snapshot holds.
func modesOn(snap ttyModeSnapshot) string {
	var b strings.Builder
	if snap.mouse {
		// 1000 button events, 1002 drag, 1006 SGR encoding.
		// SGR matters: the original encoding packs coordinates into single
		// bytes and simply cannot address a column past 223, which any
		// full-width terminal has.
		b.WriteString("\x1b[?1000h\x1b[?1002h\x1b[?1006h")
	}
	if snap.motion {
		// 1003 any-motion, layered on 1002's drag-only reporting.
		b.WriteString("\x1b[?1003h")
	}
	if snap.paste {
		b.WriteString("\x1b[?2004h")
	}
	if snap.focus {
		b.WriteString("\x1b[?1004h")
	}
	if snap.kitty {
		b.WriteString("\x1b[>1u")
	}
	return b.String()
}

// modesOff is modesOn's inverse, in the reverse order.
func modesOff(snap ttyModeSnapshot) string {
	var b strings.Builder
	if snap.kitty {
		b.WriteString("\x1b[<u")
	}
	if snap.focus {
		b.WriteString("\x1b[?1004l")
	}
	if snap.paste {
		b.WriteString("\x1b[?2004l")
	}
	if snap.motion {
		b.WriteString("\x1b[?1003l")
	}
	if snap.mouse {
		b.WriteString("\x1b[?1006l\x1b[?1002l\x1b[?1000l")
	}
	return b.String()
}

// Bell emits a terminal alert.
func (t *Terminal) Bell() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started && t.out != nil {
		_, _ = io.WriteString(t.out, "\a")
	}
}

// Notify emits a desktop notification via OSC 777 and BEL.
func (t *Terminal) Notify(title, body string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started && t.out != nil {
		cleanTitle := sanitizeTitle(title)
		cleanBody := sanitizeTitle(body)
		_, _ = io.WriteString(t.out, "\x1b]777;notify;"+cleanTitle+";"+cleanBody+"\x1b\\\a")
	}
}

// Stop restores everything Start changed. It is idempotent and safe to call
// from a deferred recover.
func (t *Terminal) Stop() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.restoreLocked()
}

func (t *Terminal) restoreLocked() error {
	if !t.started {
		return nil
	}
	t.started = false
	if t.stop != nil {
		close(t.stop)
		t.stop = nil
	}

	var b strings.Builder
	if t.kittyGraphics {
		b.WriteString(render.KittyClearAll)
	}
	b.WriteString(t.disableModesLocked())
	t.kitty, t.focus, t.paste, t.motion, t.mouse, t.kittyGraphics = false, false, false, false, false, false
	b.WriteString("\x1b[0m")     // drop any style the last frame left set
	b.WriteString("\x1b[?25h")   // show the cursor again
	b.WriteString("\x1b[?1049l") // leave the alternate screen
	b.WriteString(t.settleStatusLocked())
	b.WriteString("\x1b[23;0t") // pop the window title
	_, writeErr := io.WriteString(t.out, b.String())

	var restoreErr error
	if t.saved != nil {
		restoreErr = setState(t.in.Fd(), t.saved)
		t.saved = nil
	}
	// The termios restore is the one that matters — a terminal left in raw mode
	// is unusable, whereas a stray escape sequence is cosmetic — so its error
	// is the one reported.
	if restoreErr != nil {
		return restoreErr
	}
	return writeErr
}

// Size reports the terminal's current dimensions.
//
// A terminal that reports zero in either dimension — which happens when the
// window is being dragged, and on some multiplexers at startup — is reported as
// a small usable size rather than as zero. Laying out into a zero-width screen
// divides by it.
func (t *Terminal) Size() (int, int) {
	w, h, err := size(t.out.Fd())
	if err != nil || w <= 0 || h <= 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("COLUMNS"))); err == nil {
			w = n
		}
		if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LINES"))); err == nil {
			h = n
		}
	}
	if w <= 0 {
		w = 80
	}
	if h <= 0 {
		h = 24
	}
	return w, h
}

// Resized fires when the window changes size.
func (t *Terminal) Resized() <-chan struct{} { return t.resize }

// Resumed fires after the process returns from a suspend, when the terminal has
// been put back into raw mode and the screen must be repainted from scratch.
func (t *Terminal) Resumed() <-chan struct{} { return t.suspended }

// ttyModeSnapshot records the active terminal modes across a temporary yield
// (Ctrl+Z suspend or an external interactive process).
type ttyModeSnapshot struct {
	saved         *state
	mouse         bool
	motion        bool
	paste         bool
	focus         bool
	kitty         bool
	kittyGraphics bool
}

func (t *Terminal) snapshotLocked() ttyModeSnapshot {
	return ttyModeSnapshot{
		saved:         t.saved,
		mouse:         t.mouse,
		motion:        t.motion,
		paste:         t.paste,
		focus:         t.focus,
		kitty:         t.kitty,
		kittyGraphics: t.kittyGraphics,
	}
}

func leaveTTY(out io.Writer, fd uintptr, snap ttyModeSnapshot, settle string) error {
	clearGraphics := ""
	if snap.kittyGraphics {
		clearGraphics = render.KittyClearAll
	}
	_, _ = io.WriteString(out, clearGraphics+modesOff(snap)+"\x1b[0m\x1b[?25h\x1b[?1049l"+settle)
	return setState(fd, snap.saved)
}

func enterTTY(out io.Writer, fd uintptr, snap ttyModeSnapshot) error {
	if _, err := makeRaw(fd); err != nil {
		return err
	}
	_, err := io.WriteString(out, "\x1b[?1049h"+modesOn(snap)+"\x1b[?25l")
	return err
}

// RunExternal temporarily leaves raw mode, alternate screen, mouse, paste,
// focus, and Kitty keyboard modes, runs fn, and restores the active TUI modes
// afterwards so an interactive program (such as $VISUAL/$EDITOR) can own tty.
func (t *Terminal) RunExternal(fn func() error) (retErr error) {
	if fn == nil {
		return nil
	}
	if t == nil {
		return fn()
	}

	t.mu.Lock()
	started := t.started
	snap := t.snapshotLocked()
	settle := ""
	if started && snap.saved != nil {
		settle = t.settleStatusLocked()
	}
	t.mu.Unlock()

	if !started || snap.saved == nil {
		return fn()
	}

	if err := leaveTTY(t.out, t.in.Fd(), snap, settle); err != nil {
		return err
	}
	defer func() {
		if rErr := enterTTY(t.out, t.in.Fd(), snap); rErr != nil {
			retErr = errors.Join(retErr, rErr)
		}
	}()
	return fn()
}

// Suspend performs a Ctrl+Z: restore the terminal, stop this process, and on
// resume put everything back and ask for a repaint.
// afterRestoreForTest runs after the tty is restored and before the process
// stops. Tests use it to observe the suspended state; production leaves it nil.
var afterRestoreForTest func()

func (t *Terminal) Suspend() error {
	stopSig, contSig := suspendSignals()
	if stopSig == nil {
		return nil
	}

	t.mu.Lock()
	snap := t.snapshotLocked()
	// The tab must not go on saying an agent is running while the process is
	// stopped and a shell has the terminal. Settling also forgets what was
	// written, so the first frame after the resume writes both again.
	settle := ""
	if snap.saved != nil {
		settle = t.settleStatusLocked()
	}
	t.mu.Unlock()
	if snap.saved == nil {
		return nil
	}

	// Hand the terminal back before stopping. A process suspended while the tty
	// is raw leaves the shell with no echo and no line editing.
	if err := leaveTTY(t.out, t.in.Fd(), snap, settle); err != nil {
		return err
	}
	if afterRestoreForTest != nil {
		afterRestoreForTest()
	}

	cont := make(chan os.Signal, 1)
	signal.Notify(cont, contSig)
	defer signal.Stop(cont)

	if err := raiseSelf(stopSig); err != nil {
		return err
	}
	<-cont

	// Resumed: re-establish everything, then ask for a full repaint. The screen
	// contents are gone and the painter's diff would otherwise skip every cell
	// it believes is already correct.
	if err := enterTTY(t.out, t.in.Fd(), snap); err != nil {
		return err
	}
	// Signals are deliberately not re-armed here: the notification registered
	// by Start was never cancelled, so re-arming would leak a goroutine and
	// deliver every subsequent resize twice.
	select {
	case t.suspended <- struct{}{}:
	default:
	}
	return nil
}

// watchSignals delivers resize notifications. It does not handle a terminating
// signal: that is the caller's, because only the caller can end the run through
// its ordinary exit (runTUI cancels the loop's context on SIGTERM, SIGHUP and
// SIGINT, and the loop's deferred Stop restores the terminal).
func (t *Terminal) watchSignals() {
	if sig := resizeSignal(); sig != nil {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, sig)
		// The stop channel is captured here rather than read from the struct
		// inside the loop. Reading t.stop from the goroutine races with
		// restoreLocked setting it to nil — the race detector reports it, and
		// the consequence in a real run is a watcher that reads a nil channel
		// and blocks forever instead of retiring, leaking a goroutine and a
		// signal registration on every Start/Stop cycle. A local copy also
		// gives each watcher its own channel, which is what lets a terminal be
		// stopped and started again without the old watcher outliving it.
		stop := t.stop
		go func() {
			for {
				select {
				case <-ch:
					// Non-blocking: a burst of resizes during a window drag
					// collapses to one pending notification, and the size is
					// read fresh when it is handled.
					select {
					case t.resize <- struct{}{}:
					default:
					}
				case <-stop:
					signal.Stop(ch)
					return
				}
			}
		}()
	}
}

// sanitizeTitle strips anything that could terminate the OSC string early or
// smuggle a further sequence. A window title is set from a task title, which is
// content out of the store, and content must not be able to author escapes.
//
// Both control ranges go. The second, U+0080 to U+009F, holds the one-character
// forms of the same controls: U+009C ends a string and U+009D starts one, and a
// terminal that honours them would read a title carrying them as two sequences.
//
// Format runes (bidi overrides and isolates, invisible separators, tag
// characters) go by the rule the screen buffer applies, render.StripFormatRunes:
// a title is not drawn through the buffer, and an override in one reorders what
// a reader sees in the window list.
func sanitizeTitle(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			continue
		}
		b.WriteRune(r)
	}
	return render.TruncateWidth(render.StripFormatRunes(b.String()), 120, "")
}

// detectProfile resolves colour depth from the environment.
//
// The order is deliberate. NO_COLOR is an operator instruction and outranks
// capability. A non-tty gets no colour regardless of what TERM claims, because
// the destination is a file or a pipe. Only then is capability consulted.
func detectProfile(out *os.File) render.Profile {
	if _, set := os.LookupEnv("NO_COLOR"); set {
		return render.NoColor
	}
	term := os.Getenv("TERM")
	if term == "" || term == "dumb" {
		return render.NoColor
	}
	if !isTTY(out) {
		return render.NoColor
	}
	switch strings.ToLower(os.Getenv("COLORTERM")) {
	case "truecolor", "24bit":
		return render.TrueColor
	}
	if strings.Contains(term, "truecolor") || strings.Contains(term, "direct") {
		return render.TrueColor
	}
	if strings.Contains(term, "256") {
		return render.ANSI256
	}
	// Terminals that support 256 colours without advertising it in TERM are
	// common inside multiplexers, but claiming a depth the terminal lacks
	// prints SGR parameters as text. Sixteen is the safe floor.
	return render.ANSI16
}

// detectUnicode reports whether the locale suggests the terminal can render box
// drawing and block elements.
func detectUnicode() bool {
	for _, key := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		v := strings.ToUpper(os.Getenv(key))
		if v == "" {
			continue
		}
		return strings.Contains(v, "UTF-8") || strings.Contains(v, "UTF8")
	}
	// No locale set at all. Terminal emulators default to UTF-8 and have for
	// years; a bare `docker exec` is the usual reason the variables are absent,
	// and its terminal handles UTF-8 fine.
	return true
}

// DetectProfile reports what colour a stream can carry, for callers that print
// to one without taking over the terminal.
//
// Exported so the line-oriented commands answer the question the same way the
// full-screen face does. A second copy of this logic is how `manvi logo` ends
// up emitting truecolor into a terminal that prints the parameters as text.
func DetectProfile(out *os.File) render.Profile { return detectProfile(out) }

// DetectUnicode reports whether block elements are safe, for the same reason.
func DetectUnicode() bool { return detectUnicode() }

// DetectGraphics reports the native inline image protocol supported by out,
// gated on direct TTY or explicit multiplexer passthrough.
func DetectGraphics(out *os.File) render.GraphicsProtocol {
	return detectGraphics(out, detectProfile(out), os.Getenv)
}

// detectGraphics resolves native inline image protocol support from the
// terminal environment. It refuses non-TTY outputs and NoColor mode, and
// disables native protocols inside tmux or GNU screen unless explicit
// multiplexer passthrough is enabled.
func detectGraphics(out *os.File, profile render.Profile, getenv func(string) string) render.GraphicsProtocol {
	if profile == render.NoColor || !isTTY(out) {
		return render.GraphicsNone
	}
	return detectGraphicsEnv(getenv)
}

// detectGraphicsEnv resolves native graphics protocol from environment
// variables alone (split out for deterministic unit testing without a tty).
func detectGraphicsEnv(getenv func(string) string) render.GraphicsProtocol {
	if getenv == nil {
		getenv = os.Getenv
	}
	if getenv("NO_COLOR") != "" {
		return render.GraphicsNone
	}
	if override := strings.ToLower(strings.TrimSpace(getenv("MANVI_GRAPHICS"))); override != "" {
		switch override {
		case "none", "off", "false", "0", "halfblock":
			return render.GraphicsNone
		case "kitty":
			return render.GraphicsKitty
		case "iterm2", "iterm":
			return render.GraphicsITerm2
		}
	}
	// Inside tmux or GNU screen, native graphics escape sequences are
	// intercepted or corrupted unless explicit passthrough is enabled.
	if getenv("TMUX") != "" || getenv("STY") != "" {
		pt := strings.ToLower(strings.TrimSpace(getenv("MANVI_GRAPHICS_PASSTHROUGH")))
		if pt != "1" && pt != "true" && pt != "on" && pt != "yes" {
			return render.GraphicsNone
		}
	}
	term := strings.ToLower(strings.TrimSpace(getenv("TERM")))
	termProg := strings.ToLower(strings.TrimSpace(getenv("TERM_PROGRAM")))
	lcTerm := strings.ToLower(strings.TrimSpace(getenv("LC_TERMINAL")))

	// Kitty Graphics Protocol: Kitty, Ghostty, WezTerm.
	if getenv("KITTY_WINDOW_ID") != "" ||
		term == "xterm-kitty" ||
		strings.Contains(term, "kitty") ||
		termProg == "kitty" ||
		termProg == "ghostty" ||
		termProg == "wezterm" {
		return render.GraphicsKitty
	}
	// iTerm2 Inline Images Protocol (OSC 1337).
	if termProg == "iterm.app" || lcTerm == "iterm2" || getenv("ITERM_SESSION_ID") != "" {
		return render.GraphicsITerm2
	}
	return render.GraphicsNone
}

// DetectLightBackground reports whether COLORFGBG indicates a light terminal
// background. It inspects only the environment with zero terminal I/O and
// defaults to false (dark) when COLORFGBG is unset or unparseable.
func DetectLightBackground() bool {
	return parseColorFGBGLight(os.Getenv("COLORFGBG"))
}

// parseColorFGBGLight parses the background slot (the final semicolon-separated
// field) of COLORFGBG (e.g. "0;15", "0;7", "0;default;15"). Standard ANSI
// light background slots are 7 (light gray/white) and 9..15 (bright colors,
// including 15 for bright white).
func parseColorFGBGLight(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" {
		return false
	}
	parts := strings.Split(v, ";")
	if len(parts) < 2 {
		return false
	}
	bgStr := strings.TrimSpace(parts[len(parts)-1])
	if bgStr == "" {
		return false
	}
	bg := 0
	for i := 0; i < len(bgStr); i++ {
		c := bgStr[i]
		if c < '0' || c > '9' {
			return false
		}
		bg = bg*10 + int(c-'0')
		if bg > 15 {
			return false
		}
	}
	return bg == 7 || (bg >= 9 && bg <= 15)
}
