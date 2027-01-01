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
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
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
	// baseURL is what BaseURL reports; a local provider is accepted only on
	// loopback. Empty means http://127.0.0.1:11434/v1.
	baseURL string
	// window is the context window Capability reports; zero means 200k, and
	// a negative value reports none.
	window int
	mu     sync.Mutex
	reqs   []llm.Request
}

func (p *stubBYOKProvider) Name() string { return p.name }

func (p *stubBYOKProvider) BaseURL() string {
	if p.baseURL == "" {
		return "http://127.0.0.1:11434/v1"
	}
	return p.baseURL
}

func (p *stubBYOKProvider) Capability(_ string) (llm.Capability, bool) {
	window := p.window
	switch {
	case window == 0:
		window = 200_000
	case window < 0:
		window = 0
	}
	return llm.Capability{
		ContextWindow:   window,
		MaxOutputTokens: 8192,
	}, true
}

func (p *stubBYOKProvider) requests() []llm.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]llm.Request(nil), p.reqs...)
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

	srv, seen := newAnthropicReviewServer(t, string(replyJSON))

	adapter := anthropic.New(srv.URL, func() (credentials.Secret, error) {
		return credentials.NewSecret("sk-ant-test-key", "test"), nil
	})

	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewProvider: func(_ context.Context) (llm.Provider, string, error) {
				return adapter, "claude-sonnet-5-5", nil
			},
			AllowBuiltinRedaction: true,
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
		EgressConsent: &PRReviewEgressConsent{Approved: true},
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
	if err := VerifyPRReviewAttestationWithOptions(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, ed25519.PublicKey(pub), PRReviewAttestationVerifyOptions{AllowEphemeralKey: true}); err != nil {
		t.Fatalf("VerifyPRReviewAttestationWithOptions failed: %v", err)
	}
	seenModels := seen()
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
		EgressConsent: &PRReviewEgressConsent{Approved: true},
		CheckoutPath:  repo,
		BaseSHA:       baseSHA,
		HeadSHA:       head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{
			MaxSpendNanoUSD: 0,
		},
	})
	if _, rpcErr := mod.handleReviewPR(t.Context(), zeroParams); rpcErr == nil || !strings.Contains(rpcErr.Message, "positive") {
		t.Fatalf("expected positive budget error for local provider, got %+v", rpcErr)
	}

	params, _ := json.Marshal(PRReviewParams{
		EgressConsent: &PRReviewEgressConsent{Approved: true},
		CheckoutPath:  repo,
		BaseSHA:       baseSHA,
		HeadSHA:       head1SHA,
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
	if err := VerifyPRReviewAttestationWithOptions(*res.Attestation, res.ReviewRecord.Signature, *res.PRGate, ed25519.PublicKey(pub), PRReviewAttestationVerifyOptions{AllowEphemeralKey: true}); err != nil {
		t.Fatalf("VerifyPRReviewAttestationWithOptions failed: %v", err)
	}
}

// newAnthropicReviewServer is an Anthropic Messages endpoint that answers
// every request with replyJSON (a JSON string literal) as its text, and
// reports the models it was asked for.
func newAnthropicReviewServer(t *testing.T, replyJSON string) (*httptest.Server, func() []string) {
	t.Helper()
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
			fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", replyJSON),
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
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seenModels...)
	}
}

func prReviewTestParams(t *testing.T, maxSpend int64) json.RawMessage {
	t.Helper()
	repo, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	raw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repo,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: maxSpend},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestPRReviewRefusesAProviderOutsideTheAllowlist: a selection the factory
// refuses, and a provider that is not bedrock, anthropic or local, are both
// E_BAD_REQUEST, and nothing is sent.
func TestPRReviewRefusesAProviderOutsideTheAllowlist(t *testing.T) {
	params := prReviewTestParams(t, 100_000_000)
	refused := &PRReviewModule{Deps: PRReviewDeps{NewProvider: func(context.Context) (llm.Provider, string, error) {
		return nil, "", fmt.Errorf("MANVI_PR_REVIEW_PROVIDER=%q: %w", "xai", ErrPRReviewProviderNotAllowed)
	}}, noGateRigor: true}
	if _, rpcErr := refused.handleReviewPR(t.Context(), params); rpcErr == nil || rpcErr.Code != ErrBadRequest {
		t.Fatalf("refused selection: got %+v, want E_BAD_REQUEST", rpcErr)
	}
	for _, name := range []string{"xai", "gemini", "labs-vm"} {
		prov := &stubBYOKProvider{name: name, reply: `{"summary":"x","findings":[]}`}
		mod := &PRReviewModule{Deps: PRReviewDeps{NewProvider: func(context.Context) (llm.Provider, string, error) {
			return prov, "some-model", nil
		}}, noGateRigor: true}
		if _, rpcErr := mod.handleReviewPR(t.Context(), params); rpcErr == nil || rpcErr.Code != ErrBadRequest {
			t.Fatalf("provider %q: got %+v, want E_BAD_REQUEST", name, rpcErr)
		}
		if n := len(prov.requests()); n != 0 {
			t.Fatalf("provider %q was sent %d request(s)", name, n)
		}
	}
}

// TestPRReviewRefusesALocalProviderOffLoopback: "local" is a name, not a
// place; only a base URL on 127.0.0.0/8, ::1 or localhost is accepted.
func TestPRReviewRefusesALocalProviderOffLoopback(t *testing.T) {
	params := prReviewTestParams(t, 100_000_000)
	for _, base := range []string{
		"http://198.51.100.7:8000/v1",
		"http://0.0.0.0:11434/v1",
		"http://localhost.example.com:11434/v1",
		"http://10.0.0.5:11434/v1",
		"http://[fe80::1]:11434/v1",
		"not a url",
	} {
		prov := &stubBYOKProvider{name: "local", reply: `{"summary":"x","findings":[]}`, baseURL: base}
		mod := &PRReviewModule{Deps: PRReviewDeps{NewProvider: func(context.Context) (llm.Provider, string, error) {
			return prov, "qwen", nil
		}}, noGateRigor: true}
		if _, rpcErr := mod.handleReviewPR(t.Context(), params); rpcErr == nil || rpcErr.Code != ErrBadRequest {
			t.Fatalf("local at %q: got %+v, want E_BAD_REQUEST", base, rpcErr)
		}
		if n := len(prov.requests()); n != 0 {
			t.Fatalf("local at %q was sent %d request(s)", base, n)
		}
	}
	for _, base := range []string{"http://127.0.0.1:11434/v1", "http://127.8.9.10:8080", "http://[::1]:11434/v1", "http://LOCALHOST.:11434/v1"} {
		if err := checkPRReviewLoopbackURL(base); err != nil {
			t.Fatalf("checkPRReviewLoopbackURL(%q) = %v, want accepted", base, err)
		}
	}
}

// recordingAuthorizer counts the reservations an outer authority is asked for.
type recordingAuthorizer struct {
	budget.Authorizer
	mu       sync.Mutex
	reserved int
	settled  int
}

func (r *recordingAuthorizer) Reserve(ctx context.Context, req budget.ReserveRequest) (uint64, error) {
	r.mu.Lock()
	r.reserved++
	r.mu.Unlock()
	return r.Authorizer.Reserve(ctx, req)
}

func (r *recordingAuthorizer) TransportResult(ctx context.Context, id uint64, res transport.AttemptResult, refund bool) error {
	return r.Authorizer.TransportResult(ctx, id, res, refund)
}

func (r *recordingAuthorizer) Settle(ctx context.Context, req budget.SettleRequest) (int64, error) {
	r.mu.Lock()
	r.settled++
	r.mu.Unlock()
	return r.Authorizer.Settle(ctx, req)
}

// TestPRReviewKeepsTheOuterBudgetAuthority: a provider that arrives metered
// (the process's spend caps, or the host's brokered budget) stays metered by
// that authority; the review's own envelope is added inside it, not swapped
// for it. Stripping the wrapper let every reviewer call bypass the authority
// #470/#472 made fail closed.
func TestPRReviewKeepsTheOuterBudgetAuthority(t *testing.T) {
	reply, _ := json.Marshal(`{"summary":"ok","findings":[]}`)
	srv, _ := newAnthropicReviewServer(t, string(reply))
	adapter := anthropic.New(srv.URL, func() (credentials.Secret, error) {
		return credentials.NewSecret("sk-ant-test-key", "test"), nil
	})
	outerLedger, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "outer.json"), 50_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	outer := &recordingAuthorizer{Authorizer: outerLedger}
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewProvider: func(context.Context) (llm.Provider, string, error) {
			return &budget.Provider{Inner: adapter, Authorizer: outer}, "claude-sonnet-5-5", nil
		},
		AllowBuiltinRedaction: true,
	}, noGateRigor: true}
	out, rpcErr := mod.handleReviewPR(t.Context(), prReviewTestParams(t, 5_000_000_000))
	if rpcErr != nil {
		t.Fatalf("handleReviewPR: %+v", rpcErr)
	}
	res := out.(PRReviewResult)
	outer.mu.Lock()
	reserved, settled := outer.reserved, outer.settled
	outer.mu.Unlock()
	if reserved < 2 || settled < 2 {
		t.Fatalf("outer authority saw %d reservation(s) and %d settlement(s) for two reviewers, want at least 2 of each", reserved, settled)
	}
	if res.Budget.SettledNanoUSD <= 0 {
		t.Fatalf("the review's own envelope settled %d, want positive", res.Budget.SettledNanoUSD)
	}
	if res.Provider == nil || res.Provider.Name != "anthropic" || res.Provider.EndpointClass != PRReviewEndpointAnthropicAPI {
		t.Fatalf("provider = %+v, want anthropic / %s", res.Provider, PRReviewEndpointAnthropicAPI)
	}

	// An outer authority that refuses refuses the review's calls too.
	refusing, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "tight.json"), 1)
	if err != nil {
		t.Fatal(err)
	}
	mod = &PRReviewModule{Deps: PRReviewDeps{
		NewProvider: func(context.Context) (llm.Provider, string, error) {
			return &budget.Provider{Inner: adapter, Ledger: refusing}, "claude-sonnet-5-5", nil
		},
		AllowBuiltinRedaction: true,
	}, noGateRigor: true}
	out, rpcErr = mod.handleReviewPR(t.Context(), prReviewTestParams(t, 5_000_000_000))
	if rpcErr == nil && out.(PRReviewResult).OK {
		t.Fatal("a review ran to OK under an outer authority with a 1 nano-USD ceiling")
	}
}

// TestPRReviewLocalIsBoundedByTheContextWindowAndReportedUnpriced: a
// loopback model publishes no prices, so the review is sized by the model's
// window, refused when even the smallest diff cannot fit or the window is
// unknown, and its cost reported as unpriced rather than zero.
func TestPRReviewLocalIsBoundedByTheContextWindowAndReportedUnpriced(t *testing.T) {
	params := prReviewTestParams(t, 100_000_000)
	for _, window := range []int{1_000, -1} {
		prov := &stubBYOKProvider{name: "local", reply: `{"summary":"x","findings":[]}`, window: window}
		mod := &PRReviewModule{Deps: PRReviewDeps{NewProvider: func(context.Context) (llm.Provider, string, error) {
			return prov, "qwen", nil
		}}, noGateRigor: true}
		if _, rpcErr := mod.handleReviewPR(t.Context(), params); rpcErr == nil || rpcErr.Code != ErrBadRequest {
			t.Fatalf("window %d: got %+v, want E_BAD_REQUEST", window, rpcErr)
		}
		if n := len(prov.requests()); n != 0 {
			t.Fatalf("window %d: %d request(s) were sent past the window", window, n)
		}
	}

	const window = 40_000
	prov := &stubBYOKProvider{name: "local", reply: `{"summary":"ok","findings":[]}`, window: window}
	mod := &PRReviewModule{Deps: PRReviewDeps{NewProvider: func(context.Context) (llm.Provider, string, error) {
		return prov, "qwen", nil
	}}, noGateRigor: true}
	out, rpcErr := mod.handleReviewPR(t.Context(), params)
	if rpcErr != nil {
		t.Fatalf("handleReviewPR: %+v", rpcErr)
	}
	res := out.(PRReviewResult)
	reqs := prov.requests()
	if len(reqs) == 0 {
		t.Fatal("no reviewer request was sent")
	}
	for _, r := range reqs {
		if got := prReviewPromptTokens(r) + int64(r.MaxTokens); got > window {
			t.Fatalf("a reviewer request needs about %d tokens, past the %d window", got, window)
		}
	}
	if !res.Budget.Unpriced || res.Budget.ReviewNanoUSD != nil {
		t.Fatalf("budget = %+v, want unpriced with no review_nano_usd", res.Budget)
	}
	if res.Provider == nil || res.Provider.Name != "local" || res.Provider.EndpointClass != PRReviewEndpointLoopback {
		t.Fatalf("provider = %+v, want local / %s", res.Provider, PRReviewEndpointLoopback)
	}
}

// A host dependency that builds no provider is refused, not dereferenced.
func TestPRReviewRefusesAProviderThatWasNotBuilt(t *testing.T) {
	repo, baseSHA, head1SHA, _ := makeTestGitRepo(t)
	mod := &PRReviewModule{
		Deps: PRReviewDeps{
			NewBedrock:            func() llm.Provider { return nil },
			AllowBuiltinRedaction: true,
		},
		noGateRigor: true,
	}
	raw, err := json.Marshal(PRReviewParams{
		CheckoutPath:   repo,
		BaseSHA:        baseSHA,
		HeadSHA:        head1SHA,
		BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 5_000_000_000},
		EgressConsent:  &PRReviewEgressConsent{Approved: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, rpcErr := mod.handleReviewPR(t.Context(), raw)
	if rpcErr == nil || rpcErr.Code != ErrInternal || !strings.Contains(rpcErr.Message, "no provider was built") {
		t.Fatalf("handleReviewPR = %+v, want an internal error naming the missing provider", rpcErr)
	}
}

// TestPRReviewKeepsTheProvidersPrices: a provider the host priced itself stays
// priced so once the review meters it inside its own envelope.
func TestPRReviewKeepsTheProvidersPrices(t *testing.T) {
	reply, _ := json.Marshal(`{"summary":"ok","findings":[]}`)
	srv, _ := newAnthropicReviewServer(t, string(reply))
	adapter := anthropic.New(srv.URL, func() (credentials.Secret, error) {
		return credentials.NewSecret("sk-ant-test-key", "test"), nil
	})
	outer, err := budget.Open(t.Context(), filepath.Join(t.TempDir(), "outer.json"), 50_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	const rate = 7
	prices := budget.PricePolicyFunc(func(string) (budget.Prices, bool) {
		return budget.Prices{Rates: budget.Rates{Input: rate, Output: rate, CacheWrite: rate, CacheWrite1h: rate, CacheRead: rate}}, true
	})
	mod := &PRReviewModule{Deps: PRReviewDeps{
		NewProvider: func(context.Context) (llm.Provider, string, error) {
			return &budget.Provider{Inner: adapter, Authorizer: outer, PricePolicy: prices}, "claude-sonnet-5-5", nil
		},
		AllowBuiltinRedaction: true,
	}, noGateRigor: true}
	out, rpcErr := mod.handleReviewPR(t.Context(), prReviewTestParams(t, 5_000_000_000))
	if rpcErr != nil {
		t.Fatalf("handleReviewPR: %+v", rpcErr)
	}
	res, ok := out.(PRReviewResult)
	if !ok {
		t.Fatalf("result is %T", out)
	}
	b := res.Budget
	tokens := int64(b.InputTokens + b.OutputTokens + b.CacheReadTokens + b.CacheWriteTokens)
	if tokens == 0 || b.SettledNanoUSD != rate*tokens {
		t.Fatalf("%d tokens settled at %d nano-USD, want %d each", tokens, b.SettledNanoUSD, rate)
	}
}
