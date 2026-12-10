package serve

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// errorSpec defines the canonical Protocol v2 metadata for a registered E_* code.
type errorSpec struct {
	Category    ErrorCategory
	Retryable   bool
	SideEffects ErrorSideEffects
}

// errorRegistry is the single source of truth for every canonical wire error
// code emitted by `manvi serve`. Every handler constructs wire errors through
// this registry so no unregistered or partially populated error reaches the wire.
var errorRegistry = map[string]errorSpec{
	ErrBadRequest:            {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrBadRoot:               {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrTooLarge:              {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrNotServed:             {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrNotFound:              {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrHarnessRefused:        {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrHarnessNotFound:       {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrContinueUnsupported:   {Category: CategoryValidation, Retryable: false, SideEffects: SideEffectsNone},
	ErrConflict:              {Category: CategoryConflict, Retryable: false, SideEffects: SideEffectsNone},
	ErrContinueLimit:         {Category: CategoryConflict, Retryable: false, SideEffects: SideEffectsNone},
	ErrRunEnded:              {Category: CategoryConflict, Retryable: false, SideEffects: SideEffectsNone},
	ErrContinueUnresolved:    {Category: CategoryConflict, Retryable: false, SideEffects: SideEffectsUnknown},
	ErrBusy:                  {Category: CategoryBusy, Retryable: true, SideEffects: SideEffectsNone},
	ErrControllerBusy:        {Category: CategoryBusy, Retryable: true, SideEffects: SideEffectsNone},
	ErrHarnessBusy:           {Category: CategoryBusy, Retryable: true, SideEffects: SideEffectsNone},
	ErrTurnInFlight:          {Category: CategoryBusy, Retryable: true, SideEffects: SideEffectsNone},
	ErrContinueRate:          {Category: CategoryBusy, Retryable: true, SideEffects: SideEffectsNone},
	ErrContinuePending:       {Category: CategoryBusy, Retryable: true, SideEffects: SideEffectsUnknown},
	ErrProviderAuth:          {Category: CategoryAuth, Retryable: false, SideEffects: SideEffectsNone},
	ErrUnreachable:           {Category: CategoryDependency, Retryable: true, SideEffects: SideEffectsNone},
	ErrDependency:            {Category: CategoryDependency, Retryable: false, SideEffects: SideEffectsNone},
	ErrSchemaUpgradeRequired: {Category: CategoryDependency, Retryable: false, SideEffects: SideEffectsNone},
	ErrHarnessMaterialise:    {Category: CategoryDependency, Retryable: false, SideEffects: SideEffectsUnknown},
	ErrInternal:              {Category: CategoryInternal, Retryable: false, SideEffects: SideEffectsUnknown},
}

// newWireError constructs a Protocol v2 Error using the registry's canonical
// category, retryable, and side_effects defaults for code.
func newWireError(code, message string) *Error {
	spec, ok := errorRegistry[code]
	if !ok {
		return &Error{
			Code:        ErrInternal,
			Category:    CategoryInternal,
			Retryable:   false,
			SideEffects: SideEffectsUnknown,
			Message:     "the harness encountered an internal error; this is a defect in manvi, not in the request",
		}
	}
	return &Error{
		Code:        code,
		Category:    spec.Category,
		Retryable:   spec.Retryable,
		SideEffects: spec.SideEffects,
		Message:     message,
	}
}

// newWireErrorRetryable constructs a Protocol v2 Error using the registry's
// canonical category and side_effects while explicitly overriding retryable
// (for example, shutdown paths or transient dependency failures).
func newWireErrorRetryable(code, message string, retryable bool) *Error {
	e := newWireError(code, message)
	e.Retryable = retryable
	return e
}

func badRequest(format string, args ...any) *Error {
	return newWireError(ErrBadRequest, fmt.Sprintf(format, args...))
}

func notFoundError(format string, args ...any) *Error {
	return newWireError(ErrNotFound, fmt.Sprintf(format, args...))
}

func conflictError(format string, args ...any) *Error {
	return newWireError(ErrConflict, fmt.Sprintf(format, args...))
}

func busyError(format string, args ...any) *Error {
	return newWireError(ErrBusy, fmt.Sprintf(format, args...))
}

func shuttingDownError(code, format string, args ...any) *Error {
	return newWireErrorRetryable(code, fmt.Sprintf(format, args...), false)
}

func internalError(diagnosticID, message string) *Error {
	e := newWireError(ErrInternal, message)
	e.DiagnosticID = diagnosticID
	return e
}

// newDiagnosticID generates a short opaque incident identifier free of file
// paths, user data, or panic payloads.
func newDiagnosticID() string {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "diag-000000000000"
	}
	return "diag-" + hex.EncodeToString(raw[:])
}

// normalizeWireError ensures an Error carries all required Protocol v2 fields
// before it is written to the wire.
func normalizeWireError(e *Error) *Error {
	if e == nil {
		return nil
	}
	spec, ok := errorRegistry[e.Code]
	if !ok {
		return internalError(newDiagnosticID(), "the harness encountered an internal error; this is a defect in manvi, not in the request")
	}
	if e.Category == "" {
		e.Category = spec.Category
	}
	if e.SideEffects == "" {
		e.SideEffects = spec.SideEffects
	}
	return e
}

// translateStoreError maps an internal dc-store WorkbenchError onto the
// canonical Protocol v2 wire error envelope without altering dc-store types.
func translateStoreError(refusal *store.WorkbenchError) *Error {
	if refusal == nil {
		return newWireError(ErrDependency, "workbench store unavailable")
	}
	// If a caller already placed a registered E_* code inside a WorkbenchError,
	// honour its canonical registry entry rather than dropping it.
	if _, ok := errorRegistry[refusal.Code]; ok {
		return newWireError(refusal.Code, refusal.Message)
	}
	switch refusal.Code {
	case "invalid_input", "invalid_scope", "unknown_method":
		return newWireError(ErrBadRequest, refusal.Message)
	case "not_found":
		return newWireError(ErrNotFound, refusal.Message)
	case "revision_conflict", "request_conflict", "idempotency_conflict",
		"board_changed", "decision_stale", "claim_consumed",
		"invalid_state", "owner_mismatch", "task_in_use",
		"repository_not_empty", "not_eligible", "not_ready",
		"field_locked", "automation_disabled", "vacuum_blocked",
		"legacy_task_unmigratable":
		return newWireError(ErrConflict, refusal.Message)
	case "busy", "repository_busy", "capacity_reached":
		return newWireError(ErrBusy, refusal.Message)
	case "closed":
		return shuttingDownError(ErrBusy, "%s", refusal.Message)
	case "schema_upgrade_required":
		return newWireError(ErrSchemaUpgradeRequired, refusal.Message)
	case "response_too_large":
		return newWireError(ErrTooLarge, refusal.Message)
	case "schema_unsupported", "unavailable", "store_error",
		"backup_failed", "disk_space_unknown", "insufficient_disk_space",
		"receipt_unreadable", "unreadable_remainder":
		return newWireError(ErrDependency, refusal.Message)
	default:
		// An unrecognized future dc-store error code is translated fail-safely:
		// dependency category, non-retryable, unknown side effects.
		e := newWireError(ErrDependency, refusal.Message)
		e.SideEffects = SideEffectsUnknown
		return e
	}
}

// validWireCategory reports whether c is one of the Protocol v2 error categories.
func validWireCategory(c ErrorCategory) bool {
	switch c {
	case CategoryValidation, CategoryConflict, CategoryBusy,
		CategoryAuth, CategoryDependency, CategoryInternal:
		return true
	default:
		return false
	}
}

// validWireSideEffects reports whether s is one of the Protocol v2 side_effects values.
func validWireSideEffects(s ErrorSideEffects) bool {
	switch s {
	case SideEffectsNone, SideEffectsUnknown, SideEffectsApplied:
		return true
	default:
		return false
	}
}

// validateWireError checks that e conforms to the Protocol v2 wire error schema.
func validateWireError(e *Error) error {
	if e == nil {
		return fmt.Errorf("wire error is nil")
	}
	if !strings.HasPrefix(e.Code, "E_") || e.Code != strings.ToUpper(e.Code) {
		return fmt.Errorf("wire error code %q must be uppercase E_*", e.Code)
	}
	spec, ok := errorRegistry[e.Code]
	if !ok {
		return fmt.Errorf("wire error code %q is not registered", e.Code)
	}
	if !validWireCategory(e.Category) {
		return fmt.Errorf("wire error %s has invalid category %q", e.Code, e.Category)
	}
	if e.Category != spec.Category {
		return fmt.Errorf("wire error %s has category %q, want %q", e.Code, e.Category, spec.Category)
	}
	if !validWireSideEffects(e.SideEffects) {
		return fmt.Errorf("wire error %s has invalid side_effects %q", e.Code, e.SideEffects)
	}
	if strings.TrimSpace(e.Message) == "" {
		return fmt.Errorf("wire error %s has empty message", e.Code)
	}
	return nil
}
