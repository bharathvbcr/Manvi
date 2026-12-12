package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// pricedStubProvider is a minimal llm.Provider + budget.Pricer for testing
// session ID propagation and per-session spend breaker accumulation across
// parent turns and sub-agents.
type pricedStubProvider struct {
	usage llm.Usage
	price budget.Prices
}

func (p *pricedStubProvider) Name() string { return "stub" }

func (p *pricedStubProvider) Capability(model string) (llm.Capability, bool) {
	return llm.Capability{
		Provider:          "stub",
		Model:             model,
		ContextWindow:     200000,
		MaxOutputTokens:   8192,
		SupportsTools:     true,
		SupportsStreaming: true,
	}, true
}

func (p *pricedStubProvider) PriceOf(string) (budget.Prices, bool) {
	return p.price, true
}

func (p *pricedStubProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return &stubSingleStream{usage: p.usage}, nil
}

type stubSingleStream struct {
	done  bool
	usage llm.Usage
}

func (s *stubSingleStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	s.done = true
	return llm.Chunk{Kind: llm.ChunkText, Text: "ok"}, nil
}

func (s *stubSingleStream) Response() (llm.Response, error) {
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
		},
		StopReason: llm.StopEndTurn,
		Usage:      s.usage,
	}, nil
}

func (s *stubSingleStream) Close() error { return nil }

func TestMultiTurnAndSubAgentSessionSpendBreaker(t *testing.T) {
	configDir := t.TempDir()
	toolConfig := filepath.Join(configDir, "tools.json")
	t.Setenv("WAYLODE_TOOL_CONFIG", toolConfig)
	t.Setenv("WAYLODE_SESSION_ID", "")
	t.Setenv("MANVI_SESSION_ID", "")

	// Configure a $0.05 per-session cap and $25 daily cap.
	breakers := `{"enabled":true,"daily_cap_usd":25.0,"session_cap_usd":0.05}`
	if err := os.WriteFile(filepath.Join(configDir, "spend-breakers.json"), []byte(breakers), 0o600); err != nil {
		t.Fatalf("write spend-breakers.json: %v", err)
	}

	// Each turn spends 10,000 input tokens at 3000 nano-USD/tok = $0.03.
	// Turn 1 ($0.03) + Sub-agent ($0.03) = $0.06 >= $0.05 -> Turn 2 must trip ErrSpendBreakerTripped.
	prov := &pricedStubProvider{
		usage: llm.Usage{InputTokens: 10_000, OutputTokens: 0},
		price: budget.Prices{
			Rates: budget.Rates{Input: 3000, Output: 15000, CacheWrite: 3750, CacheRead: 300},
		},
	}
	models := llm.NewRegistry()
	if err := models.Register(prov); err != nil {
		t.Fatalf("register provider: %v", err)
	}

	const sharedSessionID = "sess-multi-turn-cap-test"
	parentLog := session.NewLog()
	reg := tools.NewRegistry(bus.New())

	// Turn 1 (parent face: CLI / TUI / ACP all use newTurnLoop with turnDeps.sessionID).
	loop1, err := newTurnLoop(turnFace{maxSteps: 4}, turnDeps{
		provider:  prov,
		models:    models,
		model:     "stub-model",
		sessionID: sharedSessionID,
		log:       parentLog,
		tools:     reg,
	})
	if err != nil {
		t.Fatalf("newTurnLoop turn 1: %v", err)
	}
	if _, err := loop1.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 1"}},
	}); err != nil {
		t.Fatalf("turn 1 failed unexpectedly: %v", err)
	}

	// Sub-agent turn inheriting parent sessionID via subAgentConfig.
	runner := &subAgentRunner{}
	runner.attach(subAgentConfig{
		provider:  prov,
		models:    models,
		model:     "stub-model",
		registry:  reg,
		sessionID: sharedSessionID,
	})
	subRes, err := runner.RunSubAgent(context.Background(), devcouncil.SubAgentRequest{
		Label:  "child-1",
		Prompt: "help with task",
	})
	if err != nil {
		t.Fatalf("sub-agent failed unexpectedly: %v", err)
	}
	if subRes.Steps == 0 {
		t.Fatalf("expected sub-agent to execute at least 1 step, got %+v", subRes)
	}

	// Verify spend-live.jsonl recorded both parent and child under sharedSessionID.
	journalRaw, err := os.ReadFile(filepath.Join(configDir, "spend-live.jsonl"))
	if err != nil {
		t.Fatalf("read spend-live.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(journalRaw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 spend-live.jsonl entries, got %d: %s", len(lines), string(journalRaw))
	}
	for i, line := range lines {
		var ev struct {
			SessionID   string `json:"session_id"`
			CostNanoUSD uint64 `json:"cost_nano_usd"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal line %d: %v", i, err)
		}
		if ev.SessionID != sharedSessionID {
			t.Fatalf("line %d session_id = %q, want %q", i, ev.SessionID, sharedSessionID)
		}
		if ev.CostNanoUSD != 30_000_000 {
			t.Fatalf("line %d cost_nano_usd = %d, want 30000000", i, ev.CostNanoUSD)
		}
	}

	// Turn 2 on the same session must trip ErrSpendBreakerTripped ($0.06 >= $0.05).
	loop2, err := newTurnLoop(turnFace{maxSteps: 4}, turnDeps{
		provider:  prov,
		models:    models,
		model:     "stub-model",
		sessionID: sharedSessionID,
		log:       parentLog,
		tools:     reg,
	})
	if err != nil {
		t.Fatalf("newTurnLoop turn 2: %v", err)
	}
	_, err = loop2.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "turn 2"}},
	})
	if !errors.Is(err, agent.ErrSpendBreakerTripped) {
		t.Fatalf("turn 2 error = %v, want ErrSpendBreakerTripped", err)
	}
}

func TestBedrockBudgetCapAndSpendLiveJournal(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("WAYLODE_TOOL_CONFIG", filepath.Join(configDir, "tools.json"))
	t.Setenv("MANVI_BUDGET_DAILY_USD", "10.00")
	t.Setenv("MANVI_BUDGET_LEDGER", filepath.Join(t.TempDir(), "ledger.json"))
	t.Setenv("WAYLODE_BUDGET_SOCKET", "")

	// Disable Waylode spend breaker tripping while keeping spend-live.jsonl recording active.
	breakers := `{"enabled":true,"daily_cap_usd":25.0,"session_cap_usd":5.0}`
	if err := os.WriteFile(filepath.Join(configDir, "spend-breakers.json"), []byte(breakers), 0o600); err != nil {
		t.Fatalf("write spend-breakers.json: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		_, _ = w.Write(encodeTestConverseEvent(t, "messageStart", map[string]any{"role": "assistant"}))
		_, _ = w.Write(encodeTestConverseEvent(t, "contentBlockDelta", map[string]any{
			"contentBlockIndex": 0,
			"delta":             map[string]any{"text": "Bedrock OK"},
		}))
		_, _ = w.Write(encodeTestConverseEvent(t, "messageStop", map[string]any{"stopReason": "end_turn"}))
		_, _ = w.Write(encodeTestConverseEvent(t, "metadata", map[string]any{
			"usage": map[string]any{
				"inputTokens":           100,
				"outputTokens":          50,
				"totalTokens":           150,
				"cacheReadInputTokens":  500,
				"cacheWriteInputTokens": 200,
			},
		}))
	}))
	defer srv.Close()

	rawBedrock := bedrock.New(bedrock.Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
		Now:             func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) },
	}, nil)

	metered, err := meterHostedProvider(context.Background(), rawBedrock)
	if err != nil {
		t.Fatalf("meterHostedProvider: %v", err)
	}
	if _, ok := metered.(*budget.Provider); !ok {
		t.Fatalf("expected *budget.Provider when MANVI_BUDGET_DAILY_USD is set, got %T", metered)
	}

	models := llm.NewRegistry()
	if err := models.Register(metered); err != nil {
		t.Fatalf("register metered bedrock: %v", err)
	}

	const model = "us.anthropic.claude-3-7-sonnet-20250219-v1:0"
	const sid = "sess-bedrock-metered"
	loop, err := newTurnLoop(turnFace{maxSteps: 4}, turnDeps{
		provider:  metered,
		models:    models,
		model:     model,
		sessionID: sid,
		log:       session.NewLog(),
		tools:     tools.NewRegistry(bus.New()),
	})
	if err != nil {
		t.Fatalf("newTurnLoop: %v", err)
	}

	outcome, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hello bedrock"}},
	})
	if err != nil {
		t.Fatalf("Bedrock metered turn failed: %v", err)
	}
	if outcome.UnpricedSteps != 0 {
		t.Fatalf("UnpricedSteps = %d, want 0", outcome.UnpricedSteps)
	}
	// Expected cost: 100*3000 + 500*300 + 200*3750 + 50*15000 = 300000 + 150000 + 750000 + 750000 = 1950000 nano-USD
	if outcome.CostNanoUSD != 1_950_000 {
		t.Fatalf("CostNanoUSD = %d, want 1950000", outcome.CostNanoUSD)
	}
	if outcome.Usage.CacheReadTokens != 500 || outcome.Usage.CacheWriteTokens != 200 {
		t.Fatalf("unexpected cache tokens: %+v", outcome.Usage)
	}

	journalRaw, err := os.ReadFile(filepath.Join(configDir, "spend-live.jsonl"))
	if err != nil {
		t.Fatalf("read spend-live.jsonl: %v", err)
	}
	var ev struct {
		SessionID           string `json:"session_id"`
		Model               string `json:"model"`
		InputTokens         uint64 `json:"input_tokens"`
		OutputTokens        uint64 `json:"output_tokens"`
		CacheReadTokens     uint64 `json:"cache_read_tokens"`
		CacheCreationTokens uint64 `json:"cache_creation_tokens"`
		CostNanoUSD         uint64 `json:"cost_nano_usd"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(journalRaw))), &ev); err != nil {
		t.Fatalf("unmarshal spend-live.jsonl: %v", err)
	}
	if ev.SessionID != sid || ev.Model != model || ev.CostNanoUSD != 1_950_000 {
		t.Fatalf("unexpected spend-live.jsonl entry: %+v", ev)
	}
	if ev.CacheReadTokens != 500 || ev.CacheCreationTokens != 200 {
		t.Fatalf("unexpected spend-live.jsonl cache tokens: %+v", ev)
	}
}

// encodeTestConverseEvent encodes a valid AWS Bedrock ConverseStream EventStream frame.
func encodeTestConverseEvent(t *testing.T, eventType string, payload any) []byte {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal converse event %s: %v", eventType, err)
	}
	msg := eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":message-type", Value: eventstream.StringValue("event")},
			{Name: ":event-type", Value: eventstream.StringValue(eventType)},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
		},
		Payload: raw,
	}
	var buf bytes.Buffer
	if err := eventstream.NewEncoder().Encode(&buf, msg); err != nil {
		t.Fatalf("encode converse event %s: %v", eventType, err)
	}
	return buf.Bytes()
}
