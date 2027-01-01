package main

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	permissionModePlan       = "plan"
	permissionModeAsk        = "ask"
	permissionModeAuto       = "auto"
	permissionModeFullAccess = "full-access"
)

// normalizePermissionMode trims, lowercases, and validates a permission mode
// flag value. An empty value is allowed and means "not specified" so callers
// preserve the existing configured posture.
func normalizePermissionMode(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	mode := strings.ToLower(trimmed)
	switch mode {
	case permissionModePlan, permissionModeAsk, permissionModeAuto, permissionModeFullAccess:
		return mode, nil
	default:
		return "", fmt.Errorf("unknown permission mode %q (valid values: %s, %s, %s, %s)",
			trimmed, permissionModePlan, permissionModeAsk, permissionModeAuto, permissionModeFullAccess)
	}
}

// resolvePermissionModeFlags validates --permission-mode and --mode together
// and fails closed when both are supplied with different values.
func resolvePermissionModeFlags(permModeFlag, modeFlag string) (string, error) {
	pm, err := normalizePermissionMode(permModeFlag)
	if err != nil {
		return "", err
	}
	m, err := normalizePermissionMode(modeFlag)
	if err != nil {
		return "", err
	}
	if pm != "" && m != "" && pm != m {
		return "", fmt.Errorf("conflicting --permission-mode %q and --mode %q", pm, m)
	}
	if pm != "" {
		return pm, nil
	}
	return m, nil
}

func isPlanPermissionMode(mode string) bool {
	return strings.EqualFold(strings.TrimSpace(mode), permissionModePlan)
}

func postureForPermissionMode(mode string) (string, bool) {
	switch mode {
	case permissionModePlan, permissionModeAsk:
		return flags.PostureStrict, true
	case permissionModeAuto:
		return flags.PostureDev, true
	case permissionModeFullAccess:
		return flags.PostureYolo, true
	default:
		return "", false
	}
}

// applyPermissionMode validates mode and applies its harness posture to reg on
// human authority. An empty mode leaves reg unchanged.
func applyPermissionMode(reg *flags.Registry, rawMode string) error {
	mode, err := normalizePermissionMode(rawMode)
	if err != nil {
		return err
	}
	if mode == "" || reg == nil {
		return nil
	}
	posture, ok := postureForPermissionMode(mode)
	if !ok {
		return nil
	}
	return reg.Set(flags.Human, flags.HarnessPosture, posture)
}

// readOnlyTools returns a subset of r containing only tools marked ReadOnly.
// It is the same agent's surface, so it keeps r's claim verifier.
func readOnlyTools(r *tools.Registry) *tools.Registry {
	if r == nil {
		return nil
	}
	sub := r.Subset(func(t tools.Tool) bool { return t.ReadOnly })
	sub.SetClaimVerifier(r.ClaimVerifier())
	return sub
}

// validateYoloPermissionModeConflict fails closed when --yolo is combined with
// a TUI or ACP permission mode that does not request full-access, so a user
// asking for read-only or stricter safety never receives write access.
func validateYoloPermissionModeConflict(yolo bool, args []string) error {
	if !yolo || len(args) == 0 {
		return nil
	}
	switch {
	case isLeadingTUIFlag(args[0]):
		opts, err := parseTUIArgs(args)
		if err != nil {
			return err
		}
		if !opts.showHelp && opts.permissionMode != "" && opts.permissionMode != permissionModeFullAccess {
			return fmt.Errorf("conflicting flags: --yolo cannot be combined with --permission-mode %s", opts.permissionMode)
		}
	case args[0] == "tui":
		opts, err := parseTUIArgs(args[1:])
		if err != nil {
			return err
		}
		if !opts.showHelp && opts.permissionMode != "" && opts.permissionMode != permissionModeFullAccess {
			return fmt.Errorf("conflicting flags: --yolo cannot be combined with --permission-mode %s", opts.permissionMode)
		}
	case args[0] == "acp":
		opts, showHelp, err := parseACPArgs(args[1:])
		if err != nil {
			return err
		}
		if !showHelp && opts.mode != "" && opts.mode != permissionModeFullAccess {
			return fmt.Errorf("conflicting flags: --yolo cannot be combined with --mode %s", opts.mode)
		}
	}
	return nil
}
