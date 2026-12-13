package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/gemini"
	"github.com/bharathvbcr/Manvi/manvi/llm/labs"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

func TestLabsVMProviderRegisteredAndBuilt(t *testing.T) {
	if !knownProvider(labs.Name) {
		t.Fatalf("knownProvider(%q) = false, want true", labs.Name)
	}
	for _, existing := range []string{anthropic.Name, gemini.Name, local.Name, xai.Name} {
		if !knownProvider(existing) {
			t.Fatalf("existing provider %q missing", existing)
		}
	}

	sock := filepath.Join(t.TempDir(), "proxy.sock")
	t.Setenv(labs.SocketEnvVar, sock)
	p, err := buildProvider(context.Background(), labs.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatalf("buildProvider(labs-vm): %v", err)
	}
	if p.Name() != labs.Name {
		t.Fatalf("provider.Name() = %q, want %q", p.Name(), labs.Name)
	}
	if _, ok := p.Capability(labs.DefaultModel); !ok {
		t.Fatalf("expected capability for default model %q", labs.DefaultModel)
	}
}

func TestLabsVMProviderRefusesNetworkURL(t *testing.T) {
	t.Setenv(labs.SocketEnvVar, "https://bedrock-runtime.us-east-1.amazonaws.com")
	_, err := buildProvider(context.Background(), labs.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err == nil || !strings.Contains(err.Error(), "Unix domain socket") {
		t.Fatalf("err = %v, want Unix domain socket refusal", err)
	}
}

func TestLabsReadinessTracksSocketPresence(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.sock")
	t.Setenv(labs.SocketEnvVar, missing)
	r := labsReadiness()
	if r.State != stateNotSet {
		t.Fatalf("missing socket readiness = %+v, want %q", r, stateNotSet)
	}

	dir, err := os.MkdirTemp("", "labs-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "live.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	t.Setenv(labs.SocketEnvVar, sock)
	r = labsReadiness()
	if r.State != stateReady {
		t.Fatalf("live socket readiness = %+v, want %q", r, stateReady)
	}
}

func TestLabsVMProviderMeteredUnderSpendCapAndHostAuthorizer(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "proxy.sock")
	t.Setenv(labs.SocketEnvVar, sock)

	t.Run("unwrapped_without_cap", func(t *testing.T) {
		t.Setenv(envBudgetDaily, "")
		t.Setenv(envBudgetRun, "")
		t.Setenv(envAnthropicBudget, "")
		p, err := buildProvider(context.Background(), labs.Name, registry(t), credentials.NewResolver(), io.Discard, "")
		if err != nil {
			t.Fatalf("buildProvider: %v", err)
		}
		if _, ok := p.(*labs.Adapter); !ok {
			t.Fatalf("labs-vm provider = %T, want *labs.Adapter when unmetered", p)
		}
	})

	t.Run("wrapped_with_ledger_cap", func(t *testing.T) {
		t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "ledger.json"))
		t.Setenv(envBudgetDaily, "20")
		t.Setenv(envBudgetRun, "5")
		t.Setenv(envAnthropicBudget, "")
		p, err := buildProvider(context.Background(), labs.Name, registry(t), credentials.NewResolver(), io.Discard, "")
		if err != nil {
			t.Fatalf("buildProvider: %v", err)
		}
		bp, ok := p.(*budget.Provider)
		if !ok {
			t.Fatalf("labs-vm provider = %T, want *budget.Provider under spend cap", p)
		}
		if _, ok := bp.Inner.(*labs.Adapter); !ok {
			t.Fatalf("budget.Provider.Inner = %T, want *labs.Adapter", bp.Inner)
		}
	})

	t.Run("wrapped_with_host_authorizer", func(t *testing.T) {
		t.Setenv(envBudgetDaily, "")
		t.Setenv(envBudgetRun, "")
		t.Setenv(envAnthropicBudget, "")
		auth := budget.NewHostAuthorizer(func(context.Context, string, any, any) error { return nil }, 0)
		restore := setHostBudgetAuthorizer(func() budget.Authorizer { return auth })
		t.Cleanup(restore)

		p, err := buildProvider(context.Background(), labs.Name, registry(t), credentials.NewResolver(), io.Discard, "")
		if err != nil {
			t.Fatalf("buildProvider: %v", err)
		}
		bp, ok := p.(*budget.Provider)
		if !ok {
			t.Fatalf("labs-vm provider = %T, want *budget.Provider under host authorizer", p)
		}
		if bp.Authorizer != auth {
			t.Fatalf("budget.Provider.Authorizer mismatch")
		}
	})
}
