package redact

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	dcredact "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/dc/redact"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

type stubStream struct {
	chunks []llm.Chunk
	idx    int
	resp   llm.Response
	closed bool
}

func (s *stubStream) Next() (llm.Chunk, error) {
	if s.idx >= len(s.chunks) {
		return llm.Chunk{}, io.EOF
	}
	c := s.chunks[s.idx]
	s.idx++
	return c, nil
}

func (s *stubStream) Response() (llm.Response, error) { return s.resp, nil }
func (s *stubStream) Close() error                    { s.closed = true; return nil }

type recordingProvider struct {
	name            string
	cap             llm.Capability
	requests        []llm.Request
	streamFn        func(ctx context.Context, req llm.Request) (llm.Stream, error)
	replayable      bool
	appliedMaxTok   int
	maxSearches     int
	unbilledStatus  int
	prices          budget.Prices
	hasPrices       bool
	settledCost     int64
	hasSettledCost  bool
	attemptGateOK   bool
	replayFromSeen  string
	replayToSeen    string
	maxTokModelSeen string
}

func (p *recordingProvider) Name() string { return p.name }

func (p *recordingProvider) Capability(model string) (llm.Capability, bool) {
	if p.cap.Model == "" || p.cap.Model == model {
		return p.cap, true
	}
	return llm.Capability{}, false
}

func (p *recordingProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.requests = append(p.requests, req)
	if p.streamFn != nil {
		return p.streamFn(ctx, req)
	}
	return &stubStream{
		chunks: []llm.Chunk{{Kind: llm.ChunkText, Text: "ok"}},
		resp: llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
		},
	}, nil
}

func (p *recordingProvider) ReplayableOn(fromModel, toModel string) bool {
	p.replayFromSeen = fromModel
	p.replayToSeen = toModel
	return p.replayable
}

func (p *recordingProvider) AppliedMaxTokens(req llm.Request) int {
	p.maxTokModelSeen = req.Model
	return p.appliedMaxTok
}

func (p *recordingProvider) MaxSearches(_ llm.Request) int { return p.maxSearches }

func (p *recordingProvider) RejectionUnbilled(status int) bool { return status == p.unbilledStatus }

func (p *recordingProvider) PriceOf(_ string) (budget.Prices, bool) { return p.prices, p.hasPrices }

func (p *recordingProvider) SettledCost(_ string, _ llm.Usage) (int64, bool) {
	return p.settledCost, p.hasSettledCost
}

func (p *recordingProvider) AttemptGateSupported() bool { return p.attemptGateOK }

type minimalProvider struct {
	name string
	cap  llm.Capability
}

func (m *minimalProvider) Name() string { return m.name }
func (m *minimalProvider) Capability(model string) (llm.Capability, bool) {
	if model == m.cap.Model {
		return m.cap, true
	}
	return llm.Capability{}, false
}
func (m *minimalProvider) Stream(_ context.Context, _ llm.Request) (llm.Stream, error) {
	return &stubStream{}, nil
}

type withheldCleaner struct{}

func (withheldCleaner) Clean(_ string) string {
	return credentials.Withheld + ": injected test failure]"
}

func writeFakeScript(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script helper requires unix")
	}
	p := filepath.Join(t.TempDir(), "dcredact")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir must be executable
		t.Fatal(err)
	}
	return p
}

// textOf is b's text, failing the test when b is not a text block.
func textOf(t *testing.T, b llm.ContentBlock) string {
	t.Helper()
	tb, ok := b.(llm.TextBlock)
	if !ok {
		t.Fatalf("content block is %T, want llm.TextBlock", b)
	}
	return tb.Text
}

// toolResultOf is b as a tool result, failing the test when it is not one.
func toolResultOf(t *testing.T, b llm.ContentBlock) llm.ToolResultBlock {
	t.Helper()
	tr, ok := b.(llm.ToolResultBlock)
	if !ok {
		t.Fatalf("content block is %T, want llm.ToolResultBlock", b)
	}
	return tr
}

func TestStreamScrubsSystemTextAndToolResultsAndPreservesCallerRequest(t *testing.T) {
	const (
		awsKey        = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // G101: AWS's documented example key, the secret this test checks is scrubbed
		ghToken       = "ghp_1234567890abcdefghijklmnopQRSTUV"
		processSecret = "manvi-super-secret-process-credential-998877" //nolint:gosec // G101: a fake secret this test checks is scrubbed
	)

	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(processSecret, "TEST_SECRET")

	inner := &recordingProvider{name: "bedrock"}
	rearmCalls := 0
	p := &Provider{
		Inner:       inner,
		DCRedact:    &dcredact.Scrubber{}, // pure-Go fallback
		Credentials: credScrubber,
		RearmCredentials: func() {
			rearmCalls++
		},
	}

	origReq := llm.Request{
		Model:  "test-model",
		System: "system prompt with " + awsKey + " and " + processSecret,
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "user diff containing " + ghToken},
					llm.ToolResultBlock{
						ToolCallID: "call-1",
						Content: []llm.ContentBlock{
							llm.TextBlock{Text: "tool output with " + processSecret},
							llm.ToolResultBlock{
								ToolCallID: "call-nested",
								Content: []llm.ContentBlock{
									llm.TextBlock{Text: "nested tool output with " + awsKey},
								},
							},
						},
					},
				},
			},
		},
	}

	stream, err := p.Stream(context.Background(), origReq)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if rearmCalls != 1 {
		t.Fatalf("RearmCredentials called %d times, want 1", rearmCalls)
	}
	if len(inner.requests) != 1 {
		t.Fatalf("inner.Stream called %d times, want 1", len(inner.requests))
	}

	got := inner.requests[0]
	for _, forbidden := range []string{awsKey, ghToken, processSecret} {
		if strings.Contains(got.System, forbidden) {
			t.Errorf("scrubbed System still contains %q: %q", forbidden, got.System)
		}
	}

	gotUserText := textOf(t, got.Messages[0].Content[0])
	if strings.Contains(gotUserText, ghToken) {
		t.Errorf("scrubbed user TextBlock still contains ghToken: %q", gotUserText)
	}

	gotToolRes := toolResultOf(t, got.Messages[0].Content[1])
	gotToolText := textOf(t, gotToolRes.Content[0])
	if strings.Contains(gotToolText, processSecret) {
		t.Errorf("scrubbed ToolResultBlock still contains processSecret: %q", gotToolText)
	}
	if !strings.Contains(gotToolText, credentials.Redacted) {
		t.Errorf("expected credentials.Redacted marker in ToolResultBlock: %q", gotToolText)
	}

	gotNestedText := textOf(t, toolResultOf(t, gotToolRes.Content[1]).Content[0])
	if strings.Contains(gotNestedText, awsKey) {
		t.Errorf("scrubbed nested ToolResultBlock still contains awsKey: %q", gotNestedText)
	}

	// Verify deep clone did not mutate caller's original request.
	if !strings.Contains(origReq.System, awsKey) || !strings.Contains(origReq.System, processSecret) {
		t.Errorf("caller origReq.System was mutated: %q", origReq.System)
	}
	if !strings.Contains(textOf(t, origReq.Messages[0].Content[0]), ghToken) {
		t.Errorf("caller origReq user TextBlock was mutated")
	}
	origNested := textOf(t, toolResultOf(t, toolResultOf(t, origReq.Messages[0].Content[1]).Content[1]).Content[0])
	if !strings.Contains(origNested, awsKey) {
		t.Errorf("caller origReq nested ToolResultBlock was mutated")
	}
}

func TestStreamFailsClosedWithZeroInnerCallsAndZeroBudgetReservations(t *testing.T) {
	const rawSecret = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // G101: AWS's documented example key, the secret this test checks never leaves
	const promptFragment = "UNIQUE_DIFF_FRAGMENT_DO_NOT_ECHO"

	newMetered := func(t *testing.T) (*budget.Provider, *budget.Ledger, *recordingProvider) {
		t.Helper()
		ledgerPath := filepath.Join(t.TempDir(), "ledger.json")
		ledger, err := budget.Open(context.Background(), ledgerPath, 5_000_000_000)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)
		trClient := &transport.Client{
			Provider: "bedrock",
			BaseURL:  srv.URL,
			HTTP:     srv.Client(),
		}
		inner := &recordingProvider{
			name: "bedrock",
			cap: llm.Capability{
				Provider:        "bedrock",
				Model:           "test-model",
				ContextWindow:   200_000,
				MaxOutputTokens: 4096,
			},
			prices: budget.Prices{
				Rates: budget.Rates{
					Input:      3_000,
					Output:     15_000,
					CacheWrite: 3_750,
					CacheRead:  300,
				},
			},
			appliedMaxTok: 4096,
			hasPrices:     true,
			attemptGateOK: true,
			streamFn: func(ctx context.Context, _ llm.Request) (llm.Stream, error) {
				body, err := trClient.PostStream(ctx, "/invoke", map[string]bool{"ok": true}, nil)
				if err != nil {
					return nil, err
				}
				_ = body.Close()
				return &stubStream{
					chunks: []llm.Chunk{{Kind: llm.ChunkText, Text: "ok"}},
					resp: llm.Response{
						StopReason: llm.StopEndTurn,
						Usage:      llm.Usage{InputTokens: 100, OutputTokens: 20},
					},
				}, nil
			},
		}
		metered := &budget.Provider{
			Inner:  inner,
			Ledger: ledger,
		}
		return metered, ledger, inner
	}

	req := llm.Request{
		Model:  "test-model",
		System: "sys " + promptFragment,
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: promptFragment + " " + rawSecret}},
		}},
	}

	t.Run("dcredact binary fails and echoes secret on stderr", func(t *testing.T) {
		badBin := writeFakeScript(t, `echo "leaked stderr: `+rawSecret+` `+promptFragment+`" >&2; exit 1`)
		metered, ledger, inner := newMetered(t)
		p := &Provider{
			Inner:    metered,
			DCRedact: &dcredact.Scrubber{Client: dcredact.New(badBin), RequireBinary: true},
		}

		_, err := p.Stream(context.Background(), req)
		if err == nil {
			t.Fatal("expected Stream to fail closed when dcredact exits non-zero")
		}
		if !errors.Is(err, ErrRedactionFailed) {
			t.Fatalf("expected ErrRedactionFailed, got %v", err)
		}
		if strings.Contains(err.Error(), rawSecret) || strings.Contains(err.Error(), promptFragment) {
			t.Fatalf("error string leaked secret or prompt fragment: %q", err.Error())
		}
		if len(inner.requests) != 0 {
			t.Fatalf("expected 0 inner.Stream calls, got %d", len(inner.requests))
		}
		snap, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap.SpentNanoUSD != 0 || snap.RetainedNanoUSD != 0 || snap.InFlightNanoUSD() != 0 || snap.Settled != 0 {
			t.Fatalf("expected zero budget reservations/spend, got %+v", snap)
		}
	})

	t.Run("dcredact RequireBinary with nil Client", func(t *testing.T) {
		metered, ledger, inner := newMetered(t)
		p := &Provider{
			Inner:    metered,
			DCRedact: &dcredact.Scrubber{RequireBinary: true},
		}

		_, err := p.Stream(context.Background(), req)
		if err == nil {
			t.Fatal("expected Stream to fail closed when RequireBinary=true and Client=nil")
		}
		if !errors.Is(err, dcredact.ErrNoBinary) {
			t.Fatalf("expected dcredact.ErrNoBinary, got %v", err)
		}
		if len(inner.requests) != 0 {
			t.Fatalf("expected 0 inner.Stream calls, got %d", len(inner.requests))
		}
		snap, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap.SpentNanoUSD != 0 || snap.RetainedNanoUSD != 0 || snap.InFlightNanoUSD() != 0 {
			t.Fatalf("expected zero budget reservations/spend, got %+v", snap)
		}
	})

	t.Run("unarmed credentials.Scrubber returns Withheld", func(t *testing.T) {
		metered, ledger, inner := newMetered(t)
		p := &Provider{
			Inner:       metered,
			Credentials: withheldCleaner{},
		}

		_, err := p.Stream(context.Background(), req)
		if err == nil {
			t.Fatal("expected Stream to fail closed when credentials.Scrubber is unarmed")
		}
		if !errors.Is(err, ErrCredentialScrubberUnarmed) {
			t.Fatalf("expected ErrCredentialScrubberUnarmed, got %v", err)
		}
		if strings.Contains(err.Error(), rawSecret) || strings.Contains(err.Error(), promptFragment) {
			t.Fatalf("error string leaked secret or prompt fragment: %q", err.Error())
		}
		if len(inner.requests) != 0 {
			t.Fatalf("expected 0 inner.Stream calls, got %d", len(inner.requests))
		}
		snap, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap.SpentNanoUSD != 0 || snap.RetainedNanoUSD != 0 || snap.InFlightNanoUSD() != 0 {
			t.Fatalf("expected zero budget reservations/spend, got %+v", snap)
		}
	})

	t.Run("unarmed credentials.Scrubber fails closed even on empty request", func(t *testing.T) {
		metered, ledger, inner := newMetered(t)
		p := &Provider{
			Inner:       metered,
			Credentials: withheldCleaner{},
		}
		_, err := p.Stream(context.Background(), llm.Request{Model: "test-model"})
		if !errors.Is(err, ErrCredentialScrubberUnarmed) {
			t.Fatalf("expected ErrCredentialScrubberUnarmed on empty request, got %v", err)
		}
		if len(inner.requests) != 0 {
			t.Fatalf("expected 0 inner.Stream calls, got %d", len(inner.requests))
		}
		snap, _ := ledger.Snapshot(context.Background())
		if snap.SpentNanoUSD != 0 || snap.RetainedNanoUSD != 0 || snap.InFlightNanoUSD() != 0 {
			t.Fatalf("expected zero budget activity, got %+v", snap)
		}
	})

	t.Run("successful scrubbed request settles through budget.Provider", func(t *testing.T) {
		metered, ledger, inner := newMetered(t)
		p := &Provider{
			Inner:    metered,
			DCRedact: &dcredact.Scrubber{},
		}
		stream, err := p.Stream(context.Background(), req)
		if err != nil {
			t.Fatalf("Stream failed: %v", err)
		}
		for {
			_, err := stream.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
		}
		resp, err := stream.Response()
		if err != nil {
			t.Fatalf("Response: %v", err)
		}
		_ = stream.Close()

		if resp.Usage.InputTokens != 100 || resp.Usage.OutputTokens != 20 {
			t.Fatalf("unexpected usage: %+v", resp.Usage)
		}
		if len(inner.requests) != 1 {
			t.Fatalf("expected 1 inner call, got %d", len(inner.requests))
		}
		gotText := textOf(t, inner.requests[0].Messages[0].Content[0])
		if strings.Contains(gotText, rawSecret) {
			t.Fatalf("rawSecret leaked to inner provider: %q", gotText)
		}
		snap, err := ledger.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap.Settled != 1 || snap.SpentNanoUSD <= 0 {
			t.Fatalf("expected settled budget entry, got %+v", snap)
		}
	})
}

func TestOptionalInterfaceForwarding(t *testing.T) {
	inner := &recordingProvider{
		name:           "test-provider",
		cap:            llm.Capability{Provider: "test-provider", Model: "m1", ContextWindow: 128000, MaxOutputTokens: 8192},
		replayable:     true,
		appliedMaxTok:  2048,
		maxSearches:    3,
		unbilledStatus: 429,
		prices:         budget.Prices{Rates: budget.Rates{Input: 100, Output: 200}},
		hasPrices:      true,
		settledCost:    999,
		hasSettledCost: true,
		attemptGateOK:  true,
	}

	var wrapped llm.Provider = &Provider{Inner: inner}

	if wrapped.Name() != "test-provider" {
		t.Fatalf("Name() = %q, want test-provider", wrapped.Name())
	}
	if cap, ok := wrapped.Capability("m1"); !ok || cap.MaxOutputTokens != 8192 {
		t.Fatalf("Capability(m1) = (%+v, %v)", cap, ok)
	}

	replayer, ok := wrapped.(llm.ReasoningReplayer)
	if !ok || !replayer.ReplayableOn("m1", "m2") {
		t.Fatalf("ReasoningReplayer not forwarded")
	}
	if inner.replayFromSeen != "m1" || inner.replayToSeen != "m2" {
		t.Fatalf("ReplayableOn args = (%q, %q), want (m1, m2)", inner.replayFromSeen, inner.replayToSeen)
	}

	reporter, ok := wrapped.(budget.MaxTokensReporter)
	if !ok || reporter.AppliedMaxTokens(llm.Request{Model: "m1"}) != 2048 {
		t.Fatalf("MaxTokensReporter not forwarded")
	}

	bounder, ok := wrapped.(budget.SearchBounder)
	if !ok || bounder.MaxSearches(llm.Request{Model: "m1"}) != 3 {
		t.Fatalf("SearchBounder not forwarded")
	}

	rejector, ok := wrapped.(budget.UnbilledRejector)
	if !ok || !rejector.RejectionUnbilled(429) || rejector.RejectionUnbilled(500) {
		t.Fatalf("UnbilledRejector not forwarded")
	}

	pricer, ok := wrapped.(budget.Pricer)
	if !ok {
		t.Fatalf("Pricer not implemented")
	}
	if pr, found := pricer.PriceOf("m1"); !found || pr.Input != 100 || pr.Output != 200 {
		t.Fatalf("PriceOf = (%+v, %v)", pr, found)
	}

	costRep, ok := wrapped.(budget.CostReporter)
	if !ok {
		t.Fatalf("CostReporter not implemented")
	}
	if cost, found := costRep.SettledCost("m1", llm.Usage{}); !found || cost != 999 {
		t.Fatalf("SettledCost = (%d, %v)", cost, found)
	}

	gated, ok := wrapped.(transport.AttemptGatedProvider)
	if !ok || !gated.AttemptGateSupported() {
		t.Fatalf("AttemptGatedProvider not forwarded")
	}

	// Fallback behavior when inner does not implement optional interfaces.
	minWrapped := &Provider{Inner: &minimalProvider{
		name: "minimal",
		cap:  llm.Capability{Model: "m1", MaxOutputTokens: 4096},
	}}
	if !minWrapped.ReplayableOn("m1", "m1") || minWrapped.ReplayableOn("m1", "m2") {
		t.Fatalf("default ReplayableOn should require identical models")
	}
	if got := minWrapped.AppliedMaxTokens(llm.Request{Model: "m1", MaxTokens: 512}); got != 512 {
		t.Fatalf("AppliedMaxTokens with req.MaxTokens = %d, want 512", got)
	}
	if got := minWrapped.AppliedMaxTokens(llm.Request{Model: "m1"}); got != 4096 {
		t.Fatalf("AppliedMaxTokens fallback to capability = %d, want 4096", got)
	}
	if got := minWrapped.MaxSearches(llm.Request{Model: "m1"}); got != 0 {
		t.Fatalf("default MaxSearches = %d, want 0", got)
	}
	if minWrapped.RejectionUnbilled(429) {
		t.Fatalf("default RejectionUnbilled should be false")
	}
	if minWrapped.AttemptGateSupported() {
		t.Fatalf("default AttemptGateSupported should be false")
	}
}

type textOnlyInner struct{ *recordingProvider }

func (textOnlyInner) RequiresTextOnlyToolHistory(_ context.Context, model string) bool {
	return model == "text-only"
}

// The egress wrapper must not hide a completion-only inner provider's
// text-only tool history rule: without it PrepareHistoryFor keeps native tool
// blocks, which the openaicompat text-fallback wire refuses to send.
func TestProviderForwardsTextOnlyToolHistory(t *testing.T) {
	var wrapped llm.Provider = &Provider{Inner: textOnlyInner{&recordingProvider{name: "local"}}}
	if !llm.RequiresTextOnlyToolHistory(context.Background(), wrapped, "text-only") {
		t.Fatal("redact.Provider hid inner RequiresTextOnlyToolHistory=true")
	}
	if llm.RequiresTextOnlyToolHistory(context.Background(), wrapped, "native") {
		t.Fatal("redact.Provider reported text-only history for a native-tools model")
	}
	if llm.RequiresTextOnlyToolHistory(context.Background(), &Provider{Inner: &recordingProvider{name: "x"}}, "text-only") {
		t.Fatal("redact.Provider reported text-only history for an inner provider without the rule")
	}
}
