package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

func testOpenAICompatAdapter(baseURL string, disableResponseFormat bool) *Adapter {
	return New(Options{
		Name:                  "local",
		BaseURL:               baseURL,
		DefaultMaxTokens:      1024,
		DisableResponseFormat: disableResponseFormat,
		Validate:              func(llm.Request) error { return nil },
		Header:                func() (http.Header, error) { return http.Header{}, nil },
	})
}

func writeSSETextResponse(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	delta, _ := json.Marshal(text)
	_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{"role":"assistant","content":`+string(delta)+`},"finish_reason":null}]}`+"\n\n")
	_, _ = io.WriteString(w, `data: {"id":"cmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":42,"completion_tokens":12}}`+"\n\n")
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func TestWireRequestSerializesResponseFormatJSONSchema(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","additionalProperties":false,"required":["summary","findings"],"properties":{"summary":{"type":"string"},"findings":{"type":"array"}}}`)
	req := llm.Request{
		Model:    "qwen2.5-coder:32b",
		System:   "Return JSON.",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
		ResponseFormat: &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{
				Name:   "pr_review_reply",
				Strict: true,
				Schema: schema,
			},
		},
	}

	adapter := testOpenAICompatAdapter("http://127.0.0.1:11434/v1", false)
	wire, err := adapter.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wireRequest: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal wireRequest: %v", err)
	}
	rf, ok := decoded["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("missing response_format in serialized wire body: %s", string(raw))
	}
	if rf["type"] != "json_schema" {
		t.Fatalf("response_format.type = %v, want json_schema", rf["type"])
	}
	js, ok := rf["json_schema"].(map[string]any)
	if !ok {
		t.Fatalf("missing response_format.json_schema: %+v", rf)
	}
	if js["name"] != "pr_review_reply" || js["strict"] != true {
		t.Fatalf("unexpected json_schema metadata: %+v", js)
	}
	if _, ok := js["schema"].(map[string]any); !ok {
		t.Fatalf("missing json_schema.schema object: %+v", js)
	}

	disabled := testOpenAICompatAdapter("http://127.0.0.1:11434/v1", true)
	wireDisabled, err := disabled.buildRequest(req)
	if err != nil {
		t.Fatalf("buildRequest (disabled): %v", err)
	}
	if wireDisabled.ResponseFormat != nil {
		t.Fatalf("expected nil ResponseFormat when DisableResponseFormat=true, got %+v", wireDisabled.ResponseFormat)
	}
}

func TestStreamFallsBackOnceOnHTTP400And422ResponseFormatRejection(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var sawRF []bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				_, hasRF := body["response_format"]
				mu.Lock()
				sawRF = append(sawRF, hasRF)
				mu.Unlock()
				if hasRF {
					http.Error(w, `{"error":"unsupported parameter: response_format"}`, status)
					return
				}
				writeSSETextResponse(w, `{"summary":"ok","findings":[]}`)
			}))
			defer srv.Close()

			adapter := testOpenAICompatAdapter(srv.URL, false)
			stream, err := adapter.Stream(context.Background(), llm.Request{
				Model:    "qwen2.5-coder:32b",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
				ResponseFormat: &llm.ResponseFormat{
					Type: "json_schema",
					JSONSchema: &llm.JSONSchemaSpec{
						Name:   "pr_review_reply",
						Strict: true,
						Schema: json.RawMessage(`{"type":"object"}`),
					},
				},
			})
			if err != nil {
				t.Fatalf("Stream failed after fallback: %v", err)
			}
			defer func() { _ = stream.Close() }()
			var got strings.Builder
			for {
				c, err := stream.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("stream.Next: %v", err)
				}
				if c.Kind == llm.ChunkText {
					got.WriteString(c.Text)
				}
			}
			if got.String() != `{"summary":"ok","findings":[]}` {
				t.Fatalf("got text %q", got.String())
			}
			resp, err := stream.Response()
			if err != nil {
				t.Fatalf("stream.Response: %v", err)
			}
			if !resp.Decoding.ResponseFormatDropped || resp.Decoding.Clean() {
				t.Fatalf("decoding = %+v, want ResponseFormatDropped reported (and not clean)", resp.Decoding)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(sawRF) != 2 || !sawRF[0] || sawRF[1] {
				t.Fatalf("expected [true, false] response_format attempts, got %v", sawRF)
			}
		})
	}
}

func TestStreamDoesNotFallbackOnContextOverflow400(t *testing.T) {
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		http.Error(w, `{"error":{"code":"context_length_exceeded","message":"prompt exceeds context window"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()

	adapter := testOpenAICompatAdapter(srv.URL, false)
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "qwen2.5-coder:32b",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		ResponseFormat: &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{
				Name:   "pr_review_reply",
				Strict: true,
				Schema: json.RawMessage(`{"type":"object"}`),
			},
		},
	})
	if err == nil {
		t.Fatal("expected error for context overflow 400")
	}
	var te *transport.Error
	if !errors.As(err, &te) || te.Status != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 transport.Error, got %v", err)
	}
	if attempts != 1 {
		t.Fatalf("expected 1 attempt without fallback on context overflow, got %d", attempts)
	}
}
