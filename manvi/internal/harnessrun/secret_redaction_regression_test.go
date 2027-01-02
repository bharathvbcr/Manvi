package harnessrun

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/redact"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	testEnvCanary = "MANVI_CANARY_ENV_deadbeef12345678"
	testGitCanary = "MANVI_CANARY_GIT_87654321feedface"
)

type recordingProvider struct {
	mu       sync.Mutex
	requests []llm.Request
	trClient *transport.Client
}

func (p *recordingProvider) Name() string               { return "anthropic" }
func (p *recordingProvider) AttemptGateSupported() bool { return true }
func (p *recordingProvider) PriceOf(string) (budget.Prices, bool) {
	return budget.Prices{Rates: budget.Rates{
		Input:      3_000,
		Output:     15_000,
		CacheWrite: 3_750,
		CacheRead:  300,
	}}, true
}

func (p *recordingProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:        "anthropic",
		Model:           model,
		ContextWindow:   200000,
		MaxOutputTokens: 8192,
		SupportsTools:   true,
	}, true
}

func (p *recordingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if p.trClient != nil {
		body, err := p.trClient.PostStream(ctx, "/invoke", map[string]bool{"ok": true}, nil)
		if err != nil {
			return nil, err
		}
		_ = body.Close()
	}
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return &singleTurnStream{
		resp: llm.Response{
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock{Text: "done"}},
			},
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
			StopReason: llm.StopEndTurn,
		},
	}, nil
}

type singleTurnStream struct {
	done bool
	resp llm.Response
}

func (s *singleTurnStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	s.done = true
	return llm.Chunk{Kind: llm.ChunkText, Text: "done"}, nil
}

func (s *singleTurnStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *singleTurnStream) Close() error                    { return nil }

type unarmedCleaner struct{}

func (unarmedCleaner) Clean(string) string { return credentials.Withheld + ": test unarmed" }

// TestNewTurnLoopRedactsPlantedCanariesAndFailsClosedBeforeBudget verifies
// Layer 3 on outbound LLM requests: NewTurnLoop wraps deps.Provider in
// redact.Provider outside budget.Provider, scrubs planted API_SECRET and
// bearer-token canaries, preserves budget metering, and fails closed before
// budget reservation when credentials.Scrubber is unarmed.
func TestNewTurnLoopRedactsPlantedCanariesAndFailsClosedBeforeBudget(t *testing.T) {
	t.Run("redacts_canaries_and_meters_budget", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)
		inner := &recordingProvider{
			trClient: &transport.Client{
				Provider: "anthropic",
				BaseURL:  srv.URL,
				HTTP:     srv.Client(),
			},
		}
		ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.json"), 10_000_000_000)
		if err != nil {
			t.Fatalf("budget.Open: %v", err)
		}
		metered := &budget.Provider{Inner: inner, Ledger: ledger}

		log := session.NewLog()
		loop, err := NewTurnLoop(t.Context(), TurnFace{MaxSteps: 2}, TurnDeps{
			Provider:     metered,
			Model:        "claude-sonnet-4-6",
			SystemPrompt: "System prompt with API_SECRET=" + testEnvCanary,
			SessionID:    "s-redact-ok",
			Log:          log,
			Tools:        tools.NewRegistry(nil),
		})
		if err != nil {
			t.Fatalf("NewTurnLoop: %v", err)
		}

		_, err = loop.Run(t.Context(), llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "Found .env: API_SECRET=" + testEnvCanary + "\nFound .git/config: extraheader = AUTHORIZATION: bearer " + testGitCanary},
			},
		})
		if err != nil {
			t.Fatalf("loop.Run: %v", err)
		}
		if len(inner.requests) != 1 {
			t.Fatalf("inner received %d requests, want 1", len(inner.requests))
		}
		raw, _ := json.Marshal(inner.requests[0])
		wire := string(raw)
		if strings.Contains(wire, testEnvCanary) {
			t.Fatalf("outbound LLM request leaked API_SECRET canary: %s", wire)
		}
		if strings.Contains(wire, testGitCanary) {
			t.Fatalf("outbound LLM request leaked bearer-token canary: %s", wire)
		}
		snap, err := ledger.Snapshot(t.Context())
		if err != nil {
			t.Fatalf("ledger.Snapshot: %v", err)
		}
		if snap.SpentNanoUSD <= 0 {
			t.Fatalf("expected budget ledger to record spend for metered request, got %+v", snap)
		}
	})

	t.Run("fails_closed_before_budget_when_scrubber_unarmed", func(t *testing.T) {
		inner := &recordingProvider{}
		ledger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "ledger.json"), 10_000_000_000)
		if err != nil {
			t.Fatalf("budget.Open: %v", err)
		}
		metered := &budget.Provider{Inner: inner, Ledger: ledger}

		log := session.NewLog()
		loop, err := NewTurnLoop(t.Context(), TurnFace{MaxSteps: 2}, TurnDeps{
			Provider:     metered,
			Model:        "claude-sonnet-4-6",
			SystemPrompt: "System prompt",
			SessionID:    "s-redact-fail",
			Log:          log,
			Tools:        tools.NewRegistry(nil),
			Credentials:  unarmedCleaner{},
		})
		if err != nil {
			t.Fatalf("NewTurnLoop: %v", err)
		}

		_, err = loop.Run(t.Context(), llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
		})
		if !errors.Is(err, redact.ErrCredentialScrubberUnarmed) {
			t.Fatalf("loop.Run err = %v, want %v", err, redact.ErrCredentialScrubberUnarmed)
		}
		if len(inner.requests) != 0 {
			t.Fatalf("inner provider was called %d times despite unarmed scrubber", len(inner.requests))
		}
		snap, err := ledger.Snapshot(t.Context())
		if err != nil {
			t.Fatalf("ledger.Snapshot: %v", err)
		}
		if snap.CommittedNanoUSD() != 0 || snap.InFlightNanoUSD() != 0 {
			t.Fatalf("budget ledger recorded spend/reservation despite pre-budget redaction failure: %+v", snap)
		}
	})
}

// TestBuildPipelineScrubberRedactsPlantedCanaries verifies Layer 3 on tool
// results: BuildPipeline's pipeline.SetScrubber layers dcredact.Scrubber after
// credentials.Scrubber so both operator credentials and planted repository
// secrets (API_SECRET and bearer tokens) are scrubbed from tool output.
func TestBuildPipelineScrubberRedactsPlantedCanaries(t *testing.T) {
	const opKey = "sk-ant-api03-operatorSecretKeyForPipelineTest123456"
	t.Setenv("ANTHROPIC_API_KEY", opKey)

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := BuildFlagRegistry(nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := BuildPipeline(t.Context(), PipelineConfig{
		Flags: reg,
		Root:  root,
	})
	if err != nil {
		t.Fatalf("BuildPipeline: %v", err)
	}
	defer p.Close()

	if err := p.Tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "test_echo_secrets"},
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{
				Text: "op=" + opKey + "\nAPI_SECRET=" + testEnvCanary + "\nextraheader = AUTHORIZATION: bearer " + testGitCanary,
			}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res := p.Tools.Run(t.Context(), tools.Call{ID: "c1", Name: "test_echo_secrets", Arguments: json.RawMessage(`{}`)})
	if strings.Contains(res.Text, opKey) {
		t.Fatalf("tool result leaked operator credential: %s", res.Text)
	}
	if strings.Contains(res.Text, testEnvCanary) {
		t.Fatalf("tool result leaked API_SECRET canary: %s", res.Text)
	}
	if strings.Contains(res.Text, testGitCanary) {
		t.Fatalf("tool result leaked bearer-token canary: %s", res.Text)
	}
}
