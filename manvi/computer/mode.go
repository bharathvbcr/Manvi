package computer

import (
	"fmt"
	"strings"
)

// SessionMode is how a run and the broker may treat the target window. The
// broker enforces it for the whole life of a session.
type SessionMode string

const (
	// ModeDrive has full foreground control, pointer and keyboard included.
	ModeDrive SessionMode = "drive"
	// ModeDryRun resolves and checks every action and dispatches none.
	ModeDryRun SessionMode = "dry_run"
	// ModeBackground acts through accessibility alone, never taking the focus,
	// the pointer or the keyboard.
	ModeBackground SessionMode = "background"
	// ModeGuide dispatches nothing and marks what a person should do next.
	ModeGuide SessionMode = "guide"
)

// ExecutionMode is a session's mode seen from the run that asks for it.
type ExecutionMode = SessionMode

// NormalizeSessionMode validates a mode and gives it the spelling the broker
// reads: case does not matter and "dry-run" is "dry_run". An empty mode is
// ModeDrive.
func NormalizeSessionMode(mode SessionMode) (SessionMode, error) {
	switch m := SessionMode(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(string(mode))), "-", "_")); m {
	case "":
		return ModeDrive, nil
	case ModeDrive, ModeDryRun, ModeBackground, ModeGuide:
		return m, nil
	default:
		return "", fmt.Errorf("unsupported session mode %q (want dry_run, background, drive or guide)", mode)
	}
}

// ParseExecutionMode is NormalizeSessionMode for a mode a person typed, where
// leaving it out means ModeDryRun: only an explicit choice acts.
func ParseExecutionMode(raw string) (ExecutionMode, error) {
	if strings.TrimSpace(raw) == "" {
		return ModeDryRun, nil
	}
	return NormalizeSessionMode(SessionMode(raw))
}

// Valid reports whether m is one of the four modes.
func (m SessionMode) Valid() bool {
	switch m {
	case ModeDryRun, ModeBackground, ModeDrive, ModeGuide:
		return true
	default:
		return false
	}
}

// RequiresForeground reports whether the mode activates the target window, on
// attach and before it acts. Only drive may.
func (m SessionMode) RequiresForeground() bool { return m == "" || m == ModeDrive }

// AllowsInput reports whether the mode dispatches actions at all.
func (m SessionMode) AllowsInput() bool { return m.RequiresForeground() || m == ModeBackground }

// AllowsActionKind reports whether the mode may dispatch an action of the given
// kind. A background session has no pointer and no keyboard on any platform, so
// it never clicks or presses a chord; for the rest the broker decides whether
// the control offers it through accessibility.
func (m SessionMode) AllowsActionKind(kind string) bool {
	if m == ModeBackground {
		return kind != "click" && kind != "key_chord"
	}
	return m.AllowsInput()
}
