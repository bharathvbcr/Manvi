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

func TestStreamReturnsCreditExhaustedOnHTTP402WithoutRetry(t *testing.T) {
	var hits atomic.Int32
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"credit_exhausted","message":"Labs $20.00 Bedrock credit cap reached"}}`)
	}))

	adapter, err := New(sock, nil)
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
	sock := startUnixTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"type":"error","error":{"type":"ledger_unavailable","message":"central ledger unreachable"}}`)
	}))

	adapter, err := New(sock, nil)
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
