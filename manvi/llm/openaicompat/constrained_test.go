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

func TestStreamGrammarRejectionRebuildsNativeRequestAndInvokesHook(t *testing.T) {
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}}}`),
		},
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				if _, hasGrammar := body["grammar"]; hasGrammar {
					http.Error(w, `{"error":"invalid grammar"}`, status)
					return
				}
				writeSSETextResponse(w, `{"ok":true}`)
			}))
			defer srv.Close()

			var hookCalls int
			var hookStatus int
			var hookModel string
			adapter := New(Options{
				Name:                 "local",
				BaseURL:              srv.URL,
				DefaultMaxTokens:     1024,
				SendConstrainedTools: true,
				TextToolFallback:     true,
				ResolveToolMode: func(_ context.Context, req llm.Request) ToolMode {
					if strings.TrimSpace(req.Grammar) != "" && !req.NoToolCalls && len(req.Tools) > 0 {
						return ToolModeTextFallback
					}
					return ToolModeNative
				},
				OnGrammarRejected: func(_ context.Context, req llm.Request, gotStatus int) {
					hookCalls++
					hookStatus = gotStatus
					hookModel = req.Model
				},
				Validate: func(llm.Request) error { return nil },
				Header:   func() (http.Header, error) { return http.Header{}, nil },
			})

			stream, err := adapter.Stream(context.Background(), llm.Request{
				Model:          "local-model",
				System:         "Be helpful.",
				Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
				Tools:          []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
				Grammar:        `root ::= "ok"`,
				ResponseFormat: rf,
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

			if hookCalls != 1 || hookStatus != status || hookModel != "local-model" {
				t.Fatalf("OnGrammarRejected got calls=%d status=%d model=%q, want 1/%d/local-model",
					hookCalls, hookStatus, hookModel, status)
			}
			if resp.Decoding.ResponseFormatOmitted != "" {
				t.Fatalf("ResponseFormatOmitted = %q, want empty when native retry restores response_format", resp.Decoding.ResponseFormatOmitted)
			}
			if !strings.Contains(resp.Decoding.ConstrainedToolsSkipped, "grammar") {
				t.Fatalf("ConstrainedToolsSkipped = %q, want grammar rejection notice", resp.Decoding.ConstrainedToolsSkipped)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(bodies) != 2 {
				t.Fatalf("server saw %d requests, want 2", len(bodies))
			}
			// Initial attempt: grammar in text-fallback mode, no wire tools or response_format.
			if _, ok := bodies[0]["grammar"]; !ok {
				t.Fatalf("attempt 1 missing grammar: %v", bodies[0])
			}
			if _, ok := bodies[0]["tools"]; ok {
				t.Fatalf("attempt 1 unexpectedly carried wire tools: %v", bodies[0])
			}
			if _, ok := bodies[0]["response_format"]; ok {
				t.Fatalf("attempt 1 unexpectedly carried response_format: %v", bodies[0])
			}
			// Retry attempt: native mode with wire tools and response_format restored, no grammar or <tool_call> prompt.
			if _, ok := bodies[1]["grammar"]; ok {
				t.Fatalf("attempt 2 unexpectedly carried grammar: %v", bodies[1])
			}
			if _, ok := bodies[1]["tools"]; !ok {
				t.Fatalf("attempt 2 did not restore native wire tools: %v", bodies[1])
			}
			if _, ok := bodies[1]["response_format"]; !ok {
				t.Fatalf("attempt 2 did not restore response_format: %v", bodies[1])
			}
			if msgs, ok := bodies[1]["messages"].([]any); ok && len(msgs) > 0 {
				if sys, ok := msgs[0].(map[string]any); ok && sys["role"] == "system" {
					if content, _ := sys["content"].(string); strings.Contains(content, "<tool_call>") {
						t.Fatalf("attempt 2 system prompt still contained text-fallback <tool_call> instructions: %q", content)
					}
				}
			}
		})
	}
}

func TestStreamGrammarRejectionPreservesTextFallbackWhenResolverRequiresIt(t *testing.T) {
	rf := &llm.ResponseFormat{
		Type: "json_schema",
		JSONSchema: &llm.JSONSchemaSpec{
			Name:   "reply",
			Strict: true,
			Schema: json.RawMessage(`{"type":"object"}`),
		},
	}

	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		if _, hasGrammar := body["grammar"]; hasGrammar {
			http.Error(w, `{"error":"grammar parse failed"}`, http.StatusUnprocessableEntity)
			return
		}
		writeSSETextResponse(w, "ok")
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
		Model:          "local-model",
		Messages:       []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
		Tools:          []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Grammar:        `root ::= "ok"`,
		ResponseFormat: rf,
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
	if !strings.Contains(resp.Decoding.ResponseFormatOmitted, "response_format omitted") {
		t.Fatalf("ResponseFormatOmitted = %q, want omission notice when staying in text-fallback mode", resp.Decoding.ResponseFormatOmitted)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("server saw %d requests, want 2", len(bodies))
	}
	if _, ok := bodies[1]["tools"]; ok {
		t.Fatalf("text-fallback retry unexpectedly sent wire tools: %v", bodies[1])
	}
	if _, ok := bodies[1]["response_format"]; ok {
		t.Fatalf("text-fallback retry unexpectedly sent response_format: %v", bodies[1])
	}
}

func TestBuildRequestWithModeConstrainedWireLowering(t *testing.T) {
	adapter := New(Options{
		Name:                 "local",
		BaseURL:              "http://127.0.0.1:8080/v1",
		SendConstrainedTools: true,
		TextToolFallback:     true,
		Validate:             func(llm.Request) error { return nil },
		Header:               func() (http.Header, error) { return http.Header{}, nil },
	})

	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read a.go"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock{Text: "Checking."},
			llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "Now summarize."}}},
	}
	req := llm.Request{
		Model:    "local-model",
		Messages: msgs,
		Tools:    []llm.ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Grammar:  `root ::= "ok"`,
	}

	wire, err := adapter.buildRequestWithMode(req, ToolModeTextFallback)
	if err != nil {
		t.Fatalf("buildRequestWithMode with grammar failed: %v", err)
	}
	if wire.Grammar == "" {
		t.Fatal("expected wire grammar to be populated")
	}
	if len(wire.Tools) != 0 {
		t.Fatalf("wire Tools = %+v, want empty in ToolModeTextFallback", wire.Tools)
	}
	// Expect: system (tool prompt), user ("read a.go"), assistant (text + <tool_call>), coalesced user (<tool_response> + "Now summarize.").
	if len(wire.Messages) != 4 {
		t.Fatalf("len(wire.Messages) = %d, want 4: %+v", len(wire.Messages), wire.Messages)
	}
	if wire.Messages[2].Role != "assistant" || !strings.Contains(wire.Messages[2].Content, "<tool_call>") || len(wire.Messages[2].ToolCalls) != 0 {
		t.Fatalf("wire.Messages[2] = %+v, want lowered assistant <tool_call> without native tool_calls", wire.Messages[2])
	}
	if wire.Messages[3].Role != "user" || !strings.Contains(wire.Messages[3].Content, "<tool_response>\npackage main\n</tool_response>\n\nNow summarize.") {
		t.Fatalf("wire.Messages[3] = %+v, want coalesced user <tool_response> + follow-up text", wire.Messages[3])
	}

	// req.Messages must not be mutated.
	if _, ok := req.Messages[1].Content[1].(llm.ToolCallBlock); !ok {
		t.Fatalf("req.Messages[1].Content[1] mutated to %T, want llm.ToolCallBlock", req.Messages[1].Content[1])
	}
	if _, ok := req.Messages[2].Content[0].(llm.ToolResultBlock); !ok {
		t.Fatalf("req.Messages[2].Content[0] mutated to %T, want llm.ToolResultBlock", req.Messages[2].Content[0])
	}

	// Without an active wire grammar, ToolModeTextFallback must keep rejecting unlowered blocks.
	noGrammarReq := req
	noGrammarReq.Grammar = ""
	if _, err := adapter.buildRequestWithMode(noGrammarReq, ToolModeTextFallback); err == nil || !strings.Contains(err.Error(), "PrepareHistoryFor") {
		t.Fatalf("buildRequestWithMode without grammar err = %v, want PrepareHistoryFor error", err)
	}
}
