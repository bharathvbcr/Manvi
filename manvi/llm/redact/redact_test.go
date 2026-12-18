package redact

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

func TestStreamScrubsToolCallArgumentsAndPreservesCallerRequest(t *testing.T) {
	const (
		awsKey        = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // G101: AWS's documented example key, the secret this test checks is scrubbed
		ghToken       = "ghp_1234567890abcdefghijklmnopQRSTUV"
		processSecret = "manvi-super-secret-process-credential-998877"  //nolint:gosec // G101: a fake secret this test checks is scrubbed
		secondSecret  = "manvi-second-secret-process-credential-112233" //nolint:gosec // G101: a fake secret this test checks is scrubbed
	)

	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(processSecret, "TEST_SECRET_1")
	credScrubber.WatchValue(secondSecret, "TEST_SECRET_2")

	inner := &recordingProvider{name: "anthropic"}
	p := &Provider{
		Inner:       inner,
		DCRedact:    &dcredact.Scrubber{},
		Credentials: credScrubber,
	}

	// Escaped AWS key (\u0041 == 'A') in both value and object key, nested array/object,
	// colliding scrubbed object keys, large integer, bool, and null.
	secretArgs := json.RawMessage(`{` +
		`"nested":{"arr":["escaped \u0041KIAIOSFODNN7EXAMPLE","` + ghToken + `",9007199254740993,true,null]},` +
		`"key_\u0041KIAIOSFODNN7EXAMPLE":"value-for-escaped-key",` +
		`"` + processSecret + `":"v1",` +
		`"` + secondSecret + `":"v2"` +
		`}`)
	cleanArgs := json.RawMessage(`{"z":1,"a":"safe value"}`)
	origReplay1 := json.RawMessage(`{"turn":"modified"}`)
	origReplay2 := json.RawMessage(`{"turn":"unchanged"}`)

	origReq := llm.Request{
		Model: "test-model",
		Messages: []llm.Message{
			{
				Role: llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{
					Provider:    "anthropic",
					Model:       "test-model",
					ReplayState: append(json.RawMessage(nil), origReplay1...),
				},
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{
						ID:        "call-secret",
						Name:      "search_code",
						Arguments: append(json.RawMessage(nil), secretArgs...),
					},
					llm.ToolCallBlock{
						ID:        "call-empty",
						Name:      "list_files",
						Arguments: nil,
					},
				},
			},
			{
				Role: llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{
					Provider:    "anthropic",
					Model:       "test-model",
					ReplayState: append(json.RawMessage(nil), origReplay2...),
				},
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{
						ID:        "call-clean",
						Name:      "read_file",
						Arguments: append(json.RawMessage(nil), cleanArgs...),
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

	if len(inner.requests) != 1 {
		t.Fatalf("inner.Stream called %d times, want 1", len(inner.requests))
	}
	got := inner.requests[0]

	// Message 0: secret tool call scrubbed, empty tool call untouched, ReplayState cleared.
	gotCall0, ok := got.Messages[0].Content[0].(llm.ToolCallBlock)
	if !ok {
		t.Fatalf("msg 0 block 0 is %T, want llm.ToolCallBlock", got.Messages[0].Content[0])
	}
	if !json.Valid(gotCall0.Arguments) {
		t.Fatalf("scrubbed Arguments is not valid JSON: %s", string(gotCall0.Arguments))
	}
	argsStr := string(gotCall0.Arguments)
	for _, forbidden := range []string{awsKey, ghToken, processSecret, secondSecret, `\u0041KIA`} {
		if strings.Contains(argsStr, forbidden) {
			t.Errorf("scrubbed ToolCallBlock.Arguments still contains %q: %s", forbidden, argsStr)
		}
	}
	// Verify large integer and both colliding keys were preserved.
	if !strings.Contains(argsStr, "9007199254740993") {
		t.Errorf("large integer was corrupted during JSON scrubbing: %s", argsStr)
	}
	var decoded map[string]any
	if err := json.Unmarshal(gotCall0.Arguments, &decoded); err != nil {
		t.Fatalf("failed to decode scrubbed arguments: %v", err)
	}
	if len(decoded) != 4 {
		t.Errorf("expected 4 keys preserved after colliding key redaction, got %d: %v", len(decoded), decoded)
	}
	if got.Messages[0].Provenance == nil || len(got.Messages[0].Provenance.ReplayState) != 0 {
		t.Errorf("expected ReplayState cleared on modified assistant message, got %+v", got.Messages[0].Provenance)
	}

	gotEmpty, ok := got.Messages[0].Content[1].(llm.ToolCallBlock)
	if !ok {
		t.Fatalf("msg 0 block 1 is %T, want llm.ToolCallBlock", got.Messages[0].Content[1])
	}
	if len(gotEmpty.Arguments) != 0 {
		t.Errorf("empty ToolCallBlock.Arguments was modified: %q", string(gotEmpty.Arguments))
	}

	// Message 1: clean tool call keeps exact JSON bytes and ReplayState.
	gotClean, ok := got.Messages[1].Content[0].(llm.ToolCallBlock)
	if !ok {
		t.Fatalf("msg 1 block 0 is %T, want llm.ToolCallBlock", got.Messages[1].Content[0])
	}
	if !bytes.Equal(gotClean.Arguments, cleanArgs) {
		t.Errorf("clean ToolCallBlock.Arguments changed: got %s, want %s", string(gotClean.Arguments), string(cleanArgs))
	}
	if got.Messages[1].Provenance == nil || !bytes.Equal(got.Messages[1].Provenance.ReplayState, origReplay2) {
		t.Errorf("expected ReplayState preserved on unchanged assistant message, got %+v", got.Messages[1].Provenance)
	}

	// Verify caller immutability.
	origCall0 := origReq.Messages[0].Content[0].(llm.ToolCallBlock)
	if !bytes.Equal(origCall0.Arguments, secretArgs) {
		t.Errorf("caller origReq ToolCallBlock.Arguments was mutated")
	}
	if !bytes.Equal(origReq.Messages[0].Provenance.ReplayState, origReplay1) {
		t.Errorf("caller origReq ReplayState was mutated")
	}
}

func TestScrubBlocksMalformedAndDeeplyNestedToolCallArgumentsFallback(t *testing.T) {
	const awsKey = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // G101: AWS's documented example key, the secret this test checks is scrubbed
	dc := &dcredact.Scrubber{}
	scrub := func(s string) (string, error) {
		return dc.Scrub(context.Background(), s)
	}

	t.Run("malformed JSON falls back to raw byte scrubbing", func(t *testing.T) {
		blocks := []llm.ContentBlock{
			llm.ToolCallBlock{
				ID:        "call-bad",
				Name:      "run",
				Arguments: json.RawMessage(`{"token": "` + awsKey + `", broken`),
			},
		}
		res, err := scrubBlocks(blocks, scrub)
		if err != nil {
			t.Fatalf("scrubBlocks failed: %v", err)
		}
		if !res.modified {
			t.Fatalf("expected res.modified=true for scrubbed malformed arguments")
		}
		got := blocks[0].(llm.ToolCallBlock)
		if strings.Contains(string(got.Arguments), awsKey) {
			t.Fatalf("malformed arguments still contain secret: %s", string(got.Arguments))
		}
	})

	t.Run("malformed JSON fails closed when scrub errors", func(t *testing.T) {
		sentinel := errors.New("scrub boom")
		blocks := []llm.ContentBlock{
			llm.ToolCallBlock{
				ID:        "call-bad",
				Name:      "run",
				Arguments: json.RawMessage(`{"token": "` + awsKey + `", broken`),
			},
		}
		_, err := scrubBlocks(blocks, func(string) (string, error) {
			return "", sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
	})

	t.Run("deeply nested JSON falls back to raw byte scrubbing", func(t *testing.T) {
		deep := strings.Repeat("[", 140) + `"` + awsKey + `"` + strings.Repeat("]", 140)
		blocks := []llm.ContentBlock{
			llm.ToolCallBlock{
				ID:        "call-deep",
				Name:      "run",
				Arguments: json.RawMessage(deep),
			},
		}
		res, err := scrubBlocks(blocks, scrub)
		if err != nil {
			t.Fatalf("scrubBlocks failed: %v", err)
		}
		if !res.modified {
			t.Fatalf("expected res.modified=true for scrubbed deeply nested arguments")
		}
		got := blocks[0].(llm.ToolCallBlock)
		if strings.Contains(string(got.Arguments), awsKey) {
			t.Fatalf("deeply nested arguments still contain secret: %s", string(got.Arguments))
		}
	})
}

func TestStreamScrubsReasoningBlocksAndHandlesSignaturesAndReplayState(t *testing.T) {
	const (
		awsKey        = "AKIAIOSFODNN7EXAMPLE"          //nolint:gosec // G101: AWS's documented example key, the secret this test checks is scrubbed
		processSecret = "manvi-reasoning-secret-776655" //nolint:gosec // G101: a fake secret this test checks is scrubbed
	)

	credScrubber := credentials.NewScrubber()
	credScrubber.WatchValue(processSecret, "REASONING_SECRET")

	inner := &recordingProvider{name: "anthropic"}
	p := &Provider{
		Inner:       inner,
		DCRedact:    &dcredact.Scrubber{},
		Credentials: credScrubber,
	}

	replaySignedDirty := json.RawMessage(`{"state":"signed-dirty"}`)
	replaySignedClean := json.RawMessage(`{"state":"signed-clean"}`)
	replayUnsignedDirty := json.RawMessage(`{"state":"unsigned-dirty"}`)
	replayTextDirty := json.RawMessage(`{"state":"text-dirty"}`)

	origReq := llm.Request{
		Model: "test-model",
		Messages: []llm.Message{
			// 0: Signed reasoning modified -> all signed reasoning dropped, unsigned & text kept, ReplayState cleared.
			{
				Role: llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{
					Provider:    "anthropic",
					Model:       "test-model",
					ReplayState: append(json.RawMessage(nil), replaySignedDirty...),
				},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: "clean signed thought", Signature: "sig-1"},
					llm.ReasoningBlock{Text: "leaked " + awsKey + " in signed thought", Signature: "sig-2"},
					llm.ReasoningBlock{Text: "unsigned thought with " + processSecret},
					llm.TextBlock{Text: "visible reply"},
				},
			},
			// 1: Signed reasoning unchanged + encrypted reasoning -> all preserved with signatures and ReplayState.
			{
				Role: llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{
					Provider:    "anthropic",
					Model:       "test-model",
					ReplayState: append(json.RawMessage(nil), replaySignedClean...),
				},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: "completely clean thought", Signature: "sig-keep"},
					llm.ReasoningBlock{Text: "", Signature: "opaque-encrypted-payload", Redacted: true},
					llm.TextBlock{Text: "clean reply"},
				},
			},
			// 2: Unsigned reasoning modified -> scrubbed in place (not dropped), ReplayState cleared.
			{
				Role: llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{
					Provider:    "anthropic",
					Model:       "test-model",
					ReplayState: append(json.RawMessage(nil), replayUnsignedDirty...),
				},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: "unsigned thought with " + awsKey},
					llm.TextBlock{Text: "ok"},
				},
			},
			// 3: TextBlock modified on assistant message -> ReplayState cleared, clean signed reasoning kept.
			{
				Role: llm.RoleAssistant,
				Provenance: &llm.AssistantProvenance{
					Provider:    "anthropic",
					Model:       "test-model",
					ReplayState: append(json.RawMessage(nil), replayTextDirty...),
				},
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: "clean thought", Signature: "sig-still-valid"},
					llm.TextBlock{Text: "reply with " + processSecret},
				},
			},
		},
	}

	stream, err := p.Stream(context.Background(), origReq)
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()

	if len(inner.requests) != 1 {
		t.Fatalf("inner.Stream called %d times, want 1", len(inner.requests))
	}
	got := inner.requests[0]

	// Check message 0: both signed reasoning blocks dropped; unsigned reasoning scrubbed; text kept; ReplayState cleared.
	msg0 := got.Messages[0]
	if len(msg0.Content) != 2 {
		t.Fatalf("msg 0 content len = %d, want 2 (signed reasoning dropped): %#v", len(msg0.Content), msg0.Content)
	}
	r0, ok := msg0.Content[0].(llm.ReasoningBlock)
	if !ok || r0.Signature != "" {
		t.Fatalf("msg 0 block 0 = %#v, want unsigned ReasoningBlock", msg0.Content[0])
	}
	if strings.Contains(r0.Text, processSecret) {
		t.Errorf("msg 0 unsigned reasoning still contains processSecret: %q", r0.Text)
	}
	if textOf(t, msg0.Content[1]) != "visible reply" {
		t.Errorf("msg 0 text = %q, want %q", textOf(t, msg0.Content[1]), "visible reply")
	}
	if msg0.Provenance == nil || len(msg0.Provenance.ReplayState) != 0 {
		t.Errorf("msg 0 ReplayState should be cleared, got %+v", msg0.Provenance)
	}

	// Check message 1: signed + encrypted reasoning and ReplayState preserved verbatim.
	msg1 := got.Messages[1]
	if len(msg1.Content) != 3 {
		t.Fatalf("msg 1 content len = %d, want 3", len(msg1.Content))
	}
	r1, ok := msg1.Content[0].(llm.ReasoningBlock)
	if !ok || r1.Text != "completely clean thought" || r1.Signature != "sig-keep" || r1.Redacted {
		t.Errorf("msg 1 signed reasoning altered: %#v", msg1.Content[0])
	}
	r1Enc, ok := msg1.Content[1].(llm.ReasoningBlock)
	if !ok || !r1Enc.Redacted || r1Enc.Text != "" || r1Enc.Signature != "opaque-encrypted-payload" {
		t.Errorf("msg 1 encrypted reasoning altered: %#v", msg1.Content[1])
	}
	if msg1.Provenance == nil || !bytes.Equal(msg1.Provenance.ReplayState, replaySignedClean) {
		t.Errorf("msg 1 ReplayState altered: %+v", msg1.Provenance)
	}

	// Check message 2: unsigned reasoning scrubbed in place, ReplayState cleared.
	msg2 := got.Messages[2]
	if len(msg2.Content) != 2 {
		t.Fatalf("msg 2 content len = %d, want 2", len(msg2.Content))
	}
	r2, ok := msg2.Content[0].(llm.ReasoningBlock)
	if !ok {
		t.Fatalf("msg 2 block 0 is %T, want llm.ReasoningBlock", msg2.Content[0])
	}
	if strings.Contains(r2.Text, awsKey) {
		t.Errorf("msg 2 unsigned reasoning still contains awsKey: %q", r2.Text)
	}
	if msg2.Provenance == nil || len(msg2.Provenance.ReplayState) != 0 {
		t.Errorf("msg 2 ReplayState should be cleared, got %+v", msg2.Provenance)
	}

	// Check message 3: text scrubbed, ReplayState cleared, clean signed reasoning kept.
	msg3 := got.Messages[3]
	if len(msg3.Content) != 2 {
		t.Fatalf("msg 3 content len = %d, want 2", len(msg3.Content))
	}
	if r3, ok := msg3.Content[0].(llm.ReasoningBlock); !ok || r3.Signature != "sig-still-valid" {
		t.Errorf("msg 3 clean signed reasoning unexpectedly changed: %#v", msg3.Content[0])
	}
	if strings.Contains(textOf(t, msg3.Content[1]), processSecret) {
		t.Errorf("msg 3 text still contains processSecret")
	}
	if msg3.Provenance == nil || len(msg3.Provenance.ReplayState) != 0 {
		t.Errorf("msg 3 ReplayState should be cleared, got %+v", msg3.Provenance)
	}

	// Verify caller immutability.
	if len(origReq.Messages[0].Content) != 4 {
		t.Errorf("caller origReq msg 0 content slice mutated")
	}
	if !bytes.Equal(origReq.Messages[0].Provenance.ReplayState, replaySignedDirty) {
		t.Errorf("caller origReq msg 0 ReplayState mutated")
	}
	if !strings.Contains(origReq.Messages[2].Content[0].(llm.ReasoningBlock).Text, awsKey) {
		t.Errorf("caller origReq msg 2 reasoning text mutated")
	}
}

func TestStreamFailsClosedOnToolCallAndReasoningErrors(t *testing.T) {
	const (
		rawSecret      = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // G101: AWS's documented example key, the secret this test checks never leaves
		promptFragment = "UNIQUE_TOOL_OR_REASONING_FRAGMENT"
	)

	cases := []struct {
		name string
		msg  llm.Message
	}{
		{
			name: "nested tool call value",
			msg: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{
						ID:        "c1",
						Name:      "grep",
						Arguments: json.RawMessage(`{"nested":{"query":"` + promptFragment + ` ` + rawSecret + `"}}`),
					},
				},
			},
		},
		{
			name: "tool call object key",
			msg: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ToolCallBlock{
						ID:        "c2",
						Name:      "env",
						Arguments: json.RawMessage(`{"` + rawSecret + `":123}`),
					},
				},
			},
		},
		{
			name: "reasoning block",
			msg: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{
						Text:      promptFragment + " " + rawSecret,
						Signature: "sig-fail",
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/unarmed credentials", func(t *testing.T) {
			inner := &recordingProvider{name: "anthropic"}
			p := &Provider{
				Inner:       inner,
				Credentials: withheldCleaner{},
			}
			_, err := p.Stream(context.Background(), llm.Request{
				Model:    "test-model",
				Messages: []llm.Message{tc.msg},
			})
			if !errors.Is(err, ErrCredentialScrubberUnarmed) {
				t.Fatalf("expected ErrCredentialScrubberUnarmed, got %v", err)
			}
			if len(inner.requests) != 0 {
				t.Fatalf("expected 0 inner calls, got %d", len(inner.requests))
			}
		})

		t.Run(tc.name+"/dcredact binary error", func(t *testing.T) {
			badBin := writeFakeScript(t, `echo "leaked stderr: `+rawSecret+` `+promptFragment+`" >&2; exit 1`)
			inner := &recordingProvider{name: "anthropic"}
			p := &Provider{
				Inner:    inner,
				DCRedact: &dcredact.Scrubber{Client: dcredact.New(badBin), RequireBinary: true},
			}
			_, err := p.Stream(context.Background(), llm.Request{
				Model:    "test-model",
				Messages: []llm.Message{tc.msg},
			})
			if !errors.Is(err, ErrRedactionFailed) {
				t.Fatalf("expected ErrRedactionFailed, got %v", err)
			}
			if strings.Contains(err.Error(), rawSecret) || strings.Contains(err.Error(), promptFragment) {
				t.Fatalf("error leaked secret or prompt fragment: %q", err.Error())
			}
			if len(inner.requests) != 0 {
				t.Fatalf("expected 0 inner calls, got %d", len(inner.requests))
			}
		})
	}
}
