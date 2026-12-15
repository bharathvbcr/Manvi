package serve

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
)

type stubReviewStream struct {
	text  string
	usage llm.Usage
	step  int
}

func (s *stubReviewStream) Next() (llm.Chunk, error) {
	switch s.step {
	case 0:
		s.step++
		return llm.Chunk{Kind: llm.ChunkText, Text: s.text}, nil
	case 1:
		s.step++
		return llm.Chunk{Kind: llm.ChunkDone}, nil
	default:
		return llm.Chunk{}, io.EOF
	}
}

func (s *stubReviewStream) Response() (llm.Response, error) {
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: s.text}},
		},
		StopReason: llm.StopEndTurn,
		Usage:      s.usage,
	}, nil
}

func (s *stubReviewStream) Close() error { return nil }

type stubBYOKProvider struct {
	name  string
	model string
	reply string
	mu    sync.Mutex
	reqs  []llm.Request
}

func (p *stubBYOKProvider) Name() string { return p.name }

func (p *stubBYOKProvider) Capability(_ string) (llm.Capability, bool) {
	return llm.Capability{
		ContextWindow:   200_000,
		MaxOutputTokens: 8192,
	}, true
}

func (p *stubBYOKProvider) Stream(_ context.Context, req llm.Request) (llm.Stream, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return &stubReviewStream{
		text: p.reply,
		usage: llm.Usage{
			InputTokens:  120,
			OutputTokens: 40,
			ServiceTier:  req.ServiceTier,
		},
	}, nil
}

func TestPRReviewWithConfiguredAnthropicProvider(t *testing.T) {
	repo, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	reply := `{"summary":"looks good with one finding","findings":[{"id":"f1","severity":"major","path":"a.go","line":3,"quote":"func A() int { return 10 }","summary":"Check magic number 10"}]}`
	replyJSON, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu         sync.Mutex
		seenModels []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seenModels = append(seenModels, body.Model)
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		events := []string{
			`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":120,"output_tokens":0}}}` + "\n\n",
			`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n",
			fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", string(replyJSON)),
			`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}` + "\n\n",
			`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":40}}` + "\n\n",
			`event: message_stop` + "\n" + `data: {"type":"message_stop"}` + "\n\n",
		}
		for _, ev := range events {
			_, _ = io.WriteString(w, ev)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	adapter := anthropic.New(srv.URL, func() (credentials.Secret, error) {
		return credentials.NewSecret("sk-ant-test-key", "test"), nil
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return adapter, "claude-sonnet-5-5", nil
			},
		},
		noGateRigor: true,
	}

	params := PRReviewParams{
		CheckoutPath: repo,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 5_000_000_000, // $5.00 ceiling covers default output allowance reservation
		},
	}
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	out, rpcErr := mod.handleReviewPR(t.Context(), raw)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR failed: %+v", rpcErr)
	}
	res, ok := out.(PRReviewResult)
	if !ok {
		t.Fatalf("unexpected result type %T", out)
	}
	if !res.OK {
		t.Fatalf("expected OK=true, got false (summary=%q, reviewers=%+v)", res.Summary, res.ReviewRecord.Reviewers)
	}
	if res.Budget.InferenceTier != llm.ServiceTierDefault {
		t.Fatalf("InferenceTier = %q, want %q", res.Budget.InferenceTier, llm.ServiceTierDefault)
	}
	if res.Budget.SettledNanoUSD <= 0 {
		t.Fatalf("expected positive SettledNanoUSD for metered Anthropic provider, got %d", res.Budget.SettledNanoUSD)
	}
	if len(res.Comments) != 1 || res.Comments[0].Path != "a.go" || res.Comments[0].Line != 3 {
		t.Fatalf("unexpected anchored comments: %+v", res.Comments)
	}
	pub, err := base64.StdEncoding.DecodeString(res.SigningPublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("invalid signing public key: %v", err)
	}
	if res.Attestation == nil || res.PRGate == nil {
		t.Fatalf("expected attestation and pr_gate to be populated")
	}
	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, ed25519.PublicKey(pub)); err != nil {
		t.Fatalf("VerifyPRReviewAttestation failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenModels) != 2 {
		t.Fatalf("expected 2 reviewer calls, got %d", len(seenModels))
	}
	for _, m := range seenModels {
		if m != "claude-sonnet-5-5" {
			t.Errorf("request model = %q, want claude-sonnet-5-5", m)
		}
	}
}

func TestPRReviewWithConfiguredLocalLoopbackProvider(t *testing.T) {
	repo, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	reply := `{"summary":"local review passed","findings":[]}`
	prov := &stubBYOKProvider{
		name:  "local",
		model: "qwen2.5-coder:32b",
		reply: reply,
	}

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return prov, "qwen2.5-coder:32b", nil
			},
		},
		noGateRigor: true,
	}

	// Unbudgeted requests are still rejected even on a local provider.
	zeroParams, _ := json.Marshal(PRReviewParams{
		CheckoutPath: repo,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 0,
		},
	})
	if _, rpcErr := mod.handleReviewPR(t.Context(), zeroParams); rpcErr == nil || !strings.Contains(rpcErr.Message, "positive") {
		t.Fatalf("expected positive budget error for local provider, got %+v", rpcErr)
	}

	params, _ := json.Marshal(PRReviewParams{
		CheckoutPath: repo,
		BaseSHA:      baseSHA,
		HeadSHA:      head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 100_000_000,
		},
	})
	out, rpcErr := mod.handleReviewPR(t.Context(), params)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR (local) failed: %+v", rpcErr)
	}
	res := out.(PRReviewResult)
	if !res.OK {
		t.Fatalf("expected OK=true, got false")
	}
	if res.Budget.SettledNanoUSD != 0 {
		t.Fatalf("expected 0 settled spend for local provider, got %d", res.Budget.SettledNanoUSD)
	}
	if res.Redaction == "" {
		t.Fatalf("expected egress redaction layer to be reported")
	}
	pub, err := base64.StdEncoding.DecodeString(res.SigningPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyPRReviewAttestation(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, ed25519.PublicKey(pub)); err != nil {
		t.Fatalf("VerifyPRReviewAttestation failed: %v", err)
	}
}
