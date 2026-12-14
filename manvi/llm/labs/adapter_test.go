package labs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func startUnixTestProxy(t *testing.T, handler http.Handler) string {
	t.Helper()
	// Use a short temp directory rather than t.TempDir() so the socket path
	// stays well below the 104/108-byte sockaddr_un.sun_path limit on macOS
	// and Windows even for long test names.
	dir, err := os.MkdirTemp("", "labs-*")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sockPath
}

func TestStreamOverUnixSocketTextAndToolCall(t *testing.T) {
	var gotAuthHeader string
	var gotModel string
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != MessagesPath {
			http.NotFound(w, r)
			return
		}
		gotAuthHeader = r.Header.Get(SessionTokenHeader)
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = req.Model
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":120,"output_tokens":0}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello from Bedrock"}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file"}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"README.md\"}"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":45}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))
	}))

	resolve := func() (credentials.Secret, error) {
		return credentials.NewSecret("ephemeral-labs-token", TokenEnvVar), nil
	}
	adapter, err := New(sock, resolve)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model: DefaultModel,
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()

	var text strings.Builder
	for {
		ch, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if ch.Kind == llm.ChunkText {
			text.WriteString(ch.Text)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	if gotAuthHeader != "ephemeral-labs-token" {
		t.Fatalf("session token header = %q, want ephemeral-labs-token", gotAuthHeader)
	}
	if gotModel != DefaultModel {
		t.Fatalf("model = %q, want %q", gotModel, DefaultModel)
	}
	if text.String() != "Hello from Bedrock" {
		t.Fatalf("streamed text = %q", text.String())
	}
	if resp.Message.Provenance == nil || resp.Message.Provenance.Provider != Name {
		t.Fatalf("provenance = %+v, want provider %q", resp.Message.Provenance, Name)
	}
	if resp.Usage.InputTokens != 120 || resp.Usage.OutputTokens != 45 {
		t.Fatalf("usage = %+v, want 120/45", resp.Usage)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Fatalf("stop_reason = %q, want tool_use", resp.StopReason)
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "read_file" || calls[0].ID != "toolu_1" {
		t.Fatalf("tool calls = %+v", calls)
	}
}

func testTokenResolver() func() (credentials.Secret, error) {
	return func() (credentials.Secret, error) {
		return credentials.NewSecret("ephemeral-labs-token", TokenEnvVar), nil
	}
}

func TestStreamReturnsCreditExhaustedOnHTTP402WithoutRetry(t *testing.T) {
	var hits atomic.Int32
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"credit_exhausted","message":"Labs $20.00 Bedrock credit cap reached"}}`)
	}))

	adapter, err := New(sock, testTokenResolver())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	var exhausted *CreditExhaustedError
	if !errors.As(err, &exhausted) {
		t.Fatalf("err = %v, want *CreditExhaustedError", err)
	}
	if exhausted.Retryable() {
		t.Fatal("CreditExhaustedError must not be retryable")
	}
	if hits.Load() != 1 {
		t.Fatalf("proxy hit count = %d, want 1 (no retries on 402)", hits.Load())
	}
}

func TestStreamFailsClosedWhenLedgerUnavailable(t *testing.T) {
	var hits atomic.Int32
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"ledger_unavailable","message":"central ledger unreachable"}}`)
	}))

	adapter, err := New(sock, testTokenResolver())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	var unavail *LedgerUnavailableError
	if !errors.As(err, &unavail) {
		t.Fatalf("err = %v, want *LedgerUnavailableError", err)
	}
	if unavail.Retryable() {
		t.Fatal("LedgerUnavailableError must not be retryable")
	}
	if hits.Load() != 1 {
		t.Fatalf("proxy hit count = %d, want 1 (no retries on 503 ledger_unavailable)", hits.Load())
	}
}

func TestRefusesRemoteURLAndMissingSocketOnLocalLaptop(t *testing.T) {
	if got, err := ValidateSocketPath(""); err != nil || got != DefaultSocketPath {
		t.Fatalf("ValidateSocketPath(\"\") = %q, %v; want %q, nil", got, err, DefaultSocketPath)
	}
	if got, err := ValidateSocketPath(DefaultSocketPath); err != nil || got != DefaultSocketPath {
		t.Fatalf("ValidateSocketPath(DefaultSocketPath) = %q, %v; want %q, nil", got, err, DefaultSocketPath)
	}
	if _, err := New("https://bedrock-runtime.us-east-1.amazonaws.com", nil); err == nil {
		t.Fatal("expected URL to be rejected")
	}
	if _, err := New("relative/proxy.sock", nil); err == nil {
		t.Fatal("expected relative path to be rejected")
	}

	missing := filepath.Join(t.TempDir(), "does-not-exist.sock")
	adapter, err := New(missing, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = adapter.Stream(context.Background(), llm.Request{
		Model:    DefaultModel,
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err == nil || !strings.Contains(err.Error(), "sandboxed Labs VM") {
		t.Fatalf("err = %v, want sandboxed Labs VM refusal", err)
	}

	regularFile := filepath.Join(t.TempDir(), "not-a-socket")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckSocketAvailable(regularFile); err == nil || !strings.Contains(err.Error(), "not a Unix domain socket") {
		t.Fatalf("CheckSocketAvailable(regularFile) = %v", err)
	}
}

func TestAdapterSatisfiesMeteringInterfaces(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "p.sock")
	adapter, err := New(sock, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var gated transport.AttemptGatedProvider = adapter
	if !gated.AttemptGateSupported() {
		t.Fatal("AttemptGateSupported() = false, want true")
	}
	var rejector budget.UnbilledRejector = adapter
	for _, status := range []int{400, 401, 402, 403, 404, 413, 429, 503} {
		if !rejector.RejectionUnbilled(status) {
			t.Errorf("RejectionUnbilled(%d) = false, want true", status)
		}
	}
	for _, status := range []int{500, 502, 504} {
		if rejector.RejectionUnbilled(status) {
			t.Errorf("RejectionUnbilled(%d) = true, want false", status)
		}
	}
}

func TestBudgetProviderRefundsUnbilledRejectionsAndRetains500(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status           int
		body             string
		wantRefused      int64
		wantRetainedAtts int64
	}{
		{"402_credit_exhausted", http.StatusPaymentRequired, `{"type":"error","error":{"type":"credit_exhausted","message":"cap reached"}}`, 1, 0},
		{"429_rate_limited", http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, 1, 0},
		{"503_ledger_unavailable", http.StatusServiceUnavailable, `{"type":"error","error":{"type":"ledger_unavailable","message":"down"}}`, 1, 0},
		{"500_internal_error", http.StatusInternalServerError, `{"type":"error","error":{"type":"api_error","message":"boom"}}`, 0, 1},
		{"504_gateway_timeout", http.StatusGatewayTimeout, `{"type":"error","error":{"type":"timeout","message":"timeout"}}`, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			adapter, err := New(sock, testTokenResolver())
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
			if err != nil {
				t.Fatalf("budget.Open: %v", err)
			}
			metered := &budget.Provider{Inner: adapter, Ledger: ledger}
			_, err = metered.Stream(context.Background(), llm.Request{
				Model:     DefaultModel,
				MaxTokens: 128,
				Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			})
			if err == nil {
				t.Fatal("expected Stream to fail")
			}
			snap, err := ledger.Snapshot(context.Background())
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if snap.RefusedAttempts != tc.wantRefused {
				t.Fatalf("RefusedAttempts = %d, want %d", snap.RefusedAttempts, tc.wantRefused)
			}
			if snap.RetainedAttempts != tc.wantRetainedAtts {
				t.Fatalf("RetainedAttempts = %d, want %d", snap.RetainedAttempts, tc.wantRetainedAtts)
			}
		})
	}
}

func TestCachedPromptNormalizationAndBudgetSettlement(t *testing.T) {
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":50,"cache_read_input_tokens":900,"cache_creation_input_tokens":150,"output_tokens":0}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cached"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))
	}))

	adapter, err := New(sock, testTokenResolver())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}

	stream, err := metered.Stream(context.Background(), llm.Request{
		Model:     DefaultModel,
		MaxTokens: 100,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("Response: %v", err)
	}
	// Whole prompt = 50 uncached + 900 cache read + 150 cache write = 1100.
	if resp.Usage.InputTokens != 1100 || resp.Usage.CacheReadTokens != 900 || resp.Usage.CacheWriteTokens != 150 || resp.Usage.OutputTokens != 20 {
		t.Fatalf("usage = %+v, want InputTokens=1100 CacheRead=900 CacheWrite=150 Output=20", resp.Usage)
	}
	p, ok := adapter.PriceOf(DefaultModel)
	if !ok {
		t.Fatal("missing price")
	}
	wantCharge, err := p.Charge(resp.Usage)
	if err != nil {
		t.Fatalf("Prices.Charge: %v", err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Settled != 1 || snap.SpentNanoUSD != wantCharge {
		t.Fatalf("Snapshot = (settled=%d, spent=%d), want (1, %d)", snap.Settled, snap.SpentNanoUSD, wantCharge)
	}
}

func TestSSEStreamUsageSoFarAndMidStreamPartialBound(t *testing.T) {
	// Before message_start arrives, UsageSoFar must report ok=false.
	unstarted := newSSEStream(io.NopCloser(strings.NewReader("")), DefaultModel, 100)
	if _, ok := unstarted.UsageSoFar(); ok {
		t.Fatal("UsageSoFar before message_start = true, want false")
	}

	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":50,"cache_read_input_tokens":900,"cache_creation_input_tokens":150,"output_tokens":0}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`,
			``,
			``,
		}, "\n"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))

	adapter, err := New(sock, testTokenResolver())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ledger, err := budget.Open(context.Background(), t.TempDir()+"/ledger.json", 5_000_000_000)
	if err != nil {
		t.Fatalf("budget.Open: %v", err)
	}
	metered := &budget.Provider{Inner: adapter, Ledger: ledger}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const maxTokens = 100
	stream, err := metered.Stream(ctx, llm.Request{
		Model:     DefaultModel,
		MaxTokens: maxTokens,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	ch, err := stream.Next()
	if err != nil || ch.Kind != llm.ChunkText || ch.Text != "partial" {
		t.Fatalf("Next = (%+v, %v), want text chunk 'partial'", ch, err)
	}

	reporter, ok := stream.(budget.UsageReporter)
	if !ok {
		t.Fatalf("stream %T does not implement budget.UsageReporter", stream)
	}
	partial, ok := reporter.UsageSoFar()
	if !ok {
		t.Fatal("UsageSoFar after message_start = false, want true")
	}
	if partial.InputTokens != 1100 || partial.CacheReadTokens != 900 || partial.CacheWriteTokens != 150 {
		t.Fatalf("UsageSoFar = %+v, want InputTokens=1100 CacheRead=900 CacheWrite=150", partial)
	}

	cancel()
	_ = stream.Close()

	p, _ := adapter.PriceOf(DefaultModel)
	wantBound, err := p.Bound(partial, maxTokens)
	if err != nil {
		t.Fatalf("Prices.Bound: %v", err)
	}
	snap, err := ledger.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.RetainedAttempts != 1 || snap.RetainedNanoUSD != wantBound {
		t.Fatalf("Retained = (%d attempts, %d nanoUSD), want (1, %d)", snap.RetainedAttempts, snap.RetainedNanoUSD, wantBound)
	}
}

func TestStreamFailsClosedWithoutSessionToken(t *testing.T) {
	var hits atomic.Int32
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name    string
		resolve func() (credentials.Secret, error)
	}{
		{
			name:    "nil_resolver",
			resolve: nil,
		},
		{
			name: "missing_env_error",
			resolve: func() (credentials.Secret, error) {
				return credentials.Secret{}, &credentials.ErrMissing{Provider: Name, EnvVars: []string{TokenEnvVar}}
			},
		},
		{
			name: "empty_secret",
			resolve: func() (credentials.Secret, error) {
				return credentials.Secret{}, nil
			},
		},
		{
			name: "whitespace_token",
			resolve: func() (credentials.Secret, error) {
				return credentials.NewSecret("   ", TokenEnvVar), nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter, err := New(sock, tc.resolve)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = adapter.Stream(context.Background(), llm.Request{
				Model:    DefaultModel,
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
			})
			if err == nil {
				t.Fatal("expected Stream to fail closed when session token is absent")
			}
			if !strings.Contains(err.Error(), TokenEnvVar) {
				t.Fatalf("error = %v, want mention of %s", err, TokenEnvVar)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("proxy received %d requests, want 0 when session token is missing", hits.Load())
	}
}

func TestStreamPropagatesServiceTierAndFlexBatchPricing(t *testing.T) {
	var gotTier string
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ServiceTier string `json:"service_tier"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		gotTier = req.ServiceTier
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":100,"output_tokens":0}}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))
	}))

	adapter, err := New(sock, testTokenResolver())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	p, ok := adapter.PriceOf(DefaultModel)
	if !ok {
		t.Fatalf("PriceOf(%q) = false", DefaultModel)
	}
	if p.TierRates.Flex.Input <= 0 || p.TierRates.Batch.Input <= 0 {
		t.Fatalf("missing flex/batch TierRates: %+v", p.TierRates)
	}

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:       DefaultModel,
		ServiceTier: llm.ServiceTierFlex,
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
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
	if gotTier != llm.ServiceTierFlex {
		t.Fatalf("wire service_tier = %q, want %q", gotTier, llm.ServiceTierFlex)
	}
	if resp.Usage.ServiceTier != llm.ServiceTierFlex {
		t.Fatalf("Usage.ServiceTier = %q, want %q", resp.Usage.ServiceTier, llm.ServiceTierFlex)
	}
	// Verify local Unix socket restriction is still enforced.
	if _, err := ValidateSocketPath("https://broker.waylode.example/v1/messages"); err == nil {
		t.Fatal("ValidateSocketPath accepted network URL, want refusal")
	}
}
