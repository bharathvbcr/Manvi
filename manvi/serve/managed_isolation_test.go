package serve

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func newTestIsolationRunner(store managedStore, factory ManagedFactory) *ManagedRunner {
	return &ManagedRunner{
		client:       store,
		factory:      factory,
		failureText:  func(err error) string { return err.Error() },
		jobs:         make(map[string]*managedJob),
		follows:      make(map[string]*armedFollow),
		history:      make(map[string]*runHistoryEntry),
		historyOrder: list.New(),
		maviSessions: make(map[string]*maviSessionEntry),
	}
}

func TestParseManagedIsolation(t *testing.T) {
	pol, key, err := parseManagedIsolation(nil)
	if err != nil || pol != nil || key != "" {
		t.Fatalf("empty raw = (%v, %q, %v), want (nil, \"\", nil)", pol, key, err)
	}

	raw := json.RawMessage(`{"posture":"contained","egress":{"mode":"deny_all","deny_raw_ips":true}}`)
	pol, key, err = parseManagedIsolation(raw)
	if err != nil {
		t.Fatalf("parseManagedIsolation(contained) error = %v", err)
	}
	if pol == nil || pol.Posture != sandbox.PostureContained || pol.Egress.Mode != sandbox.EgressDenyAll || key == "" {
		t.Fatalf("unexpected parsed policy: %+v key=%q", pol, key)
	}

	if _, _, err := parseManagedIsolation(json.RawMessage(`{"posture":"bogus"}`)); err == nil {
		t.Fatalf("expected error for unknown posture")
	}
	if _, _, err := parseManagedIsolation(json.RawMessage(`{"posture":"contained","egress":{"mode":"bogus"}}`)); err == nil {
		t.Fatalf("expected error for unknown egress mode")
	}
}

func TestManagedPrepareDelegatesContainedAndContainerIsolation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   sandbox.IsolationPolicy
		resolved sandbox.EffectiveIsolation
		wantEnv  []string
	}{
		{
			name: "contained",
			policy: sandbox.IsolationPolicy{
				Posture: sandbox.PostureContained,
				Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
			},
			resolved: sandbox.EffectiveIsolation{
				Owner:      sandbox.OwnerProviderClaude,
				Posture:    sandbox.PostureContained,
				Runtime:    sandbox.RuntimeAuto,
				EgressMode: sandbox.EgressDenyAll,
			},
			wantEnv: []string{
				"WAYLODE_ISOLATION_POSTURE=contained",
				"WAYLODE_SANDBOX_OWNER=provider_claude",
				"WAYLODE_EGRESS_MODE=deny_all",
			},
		},
		{
			name: "container",
			policy: sandbox.IsolationPolicy{
				Posture: sandbox.PostureContainer,
				Runtime: sandbox.RuntimePodman,
				Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressAllowlist, AllowedDomains: []string{"api.anthropic.com"}, DenyRawIPs: true},
			},
			resolved: sandbox.EffectiveIsolation{
				Owner:      sandbox.OwnerOCIContainer,
				Posture:    sandbox.PostureContainer,
				Runtime:    sandbox.RuntimePodman,
				EgressMode: sandbox.EgressAllowlist,
			},
			wantEnv: []string{
				"WAYLODE_ISOLATION_POSTURE=container",
				"WAYLODE_SANDBOX_OWNER=oci_container",
				"WAYLODE_EGRESS_MODE=allowlist",
				"WAYLODE_CONTAINER_RUNTIME=podman",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemoryManagedStore(t, "claude")
			var gotEnv []string
			runner := newTestIsolationRunner(store, func(_ context.Context, opts codingagent.Options) (ManagedSession, error) {
				gotEnv = slices.Clone(opts.ExtraEnv)
				return newFakeManagedSession(4242), nil
			})
			t.Cleanup(func() { _ = runner.Close() })
			runner.SetIsolationResolver(func(_ context.Context, provider string, pol sandbox.IsolationPolicy) (sandbox.EffectiveIsolation, error) {
				if provider != "claude" {
					t.Errorf("provider = %q, want claude", provider)
				}
				if pol.Posture != tc.policy.Posture {
					t.Errorf("posture = %q, want %q", pol.Posture, tc.policy.Posture)
				}
				return tc.resolved, nil
			})

			reqBytes, err := json.Marshal(ManagedPrepareParams{
				ID:               "run_1",
				RequestID:        "req_1",
				ExpectedRevision: 1,
				Isolation:        &tc.policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := runner.Prepare(context.Background(), reqBytes)
			if err != nil {
				t.Fatalf("Prepare() error = %v", err)
			}
			if prepared.EffectiveIsolation == nil {
				t.Fatalf("expected EffectiveIsolation receipt, got nil")
			}
			if *prepared.EffectiveIsolation != tc.resolved {
				t.Fatalf("EffectiveIsolation = %+v, want %+v", *prepared.EffectiveIsolation, tc.resolved)
			}
			for _, kv := range tc.wantEnv {
				if !slices.Contains(gotEnv, kv) {
					t.Fatalf("ExtraEnv %v missing %q", gotEnv, kv)
				}
			}
		})
	}
}

func TestManagedPrepareFailsClosedWhenIsolationUnavailable(t *testing.T) {
	store := newMemoryManagedStore(t, "claude")
	factoryCalled := false
	runner := newTestIsolationRunner(store, func(_ context.Context, _ codingagent.Options) (ManagedSession, error) {
		factoryCalled = true
		return newFakeManagedSession(4242), nil
	})
	t.Cleanup(func() { _ = runner.Close() })
	runner.SetIsolationResolver(func(_ context.Context, _ string, _ sandbox.IsolationPolicy) (sandbox.EffectiveIsolation, error) {
		return sandbox.EffectiveIsolation{}, errors.New("container runtime unavailable")
	})

	reqBytes, err := json.Marshal(ManagedPrepareParams{
		ID:               "run_1",
		RequestID:        "req_1",
		ExpectedRevision: 1,
		Isolation: &sandbox.IsolationPolicy{
			Posture: sandbox.PostureContainer,
			Egress:  sandbox.EgressPolicy{Mode: sandbox.EgressDenyAll, DenyRawIPs: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Prepare(context.Background(), reqBytes); err == nil {
		t.Fatalf("expected Prepare() to fail closed when isolation resolver fails")
	}
	if factoryCalled {
		t.Fatalf("factory must not be invoked when isolation resolution fails")
	}
}

type memoryManagedStore struct {
	provider string
	cwd      string
	state    string
	owner    string
	session  string
	rev      int64
}

func newMemoryManagedStore(t *testing.T, provider string) *memoryManagedStore {
	t.Helper()
	return &memoryManagedStore{
		provider: provider,
		cwd:      t.TempDir(),
		state:    "prepared",
		rev:      1,
	}
}

func (s *memoryManagedStore) Workbench(_ context.Context, op string, raw json.RawMessage) (json.RawMessage, error) {
	switch op {
	case "runs.get":
		return json.Marshal(map[string]any{
			"item": map[string]any{
				"id":         "run_1",
				"revision":   s.rev,
				"state":      s.state,
				"kind":       "managed",
				"provider":   s.provider,
				"cwd":        s.cwd,
				"mode":       "safe",
				"brief":      map[string]any{"markdown": "implement fix"},
				"owner_id":   s.owner,
				"session_id": s.session,
			},
		})
	case "runs.claim":
		var req struct {
			Owner   string `json:"owner_id"`
			Session string `json:"session_id"`
		}
		_ = json.Unmarshal(raw, &req)
		s.state = "starting"
		s.owner = req.Owner
		s.session = req.Session
		s.rev++
		return json.RawMessage(`{"ok":true}`), nil
	default:
		return json.RawMessage(`{"ok":true}`), nil
	}
}

func (s *memoryManagedStore) CreateDecision(context.Context, store.DecisionRequest) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}

func (s *memoryManagedStore) ClaimDecision(context.Context, store.DecisionRequest, string, int64) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}

type fakeManagedSession struct {
	pid  int
	done chan struct{}
}

func newFakeManagedSession(pid int) *fakeManagedSession {
	return &fakeManagedSession{pid: pid, done: make(chan struct{})}
}

func (f *fakeManagedSession) PID() int                                { return f.pid }
func (f *fakeManagedSession) Initialize(context.Context) error        { return nil }
func (f *fakeManagedSession) Effective() codingagent.Effective        { return codingagent.Effective{} }
func (f *fakeManagedSession) StartTurn(context.Context, string) error { return nil }
func (f *fakeManagedSession) ContinueTurn(context.Context, string) error {
	return codingagent.ErrContinueUnsupported
}
func (f *fakeManagedSession) Done() <-chan struct{} { return f.done }
func (f *fakeManagedSession) Next(ctx context.Context) (codingagent.Event, error) {
	<-ctx.Done()
	return codingagent.Event{}, ctx.Err()
}
func (f *fakeManagedSession) ValidateResponse(codingagent.Request, codingagent.Response) error {
	return nil
}
func (f *fakeManagedSession) Respond(context.Context, codingagent.Request, codingagent.Response) error {
	return nil
}
func (f *fakeManagedSession) Cancel() error { return nil }
func (f *fakeManagedSession) Close() (codingagent.Exit, error) {
	select {
	case <-f.done:
	default:
		close(f.done)
	}
	return codingagent.Exit{}, nil
}
