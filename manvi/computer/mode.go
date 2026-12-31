package computer

import (
	"fmt"
	"strings"
)

// SessionMode governs how desktop sessions attach, focus, and dispatch input.
// The native broker enforces it per session and the runner enforces it again
// before asking. The canonical wire values are the constants below; "dry-run"
// is accepted as an input spelling of ModeDryRun and is never emitted.
//   - dry_run: observe, resolve, and validate without stealing focus or posting OS input.
//   - background: act through accessibility APIs without stealing foreground focus.
//   - drive: full foreground control including physical pointer and keyboard input.
//   - guide: observe and render click-through overlays without focus or OS input.
type SessionMode string

// ExecutionMode is SessionMode under the name run-level callers use. A run and
// the session it drives always share one mode, so there is one type.
type ExecutionMode = SessionMode

const (
	ModeDryRun     SessionMode = "dry_run"
	ModeBackground SessionMode = "background"
	ModeDrive      SessionMode = "drive"
	ModeGuide      SessionMode = "guide"
)

// parseMode maps every accepted spelling to its canonical mode, or "".
func parseMode(raw string) SessionMode {
	switch mode := SessionMode(strings.ToLower(strings.TrimSpace(raw))); mode {
	case "dry-run":
		return ModeDryRun
	case ModeDryRun, ModeBackground, ModeDrive, ModeGuide:
		return mode
	}
	return ""
}

// NormalizeSessionMode validates a mode supplied by code. An empty mode is
// ModeDrive, which is what brokers and batch callers that predate modes mean.
func NormalizeSessionMode(mode SessionMode) (SessionMode, error) {
	if mode == "" {
		return ModeDrive, nil
	}
	if parsed := parseMode(string(mode)); parsed != "" {
		return parsed, nil
	}
	return "", fmt.Errorf("unsupported session mode %q", mode)
}

// ParseExecutionMode validates a mode supplied by a person or a request. Unlike
// NormalizeSessionMode, an empty string is ModeDryRun, so interactive callers
// default to a safe preview.
func ParseExecutionMode(raw string) (ExecutionMode, error) {
	if strings.TrimSpace(raw) == "" {
		return ModeDryRun, nil
	}
	if parsed := parseMode(raw); parsed != "" {
		return parsed, nil
	}
	return "", fmt.Errorf("unsupported execution mode %q (want dry_run, background, drive, or guide)", raw)
}

// Valid reports whether m is one of the four protocol v1 execution modes.
func (m SessionMode) Valid() bool {
	switch m {
	case ModeDryRun, ModeBackground, ModeDrive, ModeGuide:
		return true
	default:
		return false
	}
}

// RequiresForeground reports whether the mode focuses the target window before
// attachment and change-action dispatch.
func (m SessionMode) RequiresForeground() bool {
	return m == ModeDrive
}

// AllowsInput reports whether the mode is permitted to dispatch OS input actions.
func (m SessionMode) AllowsInput() bool {
	return m == ModeBackground || m == ModeDrive
}

// AllowsActionKind reports whether the mode permits dispatching an action of
// the given kind on any session. Background mode allows only the actions that are
// accessibility-backed whatever the session (press, set_value). The runner also
// lets type_text and scroll through on a session the broker attached as
// ModeBackground, where the broker substitutes accessibility equivalents and
// refuses when there is none.
func (m SessionMode) AllowsActionKind(kind string) bool {
	switch m {
	case ModeDrive:
		return true
	case ModeBackground:
		return kind == "press" || kind == "set_value"
	default:
		return false
	}
}

// modeDispatches reports whether a step's action may be handed to the broker.
// A dry run is, but only on a session the broker attached as ModeDryRun: that
// broker resolves and validates the action and answers "dry_run". On any other
// session the same request would post real input.
func modeDispatches(mode SessionMode, session Session) bool {
	return mode.AllowsInput() || mode == ModeDryRun && session.Mode == ModeDryRun
}

// modeRefusesKind reports why mode cannot deliver an action kind, or nil.
func modeRefusesKind(mode SessionMode, session Session, kind string) *BrokerError {
	if mode != ModeBackground || mode.AllowsActionKind(kind) {
		return nil
	}
	if session.Mode == ModeBackground && (kind == "type_text" || kind == "scroll") {
		return nil
	}
	return &BrokerError{Code: "background_mode_unsupported", Delivery: "not_sent", Message: fmt.Sprintf("mode %s does not permit physical input kind %q", mode, kind)}
}

// modeHoldsHostStep reports whether an http_request, exec_script or script step
// is only planned in this mode. A dry run and a guide promise that nothing
// happens, and a request or a program changes the world as surely as a click.
func modeHoldsHostStep(mode SessionMode) bool { return !mode.AllowsInput() }

// modeRefusesHostStep reports why mode cannot run a step that no broker serves,
// or nil. AppleScript and browser scripts drive the person's applications, which
// they can bring to the front, and nothing here could stop one that does.
func modeRefusesHostStep(mode SessionMode, kind string) *BrokerError {
	if mode == ModeBackground && (kind == "run_applescript" || kind == "run_browser_script") {
		return &BrokerError{Code: "background_mode_unsupported", Delivery: "not_sent", Message: fmt.Sprintf("mode %s does not permit %s, which can take the foreground", mode, kind)}
	}
	return nil
}

// modeRefusesHumanAction applies the same rules to an action a person or an
// assisted recovery asks for while a run is paused. Neither may post input from
// a mode that promises none.
func modeRefusesHumanAction(mode SessionMode, session Session, kind string) error {
	if !mode.AllowsInput() {
		return &BrokerError{Code: string(mode) + "_no_input", Delivery: "not_sent", Message: fmt.Sprintf("mode %s does not dispatch input", mode)}
	}
	if err := modeRefusesKind(mode, session, kind); err != nil {
		return err
	}
	return nil
}
