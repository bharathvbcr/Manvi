package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Bedrock reports a failure after it has accepted a streaming request as an
// exception frame inside the stream, not as an HTTP status. The transient ones
// (a 503 for capacity, throttling, an internal error, a model stream error)
// must come back as a retryable in-stream transport.Error, which is what the
// agent loop retries with backoff; a plain error ended the turn on the first
// passing 503 ("Bedrock is unable to process your request."). A request the
// service refuses for its content must stay fatal.
func TestStreamExceptionsAreTypedForRetry(t *testing.T) {
	cases := []struct {
		exType    string
		retryable bool
	}{
		{"serviceUnavailableException", true},
		{"throttlingException", true},
		{"internalServerException", true},
		{"modelStreamErrorException", true},
		{"validationException", false},
		{"", false},
	}
	paths := []struct {
		name, model string
		lead        func() []byte
	}{
		{"converse", "us.openai.gpt-6.3-astra", func() []byte {
			return encodeEventStreamFrameWithHeaders(map[string]string{
				":message-type": "event", ":event-type": "messageStart", ":content-type": "application/json",
			}, []byte(`{"role":"assistant"}`))
		}},
		{"invoke", DefaultModel, func() []byte {
			env, _ := json.Marshal(map[string]string{"bytes": base64.StdEncoding.EncodeToString(
				[]byte(`{"type":"message_start","message":{"usage":{"input_tokens":3,"output_tokens":0}}}`))})
			return encodeEventStreamFrame(env)
		}},
	}
	for _, p := range paths {
		for _, c := range cases {
			name := c.exType
			if name == "" {
				name = "untyped"
			}
			t.Run(p.name+"/"+name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
					_, _ = w.Write(p.lead())
					headers := map[string]string{":message-type": "exception", ":content-type": "application/json"}
					if c.exType != "" {
						headers[":exception-type"] = c.exType
					}
					_, _ = w.Write(encodeEventStreamFrameWithHeaders(headers, []byte(`{"message":"Bedrock is unable to process your request."}`)))
				}))
				defer srv.Close()
				adapter := New(Config{
					Region: "us-east-1", Endpoint: srv.URL,
					AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret-example-key",
					HTTPClient: srv.Client(),
					Now:        func() time.Time { return time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC) },
				}, nil)
				stream, err := adapter.Stream(context.Background(), llm.Request{
					Model:    p.model,
					Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
				})
				if err != nil {
					t.Fatalf("Stream: %v", err)
				}
				defer func() { _ = stream.Close() }()
				var streamErr error
				for range 16 {
					if _, err := stream.Next(); err != nil {
						streamErr = err
						break
					}
				}
				if streamErr == nil || errors.Is(streamErr, io.EOF) {
					t.Fatalf("stream ended with %v, want the exception", streamErr)
				}
				var te *transport.Error
				if !errors.As(streamErr, &te) {
					t.Fatalf("exception came back as %T (%v), want a *transport.Error", streamErr, streamErr)
				}
				if !te.InStream() {
					t.Fatalf("exception not marked as arriving inside the stream: %v", te)
				}
				if te.Retryable() != c.retryable {
					t.Fatalf("Retryable() = %v, want %v for %q: %v", te.Retryable(), c.retryable, c.exType, te)
				}
				if !strings.Contains(te.Error(), "Bedrock is unable to process your request.") {
					t.Fatalf("error lost Bedrock's message: %v", te)
				}
				if c.exType != "" && !strings.Contains(te.Error(), c.exType) {
					t.Fatalf("error lost the exception type %q: %v", c.exType, te)
				}
			})
		}
	}
}
