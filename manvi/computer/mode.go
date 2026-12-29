package computer

import (
	"fmt"
	"strings"
)

// ExecutionMode controls how desktop runs attach, focus, and dispatch input.
// The four modes match Freefall protocol v1:
//   - dry-run: observe and plan without stealing focus or posting OS input.
//   - background: act via Accessibility APIs (press, set_value) without stealing foreground focus.
//   - drive: full foreground control including physical pointer and keyboard input.
//   - guide: observe and emit guidance overlays without stealing focus or posting OS input.
type ExecutionMode string

const (
	ModeDryRun     ExecutionMode = "dry-run"
	ModeBackground ExecutionMode = "background"
	ModeDrive      ExecutionMode = "drive"
	ModeGuide      ExecutionMode = "guide"
)

// ParseExecutionMode normalizes and validates a mode string.
// An empty string returns ModeDryRun so interactive callers default to safe preview.
func ParseExecutionMode(raw string) (ExecutionMode, error) {
	switch ExecutionMode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", ModeDryRun:
		return ModeDryRun, nil
	case ModeBackground:
		return ModeBackground, nil
	case ModeDrive:
		return ModeDrive, nil
	case ModeGuide:
		return ModeGuide, nil
	default:
		return "", fmt.Errorf("unsupported execution mode %q (want dry-run, background, drive, or guide)", raw)
	}
}

// Valid reports whether m is one of the four protocol v1 execution modes.
func (m ExecutionMode) Valid() bool {
	switch m {
	case ModeDryRun, ModeBackground, ModeDrive, ModeGuide:
		return true
	default:
		return false
	}
}

// RequiresForeground reports whether the mode focuses the target window before
// attachment and change-action dispatch.
func (m ExecutionMode) RequiresForeground() bool {
	return m == ModeDrive
}

// AllowsInput reports whether the mode is permitted to dispatch OS input actions.
func (m ExecutionMode) AllowsInput() bool {
	return m == ModeBackground || m == ModeDrive
}

// AllowsActionKind reports whether the mode permits dispatching an action of
// the given kind. Background mode allows only Accessibility-backed actions
// (press, set_value) and refuses physical input kinds (click, type_text, scroll)
// that require foreground focus.
func (m ExecutionMode) AllowsActionKind(kind string) bool {
	switch m {
	case ModeDrive:
		return true
	case ModeBackground:
		return kind == "press" || kind == "set_value"
	default:
		return false
	}
}
