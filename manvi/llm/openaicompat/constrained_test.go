package openaicompat

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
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

// TestGrammarNeverAccompaniesResponseFormat pins the defensive wire guard:
// buildRequestWithMode must never emit both "grammar" and "response_format" in
// the same JSON payload for any caller.
func TestGrammarNeverAccompaniesResponseFormat(t *testing.T) {
	req := llm.Request{
		Model:    "local-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read main.go"}}}},
		Tools: []llm.ToolSchema{{
			Name:        "read_file",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
		}},
		Grammar: `root ::= "ok"`,
		ResponseFormat: &llm.ResponseFormat{
			Type: "json_schema",
			JSONSchema: &llm.JSONSchemaSpec{
				Name:   "pr_review_reply",
				Strict: true,
				Schema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}},"required":["summary"]}`),
			},
		},
	}

	t.Run("response_format active suppresses grammar", func(t *testing.T) {
		a := New(Options{
			Name:                 "local",
			BaseURL:              "http://127.0.0.1:8080/v1",
			SendConstrainedTools: true,
			Validate:             func(llm.Request) error { return nil },
			Header:               func() (http.Header, error) { return http.Header{}, nil },
		})
		wire, err := a.buildRequestWithMode(req, ToolModeTextFallback)
		if err != nil {
			t.Fatalf("buildRequestWithMode: %v", err)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		_, hasGrammar := m["grammar"]
		_, hasRF := m["response_format"]
		if hasGrammar && hasRF {
			t.Fatalf("wire payload serialized both grammar and response_format: %s", raw)
		}
		if hasGrammar {
			t.Errorf("expected grammar omitted when response_format is active, got: %s", raw)
		}
		if !hasRF {
			t.Errorf("expected response_format present, got: %s", raw)
		}
	})

	t.Run("DisableResponseFormat allows grammar", func(t *testing.T) {
		a := New(Options{
			Name:                  "local",
			BaseURL:               "http://127.0.0.1:8080/v1",
			SendConstrainedTools:  true,
			DisableResponseFormat: true,
			Validate:              func(llm.Request) error { return nil },
			Header:                func() (http.Header, error) { return http.Header{}, nil },
		})
		wire, err := a.buildRequestWithMode(req, ToolModeTextFallback)
		if err != nil {
			t.Fatalf("buildRequestWithMode: %v", err)
		}
		raw, err := json.Marshal(wire)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("json.Unmarshal: %v", err)
		}
		if _, hasRF := m["response_format"]; hasRF {
			t.Errorf("expected response_format omitted when disabled, got: %s", raw)
		}
		if got, _ := m["grammar"].(string); got != `root ::= "ok"` {
			t.Errorf("grammar = %#v, want %q", m["grammar"], `root ::= "ok"`)
		}
	})
}
