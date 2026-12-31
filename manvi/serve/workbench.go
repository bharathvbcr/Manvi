package serve

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// WorkbenchModule exposes profile data to the local owning host. It is enabled
// explicitly with a profile Client; it is not an agent tool or permission grant.
type WorkbenchModule struct {
	Client        *store.Client
	Runner        *EnhancementRunner
	Configuration *EnhancementConfiguration
	Managed       *ManagedRunner
	// Devmap builds the code-index client for a validated repository root that
	// grounds refinements. Optional: without it a refinement is served
	// ungrounded and says so.
	Devmap func(ctx context.Context, root string) DevmapClient
	// Scan enables work.scan.gaps, .get and .cancel: a deterministic repository
	// audit that proposes backlog tasks and never writes the board itself.
	Scan *ScanRunner
	// Verify enables work.verify.task and work.verify.get. Nil leaves them
	// unregistered, so a build with no critic never offers a verdict it cannot
	// back.
	Verify *VerifyRunner
	// LegacyCRUDProxy exposes the frozen, deprecated 58 work.<crud> passthrough
	// operations backed by dc-store. Off by default; new methods must never be
	// added here because this surface exists strictly for deprecation sunsetting.
	LegacyCRUDProxy bool
}

// legacyWorkbenchCRUDMethods is the frozen allowlist of 58 dc-store workbench
// CRUD passthrough methods exposed only when WorkbenchModule.LegacyCRUDProxy is
// true (--legacy-workbench-crud). Do not add new methods here: board CRUD runs
// via the dcstore CLI or in-process dc-store, and this list is scheduled for
// removal.
var legacyWorkbenchCRUDMethods = []string{
	"workspaces.list", "workspaces.get", "workspaces.put", "workspaces.delete",
	"repositories.list", "repositories.get", "repositories.put", "repositories.relink",
	"items.list", "items.get", "items.brief.get", "items.put", "items.delete", "items.restore", "items.history",
	"events.list",
	"attention.list", "attention.get", "attention.update",
	"notifications.settings.get", "notifications.settings.put", "notifications.pending.list",
	"notifications.delivery.get", "notifications.claim", "notifications.finish",
	"notifications.activate", "notifications.activations.list", "notifications.ack",
	"decisions.create", "decisions.decide", "decisions.claim", "decisions.resolve", "decisions.get", "decisions.list",
	"enhancements.create", "enhancements.complete", "enhancements.get", "enhancements.list",
	"enhancements.accept", "enhancements.dismiss", "enhancements.undo",
	"enhancements.claim", "enhancements.recover", "enhancements.revise",
	"automation.get", "automation.put", "automation.list", "automation.prepare",
	"runs.prepare", "runs.claim", "runs.started", "runs.protocol", "runs.finish", "runs.cancel", "runs.get", "runs.list",
	"store.compact", "store.upgrade",
}

// ModelSourceDefault is the ModelSource of a model nothing the operator set
// named: the harness's own built-in choice. An interactive op may run on it,
// as `manvi run` does; automatic enhancement spends with nobody present and
// treats it as no selection.
const ModelSourceDefault = "default"

// EnhancementConfiguration describes the host's selection, not provider health.
// It contains no credential or permission settings and requires no model call.
type EnhancementConfiguration struct {
	OK          bool     `json:"ok"`
	Provider    string   `json:"provider"`
	Model       string   `json:"model"`
	ModelSource string   `json:"model_source"`
	Providers   []string `json:"providers"`
}

type okResult struct {
	OK bool `json:"ok"`
}

func (m WorkbenchModule) Configure(r *Router) error {
	if m.Client == nil {
		return errors.New("workbench module has no client")
	}
	if m.Runner != nil && m.Runner.client != m.Client {
		return errors.New("enhancement runner and host module must share the same profile client")
	}
	if m.Managed != nil && m.Managed.client != m.Client {
		return errors.New("managed runner and host must share the same profile client")
	}
	if m.Verify != nil && m.Verify.deps.Client != m.Client {
		return errors.New("verify runner and host module must share the same profile client")
	}
	if m.LegacyCRUDProxy {
		for _, method := range legacyWorkbenchCRUDMethods {
			if err := RegisterTypedRaw[json.RawMessage, json.RawMessage](r, "work."+method, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
				result, err := m.Client.Workbench(ctx, method, raw)
				if err != nil {
					return nil, legacyStorePassthroughError("workbench", err)
				}
				return result, nil
			}, WithPassthrough("dc-store"), WithDeprecated(), WithStrictUnknownFields()); err != nil {
				return err
			}
		}
	}
	if m.Managed != nil {
		// Published at `hello` so a host can refuse a provider this build has
		// no adapter for *before* it stores an attempt and takes the
		// repository's capacity. Read from the adapter set itself rather than
		// restated here: a transcribed list is the drift this exists to stop.
		r.managedProviders = append([]string(nil), codingagent.ManagedProviders...)
		r.managedCapabilities = []string{
			"progress_supervisor",
			"budget_pool",
			"stall_telemetry",
			"turn_and_budget_caps",
			"mavi_session",
			"mavi_fingerprint",
			"git_hooks_path",
		}
		if steward := m.Managed.ResourceSteward(); steward != nil {
			r.managedCapabilities = append(r.managedCapabilities, "host_resource_steward")
			r.resourceSteward = steward
		}
		if err := registerBudgetOps(r, m.Managed); err != nil {
			return err
		}
		if err := registerMaviOps(r, m.Managed); err != nil {
			return err
		}
		if err := RegisterTypedRaw[ManagedPrepareParams, ManagedPrepared](r, "work.runs.managed.prepare", func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Prepare(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed preparation", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTypedRaw[managedActivateParams, json.RawMessage](r, "work.runs.managed.activate", func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Activate(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed activation", err)
			}
			return result, nil
		}, WithParamsName("ManagedActivateParams"), WithResultName("RawJSON")); err != nil {
			return err
		}
		if err := RegisterTypedRaw[managedStopParams, okResult](r, "work.runs.managed.stop", func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.Stop(raw); err != nil {
				return nil, workbenchHostError("managed stop", err)
			}
			return okResult{OK: true}, nil
		}, WithParamsName("ManagedStopParams"), WithResultName("OKResult")); err != nil {
			return err
		}
		if err := RegisterTypedRaw[managedWakeParams, okResult](r, opManagedWake, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.Wake(raw); err != nil {
				return nil, workbenchHostError("managed wake", err)
			}
			return okResult{OK: true}, nil
		}, WithParamsName("ManagedWakeParams"), WithResultName("OKResult")); err != nil {
			return err
		}
		if err := RegisterTypedRaw[managedFollowParams, followResult](r, opManagedFollow, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Follow(raw)
			if err != nil {
				return nil, workbenchHostError("managed follow", err)
			}
			return result, nil
		}, WithParamsName("ManagedFollowParams"), WithResultName("ManagedFollowResult")); err != nil {
			return err
		}
		if err := RegisterTypedRaw[ManagedContinueParams, ManagedContinueResult](r, opManagedContinue, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Continue(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed continue", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTypedRaw[ManagedQueueParams, ManagedContinueResult](r, OpManagedQueue, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Queue(raw)
			if err != nil {
				return nil, workbenchHostError("managed queue", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
	}
	if err := RegisterTypedRaw[SuggestParams, SuggestResult](r, OpTasksSuggest, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		result, err := Suggest(ctx, m.Client, raw)
		if err != nil {
			return nil, workbenchHostError("task suggestion", err)
		}
		return result, nil
	}); err != nil {
		return err
	}
	if err := RegisterTypedRaw[OrganizeParams, OrganizeResult](r, OpTasksOrganize, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		result, err := Organize(ctx, m.Client, raw)
		if err != nil {
			return nil, workbenchHostError("organising the board", err)
		}
		return result, nil
	}); err != nil {
		return err
	}
	if m.Scan != nil {
		if err := RegisterTypedRaw[GapScanParams, ScanView](r, OpScanGaps, m.Scan.Start); err != nil {
			return err
		}
		if err := RegisterTypedRaw[GapScanReadParams, ScanView](r, OpScanGet, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Scan.Get(raw)
		}); err != nil {
			return err
		}
		if err := RegisterTypedRaw[GapScanReadParams, ScanView](r, OpScanCancel, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Scan.Cancel(raw)
		}); err != nil {
			return err
		}
	}
	if m.Verify != nil {
		if err := RegisterTypedRaw[VerifyTaskParams, VerifyResult](r, OpVerifyTask, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Start(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("verification", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTypedRaw[VerifyGetParams, VerifyResult](r, OpVerifyGet, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Get(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("verification", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTypedRaw[VerifyCancelParams, VerifyCancelResult](r, OpVerifyCancel, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Cancel(raw)
			if err != nil {
				return nil, workbenchHostError("verification", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
	}
	if m.Runner != nil {
		if m.Configuration != nil {
			configuration := *m.Configuration
			configuration.Providers = append([]string(nil), m.Configuration.Providers...)
			for _, op := range []string{"wake", "worker"} {
				if err := RegisterTypedRaw[NoParams, AutomaticStatus](r, "work.enhancements."+op, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
					if err := automaticInput(raw); err != nil {
						return nil, &Error{Code: ErrBadRequest, Message: err.Error()}
					}
					if op == "worker" {
						return m.Runner.AutomaticStatus(), nil
					}
					result, err := m.Runner.Wake(ctx, raw, configuration)
					if err != nil {
						return nil, workbenchHostError("automatic enhancement", err)
					}
					return result, nil
				}); err != nil {
					return err
				}
			}
			if err := RegisterTypedRaw[refineRequest, RefineResult](r, OpWorkRefine, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
				// The grounding lookups run in the repository the request names,
				// never this process's working directory. A task record carries
				// repository ids, not paths, so the host supplies the root.
				var p struct {
					RepoRoot string `json:"repo_root"`
				}
				if e := decodeParams(raw, "refinement", &p); e != nil {
					return nil, e
				}
				root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
				if e != nil {
					return nil, e
				}
				var devmap DevmapClient
				if m.Devmap != nil {
					devmap = m.Devmap(ctx, root)
				}
				result, err := m.Runner.Refine(ctx, raw, configuration, devmap)
				if err != nil {
					return nil, workbenchHostError("refinement", err)
				}
				return result, nil
			}, WithParamsName("RefineParams")); err != nil {
				return err
			}
			if err := RegisterTypedRaw[AssistParams, AssistResult](r, OpWorkAssistComplete, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
				params, refused := decodeAssistParams(raw)
				if refused != nil {
					return nil, refused
				}
				result, err := m.Runner.Assist(ctx, params, configuration)
				if err != nil {
					return nil, workbenchHostError("assist completion", err)
				}
				return result, nil
			}, WithParamsName("AssistCompleteParams"), WithResultName("AssistCompleteResult")); err != nil {
				return err
			}
			if err := RegisterTypedRaw[NoParams, EnhancementConfiguration](r, "work.enhancements.configuration", func(_ context.Context, raw json.RawMessage) (any, *Error) {
				if len(raw) == 0 {
					raw = json.RawMessage(`{}`)
				}
				if _, err := decodeWireObject(raw, 1024); err != nil {
					return nil, &Error{Code: ErrBadRequest, Message: err.Error()}
				}
				return configuration, nil
			}); err != nil {
				return err
			}
		}
		return RegisterTypedRaw[generationRequest, json.RawMessage](r, "work.enhancements.generate", func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Runner.Generate(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("enhancement", err)
			}
			return result, nil
		}, WithParamsName("EnhancementGenerateParams"), WithResultName("RawJSON"))
	}
	return nil
}

// canonicalWorkbenchError maps a lowercase store.WorkbenchError.Code onto its
// canonical uppercase E_* wire code and explicit retryability. Every Go-owned
// workbench handler routes store.WorkbenchError values through this table so
// no undocumented lowercase code escapes onto the serve wire.
func canonicalWorkbenchError(code string) (wireCode string, retryable bool, ok bool) {
	switch code {
	case "invalid_input":
		return ErrBadRequest, false, true
	case "busy":
		return ErrBusy, true, true
	case "closed":
		return ErrClosed, false, true
	case "not_found":
		return ErrNotFound, false, true
	case "request_conflict":
		return ErrRequestConflict, false, true
	case "revision_conflict":
		return ErrRevisionConflict, false, true
	case "unavailable":
		return ErrUnavailable, true, true
	case "unreadable_remainder":
		return ErrUnreadableRemainder, false, true
	case "budget_exceeded":
		return ErrBudgetExceeded, false, true
	case "budget_refused":
		return ErrBudgetRefused, false, true
	case "store_error":
		return ErrStoreError, false, true
	default:
		return ErrInternal, false, false
	}
}

func retryableForWorkbenchCode(code string) bool {
	_, retryable, _ := canonicalWorkbenchError(code)
	return retryable
}

// legacyStorePassthroughError is used exclusively by the deprecated, off-by-default
// dc-store CRUD passthrough operations (WorkbenchModule.LegacyCRUDProxy) during
// protocol 1 so legacy callers that branch on raw dc-store error codes do not
// break before sunsetting.
func legacyStorePassthroughError(dependency string, err error) *Error {
	var refusal *store.WorkbenchError
	if errors.As(err, &refusal) {
		return &Error{
			Code:      refusal.Code,
			Message:   refusal.Message,
			Retryable: retryableForWorkbenchCode(refusal.Code),
		}
	}
	return workbenchHostError(dependency, err)
}

// workbenchTypedError pairs a canonical wire *Error (carrying structured
// Reason and RetryAfterMs fields) with a *store.WorkbenchError so Go callers
// that inspect store.WorkbenchError via errors.As keep working while
// workbenchHostError emits the enriched wire Error.
type workbenchTypedError struct {
	wire *Error
	wb   *store.WorkbenchError
}

func (e *workbenchTypedError) Error() string { return e.wire.Error() }

func (e *workbenchTypedError) Unwrap() []error { return []error{e.wire, e.wb} }

func workbenchHostError(dependency string, err error) *Error {
	// A typed refusal from this package (carrying Code, Retryable, Reason, and
	// RetryAfterMs) takes precedence so structured metadata is preserved.
	var typed *Error
	if errors.As(err, &typed) && typed != nil {
		return typed
	}
	var refusal *store.WorkbenchError
	if errors.As(err, &refusal) {
		wireCode, retryable, _ := canonicalWorkbenchError(refusal.Code)
		return &Error{
			Code:      wireCode,
			Message:   refusal.Message,
			Retryable: retryable,
		}
	}
	var materialise *harnessMaterialiseError
	if errors.As(err, &materialise) {
		return &Error{Code: ErrHarnessMaterialise, Message: materialise.cause.Error()}
	}
	return dependencyError(dependency, err)
}

func registerBudgetOps(r *Router, managed *ManagedRunner) error {
	if err := RegisterTypedRaw[BudgetRegisterParams, BudgetGroupStatus](r, OpBudgetRegister, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return managed.BudgetRegister(ctx, raw)
	}); err != nil {
		return err
	}
	if err := RegisterTypedRaw[BudgetStatusParams, BudgetGroupStatus](r, OpBudgetStatus, func(_ context.Context, raw json.RawMessage) (any, *Error) {
		return managed.BudgetStatus(raw)
	}); err != nil {
		return err
	}
	if err := RegisterTypedRaw[BudgetRecordParams, BudgetGroupStatus](r, OpBudgetRecord, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		return managed.BudgetRecord(ctx, raw)
	}); err != nil {
		return err
	}
	return RegisterTypedRaw[BudgetReleaseParams, okResult](r, OpBudgetRelease, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		if err := managed.BudgetRelease(ctx, raw); err != nil {
			return nil, err
		}
		return okResult{OK: true}, nil
	}, WithResultName("OKResult"))
}
