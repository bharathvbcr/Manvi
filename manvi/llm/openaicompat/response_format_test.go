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

func TestBuildRequestWithModeResponseFormatTextFallbackAndGrammarMutualExclusion(t *testing.T) {
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "pr_review_reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","required":["summary","findings"],"properties":{"summary":{"type":"string"},"findings":{"type":"array"}}}`),
		},
	}
	sampleTools := []llm.ToolSchema{{
		Name:        "review_grep",
		Description: "Search repository text",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}},"required":["pattern"]}`),
	}}
	adapter := New(Options{
		Name:                 "local",
		BaseURL:              "http://127.0.0.1:8080/v1",
		DefaultMaxTokens:     1024,
		SendConstrainedTools: true,
		TextToolFallback:     true,
		Validate:             func(llm.Request) error { return nil },
		Header:               func() (http.Header, error) { return http.Header{}, nil },
	})

	cases := []struct {
		name               string
		mode               ToolMode
		req                llm.Request
		wantResponseFormat bool
		wantGrammar        bool
		wantWireTools      bool
	}{
		{
			name: "text_fallback active tools omits response_format without grammar",
			mode: ToolModeTextFallback,
			req: llm.Request{
				Model:          "qwen2.5-coder:32b",
				Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
				Tools:          sampleTools,
				ResponseFormat: rf,
			},
			wantResponseFormat: false,
			wantGrammar:        false,
			wantWireTools:      false,
		},
		{
			name: "text_fallback active tools with grammar sends grammar only",
			mode: ToolModeTextFallback,
			req: llm.Request{
				Model:          "qwen2.5-coder:32b",
				Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
				Tools:          sampleTools,
				Grammar:        `root ::= "ok"`,
				ResponseFormat: rf,
			},
			wantResponseFormat: false,
			wantGrammar:        true,
			wantWireTools:      false,
		},
		{
			name: "text_fallback NoToolCalls preserves response_format and omits grammar",
			mode: ToolModeTextFallback,
			req: llm.Request{
				Model:          "qwen2.5-coder:32b",
				Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "repair"}}}},
				Tools:          sampleTools,
				NoToolCalls:    true,
				Grammar:        `root ::= "ok"`,
				ResponseFormat: rf,
			},
			wantResponseFormat: true,
			wantGrammar:        false,
			wantWireTools:      false,
		},
		{
			name: "text_fallback zero tools preserves response_format and omits grammar",
			mode: ToolModeTextFallback,
			req: llm.Request{
				Model:          "qwen2.5-coder:32b",
				Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
				Grammar:        `root ::= "ok"`,
				ResponseFormat: rf,
			},
			wantResponseFormat: true,
			wantGrammar:        false,
			wantWireTools:      false,
		},
		{
			name: "native mode active tools preserves response_format and omits grammar",
			mode: ToolModeNative,
			req: llm.Request{
				Model:          "qwen2.5-coder:32b",
				Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
				Tools:          sampleTools,
				Grammar:        `root ::= "ok"`,
				ResponseFormat: rf,
			},
			wantResponseFormat: true,
			wantGrammar:        false,
			wantWireTools:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, err := adapter.buildRequestWithMode(tc.req, tc.mode)
			if err != nil {
				t.Fatalf("buildRequestWithMode: %v", err)
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			_, hasRF := decoded["response_format"]
			_, hasGrammar := decoded["grammar"]
			_, hasTools := decoded["tools"]

			if hasRF && hasGrammar {
				t.Fatalf("wire body serialized both grammar and response_format: %s", string(raw))
			}
			if hasRF != tc.wantResponseFormat {
				t.Errorf("has response_format = %v, want %v (body=%s)", hasRF, tc.wantResponseFormat, string(raw))
			}
			if hasGrammar != tc.wantGrammar {
				t.Errorf("has grammar = %v, want %v (body=%s)", hasGrammar, tc.wantGrammar, string(raw))
			}
			if hasTools != tc.wantWireTools {
				t.Errorf("has tools = %v, want %v (body=%s)", hasTools, tc.wantWireTools, string(raw))
			}
		})
	}
}

// TestStreamToolFreeTextFallbackRequestSendsResponseFormatAndReportsNothing
// pins the other side of the omission report: a tool-free request on a
// text-prompt server keeps response_format and reports no omission.
func TestStreamToolFreeTextFallbackRequestSendsResponseFormatAndReportsNothing(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		writeSSETextResponse(w, `{"summary":"ok","findings":[]}`)
	}))
	defer srv.Close()

	adapter := New(Options{
		Name:             "local",
		BaseURL:          srv.URL,
		DefaultMaxTokens: 1024,
		TextToolFallback: true,
		ResolveToolMode:  func(context.Context, llm.Request) ToolMode { return ToolModeTextFallback },
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})
	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:       "qwen2.5-coder:32b",
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
		Tools:       []llm.ToolSchema{{Name: "review_grep", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		NoToolCalls: true,
		ResponseFormat: &llm.ResponseFormat{
			Type:       "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{Name: "pr_review_reply", Strict: true, Schema: json.RawMessage(`{"type":"object"}`)},
		},
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		if _, err := stream.Next(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("stream.Response: %v", err)
	}
	if resp.Decoding.ResponseFormatOmitted != "" {
		t.Fatalf("tool-free request reported an omission: %q", resp.Decoding.ResponseFormatOmitted)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("server saw %d requests, want 1", len(bodies))
	}
	if _, ok := bodies[0]["response_format"]; !ok {
		t.Fatalf("tool-free request lost response_format: %+v", bodies[0])
	}
}

func TestStreamTextFallbackActiveToolsOmitsResponseFormatWithoutRetryOrDrop(t *testing.T) {
	var (
		mu       sync.Mutex
		attempts int
		bodies   []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		attempts++
		bodies = append(bodies, body)
		mu.Unlock()
		if _, hasRF := body["response_format"]; hasRF {
			http.Error(w, `{"error":"response_format conflicts with grammar / text-fallback tools"}`, http.StatusUnprocessableEntity)
			return
		}
		writeSSETextResponse(w, `<tool_call>{"name":"review_grep","arguments":{"pattern":"func A"}}</tool_call>`)
	}))
	defer srv.Close()

	adapter := New(Options{
		Name:                 "local",
		BaseURL:              srv.URL,
		DefaultMaxTokens:     1024,
		SendConstrainedTools: true,
		TextToolFallback:     true,
		ResolveToolMode:      func(context.Context, llm.Request) ToolMode { return ToolModeTextFallback },
		Validate:             func(llm.Request) error { return nil },
		Header:               func() (http.Header, error) { return http.Header{}, nil },
	})

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "qwen2.5-coder:32b",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review"}}}},
		Tools: []llm.ToolSchema{{
			Name:        "review_grep",
			Description: "Search repository text",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"pattern":{"type":"string"}},"required":["pattern"]}`),
		}},
		Grammar: `root ::= "ok"`,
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
		t.Fatalf("Stream failed: %v", err)
	}
	defer func() { _ = stream.Close() }()
	for {
		_, err := stream.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Next: %v", err)
		}
	}
	resp, err := stream.Response()
	if err != nil {
		t.Fatalf("stream.Response: %v", err)
	}
	if resp.Decoding.ResponseFormatDropped {
		t.Fatalf("expected ResponseFormatDropped=false when omitted intentionally, got %+v", resp.Decoding)
	}
	// Omitted without asking the server, but not silently: the settled
	// response says the reply was not schema-constrained.
	if !strings.Contains(resp.Decoding.ResponseFormatOmitted, "response_format omitted") || resp.Decoding.Clean() {
		t.Fatalf("expected Decoding to report the omitted response_format, got %+v", resp.Decoding)
	}
	var sawToolCall bool
	for _, block := range resp.Message.Content {
		if tc, ok := block.(llm.ToolCallBlock); ok && tc.Name == "review_grep" {
			sawToolCall = true
		}
	}
	if !sawToolCall {
		t.Fatalf("expected review_grep tool call recovered from text fallback, got %+v", resp.Message.Content)
	}
	mu.Lock()
	defer mu.Unlock()
	if attempts != 1 {
		t.Fatalf("expected 1 HTTP attempt (zero 422 retries), got %d", attempts)
	}
	if _, hasRF := bodies[0]["response_format"]; hasRF {
		t.Fatalf("expected response_format omitted on wire body: %+v", bodies[0])
	}
	if _, hasGrammar := bodies[0]["grammar"]; !hasGrammar {
		t.Fatalf("expected grammar present on wire body: %+v", bodies[0])
	}
}
