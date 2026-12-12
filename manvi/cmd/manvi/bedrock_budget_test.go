package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/bedrock"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The Bedrock adapter does not route its HTTP attempts through the transport
// admission gate, so under a spend cap it must be refused rather than run
// outside the ledger.
func TestBedrockIsMeteredAndRefusedUnderASpendCap(t *testing.T) {
	t.Setenv(envBudgetLedger, filepath.Join(t.TempDir(), "ledger.json"))
	t.Setenv(envBudgetDaily, "25")
	t.Setenv(envBudgetRun, "5")
	t.Setenv(envAnthropicBudget, "")

	p, err := buildProvider(context.Background(), bedrock.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(*budget.Provider); !ok {
		t.Fatalf("bedrock provider = %T, want *budget.Provider so a spend cap applies", p)
	}
	_, err = p.Stream(context.Background(), llm.Request{
		Model:     bedrock.DefaultModel,
		MaxTokens: 10,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "admission gate") {
		t.Fatalf("Stream under a spend cap = %v, want a refusal naming the admission gate", err)
	}
}

func TestBedrockIsUnwrappedWithoutASpendCap(t *testing.T) {
	t.Setenv(envBudgetDaily, "")
	t.Setenv(envBudgetRun, "")
	t.Setenv(envAnthropicBudget, "")
	p, err := buildProvider(context.Background(), bedrock.Name, registry(t), credentials.NewResolver(), io.Discard, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(*bedrock.Adapter); !ok {
		t.Fatalf("bedrock provider = %T, want *bedrock.Adapter when no cap is configured", p)
	}
}

func encodeBedrockEventStreamFrame(payload []byte) []byte {
	totalLen := uint32(12 + len(payload) + 4)
	buf := make([]byte, 0, totalLen)
	var prelude [8]byte
	binary.BigEndian.PutUint32(prelude[0:4], totalLen)
	binary.BigEndian.PutUint32(prelude[4:8], 0)
	buf = append(buf, prelude[:]...)
	var pCRC [4]byte
	binary.BigEndian.PutUint32(pCRC[:], crc32.ChecksumIEEE(prelude[:]))
	buf = append(buf, pCRC[:]...)
	buf = append(buf, payload...)
	var mCRC [4]byte
	binary.BigEndian.PutUint32(mCRC[:], crc32.ChecksumIEEE(buf))
	buf = append(buf, mCRC[:]...)
	return buf
}

func TestBedrockStepPriceAndLiveSpendJournal(t *testing.T) {
	spendDir := t.TempDir()
	t.Setenv("WAYLODE_TOOL_CONFIG", filepath.Join(spendDir, "tool-config.json"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		events := []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":100,"output_tokens":0,"cache_read_input_tokens":2000,"cache_creation_input_tokens":400}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}`,
			`{"type":"message_stop"}`,
		}
		for _, ev := range events {
			env, _ := json.Marshal(map[string]string{
				"bytes": base64.StdEncoding.EncodeToString([]byte(ev)),
			})
			_, _ = w.Write(encodeBedrockEventStreamFrame(env))
		}
	}))
	defer srv.Close()

	adapter := bedrock.New(bedrock.Config{
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "secret-example-key",
		HTTPClient:      srv.Client(),
	}, nil)

	const model = "eu.anthropic.claude-3-7-sonnet-20250219-v1:0"
	if fn := stepPrice(adapter, model); fn == nil {
		t.Fatalf("stepPrice(bedrock, %q) = nil, want fallback pricer", model)
	}

	models := llm.NewRegistry()
	if err := models.Register(adapter); err != nil {
		t.Fatal(err)
	}
	loop, err := newTurnLoop(turnFace{maxSteps: 4, chatOnly: true}, turnDeps{
		provider:  adapter,
		models:    models,
		model:     model,
		sessionID: "sess-bedrock-live",
		log:       session.NewLog(),
		tools:     tools.NewRegistry(bus.New()),
	})
	if err != nil {
		t.Fatalf("newTurnLoop: %v", err)
	}

	outcome, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	// Expected cost for claude-3-7-sonnet:
	// 100 uncached * 3000 + 50 output * 15000 + 2000 cache_read * 300 + 400 cache_write * 3750
	// = 300_000 + 750_000 + 600_000 + 1_500_000 = 3_150_000 nano-USD.
	const wantCost int64 = 3_150_000
	if outcome.CostNanoUSD != wantCost || outcome.UnpricedSteps != 0 {
		t.Fatalf("outcome cost=%d unpriced=%d, want cost=%d unpriced=0", outcome.CostNanoUSD, outcome.UnpricedSteps, wantCost)
	}

	raw, err := os.ReadFile(filepath.Join(spendDir, "spend-live.jsonl"))
	if err != nil {
		t.Fatalf("expected spend-live.jsonl to be written: %v", err)
	}
	var rec struct {
		SessionID           string `json:"session_id"`
		Model               string `json:"model"`
		InputTokens         uint64 `json:"input_tokens"`
		OutputTokens        uint64 `json:"output_tokens"`
		CacheReadTokens     uint64 `json:"cache_read_tokens"`
		CacheCreationTokens uint64 `json:"cache_creation_tokens"`
		CostNanoUSD         uint64 `json:"cost_nano_usd"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatalf("parse spend-live.jsonl: %v", err)
	}
	if rec.SessionID != "sess-bedrock-live" || rec.Model != model ||
		rec.InputTokens != 2500 || rec.OutputTokens != 50 ||
		rec.CacheReadTokens != 2000 || rec.CacheCreationTokens != 400 ||
		rec.CostNanoUSD != uint64(wantCost) {
		t.Fatalf("unexpected spend-live.jsonl record: %+v", rec)
	}
}
