package serve

import (
	"fmt"
	"strings"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
)

// Canonical wire error codes for workbench and store refusals.
//
// Core serve codes live in protocol.go and domain-specific codes in their
// owning files (root.go, assist.go, harness.go, harness_materialise.go,
// managed.go, managed_continue.go). Every wire code in package serve is
// registered in canonicalErrorPolicies below so that code shape (uppercase
// E_*) and default retryable policy have one owner.
const (
	// ErrNotFound means the named workbench entity or record does not exist.
	ErrNotFound = "E_NOT_FOUND"
	// ErrUnavailable means a required local workbench resource or state is
	// temporarily unavailable.
	ErrUnavailable = "E_UNAVAILABLE"
	// ErrRevisionConflict means the target entity changed since the caller's
	// expected revision; re-reading before re-issuing is required.
	ErrRevisionConflict = "E_REVISION_CONFLICT"
	// ErrRequestConflict means an idempotency request_id was reused with
	// different parameters.
	ErrRequestConflict = "E_REQUEST_CONFLICT"
	// ErrClosed means the worker or server is closed or shutting down and will
	// not accept new work.
	ErrClosed = "E_CLOSED"
	// ErrUnreadableRemainder means a partial workbench listing could not be
	// verified against the store's reported remainder.
	ErrUnreadableRemainder = "E_UNREADABLE_REMAINDER"
	// ErrSchemaUpgradeRequired means the shared profile database is on an older
	// schema that the read-only sidecar will not migrate implicitly.
	ErrSchemaUpgradeRequired = "E_SCHEMA_UPGRADE_REQUIRED"
)

// errorPolicy defines the canonical wire code and default retryable semantics
// for one serve error.
type errorPolicy struct {
	Code      string
	Retryable bool
}

// canonicalErrorPolicies is the single registry of every E_* wire code emitted
// by `manvi serve` and its default Retryable value.
var canonicalErrorPolicies = map[string]errorPolicy{
	// Core protocol codes (protocol.go)
	ErrBadRequest:     {Code: ErrBadRequest, Retryable: false},
	ErrUnreachable:    {Code: ErrUnreachable, Retryable: true},
	ErrNotServed:      {Code: ErrNotServed, Retryable: false},
	ErrTooLarge:       {Code: ErrTooLarge, Retryable: false},
	ErrInternal:       {Code: ErrInternal, Retryable: false},
	ErrDependency:     {Code: ErrDependency, Retryable: false},
	ErrBusy:           {Code: ErrBusy, Retryable: true},
	ErrControllerBusy: {Code: ErrControllerBusy, Retryable: true},

	// Root & assist codes (root.go, assist.go)
	ErrBadRoot:      {Code: ErrBadRoot, Retryable: false},
	ErrProviderAuth: {Code: ErrProviderAuth, Retryable: false},

	// Harness & managed run codes (harness.go, harness_materialise.go, managed.go)
	ErrHarnessRefused:     {Code: ErrHarnessRefused, Retryable: false},
	ErrHarnessNotFound:    {Code: ErrHarnessNotFound, Retryable: false},
	ErrHarnessMaterialise: {Code: ErrHarnessMaterialise, Retryable: false},
	ErrHarnessBusy:        {Code: ErrHarnessBusy, Retryable: true},

	// Managed continuation codes (managed_continue.go)
	ErrContinueUnsupported: {Code: ErrContinueUnsupported, Retryable: false},
	ErrTurnInFlight:        {Code: ErrTurnInFlight, Retryable: true},
	ErrContinueLimit:       {Code: ErrContinueLimit, Retryable: false},
	ErrContinueRate:        {Code: ErrContinueRate, Retryable: true},
	ErrContinueUnresolved:  {Code: ErrContinueUnresolved, Retryable: false},
	ErrContinuePending:     {Code: ErrContinuePending, Retryable: true},
	ErrRunEnded:            {Code: ErrRunEnded, Retryable: false},

	// Workbench & store refusal codes (errors.go)
	ErrNotFound:              {Code: ErrNotFound, Retryable: false},
	ErrUnavailable:           {Code: ErrUnavailable, Retryable: true},
	ErrRevisionConflict:      {Code: ErrRevisionConflict, Retryable: false},
	ErrRequestConflict:       {Code: ErrRequestConflict, Retryable: false},
	ErrClosed:                {Code: ErrClosed, Retryable: false},
	ErrUnreadableRemainder:   {Code: ErrUnreadableRemainder, Retryable: false},
	ErrSchemaUpgradeRequired: {Code: ErrSchemaUpgradeRequired, Retryable: false},
}

// workbenchCodeMap maps dc-store lowercase WorkbenchError codes to their
// canonical E_* wire codes. Default Retryable values are looked up from
// canonicalErrorPolicies so each code has one policy definition.
var workbenchCodeMap = map[string]string{
	// Core workbench refusal codes
	"invalid_input":        ErrBadRequest,
	"busy":                 ErrBusy,
	"not_found":            ErrNotFound,
	"unavailable":          ErrUnavailable,
	"revision_conflict":    ErrRevisionConflict,
	"request_conflict":     ErrRequestConflict,
	"closed":               ErrClosed,
	"unreadable_remainder": ErrUnreadableRemainder,

	// Additional dc-store refusal codes
	"schema_upgrade_required":  ErrSchemaUpgradeRequired,
	"unknown_method":           ErrBadRequest,
	"invalid_scope":            ErrBadRequest,
	"invalid_state":            ErrBadRequest,
	"legacy_task_unmigratable": ErrBadRequest,
	"idempotency_conflict":     ErrRequestConflict,
	"board_changed":            ErrRevisionConflict,
	"decision_stale":           ErrRevisionConflict,
	"claim_consumed":           ErrRevisionConflict,
	"capacity_reached":         ErrBusy,
	"repository_busy":          ErrBusy,
	"task_in_use":              ErrBusy,
	"response_too_large":       ErrTooLarge,
	"store_error":              ErrDependency,
	"backup_failed":            ErrDependency,
	"receipt_unreadable":       ErrDependency,
	"schema_unsupported":       ErrDependency,
	"disk_space_unknown":       ErrDependency,
	"insufficient_disk_space":  ErrDependency,
	"vacuum_blocked":           ErrDependency,
	"not_eligible":             ErrBadRequest,
	"repository_not_empty":     ErrBadRequest,
	"automation_disabled":      ErrBadRequest,
	"not_ready":                ErrBadRequest,
	"field_locked":             ErrRevisionConflict,
	"owner_mismatch":           ErrBadRequest,
}

// newServeError constructs a wire Error using the registered default policy for
// code. Unknown codes fall back to ErrInternal with Retryable false so no
// unregistered code can escape onto the wire.
func newServeError(code, message string) *Error {
	policy, ok := canonicalErrorPolicies[code]
	if !ok {
		return &Error{Code: ErrInternal, Message: message, Retryable: false}
	}
	return &Error{Code: policy.Code, Message: message, Retryable: policy.Retryable}
}

// newServeErrorf formats message and constructs a wire Error with the
// registered default policy for code.
func newServeErrorf(code, format string, args ...any) *Error {
	return newServeError(code, fmt.Sprintf(format, args...))
}

// mapWorkbenchError translates a dc-store WorkbenchError into a canonical wire
// Error using workbenchCodeMap and canonicalErrorPolicies.
func mapWorkbenchError(refusal *store.WorkbenchError) *Error {
	if refusal == nil {
		return newServeError(ErrInternal, "workbench error")
	}
	if canonical, ok := workbenchCodeMap[refusal.Code]; ok {
		return newServeError(canonical, refusal.Message)
	}
	if policy, ok := canonicalErrorPolicies[refusal.Code]; ok {
		return &Error{Code: policy.Code, Message: refusal.Message, Retryable: policy.Retryable}
	}
	return newServeError(ErrDependency, refusal.Message)
}

// isCanonicalErrorCode reports whether code is a registered uppercase E_* code.
func isCanonicalErrorCode(code string) bool {
	if !strings.HasPrefix(code, "E_") || code != strings.ToUpper(code) {
		return false
	}
	_, ok := canonicalErrorPolicies[code]
	return ok
}
