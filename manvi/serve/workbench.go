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
	Devmap func(root string) DevmapClient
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
			if err := r.Register("work."+method, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
				result, err := m.Client.Workbench(ctx, method, raw)
				if err != nil {
					return nil, workbenchHostError("workbench", err)
				}
				return result, nil
			}); err != nil {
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
		}
		if err := r.Register(OpBudgetRegister, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.BudgetRegister(raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpBudgetStatus, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.BudgetStatus(raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpBudgetRecord, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.BudgetRecord(raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpBudgetRelease, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.BudgetRelease(raw); err != nil {
				return nil, err
			}
			return struct {
				OK bool `json:"ok"`
			}{true}, nil
		}); err != nil {
			return err
		}
		if err := r.Register(OpMaviStart, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.MaviStart(ctx, raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpMaviSend, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.MaviSend(ctx, raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpMaviPoll, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.MaviPoll(ctx, raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpMaviAnswer, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.MaviAnswer(ctx, raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpMaviInterrupt, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.MaviInterrupt(raw)
		}); err != nil {
			return err
		}
		if err := r.Register(OpMaviStop, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			return m.Managed.MaviStop(raw)
		}); err != nil {
			return err
		}
		if err := r.Register("work.runs.managed.prepare", func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Prepare(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed preparation", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := r.Register("work.runs.managed.activate", func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Activate(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed activation", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := r.Register("work.runs.managed.stop", func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.Stop(raw); err != nil {
				return nil, workbenchHostError("managed stop", err)
			}
			return okResult{OK: true}, nil
		}); err != nil {
			return err
		}
		if err := r.Register(opManagedWake, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			if err := m.Managed.Wake(raw); err != nil {
				return nil, workbenchHostError("managed wake", err)
			}
			return okResult{OK: true}, nil
		}); err != nil {
			return err
		}
		if err := r.Register(opManagedFollow, func(_ context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Follow(raw)
			if err != nil {
				return nil, workbenchHostError("managed follow", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := r.Register(opManagedContinue, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Managed.Continue(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("managed continue", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
	}
	if err := r.Register(OpTasksSuggest, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		result, err := Suggest(ctx, m.Client, raw)
		if err != nil {
			return nil, workbenchHostError("task suggestion", err)
		}
		return result, nil
	}); err != nil {
		return err
	}
	if err := r.Register(OpTasksOrganize, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
		result, err := Organize(ctx, m.Client, raw)
		if err != nil {
			return nil, workbenchHostError("organising the board", err)
		}
		return result, nil
	}); err != nil {
		return err
	}
	if m.Scan != nil {
		for op, handler := range map[string]func(context.Context, json.RawMessage) (any, *Error){
			OpScanGaps:   m.Scan.Start,
			OpScanGet:    func(_ context.Context, raw json.RawMessage) (any, *Error) { return m.Scan.Get(raw) },
			OpScanCancel: func(_ context.Context, raw json.RawMessage) (any, *Error) { return m.Scan.Cancel(raw) },
		} {
			if err := r.Register(op, handler); err != nil {
				return err
			}
		}
	}
	if m.Verify != nil {
		if err := r.Register(OpVerifyTask, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Start(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("verification", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := r.Register(OpVerifyGet, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Verify.Get(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("verification", err)
			}
			return result, nil
		}); err != nil {
			return err
		}
		if err := r.Register(OpVerifyCancel, func(_ context.Context, raw json.RawMessage) (any, *Error) {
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
				if err := r.Register("work.enhancements."+op, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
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
			if err := r.Register(OpWorkRefine, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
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
			if err := r.Register(OpWorkAssistComplete, func(ctx context.Context, raw json.RawMessage) (any, *Error) {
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
			if err := r.Register("work.enhancements.configuration", func(_ context.Context, raw json.RawMessage) (any, *Error) {
				if len(raw) == 0 {
					raw = json.RawMessage(`{}`)
				}
				if _, err := decodeWireObject(raw, 1024); err != nil {
					return nil, &Error{Code: "invalid_input", Message: err.Error()}
				}
				return configuration, nil
			}); err != nil {
				return err
			}
		}
		return r.Register("work.enhancements.generate", func(ctx context.Context, raw json.RawMessage) (any, *Error) {
			result, err := m.Runner.Generate(ctx, raw)
			if err != nil {
				return nil, workbenchHostError("enhancement", err)
			}
			return result, nil
		})
	}
	return nil
}

func retryableForWorkbenchCode(code string) bool {
	switch code {
	case "busy", "unavailable":
		return true
	case "invalid_input", "not_found", "revision_conflict", "request_conflict", "closed", "unreadable_remainder":
		return false
	default:
		return false
	}
}

func workbenchHostError(dependency string, err error) *Error {
	var refusal *store.WorkbenchError
	if errors.As(err, &refusal) {
		return &Error{
			Code:      refusal.Code,
			Message:   refusal.Message,
			Retryable: retryableForWorkbenchCode(refusal.Code),
		}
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
