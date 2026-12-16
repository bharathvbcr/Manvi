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

func TestNeutralRequestJSONOmitsLocalConstraintFields(t *testing.T) {
	req := llm.Request{
		Model:      "qwen3:8b",
		Messages:   []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Grammar:    `root ::= "ok"`,
		GuidedJSON: json.RawMessage(`{"type":"object"}`),
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal(llm.Request) failed: %v", err)
	}
	s := string(raw)
	for _, forbidden := range []string{"grammar", "guided_json", "Grammar", "GuidedJSON"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("neutral llm.Request JSON leaked %q: %s", forbidden, s)
		}
	}
}

func TestBuildRequestWithModeConstrainedFields(t *testing.T) {
	sampleTool := llm.ToolSchema{
		Name:        "read_file",
		Description: "Read a file",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}
	baseReq := llm.Request{
		Model:      "local-model",
		Messages:   []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}}},
		Tools:      []llm.ToolSchema{sampleTool},
		Grammar:    `root ::= "ok"`,
		GuidedJSON: json.RawMessage(`{"type":"object"}`),
	}

	t.Run("default and hosted adapters omit all constraint fields", func(t *testing.T) {
		hosted := New(Options{
			Name:     "xai",
			BaseURL:  "https://api.x.ai/v1",
			Validate: func(llm.Request) error { return nil },
			Header:   func() (http.Header, error) { return http.Header{}, nil },
		})
		wire, err := hosted.buildRequestWithMode(baseReq, ToolModeNative)
		if err != nil {
			t.Fatalf("buildRequestWithMode failed: %v", err)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("json.Marshal(wireRequest) failed: %v", err)
		}
		s := string(raw)
		for _, key := range []string{`"grammar"`, `"guided_json"`, `"response_format"`} {
			if strings.Contains(s, key) {
				t.Errorf("default/hosted wireRequest must omit %s, got: %s", key, s)
			}
		}
	})

	t.Run("local adapter emits grammar only when populated, in text-fallback mode", func(t *testing.T) {
		localAdapter := New(Options{
			Name:                 "local",
			BaseURL:              "http://127.0.0.1:8080/v1",
			SendConstrainedTools: true,
			Validate:             func(llm.Request) error { return nil },
			Header:               func() (http.Header, error) { return http.Header{}, nil },
		})

		reqGrammar := baseReq
		reqGrammar.GuidedJSON = nil
		wire, err := localAdapter.buildRequestWithMode(reqGrammar, ToolModeTextFallback)
		if err != nil {
			t.Fatalf("buildRequestWithMode failed: %v", err)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if got, ok := m["grammar"].(string); !ok || got != `root ::= "ok"` {
			t.Errorf("grammar = %#v, want %q", m["grammar"], `root ::= "ok"`)
		}
		if _, ok := m["guided_json"]; ok {
			t.Errorf("guided_json unexpectedly present: %s", raw)
		}
		if _, ok := m["response_format"]; ok {
			t.Errorf("response_format unexpectedly present: %s", raw)
		}

		// Whitespace-only grammar must be omitted.
		reqBlank := reqGrammar
		reqBlank.Grammar = "   \n\t "
		wireBlank, err := localAdapter.buildRequestWithMode(reqBlank, ToolModeTextFallback)
		if err != nil {
			t.Fatalf("buildRequestWithMode failed: %v", err)
		}
		rawBlank, err := json.Marshal(wireBlank)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		if strings.Contains(string(rawBlank), `"grammar"`) {
			t.Errorf("whitespace-only grammar should be omitted, got: %s", rawBlank)
		}
	})

	t.Run("local adapter emits guided_json when populated", func(t *testing.T) {
		localAdapter := New(Options{
			Name:                 "local",
			BaseURL:              "http://127.0.0.1:8000/v1",
			SendConstrainedTools: true,
			Validate:             func(llm.Request) error { return nil },
			Header:               func() (http.Header, error) { return http.Header{}, nil },
		})

		reqGuided := baseReq
		reqGuided.Grammar = ""
		wire, err := localAdapter.buildRequestWithMode(reqGuided, ToolModeNative)
		if err != nil {
			t.Fatalf("buildRequestWithMode failed: %v", err)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("json.Marshal failed: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		if _, ok := m["guided_json"]; !ok {
			t.Errorf("expected guided_json in wire body, got: %s", raw)
		}
		if _, ok := m["grammar"]; ok {
			t.Errorf("grammar unexpectedly present: %s", raw)
		}
	})

	t.Run("NoToolCalls and zero offered tools omit constraint fields", func(t *testing.T) {
		localAdapter := New(Options{
			Name:                 "local",
			BaseURL:              "http://127.0.0.1:8080/v1",
			SendConstrainedTools: true,
			Validate:             func(llm.Request) error { return nil },
			Header:               func() (http.Header, error) { return http.Header{}, nil },
		})

		for _, tc := range []struct {
			name string
			req  llm.Request
		}{
			{
				name: "NoToolCalls true",
				req: func() llm.Request {
					r := baseReq
					r.NoToolCalls = true
					return r
				}(),
			},
			{
				name: "zero tools",
				req: func() llm.Request {
					r := baseReq
					r.Tools = nil
					return r
				}(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wire, err := localAdapter.buildRequestWithMode(tc.req, ToolModeNative)
				if err != nil {
					t.Fatalf("buildRequestWithMode failed: %v", err)
				}
				raw, err := json.Marshal(wire)
				if err != nil {
					t.Fatalf("json.Marshal failed: %v", err)
				}
				s := string(raw)
				for _, key := range []string{`"grammar"`, `"guided_json"`, `"response_format"`} {
					if strings.Contains(s, key) {
						t.Errorf("%s: wireRequest must omit %s, got: %s", tc.name, key, s)
					}
				}
			})
		}
	})
}

// TestGrammarNeverAccompaniesWireTools pins the llama.cpp contract: its
// server refuses a chat request that carries both a "tools" array and a
// "grammar" ("Cannot use custom grammar constraints with tools."), so a
// native-mode request with offered tools must drop the grammar, and a
// text-fallback request (tools rendered into the prompt) may carry it.
func TestGrammarNeverAccompaniesWireTools(t *testing.T) {
	a := New(Options{
		Name:                 "local",
		BaseURL:              "http://127.0.0.1:8080/v1",
		SendConstrainedTools: true,
		Validate:             func(llm.Request) error { return nil },
		Header:               func() (http.Header, error) { return http.Header{}, nil },
	})
	req := llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}}},
		Tools: []llm.ToolSchema{{
			Name:        "read_file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		}},
		Grammar: `root ::= "ok"`,
	}

	native, err := a.buildRequestWithMode(req, ToolModeNative)
	if err != nil {
		t.Fatalf("buildRequestWithMode(native): %v", err)
	}
	if len(native.Tools) == 0 {
		t.Fatal("native mode sent no wire tools; the test no longer exercises the conflict")
	}
	if native.Grammar != "" {
		t.Errorf("native mode sent grammar alongside %d wire tools; llama.cpp refuses that request", len(native.Tools))
	}

	text, err := a.buildRequestWithMode(req, ToolModeTextFallback)
	if err != nil {
		t.Fatalf("buildRequestWithMode(text fallback): %v", err)
	}
	if len(text.Tools) != 0 {
		t.Fatalf("text-fallback mode sent %d wire tools", len(text.Tools))
	}
	if text.Grammar != `root ::= "ok"` {
		t.Errorf("text-fallback grammar = %q, want the request's grammar", text.Grammar)
	}
}

// TestGrammarNeverAccompaniesResponseFormat pins that buildRequestWithMode
// never emits a grammar on the same wire request as response_format.
func TestGrammarNeverAccompaniesResponseFormat(t *testing.T) {
	a := New(Options{
		Name:                 "local",
		BaseURL:              "http://127.0.0.1:8080/v1",
		SendConstrainedTools: true,
		Validate:             func(llm.Request) error { return nil },
		Header:               func() (http.Header, error) { return http.Header{}, nil },
	})
	req := llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools: []llm.ToolSchema{{
			Name:        "read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
		Grammar: `root ::= "ok"`,
		ResponseFormat: &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{
				Name:   "reply",
				Strict: true,
				Schema: json.RawMessage(`{"type":"object"}`),
			},
		},
	}

	// A text-fallback tool step omits response_format (it would block
	// <tool_call> emission), so the constrained-decoding fields go out alone.
	text, err := a.buildRequestWithMode(req, ToolModeTextFallback)
	if err != nil {
		t.Fatalf("buildRequestWithMode(text fallback): %v", err)
	}
	if text.ResponseFormat != nil {
		t.Fatal("text-fallback tool step must not send response_format")
	}
	if text.Grammar != `root ::= "ok"` {
		t.Fatalf("text-fallback grammar = %q, want the request's grammar", text.Grammar)
	}

	// A native-tool step keeps response_format; a grammar rides only
	// text-prompt tool steps, so it may not accompany it.
	native, err := a.buildRequestWithMode(req, ToolModeNative)
	if err != nil {
		t.Fatalf("buildRequestWithMode(native): %v", err)
	}
	if native.ResponseFormat == nil {
		t.Fatal("native-tool step must preserve response_format")
	}
	if native.Grammar != "" {
		t.Fatalf("expected Grammar omitted alongside ResponseFormat, got %q", native.Grammar)
	}

	for name, wire := range map[string]*wireRequest{"text fallback": text, "native": native} {
		if wire.ResponseFormat != nil && wire.Grammar != "" {
			t.Fatalf("%s: response_format serialized alongside a grammar", name)
		}
	}
}

// TestStreamDoesNotRetryWithoutGrammarOnOtherRejections pins that the
// grammar retry has its own predicate: a context-length 400 (even one whose
// text mentions the grammar) and a 400/422 that does not name the grammar
// are surfaced as errors after exactly one request, never resent unconstrained.
func TestStreamDoesNotRetryWithoutGrammarOnOtherRejections(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"context length", http.StatusBadRequest, `{"error":"the request exceeds the available context size, try increasing it (grammar applied)"}`},
		{"unrelated 400", http.StatusBadRequest, `{"error":"invalid value for temperature"}`},
		{"unrelated 422", http.StatusUnprocessableEntity, `{"error":"unknown field: foo"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			attempts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempts++
				mu.Unlock()
				http.Error(w, tc.body, tc.status)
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
				Model:    "local-model",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
				Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
				Grammar:  `root ::= "ok"`,
			})
			if err == nil {
				_ = stream.Close()
				t.Fatal("Stream succeeded; want the server's rejection surfaced")
			}
			mu.Lock()
			defer mu.Unlock()
			if attempts != 1 {
				t.Fatalf("server saw %d requests, want 1 (no retry without grammar)", attempts)
			}
		})
	}
}

func TestStreamFallsBackOnceOnHTTP400And422GrammarRejection(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var sawGrammar []bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				_, hasGrammar := body["grammar"]
				mu.Lock()
				sawGrammar = append(sawGrammar, hasGrammar)
				mu.Unlock()
				if hasGrammar {
					http.Error(w, `{"error":"invalid grammar"}`, status)
					return
				}
				writeSSETextResponse(w, "ok without grammar")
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
				Model:    "local-model",
				Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
				Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
				Grammar:  `root ::= "ok"`,
			})
			if err != nil {
				t.Fatalf("Stream failed after grammar fallback: %v", err)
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
			if resp.Message.Text() != "ok without grammar" {
				t.Fatalf("text = %q, want %q", resp.Message.Text(), "ok without grammar")
			}
			if !strings.Contains(resp.Decoding.ConstrainedToolsSkipped, "grammar") || resp.Decoding.Clean() {
				t.Fatalf("decoding = %+v, want ConstrainedToolsSkipped reporting grammar fallback", resp.Decoding)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(sawGrammar) != 2 || !sawGrammar[0] || sawGrammar[1] {
				t.Fatalf("expected [true, false] grammar attempts, got %v", sawGrammar)
			}
		})
	}
}

func TestStreamDoesNotFallbackOnGrammarContextOverflow400(t *testing.T) {
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		http.Error(w, `{"error":{"code":"context_length_exceeded","message":"prompt exceeds context window"}}`, http.StatusBadRequest)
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
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Grammar:  `root ::= "ok"`,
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

func TestStreamGrammarFallbackRetriesAtMostOnce(t *testing.T) {
	var attempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		http.Error(w, `{"error":"failed to parse grammar"}`, http.StatusBadRequest)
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
	_, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Grammar:  `root ::= "ok"`,
	})
	if err == nil {
		t.Fatal("expected error when retry without grammar also fails")
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts (initial + 1 fallback), got %d", attempts)
	}
}
