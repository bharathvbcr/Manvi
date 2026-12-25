package tui

// Cmd is a bound command: what a key means once focus and mode are known.
type Cmd int

// The bound commands.
const (
	CmdNone Cmd = iota

	// Global.
	CmdQuit
	CmdPalette
	CmdHelp
	CmdNewSession
	CmdCloseSession
	CmdDashboard
	CmdNextSession
	CmdPrevSession
	CmdSessions
	CmdTheme
	CmdToggleInspector
	CmdToggleVerbose
	CmdToggleTranscriptVerbosity
	CmdSuspend
	CmdRedraw

	// Session.
	CmdFocusToggle
	CmdCancel
	CmdSubmit
	CmdForceSubmit
	CmdNewline
	CmdMultiline
	CmdHistoryPrev
	CmdHistoryNext
	CmdHistorySearch
	CmdPasteClipboard

	// Scrollback.
	CmdScrollUp
	CmdScrollDown
	CmdPageUp
	CmdPageDown
	CmdHalfPageUp
	CmdHalfPageDown
	CmdTop
	CmdBottom
	CmdSelectNext
	CmdSelectPrev
	CmdToggleFold
	CmdFoldAll
	CmdExpandAll
	CmdCopy
	CmdCopyMenu
	CmdSuggestions
	CmdCopySuggestion
	CmdCommands
	CmdSearch
	CmdFindNext
	CmdFindPrev
	CmdOpenFile

	// Inspector drawer.
	CmdInspectorNextTab
	CmdInspectorPrevTab
	CmdInspectorStepPrev
	CmdInspectorStepNext

	// Prompt editing.
	CmdCursorLeft
	CmdCursorRight
	CmdWordLeft
	CmdWordRight
	CmdLineStart
	CmdLineEnd
	CmdBackspace
	CmdDelete
	CmdDeleteWord
	CmdDeleteToStart
	CmdDeleteToEnd
	CmdClearDraft
	CmdClearQueue
	CmdExpandPaste
	CmdYank
	CmdUndo
	CmdExternalEditor

	// Dashboard.
	CmdRenameSession

	// Overlays.
	CmdAccept
	CmdComplete
	CmdPreviewUp
	CmdPreviewDown
	CmdDismiss
	CmdNextItem
	CmdPrevItem
	CmdToggleSelect
	CmdToggleApprovalDiff
)

// Context is where a key is being pressed.
type Context int

// The contexts, most specific first. An overlay takes keys before the view
// behind it does; that ordering is what makes Escape close a modal rather than
// cancel the turn running behind it.
const (
	CtxOverlay Context = iota
	CtxApproval
	CtxPrompt
	CtxTextEdit
	CtxScrollback
	CtxInspector
	CtxDashboard
	CtxGlobal
)

// Binding maps keys to a command in a context.
type Binding struct {
	Keys  []string
	Cmd   Cmd
	Ctx   Context
	Label string
	// Hint places the binding on the contextual shortcut bar. Not every binding
	// earns a place there — a bar that lists everything is read by nobody.
	Hint bool
}

// bindings is the single source of truth.
//
// The shortcut bar, the help modal, and the command palette all read this table
// rather than carrying their own copies. A UI that documents a key in one place
// and implements it in another documents keys it does not have.
var bindings = []Binding{
	// Overlays first.
	{Keys: []string{"shift+up"}, Cmd: CmdPreviewUp, Ctx: CtxOverlay, Label: "scroll preview up"},
	{Keys: []string{"shift+down"}, Cmd: CmdPreviewDown, Ctx: CtxOverlay, Label: "scroll preview down"},
	{Keys: []string{"esc", "ctrl+c"}, Cmd: CmdDismiss, Ctx: CtxOverlay, Label: "close", Hint: true},
	{Keys: []string{"enter"}, Cmd: CmdAccept, Ctx: CtxOverlay, Label: "select", Hint: true},
	{Keys: []string{"down", "ctrl+n"}, Cmd: CmdNextItem, Ctx: CtxOverlay, Label: "next"},
	{Keys: []string{"up", "ctrl+p"}, Cmd: CmdPrevItem, Ctx: CtxOverlay, Label: "prev"},
	{Keys: []string{"pgdn"}, Cmd: CmdPageDown, Ctx: CtxOverlay, Label: "page down"},
	{Keys: []string{"pgup"}, Cmd: CmdPageUp, Ctx: CtxOverlay, Label: "page up"},
	{Keys: []string{"tab"}, Cmd: CmdComplete, Ctx: CtxOverlay, Label: "complete", Hint: true},

	// An approval card is modal on purpose: it is a human-in-the-loop control,
	// and letting the keys behind it through is how one gets answered by
	// accident.
	{Keys: []string{"down", "j"}, Cmd: CmdNextItem, Ctx: CtxApproval, Label: "next option"},
	{Keys: []string{"up", "k"}, Cmd: CmdPrevItem, Ctx: CtxApproval, Label: "prev option"},
	{Keys: []string{"space"}, Cmd: CmdToggleSelect, Ctx: CtxApproval, Label: "tick option"},
	{Keys: []string{"pgup"}, Cmd: CmdPageUp, Ctx: CtxApproval, Label: "scroll card up"},
	{Keys: []string{"pgdn"}, Cmd: CmdPageDown, Ctx: CtxApproval, Label: "scroll card down"},
	{Keys: []string{"v"}, Cmd: CmdToggleApprovalDiff, Ctx: CtxApproval, Label: "expand diff"},
	{Keys: []string{"alt+x"}, Cmd: CmdCommands, Ctx: CtxApproval, Label: "shell commands"},
	{Keys: []string{"enter"}, Cmd: CmdAccept, Ctx: CtxApproval, Label: "confirm"},
	{Keys: []string{"esc"}, Cmd: CmdDismiss, Ctx: CtxApproval, Label: "deny"},

	// Prompt.
	{Keys: []string{"enter"}, Cmd: CmdSubmit, Ctx: CtxPrompt, Label: "send"},
	{Keys: []string{"shift+enter", "alt+enter"}, Cmd: CmdNewline, Ctx: CtxPrompt, Label: "newline (send in multiline)"},
	{Keys: []string{"ctrl+j"}, Cmd: CmdForceSubmit, Ctx: CtxPrompt, Label: "send (multiline)"},
	{Keys: []string{"alt+m"}, Cmd: CmdMultiline, Ctx: CtxPrompt, Label: "multiline"},
	{Keys: []string{"up"}, Cmd: CmdHistoryPrev, Ctx: CtxPrompt, Label: "history"},
	{Keys: []string{"down"}, Cmd: CmdHistoryNext, Ctx: CtxPrompt, Label: "history"},
	{Keys: []string{"alt+y"}, Cmd: CmdYank, Ctx: CtxPrompt, Label: "yank"},
	{Keys: []string{"ctrl+_", "alt+u"}, Cmd: CmdUndo, Ctx: CtxPrompt, Label: "undo"},
	{Keys: []string{"ctrl+o"}, Cmd: CmdExpandPaste, Ctx: CtxPrompt, Label: "expand paste"},
	{Keys: []string{"ctrl+r"}, Cmd: CmdHistorySearch, Ctx: CtxPrompt, Label: "history search"},
	{Keys: []string{"alt+e", "f4"}, Cmd: CmdExternalEditor, Ctx: CtxPrompt, Label: "external editor"},
	{Keys: []string{"esc"}, Cmd: CmdClearDraft, Ctx: CtxPrompt, Label: "clear"},

	// Shared text editing layer — active whenever textTarget() is non-nil
	// (composer, searchable overlays, and approval reason prompts).
	{Keys: []string{"left"}, Cmd: CmdCursorLeft, Ctx: CtxTextEdit, Label: "cursor left"},
	{Keys: []string{"right"}, Cmd: CmdCursorRight, Ctx: CtxTextEdit, Label: "cursor right"},
	{Keys: []string{"alt+left", "alt+b"}, Cmd: CmdWordLeft, Ctx: CtxTextEdit, Label: "word left"},
	{Keys: []string{"alt+right", "alt+f"}, Cmd: CmdWordRight, Ctx: CtxTextEdit, Label: "word right"},
	{Keys: []string{"home", "ctrl+a"}, Cmd: CmdLineStart, Ctx: CtxTextEdit, Label: "line start"},
	{Keys: []string{"end", "ctrl+e"}, Cmd: CmdLineEnd, Ctx: CtxTextEdit, Label: "line end"},
	{Keys: []string{"backspace"}, Cmd: CmdBackspace, Ctx: CtxTextEdit, Label: "backspace"},
	{Keys: []string{"delete", "ctrl+d"}, Cmd: CmdDelete, Ctx: CtxTextEdit, Label: "delete char"},
	{Keys: []string{"ctrl+w", "alt+backspace"}, Cmd: CmdDeleteWord, Ctx: CtxTextEdit, Label: "delete word"},
	{Keys: []string{"ctrl+u"}, Cmd: CmdDeleteToStart, Ctx: CtxTextEdit, Label: "delete to start"},
	{Keys: []string{"ctrl+k"}, Cmd: CmdDeleteToEnd, Ctx: CtxTextEdit, Label: "delete to end"},
	{Keys: []string{"ctrl+v"}, Cmd: CmdPasteClipboard, Ctx: CtxTextEdit, Label: "paste"},

	{Keys: []string{"alt+c"}, Cmd: CmdCopySuggestion, Ctx: CtxPrompt, Label: "copy suggested command"},
	{Keys: []string{"alt+c"}, Cmd: CmdCopySuggestion, Ctx: CtxScrollback, Label: "copy suggested command"},
	{Keys: []string{"alt+r"}, Cmd: CmdSuggestions, Ctx: CtxPrompt, Label: "suggested commands"},
	{Keys: []string{"alt+r"}, Cmd: CmdSuggestions, Ctx: CtxScrollback, Label: "suggested commands"},
	{Keys: []string{"alt+x"}, Cmd: CmdCommands, Ctx: CtxPrompt, Label: "shell commands"},
	{Keys: []string{"alt+x"}, Cmd: CmdCommands, Ctx: CtxScrollback, Label: "shell commands"},

	// Scrollback.
	{Keys: []string{"up", "k"}, Cmd: CmdSelectPrev, Ctx: CtxScrollback, Label: "prev entry", Hint: true},
	{Keys: []string{"down", "j"}, Cmd: CmdSelectNext, Ctx: CtxScrollback, Label: "next entry", Hint: true},
	{Keys: []string{"/"}, Cmd: CmdSearch, Ctx: CtxScrollback, Label: "search", Hint: true},
	{Keys: []string{"n"}, Cmd: CmdFindNext, Ctx: CtxScrollback, Label: "next match"},
	{Keys: []string{"N"}, Cmd: CmdFindPrev, Ctx: CtxScrollback, Label: "prev match"},
	{Keys: []string{"ctrl+k"}, Cmd: CmdScrollUp, Ctx: CtxScrollback, Label: "scroll up"},
	{Keys: []string{"ctrl+j"}, Cmd: CmdScrollDown, Ctx: CtxScrollback, Label: "scroll down"},
	{Keys: []string{"pgup"}, Cmd: CmdPageUp, Ctx: CtxScrollback, Label: "page up"},
	{Keys: []string{"pgdn"}, Cmd: CmdPageDown, Ctx: CtxScrollback, Label: "page down"},
	{Keys: []string{"ctrl+u"}, Cmd: CmdHalfPageUp, Ctx: CtxScrollback, Label: "half page up"},
	{Keys: []string{"ctrl+d"}, Cmd: CmdHalfPageDown, Ctx: CtxScrollback, Label: "half page down"},
	{Keys: []string{"g", "home"}, Cmd: CmdTop, Ctx: CtxScrollback, Label: "top"},
	{Keys: []string{"G", "end"}, Cmd: CmdBottom, Ctx: CtxScrollback, Label: "bottom"},
	{Keys: []string{"e", "enter"}, Cmd: CmdToggleFold, Ctx: CtxScrollback, Label: "fold", Hint: true},
	{Keys: []string{"E"}, Cmd: CmdFoldAll, Ctx: CtxScrollback, Label: "fold all"},
	{Keys: []string{"R"}, Cmd: CmdExpandAll, Ctx: CtxScrollback, Label: "expand all"},
	{Keys: []string{"y"}, Cmd: CmdCopy, Ctx: CtxScrollback, Label: "copy", Hint: true},
	{Keys: []string{"Y"}, Cmd: CmdCopyMenu, Ctx: CtxScrollback, Label: "copy menu"},
	{Keys: []string{"o"}, Cmd: CmdOpenFile, Ctx: CtxScrollback, Label: "open file"},
	{Keys: []string{"i"}, Cmd: CmdToggleInspector, Ctx: CtxScrollback, Label: "inspector"},
	{Keys: []string{"v"}, Cmd: CmdToggleTranscriptVerbosity, Ctx: CtxScrollback, Label: "verbose notices"},
	{Keys: []string{"esc"}, Cmd: CmdDismiss, Ctx: CtxScrollback, Label: "back to prompt"},

	// Inspector drawer.
	{Keys: []string{"up", "k"}, Cmd: CmdScrollUp, Ctx: CtxInspector, Label: "scroll up", Hint: true},
	{Keys: []string{"down", "j"}, Cmd: CmdScrollDown, Ctx: CtxInspector, Label: "scroll down", Hint: true},
	{Keys: []string{"pgup"}, Cmd: CmdPageUp, Ctx: CtxInspector, Label: "page up"},
	{Keys: []string{"pgdn"}, Cmd: CmdPageDown, Ctx: CtxInspector, Label: "page down"},
	{Keys: []string{"]"}, Cmd: CmdInspectorNextTab, Ctx: CtxInspector, Label: "next tab", Hint: true},
	{Keys: []string{"["}, Cmd: CmdInspectorPrevTab, Ctx: CtxInspector, Label: "prev tab"},
	{Keys: []string{"left", "h"}, Cmd: CmdInspectorStepPrev, Ctx: CtxInspector, Label: "prev step"},
	{Keys: []string{"right", "l"}, Cmd: CmdInspectorStepNext, Ctx: CtxInspector, Label: "next step"},
	{Keys: []string{"e", "enter"}, Cmd: CmdToggleFold, Ctx: CtxInspector, Label: "fold", Hint: true},
	{Keys: []string{"v"}, Cmd: CmdOpenFile, Ctx: CtxInspector, Label: "view file"},
	{Keys: []string{"y"}, Cmd: CmdCopy, Ctx: CtxInspector, Label: "copy", Hint: true},
	{Keys: []string{"esc"}, Cmd: CmdDismiss, Ctx: CtxInspector, Label: "back to prompt", Hint: true},

	// Dashboard. Built for fan-out, so it moves in every way a list can:
	// one row, one page, or to an end.
	{Keys: []string{"up", "k", "left", "h"}, Cmd: CmdPrevItem, Ctx: CtxDashboard, Label: "prev", Hint: true},
	{Keys: []string{"down", "j", "right", "l"}, Cmd: CmdNextItem, Ctx: CtxDashboard, Label: "next", Hint: true},
	{Keys: []string{"pgup"}, Cmd: CmdPageUp, Ctx: CtxDashboard, Label: "page up"},
	{Keys: []string{"pgdn"}, Cmd: CmdPageDown, Ctx: CtxDashboard, Label: "page down"},
	{Keys: []string{"g", "home"}, Cmd: CmdTop, Ctx: CtxDashboard, Label: "first"},
	{Keys: []string{"G", "end"}, Cmd: CmdBottom, Ctx: CtxDashboard, Label: "last"},
	{Keys: []string{"enter"}, Cmd: CmdAccept, Ctx: CtxDashboard, Label: "open", Hint: true},
	{Keys: []string{"r"}, Cmd: CmdRenameSession, Ctx: CtxDashboard, Label: "rename", Hint: true},
	{Keys: []string{"ctrl+x"}, Cmd: CmdCloseSession, Ctx: CtxDashboard, Label: "close session"},
	{Keys: []string{"esc"}, Cmd: CmdDismiss, Ctx: CtxDashboard, Label: "back", Hint: true},

	// Global. Ctrl+C is deliberately not quit: in raw mode it is the only way
	// to interrupt a turn, and a harness that exits on it loses the transcript
	// of whatever the operator was trying to stop.
	{Keys: []string{"ctrl+c"}, Cmd: CmdCancel, Ctx: CtxGlobal, Label: "cancel turn"},
	{Keys: []string{"alt+k"}, Cmd: CmdClearQueue, Ctx: CtxGlobal, Label: "clear queue"},
	{Keys: []string{"tab"}, Cmd: CmdFocusToggle, Ctx: CtxGlobal, Label: "focus", Hint: true},
	{Keys: []string{"ctrl+p"}, Cmd: CmdPalette, Ctx: CtxGlobal, Label: "commands", Hint: true},
	{Keys: []string{"f1"}, Cmd: CmdHelp, Ctx: CtxGlobal, Label: "keys"},
	{Keys: []string{"ctrl+q"}, Cmd: CmdQuit, Ctx: CtxGlobal, Label: "quit"},
	{Keys: []string{"ctrl+n"}, Cmd: CmdNewSession, Ctx: CtxGlobal, Label: "new session"},
	{Keys: []string{"ctrl+f"}, Cmd: CmdSearch, Ctx: CtxGlobal, Label: "search"},
	{Keys: []string{"ctrl+g"}, Cmd: CmdDashboard, Ctx: CtxGlobal, Label: "dashboard"},
	{Keys: []string{"ctrl+t"}, Cmd: CmdNextSession, Ctx: CtxGlobal, Label: "next session"},
	// Shift+Tab is the one "previous" chord every terminal encodes (CSI Z);
	// ctrl+shift+t exists only on keyboards the wire protocol cannot see.
	// The command it binds existed from the start but had no key, so the
	// strip advertised "next" and offered no way back.
	{Keys: []string{"shift+tab"}, Cmd: CmdPrevSession, Ctx: CtxGlobal, Label: "prev session"},
	{Keys: []string{"ctrl+s"}, Cmd: CmdSessions, Ctx: CtxGlobal, Label: "sessions"},
	{Keys: []string{"ctrl+b"}, Cmd: CmdToggleInspector, Ctx: CtxGlobal, Label: "drawer"},
	{Keys: []string{"ctrl+o"}, Cmd: CmdToggleVerbose, Ctx: CtxGlobal, Label: "expand work"},
	{Keys: []string{"alt+v"}, Cmd: CmdToggleTranscriptVerbosity, Ctx: CtxGlobal, Label: "verbose notices"},
	{Keys: []string{"ctrl+y"}, Cmd: CmdTheme, Ctx: CtxGlobal, Label: "theme"},
	{Keys: []string{"ctrl+z"}, Cmd: CmdSuspend, Ctx: CtxGlobal, Label: "suspend"},
	{Keys: []string{"ctrl+l"}, Cmd: CmdRedraw, Ctx: CtxGlobal, Label: "redraw"},
}

// resolve looks a key up across an ordered chain of contexts, falling back to
// CtxGlobal last if it was not already checked.
//
// The chain is deliberate: the active surface wins, editable surfaces insert
// CtxTextEdit before falling through to CtxGlobal, and CtxGlobal answers
// anything unbound above it.
func resolve(key string, ctxs ...Context) Cmd {
	checkedGlobal := false
	for _, ctx := range ctxs {
		if ctx == CtxGlobal {
			checkedGlobal = true
		}
		if cmd := resolveIn(key, ctx); cmd != CmdNone {
			return cmd
		}
	}
	if checkedGlobal {
		return CmdNone
	}
	return resolveIn(key, CtxGlobal)
}

func resolveIn(key string, ctx Context) Cmd {
	for _, b := range bindings {
		if b.Ctx != ctx {
			continue
		}
		for _, k := range b.Keys {
			if k == key {
				return b.Cmd
			}
		}
	}
	return CmdNone
}

// resolveChain returns the ordered context chain for the current focus state:
// active context, optional CtxTextEdit when textTarget() is non-nil, then CtxGlobal.
func (a *App) resolveChain() []Context {
	ctx := a.Context()
	if a.textTarget() != nil {
		return []Context{ctx, CtxTextEdit, CtxGlobal}
	}
	return []Context{ctx, CtxGlobal}
}

// hintsFor returns the shortcut-bar entries for a context, global ones last.
// When ctx is CtxPrompt and multiline is active, it dynamically surfaces the
// active newline and send chords so the operator always sees how to submit.
func hintsFor(ctx Context, multiline bool) []Binding {
	return hintsForStatus(ctx, multiline, false)
}

// hintsForStatus returns shortcut-bar entries for a context, dynamically
// surfacing multiline prompt chords. During CtxApproval, ApprovalCard owns all
// modal keyboard hints and the footer shows only session status and notices.
func hintsForStatus(ctx Context, multiline, approvalHasDiff bool) []Binding {
	_ = approvalHasDiff
	if ctx == CtxApproval {
		return nil
	}
	var out []Binding
	if ctx == CtxPrompt && multiline {
		out = append(out,
			Binding{Keys: []string{"enter"}, Cmd: CmdNewline, Ctx: CtxPrompt, Label: "newline", Hint: true},
			Binding{Keys: []string{"alt+enter / ctrl+j"}, Cmd: CmdForceSubmit, Ctx: CtxPrompt, Label: "send", Hint: true},
		)
	}
	for _, b := range bindings {
		if b.Ctx == ctx && b.Hint {
			out = append(out, b)
		}
	}
	if ctx != CtxGlobal {
		for _, b := range bindings {
			if b.Ctx == CtxGlobal && b.Hint {
				out = append(out, b)
			}
		}
	}
	return out
}

// allBindings exposes the table for the help modal.
func allBindings() []Binding { return bindings }

// ctxName labels a context in the help modal.
func ctxName(c Context) string {
	switch c {
	case CtxOverlay:
		return "overlay"
	case CtxApproval:
		return "approval"
	case CtxPrompt:
		return "prompt"
	case CtxTextEdit:
		return "text editing"
	case CtxScrollback:
		return "transcript"
	case CtxInspector:
		return "inspector"
	case CtxDashboard:
		return "dashboard"
	}
	return "global"
}

func (a *App) rune(t ActionRune) []Effect {
	if len(t.Runes) == 0 {
		return nil
	}
	if p := a.textTarget(); p != nil {
		for _, r := range t.Runes {
			p.Insert(r)
		}
		if a.overlay != nil && a.overlay.Kind == OverlayFileView {
			if fv := a.overlay.FileView(); fv != nil && fv.mode == fileViewSearch {
				fv.UpdateSearch(p.Value())
			}
		} else if a.overlay != nil && a.overlay.Searchable {
			a.overlay.Refilter()
		} else {
			a.refreshCompletion()
		}
		return nil
	}
	// Outside a text field a printable key is a binding: j, k, g, y in the
	// transcript, digits on an approval card. Space arrives here as a rune
	// because it is printable, but the bindings table names it "space" — the
	// same name the input decoder gives it — so it is translated rather than
	// looked up as " " and found by nothing.
	if len(t.Runes) == 1 && t.Runes[0] == ' ' {
		return a.key("space")
	}
	return a.key(string(t.Runes))
}

func (a *App) key(binding string) []Effect {
	if a.overlay != nil && a.overlay.Kind == OverlayFileView {
		return a.fileViewKey(binding)
	}
	ctx := a.Context()

	// Digits pick an approval option directly, which is the fastest safe answer
	// and the one an operator reaches for under time pressure.
	if ctx == CtxApproval && len(binding) == 1 && binding[0] >= '1' && binding[0] <= '9' {
		if v := a.Current(); v != nil && v.Approval() != nil {
			card := v.Approval()
			idx := int(binding[0] - '1')
			if card.ControlsClipped() || (card.drawn && !card.optionPainted(idx)) {
				a.setNotice(approvalClippedNotice, StatusWarn)
				return nil
			}
			if idx < len(card.options()) {
				card.option = idx
				// On a multi-select the digit ticks the row rather than
				// answering with it. Answering on the first digit would send a
				// one-option answer to a question that asked for several, and
				// the result could not be told from a deliberate single pick.
				if card.Toggle() {
					return nil
				}
				return a.acceptApproval()
			}
		}
	}

	cmd := resolve(binding, a.resolveChain()...)
	switch cmd {
	case CmdQuit:
		return a.requestQuit()
	case CmdRedraw:
		return []Effect{EffectRedraw{}}
	case CmdSuspend:
		return []Effect{EffectSuspend{}}
	case CmdHelp:
		a.overlay = HelpOverlay(a.menuCommands()...)
		return nil
	case CmdPalette:
		a.openPalette()
		return nil
	case CmdDashboard:
		return a.toggleDashboard()
	case CmdRenameSession:
		v := a.targetView()
		if v == nil {
			return nil
		}
		if v.Closing() {
			a.setNotice("session is closing", StatusInfo)
			return nil
		}
		a.overlay = RenameOverlay(v.Title)
		return nil
	case CmdNewSession:
		return []Effect{EffectNewSession{}}
	case CmdCloseSession:
		return a.closeSelected()
	case CmdNextSession:
		return a.cycleSession(1)
	case CmdPrevSession:
		return a.cycleSession(-1)
	case CmdSessions:
		if len(a.views) == 0 {
			a.setNotice("no open sessions — ctrl+n to open one", StatusInfo)
			return nil
		}
		a.overlay = SessionsOverlayWithDaemon(a.views, a.active, a.daemonSessions)
		return nil
	case CmdTheme:
		a.overlay = ThemeOverlay(a.Theme.Name)
		return nil
	case CmdFocusToggle:
		return a.toggleFocus()
	case CmdToggleSelect:
		if v := a.Current(); v != nil && v.Approval() != nil {
			v.Approval().Toggle()
		}
		return nil
	case CmdToggleApprovalDiff:
		if v := a.Current(); v != nil && v.Approval() != nil {
			v.Approval().ToggleDiff()
		}
		return nil
	case CmdToggleInspector:
		a.toggleInspector()
		return nil
	case CmdToggleVerbose:
		a.toggleStackWork()
		return nil
	case CmdToggleTranscriptVerbosity:
		a.toggleTranscriptVerbosity()
		return nil
	case CmdSuggestions, CmdCopySuggestion:
		fx := a.runCommand("suggestions", "")
		if cmd == CmdCopySuggestion && a.overlay != nil && a.overlay.Kind == OverlaySuggestions && len(a.overlay.items) == 1 {
			return a.complete()
		}
		return fx
	case CmdCommands:
		a.openCommands(a.Current())
		return nil
	case CmdCopyMenu:
		if v := a.Current(); v != nil {
			if ov := CopyOverlay(v); ov != nil {
				a.overlay = ov
			} else {
				a.setNotice("nothing in this transcript to copy yet", StatusWarn)
			}
		}
		return nil
	case CmdHistorySearch:
		if v := a.Current(); v != nil {
			if ov := HistoryOverlay(v.Prompt.History()); ov != nil {
				a.overlay = ov
			} else {
				a.setNotice("no prompt history yet", StatusInfo)
			}
		}
		return nil
	case CmdPasteClipboard:
		if a.textTarget() == nil {
			return nil
		}
		return []Effect{EffectPasteClipboard{}}
	case CmdExternalEditor:
		if ctx != CtxPrompt {
			return nil
		}
		return a.launchExternalEditor()
	case CmdInspectorNextTab:
		if v := a.Current(); v != nil && v.Inspector != nil {
			v.Inspector.NextTab(1)
		}
		return nil
	case CmdInspectorPrevTab:
		if v := a.Current(); v != nil && v.Inspector != nil {
			v.Inspector.NextTab(-1)
		}
		return nil
	case CmdInspectorStepPrev:
		if v := a.Current(); v != nil && v.Inspector != nil {
			entries := v.Scroll.Entries()
			switch v.Inspector.Tab {
			case TabThink:
				v.Inspector.StepThought(-1, len(thoughtsOf(entries)))
			case TabSteps:
				v.Inspector.StepAgent(-1, len(stepSubagentsOf(entries)))
			case TabDiffs:
				v.Inspector.StepDiff(-1, len(inspectorEditsOf(entries)))
			}
		}
		return nil
	case CmdInspectorStepNext:
		if v := a.Current(); v != nil && v.Inspector != nil {
			entries := v.Scroll.Entries()
			switch v.Inspector.Tab {
			case TabThink:
				v.Inspector.StepThought(1, len(thoughtsOf(entries)))
			case TabSteps:
				v.Inspector.StepAgent(1, len(stepSubagentsOf(entries)))
			case TabDiffs:
				v.Inspector.StepDiff(1, len(inspectorEditsOf(entries)))
			}
		}
		return nil
	case CmdSearch:
		if a.mode != ModeSession {
			return nil
		}
		v := a.Current()
		if v == nil {
			return nil
		}
		a.overlay = SearchOverlay(v.Scroll.SearchQuery())
		return nil
	case CmdCancel:
		return a.cancel()
	case CmdSubmit:
		return a.submit()
	case CmdForceSubmit:
		return a.forceSubmit()
	case CmdNewline:
		if ctx == CtxPrompt {
			if v := a.Current(); v != nil && v.Prompt.Multiline {
				return a.forceSubmit()
			}
		}
		if p := a.textTarget(); p != nil {
			p.Insert('\n')
			if a.overlay != nil && a.overlay.Searchable {
				a.overlay.Refilter()
			} else {
				a.refreshCompletion()
			}
		}
		return nil
	case CmdMultiline:
		a.toggleMultiline()
		return nil
	case CmdPreviewUp:
		a.overlay.scrollPreview(-1)
		return nil
	case CmdPreviewDown:
		a.overlay.scrollPreview(1)
		return nil
	case CmdAccept:
		return a.accept()
	case CmdComplete:
		return a.complete()
	case CmdDismiss:
		return a.dismiss()
	case CmdNextItem:
		a.moveSelection(1)
		return nil
	case CmdPrevItem:
		a.moveSelection(-1)
		return nil
	case CmdClearDraft:
		return a.clearDraft()
	case CmdClearQueue:
		return a.clearQueue()
	case CmdOpenFile:
		v := a.Current()
		if v == nil {
			return nil
		}
		if ctx == CtxInspector {
			return a.openFromInspector(v)
		}
		if ctx == CtxScrollback {
			return a.openFromScrollback(v)
		}
		return nil
	case CmdCopy:
		if v := a.Current(); v != nil {
			if ctx == CtxInspector && v.Inspector != nil {
				if label, text := v.Inspector.CopyContent(v); text != "" {
					return []Effect{EffectCopy{Text: text, Label: label}}
				}
				a.setNotice("nothing to copy in this tab", StatusWarn)
				return nil
			}
			if drag := v.Scroll.DragSelectedText(); drag != "" {
				return []Effect{EffectCopy{Text: drag, Label: "selection"}}
			}
			if text := v.Scroll.SelectedText(); text != "" {
				return []Effect{EffectCopy{Text: text}}
			}
			a.noticeNothingToCopy(v)
		}
		return nil
	case CmdHistoryPrev:
		return a.history(-1)
	case CmdHistoryNext:
		return a.history(1)
	case CmdPageUp:
		if a.overlay != nil {
			a.overlay.MovePage(-1)
			return nil
		}
		if ctx == CtxApproval {
			if v := a.Current(); v != nil && v.Approval() != nil {
				card := v.Approval()
				card.ScrollBody(-card.BodyPageSize())
			}
			return nil
		}
		if ctx == CtxDashboard {
			a.dashboard.Page(-1, len(a.views))
			return nil
		}
	case CmdPageDown:
		if a.overlay != nil {
			a.overlay.MovePage(1)
			return nil
		}
		if ctx == CtxApproval {
			if v := a.Current(); v != nil && v.Approval() != nil {
				card := v.Approval()
				card.ScrollBody(card.BodyPageSize())
			}
			return nil
		}
		if ctx == CtxDashboard {
			a.dashboard.Page(1, len(a.views))
			return nil
		}
	case CmdTop:
		if ctx == CtxDashboard {
			a.dashboard.Select(0)
			return nil
		}
	case CmdBottom:
		if ctx == CtxDashboard {
			a.dashboard.Select(len(a.views) - 1)
			a.dashboard.Clamp(len(a.views))
			return nil
		}
		// No return outside the handled surfaces: the transcript's own
		// pgup/pgdn/g/G resolve to the same commands and are answered by
		// scrollbackKey below.
	}

	if v := a.Current(); v != nil {
		if ctx == CtxInspector && v.Inspector != nil {
			switch resolve(binding, CtxInspector) {
			case CmdScrollUp:
				v.Inspector.ScrollBy(-1)
				return nil
			case CmdScrollDown:
				v.Inspector.ScrollBy(1)
				return nil
			case CmdPageUp:
				v.Inspector.ScrollBy(-10)
				return nil
			case CmdPageDown:
				v.Inspector.ScrollBy(10)
				return nil
			case CmdToggleFold:
				if v.Inspector.Tab == TabSteps {
					v.Inspector.ToggleFocusedAgent(v.Scroll.Entries())
				}
				return nil
			}
		}
		if handled := a.scrollbackKey(v, binding, ctx); handled {
			return nil
		}
	}
	if p := a.textTarget(); p != nil && a.promptKey(p, cmd) {
		if a.overlay != nil && a.overlay.Searchable {
			a.overlay.Refilter()
		} else {
			a.refreshCompletion()
		}
		return nil
	}
	return nil
}

func (a *App) scrollbackKey(v *AgentView, binding string, ctx Context) bool {
	if ctx != CtxScrollback {
		return false
	}
	sb := v.Scroll
	// The page size is the transcript's own height from the last frame, not a
	// figure derived from the terminal's — those differ by the composer, the
	// footer, the strict banner, and whatever else the layout placed.
	page := sb.Viewport()
	switch resolve(binding, CtxScrollback) {
	case CmdScrollUp:
		sb.ScrollBy(-1)
	case CmdScrollDown:
		sb.ScrollBy(1)
	case CmdPageUp:
		sb.ScrollBy(-page)
	case CmdPageDown:
		sb.ScrollBy(page)
	case CmdHalfPageUp:
		sb.ScrollBy(-page / 2)
	case CmdHalfPageDown:
		sb.ScrollBy(page / 2)
	case CmdTop:
		sb.ScrollToTop()
	case CmdBottom:
		sb.ScrollToBottom()
	case CmdSelectNext:
		sb.SelectDelta(1, a.Theme)
	case CmdSelectPrev:
		sb.SelectDelta(-1, a.Theme)
	case CmdToggleFold:
		sb.ToggleFold()
	case CmdFoldAll:
		sb.SetFoldAll(true)
	case CmdExpandAll:
		sb.SetFoldAll(false)
	case CmdFindNext:
		if sb.NextMatch(a.Theme) {
			a.emitNotice(TopicSearchMatch, sb.SearchStatus(), StatusInfo)
		} else if sb.SearchQuery() != "" {
			a.emitNotice(TopicDiagnostic, "no matches for: "+sb.SearchQuery(), StatusWarn)
		} else {
			a.setNotice("no active search — press ctrl+f to search", StatusInfo)
		}
	case CmdFindPrev:
		if sb.PrevMatch(a.Theme) {
			a.emitNotice(TopicSearchMatch, sb.SearchStatus(), StatusInfo)
		} else if sb.SearchQuery() != "" {
			a.emitNotice(TopicDiagnostic, "no matches for: "+sb.SearchQuery(), StatusWarn)
		} else {
			a.setNotice("no active search — press ctrl+f to search", StatusInfo)
		}
	default:
		return false
	}
	return true
}

func (a *App) promptKey(p *Prompt, cmd Cmd) bool {
	switch cmd {
	case CmdCursorLeft:
		p.MoveLeft()
	case CmdCursorRight:
		p.MoveRight()
	case CmdWordLeft:
		p.MoveWordLeft()
	case CmdWordRight:
		p.MoveWordRight()
	case CmdLineStart:
		p.MoveHome()
	case CmdLineEnd:
		p.MoveEnd()
	case CmdBackspace:
		p.Backspace()
	case CmdDelete:
		p.Delete()
	case CmdDeleteWord:
		p.DeleteWord()
	case CmdDeleteToStart:
		p.DeleteToStart()
	case CmdDeleteToEnd:
		p.DeleteToEnd()
	case CmdYank:
		p.Yank()
	case CmdUndo:
		p.Undo()
	case CmdExpandPaste:
		if p.ExpandPastes() {
			a.setNotice("expanded paste", StatusInfo)
		} else {
			// When there are no paste chips to expand in the composer, Ctrl+O
			// acts as the universal verbose-transcript toggle.
			a.toggleStackWork()
		}
	default:
		return false
	}
	return true
}

func (a *App) history(delta int) []Effect {
	v := a.Current()
	if v == nil || a.overlay != nil || v.Approval() != nil || v.Focus != CtxPrompt {
		return nil
	}
	// Inside a multi-line draft, Up/Down move vertically between lines first
	// and fall through to prompt history only at the first/last line.
	if v.Prompt.MoveLine(delta) {
		return nil
	}
	if delta < 0 {
		v.Prompt.HistoryPrev()
	} else {
		v.Prompt.HistoryNext()
	}
	return nil
}

func (a *App) toggleFocus() []Effect {
	v := a.Current()
	if v == nil || a.mode != ModeSession || a.inspectorModalOpen() || v.activeCard() != nil {
		return nil
	}
	drawerVisible := v.Inspector != nil && v.Inspector.Open && !v.Inspector.rect.Empty()
	switch v.Focus {
	case CtxPrompt:
		v.Focus = CtxScrollback
		// Entering the transcript with nothing selected selects the newest
		// entry, so the first arrow key moves rather than jumping to the top.
		v.Scroll.SelectDelta(0, a.Theme)
	case CtxScrollback:
		v.Scroll.SelectNone()
		if drawerVisible {
			v.Focus = CtxInspector
		} else {
			v.Focus = CtxPrompt
		}
	default:
		v.Focus = CtxPrompt
		v.Scroll.SelectNone()
	}
	return nil
}

func (a *App) toggleDashboard() []Effect {
	if a.mode == ModeDashboard {
		a.mode = ModeSession
		return nil
	}
	a.leaveCurrent()
	a.mode = ModeDashboard
	a.dashboard.Select(a.active)
	a.dashboard.Clamp(len(a.views))
	return nil
}

func (a *App) cycleSession(delta int) []Effect {
	if len(a.views) == 0 {
		return nil
	}
	n := len(a.views)
	for step := 1; step <= n; step++ {
		idx := (a.active + delta*step + n*step) % n
		if !a.views[idx].Closing() {
			a.showSession(idx)
			return nil
		}
	}
	return nil
}

func (a *App) moveSelection(delta int) {
	if a.overlay != nil {
		a.overlay.Move(delta)
		return
	}
	if a.mode == ModeDashboard {
		a.dashboard.Move(delta, len(a.views))
		return
	}
	if v := a.Current(); v != nil && v.Approval() != nil {
		v.Approval().Next(delta)
	}
}

// complete is Tab inside an overlay: take the highlighted row.
func (a *App) complete() []Effect {
	if a.overlay == nil {
		return nil
	}
	if a.overlay.Kind == OverlaySuggestions {
		item, ok := a.overlay.Selected()
		if !ok {
			return nil
		}
		a.overlay = nil
		return []Effect{EffectCopy{Text: item.Value, Label: "command"}}
	}
	if a.overlay.Kind == OverlayCommands {
		if v := a.Current(); v == nil || v.Approval() != nil {
			a.setNotice("Cannot draft while approval is active — Enter copies", StatusWarn)
			return nil
		}
		item, ok := a.overlay.Selected()
		if !ok {
			return nil
		}
		a.overlay = nil
		a.draftSuggestion(item.Value)
		return nil
	}
	return a.acceptOverlay()
}

func (a *App) toggleMultiline() {
	v := a.Current()
	if v == nil {
		return
	}
	a.setMultiline(!v.Prompt.Multiline)
}

func (a *App) setMultiline(on bool) {
	v := a.Current()
	if v == nil {
		return
	}
	v.Prompt.Multiline = on
	if v.Prompt.Multiline {
		a.setNotice("multiline on", StatusInfo)
	} else {
		a.setNotice("multiline off", StatusInfo)
	}
}

func (a *App) toggleStackWork() {
	v := a.Current()
	if v == nil {
		return
	}
	a.setStackWork(!v.Scroll.StackWork)
}

func (a *App) setStackWork(on bool) {
	v := a.Current()
	if v == nil {
		return
	}
	if v.Scroll.SetStackWork(on) {
		a.setNotice("work: stacked", StatusInfo)
		return
	}
	a.setNotice("work: expanded", StatusInfo)
}

func (a *App) toggleTranscriptVerbosity() {
	v := a.Current()
	if v == nil {
		return
	}
	a.setTranscriptVerbosity(v.Scroll.Verbosity != VerbosityVerbose)
}

func (a *App) setTranscriptVerbosity(verbose bool) {
	v := a.Current()
	if v == nil {
		return
	}
	target := VerbosityQuiet
	if verbose {
		target = VerbosityVerbose
	}
	if v.Scroll.SetVerbosity(target) == VerbosityVerbose {
		a.setNotice("transcript: verbose", StatusInfo)
		return
	}
	a.setNotice("transcript: quiet", StatusInfo)
}

func (a *App) launchExternalEditor() []Effect {
	v := a.Current()
	if v == nil {
		return nil
	}
	return []Effect{EffectExternalEditor{
		SessionID: v.ID,
		Initial:   v.Prompt.Value(),
	}}
}
