package serve

import (
	"context"
	"encoding/json"
	"errors"
	"log"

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
	Devmap func(root string) DevmapClient
	// Scan enables work.scan.gaps, .get and .cancel: a deterministic repository
	// audit that proposes backlog tasks and never writes the board itself.
	Scan *ScanRunner
	// Verify enables work.verify.task and work.verify.get. Nil leaves them
	// unregistered, so a build with no critic never offers a verdict it cannot
	// back.
	Verify *VerifyRunner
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

// ManagedActivateParams is work.runs.managed.activate's request.
type ManagedActivateParams struct {
	ID      string `json:"id"`
	Owner   string `json:"owner_id"`
	Session string `json:"session_id"`
	PID     int    `json:"process_id"`
	Birth   string `json:"process_start"`
}

// ManagedStopParams is work.runs.managed.stop's request.
type ManagedStopParams struct {
	ID string `json:"id"`
}

// ManagedWakeParams is work.runs.managed.wake's request.
type ManagedWakeParams struct {
	ID string `json:"id,omitempty"`
}

// ManagedFollowParams is work.runs.managed.follow's request.
type ManagedFollowParams struct {
	ID      string  `json:"id"`
	Message *string `json:"message,omitempty"`
}

// ManagedOKResult is the acknowledgment returned by managed stop/wake ops.
type ManagedOKResult struct {
	OK bool `json:"ok"`
}

// WorkbenchItemReply is the canonical single-item reply returned by store-backed
// workbench operations such as managed activation and enhancement generation.
type WorkbenchItemReply struct {
	OK       bool            `json:"ok"`
	Item     json.RawMessage `json:"item"`
	Sequence *int64          `json:"sequence,omitempty"`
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
	methodSchemas := store.WorkbenchMethodSchemas()
	for _, method := range store.WorkbenchMethods() {
		ms, ok := methodSchemas[method]
		if !ok {
			return errors.New("workbench method missing canonical dc-store schema: " + method)
		}
		errCodes := append([]string{ErrBadRequest, ErrDependency, ErrBusy}, ms.Errors...)
		if err := r.RegisterSpec("work."+method, OpSpec{
			ParamsSchema: ms.ParamsSchema,
			ResultSchema: ms.ResultSchema,
			Errors:       errCodes,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Client.Workbench(ctx, method, raw)
			if err != nil {
				return nil, workbenchHostError("workbench", err)
			}
			if m.Runner != nil && m.Configuration != nil && (method == "items.put" || method == "automation.put") {
				var receipt struct {
					Queued bool `json:"automatic_enhancement_queued"`
				}
				if decodeErr := json.Unmarshal(result, &receipt); decodeErr != nil {
					log.Printf("workbench save wake unavailable: %s", m.Runner.errorText(decodeErr))
				} else if receipt.Queued || method == "automation.put" {
					// Persistence already succeeded. Wake-up is a coalesced hint; a
					// stopped coordinator must never turn that receipt into failure.
					if _, wakeErr := m.Runner.Wake(context.WithoutCancel(ctx), json.RawMessage(`{}`), *m.Configuration); wakeErr != nil {
						log.Printf("workbench save wake unavailable: %s", m.Runner.errorText(wakeErr))
					}
				}
			}
			return result, nil
		}); err != nil {
			return err
		}
	}
	if m.Managed != nil {
		// Published at `hello` so a host can refuse a provider this build has
		// no adapter for *before* it stores an attempt and takes the
		// repository's capacity. Read from the adapter set itself rather than
		// restated here: a transcribed list is the drift this exists to stop.
		r.managedProviders = append([]string(nil), codingagent.ManagedProviders...)
		if err := RegisterTyped[ManagedPrepareParams, ManagedPrepared](r, "work.runs.managed.prepare", []string{
			ErrBadRequest, ErrDependency, ErrBusy, ErrHarnessBusy, ErrHarnessRefused, ErrHarnessNotFound, ErrHarnessMaterialise,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Prepare(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed preparation", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTyped[ManagedActivateParams, WorkbenchItemReply](r, "work.runs.managed.activate", []string{
			ErrBadRequest, ErrDependency, ErrBusy,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Activate(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed activation", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTyped[ManagedStopParams, ManagedOKResult](r, "work.runs.managed.stop", []string{
			ErrBadRequest, ErrDependency,
		}, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.Stop(raw); err != nil {
				return nil, workbenchHostError("managed stop", err)
			}
			return ManagedOKResult{OK: true}, nil
		}); err != nil {
			return err
		}
		if err := RegisterTyped[ManagedWakeParams, ManagedOKResult](r, opManagedWake, []string{
			ErrBadRequest, ErrDependency,
		}, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.Wake(raw); err != nil {
				return nil, workbenchHostError("managed wake", err)
			}
			return ManagedOKResult{OK: true}, nil
		}); err != nil {
			return err
		}
		if err := RegisterTyped[ManagedFollowParams, followResult](r, opManagedFollow, []string{
			ErrBadRequest, ErrDependency,
		}, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Follow(raw)
			if err != nil {
				return nil, workbenchHostError("managed follow", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTyped[ManagedContinueParams, ManagedContinueResult](r, opManagedContinue, []string{
			ErrBadRequest, ErrDependency, ErrBusy,
			ErrContinueUnsupported, ErrTurnInFlight, ErrContinueLimit, ErrContinueRate,
			ErrContinueUnresolved, ErrContinuePending, ErrRunEnded,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Continue(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed continue", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
	}
	if err := RegisterTyped[SuggestParams, SuggestResult](r, OpTasksSuggest, []string{
		ErrBadRequest, ErrDependency, ErrBusy,
	}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		result, err := Suggest(ctx, m.Client, raw)
		if err != nil {
			return nil, workbenchHostError("task suggestion", err)
		}
		return result, nil
	}); err != nil {
		return err
	}
	if err := RegisterTyped[OrganizeParams, OrganizeResult](r, OpTasksOrganize, []string{
		ErrBadRequest, ErrDependency, ErrBusy,
	}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		result, err := Organize(ctx, m.Client, raw)
		if err != nil {
			return nil, workbenchHostError("organising the board", err)
		}
		return result, nil
	}); err != nil {
		return err
	}
	if m.Scan != nil {
		if err := RegisterTyped[GapScanParams, ScanView](r, OpScanGaps, []string{
			ErrBadRequest, ErrBadRoot, ErrDependency, ErrBusy,
		}, m.Scan.Start); err != nil {
			return err
		}
		if err := RegisterTyped[GapScanReadParams, ScanView](r, OpScanGet, []string{
			ErrBadRequest, ErrDependency,
		}, func(_ context.Context, raw json.RawMessage) (any, *Error) { return m.Scan.Get(raw) }); err != nil {
			return err
		}
		if err := RegisterTyped[GapScanReadParams, ScanView](r, OpScanCancel, []string{
			ErrBadRequest, ErrDependency,
		}, func(_ context.Context, raw json.RawMessage) (any, *Error) { return m.Scan.Cancel(raw) }); err != nil {
			return err
		}
	}
	if m.Verify != nil {
		if err := RegisterTyped[VerifyTaskParams, VerifyResult](r, OpVerifyTask, []string{
			ErrBadRequest, ErrBadRoot, ErrDependency, ErrBusy,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Start(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("verification", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := RegisterTyped[VerifyGetParams, VerifyResult](r, OpVerifyGet, []string{
			ErrBadRequest, ErrDependency,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Get(ctx, raw)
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
				if err := RegisterTyped[EmptyParams, AutomaticStatus](r, "work.enhancements."+op, []string{
					ErrBadRequest, ErrDependency, ErrBusy,
				}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
					if err := automaticInput(raw); err != nil {
						return nil, &Error{Code: "invalid_input", Message: err.Error()}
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
			if err := RegisterTyped[refineRequest, RefineResult](r, OpWorkRefine, []string{
				ErrBadRequest, ErrBadRoot, ErrDependency, ErrBusy,
			}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
				// The grounding lookups run in the repository the request names,
				// never this process's working directory. A task record carries
				// repository ids, not paths, so the host supplies the root.
				var p struct {
					RepoRoot string `json:"repo_root"`
				}
				if err := json.Unmarshal(raw, &p); err != nil {
					return nil, badRequest("refinement params: %v", err)
				}
				root, e := canonicalRepoRoot(ctx, "repo_root", p.RepoRoot)
				if e != nil {
					return nil, e
				}
				var devmap DevmapClient
				if m.Devmap != nil {
					devmap = m.Devmap(root)
				}
				result, err := m.Runner.Refine(ctx, raw, configuration, devmap)
				if err != nil {
					return nil, workbenchHostError("refinement", err)
				}
				return result, nil
			}); err != nil {
				return err
			}
			if err := RegisterTyped[AssistParams, AssistResult](r, OpWorkAssistComplete, []string{
				ErrBadRequest, ErrProviderAuth, ErrDependency, ErrBusy,
			}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
				params, refused := decodeAssistParams(raw)
				if refused != nil {
					return nil, refused
				}
				result, err := m.Runner.Assist(ctx, params, configuration)
				if err != nil {
					return nil, workbenchHostError("assist completion", err)
				}
				return result, nil
			}); err != nil {
				return err
			}
			if err := RegisterTyped[EmptyParams, EnhancementConfiguration](r, "work.enhancements.configuration", []string{
				ErrBadRequest,
			}, func(_ context.Context, raw json.RawMessage) (any, *Error) {
				if len(raw) == 0 {
					raw = json.RawMessage(`{}`)
				}
				if _, err := enhancementObject(raw, 1024); err != nil {
					return nil, &Error{Code: "invalid_input", Message: err.Error()}
				}
				return configuration, nil
			}); err != nil {
				return err
			}
		}
		return RegisterTyped[generationRequest, WorkbenchItemReply](r, "work.enhancements.generate", []string{
			ErrBadRequest, ErrDependency, ErrBusy,
		}, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Runner.Generate(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("enhancement", err)
			}
			return result, nil
		})
	}
	return nil
}

func workbenchHostError(dependency string, err error) *Error {
	var refusal *store.WorkbenchError
	if errors.As(err, &refusal) {
		return &Error{Code: refusal.Code, Message: refusal.Message}
	}
	// A typed refusal from this package, a harness one for instance, keeps its
	// code: a host branches on it, and E_DEPENDENCY would say the wrong thing.
	var typed *Error
	if errors.As(err, &typed) && typed != nil {
		return typed
	}
	var materialise *harnessMaterialiseError
	if errors.As(err, &materialise) {
		return &Error{Code: ErrHarnessMaterialise, Message: materialise.cause.Error()}
	}
	return dependencyError(dependency, err)
}
