package tui

import (
	"context"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Action is something that has happened and that the dispatcher must fold into
// state. Input becomes an Action; so does an event arriving from the harness,
// and so does the completion of an Effect.
//
// The vocabulary is closed and every member is a plain value. That is what makes
// the loop testable without a terminal: a test feeds Actions and asserts on
// state, with no goroutines, no timing, and no tty.
type Action interface{ action() }

// Input actions.
type (
	// ActionKey is a keystroke that no widget consumed.
	ActionKey struct{ Binding string }
	// ActionRune is printable text destined for whatever holds focus.
	ActionRune struct{ Runes []rune }
	// ActionPaste is pasted text.
	ActionPaste struct{ Text string }
	// ActionPasteImage is a pasted image from the OS clipboard.
	ActionPasteImage struct{ Image ui.ImageAttachment }
	// ActionResize is a new terminal size.
	ActionResize struct{ W, H int }
	// ActionClick is a pointer press. Button follows input.MouseButton:
	// 1 is left, 2 middle, 3 right.
	ActionClick struct {
		X, Y   int
		Button int
	}
	// ActionRelease is a pointer button going up. Its main job is ending
	// whatever drag the matching press began.
	ActionRelease struct {
		X, Y   int
		Button int
	}
	// ActionMotion is the pointer moving. Button is the button held during
	// the move, or 0 for a bare hover — the terminal's any-motion mode is
	// what lets an overlay highlight follow the pointer before a click.
	ActionMotion struct {
		X, Y   int
		Button int
	}
	// ActionScroll is a wheel notch; Delta is rows, negative for up.
	ActionScroll struct {
		X, Y  int
		Delta int
	}
	// ActionTick advances animations.
	ActionTick struct{}
	// ActionFocus reports terminal window focus in/out events.
	ActionFocus struct{ In bool }
	// ActionSetDraft replaces the target session composer's draft text (e.g.
	// after returning from an external editor).
	ActionSetDraft struct {
		SessionID string
		Text      string
	}
)

// Harness actions.
type (
	// ActionEvent is one event from the harness's event stream.
	ActionEvent struct {
		SessionID string
		Event     ui.Event
	}
	// ActionApprovalRequest is a blocked operation awaiting a decision.
	ActionApprovalRequest struct {
		SessionID string
		Request   ui.Request
		// Reply carries the answer back to the blocked caller. Buffered by the
		// sender, so a decision never blocks the UI loop.
		Reply chan ui.Decision
		// Done, when set, is closed when the blocked caller stops waiting: its
		// context was cancelled or timed out. The card is withdrawn then, and a
		// late answer to it is refused, because nobody is left to receive it.
		Done <-chan struct{}
		// Unanswered, when set, marks a request that stays parked with its
		// caller until an operator decides it, as the daemon's do. When no view
		// can show it, or its view closes, the app signals here instead of
		// answering Reply: a missing view is not a decision. Buffered by the
		// sender.
		Unanswered chan struct{}
	}
	// ActionTurnStarted marks a session busy.
	ActionTurnStarted struct{ SessionID string }
	// ActionLiveUsage carries cumulative in-turn token spend for an active turn.
	ActionLiveUsage struct {
		SessionID    string
		InputTokens  int
		OutputTokens int
	}
	// ActionToolArguments says the model is still writing a call's arguments,
	// which are drawn only once the call is logged. At is the piece's own time.
	ActionToolArguments struct {
		SessionID string
		At        time.Time
		Tool      string
	}
	// ActionTurnEnded marks it idle. Err is non-nil if the turn failed.
	// Canceled is true when the turn ended due to context cancellation.
	ActionTurnEnded struct {
		SessionID string
		Err       error
		Canceled  bool
	}
	// ActionSessionAdded registers a new session.
	ActionSessionAdded struct {
		ID    string
		Title string
	}
	// ActionNotice is a message from an effect that produced no events.
	ActionNotice struct {
		SessionID string
		Text      string
		Status    StatusKind
	}
	// DaemonSessionSummary describes a scheduled, running, completed, or
	// approval-parked session reported by the local manvi serve daemon.
	DaemonSessionSummary struct {
		ScheduleID string
		SessionID  string
		ViewID     string
		Prompt     string
		Status     string // pending, running, approval_waiting, completed, failed, cancelled
		RunAt      time.Time
		ApprovalID string
		LastError  string
	}
	// ActionDaemonSync updates the TUI with live schedule and approval state
	// polled from the local manvi serve daemon.
	ActionDaemonSync struct {
		Sessions        []DaemonSessionSummary
		ParkedApprovals int
		// DaemonDown reports that no daemon answered, or that the one that did
		// runs no schedules, so Sessions came from the store and nothing pending
		// in it will fire until a daemon that runs them serves the project.
		DaemonDown bool
	}
	// ActionCopyResult reports the outcome of an EffectCopy after the native
	// clipboard tool or OSC 52 transport completes.
	ActionCopyResult struct {
		Label           string
		Bytes           int
		Backend         string
		Truncated       bool
		TmuxPassthrough bool
		Err             error
	}
)

func (ActionKey) action()             {}
func (ActionRune) action()            {}
func (ActionPaste) action()           {}
func (ActionPasteImage) action()      {}
func (ActionResize) action()          {}
func (ActionClick) action()           {}
func (ActionRelease) action()         {}
func (ActionMotion) action()          {}
func (ActionScroll) action()          {}
func (ActionTick) action()            {}
func (ActionFocus) action()           {}
func (ActionSetDraft) action()        {}
func (ActionEvent) action()           {}
func (ActionApprovalRequest) action() {}
func (ActionTurnStarted) action()     {}
func (ActionLiveUsage) action()       {}
func (ActionToolArguments) action()   {}
func (ActionTurnEnded) action()       {}
func (ActionSessionAdded) action()    {}
func (ActionNotice) action()          {}
func (ActionDaemonSync) action()      {}
func (ActionCopyResult) action()      {}

// Effect is work that must happen off the loop.
//
// Effects are values rather than closures so the dispatcher stays pure: it
// returns a description of what should happen, and the runner performs it. A
// dispatcher that called the harness directly could not be tested without one.
type Effect interface{ effect() }

// ImageList holds optional multimodal image blocks on EffectSubmit while
// keeping EffectSubmit comparable with == / != when no images are attached.
type ImageList struct {
	Blocks []llm.ImageBlock
}

// NewImageList returns nil when blocks is empty so text-only EffectSubmit
// values compare equal to struct literals omitting Images.
func NewImageList(blocks []llm.ImageBlock) *ImageList {
	if len(blocks) == 0 {
		return nil
	}
	return &ImageList{Blocks: blocks}
}

// ImageBlocks returns the image blocks carried by an EffectSubmit.
func (e EffectSubmit) ImageBlocks() []llm.ImageBlock {
	if e.Images == nil {
		return nil
	}
	return e.Images.Blocks
}

// The effects.
type (
	// EffectSubmit sends a prompt (and optional multimodal image blocks) to a session.
	EffectSubmit struct {
		SessionID string
		Text      string
		Images    *ImageList
	}
	// EffectCancel stops a session's running turn.
	EffectCancel struct{ SessionID string }
	// EffectForceStop detaches a stalled cancelling turn from a session and
	// cancels its context so the operator regains control of the UI.
	EffectForceStop struct{ SessionID string }
	// EffectCommand runs a harness command, which streams events back.
	EffectCommand struct {
		SessionID string
		Name      string
		Args      string
	}
	// EffectDecide answers an approval.
	EffectDecide struct {
		Reply    chan ui.Decision
		Decision ui.Decision
	}
	// EffectLeaveParked tells the caller of a parked approval that it was not
	// put to an operator here, or was put and not answered.
	EffectLeaveParked struct{ Unanswered chan struct{} }
	// EffectNewSession asks the host for another session.
	EffectNewSession struct{}
	// EffectResumeSession asks the host to open and attach to a saved/daemon session.
	EffectResumeSession struct{ StoreID string }
	// EffectCloseSession ends one.
	EffectCloseSession struct{ SessionID string }
	// EffectCopy puts text on the system clipboard.
	EffectCopy struct {
		Text  string
		Label string
	}
	// EffectPasteClipboard reads text from the local system clipboard and
	// delivers it back as an ActionPaste.
	EffectPasteClipboard struct{}
	// EffectExternalEditor opens $VISUAL/$EDITOR with Initial and delivers the
	// edited result back to SessionID's composer.
	EffectExternalEditor struct {
		SessionID string
		Initial   string
	}
	// EffectSuspend performs a Ctrl+Z.
	EffectSuspend struct{}
	// EffectRedraw forces a full repaint, after something else wrote to the tty.
	EffectRedraw struct{}
	// EffectQuit ends the session.
	EffectQuit struct{}
)

func (EffectSubmit) effect()         {}
func (EffectCancel) effect()         {}
func (EffectForceStop) effect()      {}
func (EffectCommand) effect()        {}
func (EffectDecide) effect()         {}
func (EffectLeaveParked) effect()    {}
func (EffectNewSession) effect()     {}
func (EffectResumeSession) effect()  {}
func (EffectCloseSession) effect()   {}
func (EffectCopy) effect()           {}
func (EffectPasteClipboard) effect() {}
func (EffectExternalEditor) effect() {}
func (EffectSuspend) effect()        {}
func (EffectRedraw) effect()         {}
func (EffectQuit) effect()           {}

// Host is everything the TUI can ask the harness to do.
//
// The interface exists so this package depends on no harness wiring. It is also
// the honesty seam: a host with no model credential returns an error from
// Submit, and the TUI renders that error, rather than either package pretending
// a turn ran.
type Host interface {
	// Submit runs a turn with text and optional multimodal image attachments.
	// Events are delivered to the sink the host was built with; the returned
	// error ends the turn.
	Submit(ctx context.Context, sessionID, text string, images ...llm.ImageBlock) error
	// Cancel stops a running turn. It must be safe to call when nothing runs.
	Cancel(sessionID string)
	// Command runs a named harness command — the same code paths the CLI
	// subcommands use, not a reimplementation.
	Command(ctx context.Context, sessionID, name, args string) error
	// Commands lists what Command accepts, for the palette and completion.
	Commands() []CommandSpec
	// Settings lists every harness setting with its current value, for the
	// settings picker. It is a read: moving one goes back through Command, so
	// there is exactly one path that changes a setting and exactly one place
	// that reports, validates, and audits the change.
	Settings() []SettingSpec
	// NewSession creates a session and returns its id and title.
	NewSession(ctx context.Context) (string, string, error)
	// CloseSession releases whatever the session held — a lease, most
	// importantly, which outlives the process if it is not given back.
	CloseSession(ctx context.Context, sessionID string) error
}

// FileCompleter is an optional extension on Host that supplies repository file
// paths for @-mention completion in the composer.
type FileCompleter interface {
	Files(query string) []string
}

// SessionResumer is an optional extension on Host that opens a saved or
// daemon-tracked session into a new TUI tab.
type SessionResumer interface {
	ResumeSession(ctx context.Context, storeID string) (string, string, error)
}

// DefaultFileViewMaxBytes caps a single file viewer load so oversized files
// stay responsive and bounded in memory.
const DefaultFileViewMaxBytes int64 = 512 << 10

// FileReadResult is the bounded result of reading a workspace file or
// DevCouncil artifact for display in OverlayFileView.
type FileReadResult struct {
	// Path is the workspace-relative path (or artifact name).
	Path string
	// Content is the bounded text content (empty when Binary is true).
	Content string
	// Size is the total file size in bytes.
	Size int64
	// Read is how many bytes of the file Content was made from. It differs from
	// the length of Content where that was converted. Zero means not stated.
	Read int64
	// Truncated reports whether Content was capped below Size.
	Truncated bool
	// Binary reports whether the file contains NUL bytes or non-UTF-8 binary
	// data in its leading chunk.
	Binary bool
	// IsArtifact reports whether the document came from the DevCouncil artifact
	// store rather than the workspace tree.
	IsArtifact bool
	// ArtifactMeta is optional metadata (such as revision or summary) shown in
	// the file viewer header for artifacts.
	ArtifactMeta string
	// Image is the whole file, for a Binary workspace file that is a PNG, JPEG,
	// GIF or WebP within ui.MaxImageBytes. It comes from the same verified read
	// as the rest of the result, so the viewer never opens a path itself.
	Image []byte
	// Encoding names the encoding Content was converted from, and is empty for
	// UTF-8.
	Encoding string
}

// FileReader is an optional extension on Host that reads workspace files and
// DevCouncil artifacts safely for OverlayFileView.
type FileReader interface {
	ReadWorkspaceFile(path string, maxBytes int64) (FileReadResult, error)
	ReadArtifact(name string, maxBytes int64) (FileReadResult, error)
}

// ArgPolicy declares how a slash command validates its argument list.
// The zero value (ArgsCustom) delegates validation to the command handler so
// existing host stubs and custom-validated commands remain safe by default.
type ArgPolicy int

const (
	// ArgsCustom delegates argument validation to the command handler.
	ArgsCustom ArgPolicy = iota
	// ArgsNone rejects any arguments other than -h/--help before "--".
	ArgsNone
	// ArgsToggleOnOff accepts no arguments (toggle) or a single case-insensitive
	// "on" or "off" token.
	ArgsToggleOnOff
)

// CommandSpec describes a slash command.
type CommandSpec struct {
	Name string
	// Aliases are alternate spellings that resolve to this command without
	// appearing as separate entries in the palette or completion dropdown.
	Aliases []string
	// Args is a usage hint shown in the dropdown, e.g. "PATH --reason TEXT".
	// Usage that starts with "[" means every argument is optional: Enter on the
	// inline dropdown then runs the command bare instead of arming it.
	Args string
	// ArgPolicy declares machine-checked argument validation enforced centrally
	// during command dispatch. Zero value is ArgsCustom.
	ArgPolicy ArgPolicy
	// Summary is a concise single-line row label (36 display columns or fewer)
	// shown in inline completion and command palette rows.
	Summary string
	// Detail is optional extended guidance, shortcut chords, or caveats shown
	// in the OverlayPalette note strip when this command is highlighted.
	Detail string
	// Mutating marks a command that changes state, so the palette can show it
	// differently from a read-only inspection.
	Mutating bool
}

// SettingSpec is one harness setting as the settings picker shows it.
//
// It is a flattened view rather than the registry's own type because this
// package depends on no harness wiring, and because the picker needs the two
// facts the registry computes rather than stores: whether a safety setting is
// currently at its safest value, and whether it can be moved at all from here.
type SettingSpec struct {
	Key   string
	Value string
	// Origin is which layer supplied the value: default, config, env, override.
	Origin string
	// Mutable is who may move it: startup, human, agent.
	Mutable string
	// Safety marks a setting whose relaxed state weakens a gate.
	Safety bool
	// AtSafest is false only for a Safety setting sitting off its strictest
	// value. It is a separate field because Value alone cannot answer it — the
	// safest value is not always the default.
	AtSafest bool
	// Choices enumerates the legal values, or is empty when the value is
	// free-form. The picker shows them, because "expected one of [...]" is
	// otherwise something an operator learns by being refused.
	Choices []string
	// Summary is the setting's one-line description.
	Summary string
}
