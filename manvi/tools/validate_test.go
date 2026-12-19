package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestRegisterRejectsMalformedSchemas(t *testing.T) {
	noop := func(context.Context, Call) Result { return Result{Text: "ok"} }
	cases := []struct {
		name   string
		schema string
	}{
		{"invalid json", `{"type":"object"`},
		{"trailing json", `{"type":"object"} {}`},
		{"duplicate schema key", `{"type":"object","type":"string"}`},
		{"non-object root", `["object"]`},
		{"invalid type keyword", `{"type":"not_a_real_type"}`},
		{"invalid properties value", `{"type":"object","properties":"nope"}`},
		{"invalid pattern regex", `{"type":"object","properties":{"x":{"type":"string","pattern":"["}}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry(bus.New())
			err := reg.Register(Tool{
				Schema: llm.ToolSchema{
					Name:        "bad_tool",
					Description: "bad",
					InputSchema: json.RawMessage(tc.schema),
				},
				Handler: noop,
			})
			if err == nil {
				t.Fatalf("Register(%s) succeeded, want error", tc.schema)
			}
		})
	}
}

func TestDispatchValidatesSchemaAndFormatsErrors(t *testing.T) {
	reg := NewRegistry(bus.New())
	var called int
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "write_doc",
			Description: "write a doc",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string"},
					"content": {"type": "string"},
					"mode": {"type": "string", "enum": ["create", "overwrite"]},
					"depth": {"type": "integer", "minimum": 1, "maximum": 8},
					"meta": {
						"type": "object",
						"properties": {"summary": {"type": "string"}},
						"required": ["summary"],
						"additionalProperties": false
					}
				},
				"required": ["path", "content"],
				"additionalProperties": false
			}`),
		},
		Handler: func(context.Context, Call) Result {
			called++
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name         string
		args         string
		wantContains []string
	}{
		{
			name:         "aliased and missing required",
			args:         `{"path":"a.go","text":"hello"}`,
			wantContains: []string{"write_doc", `"content"`, `"text"`, "allowed: content, depth, meta, mode, path"},
		},
		{
			name:         "wrong type",
			args:         `{"path":"a.go","content":123}`,
			wantContains: []string{"content", "string", "number"},
		},
		{
			name:         "null required field",
			args:         `{"path":"a.go","content":null}`,
			wantContains: []string{"content", "string", "null"},
		},
		{
			name:         "enum mismatch",
			args:         `{"path":"a.go","content":"x","mode":"append"}`,
			wantContains: []string{"mode", `"create"`, `"overwrite"`},
		},
		{
			name:         "numeric bound exceeded",
			args:         `{"path":"a.go","content":"x","depth":99}`,
			wantContains: []string{"depth", "8", "99"},
		},
		{
			name:         "nested missing required and unknown key",
			args:         `{"path":"a.go","content":"x","meta":{"note":"hi"}}`,
			wantContains: []string{"meta", `"summary"`, `"note"`, "allowed: summary"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := called
			res := reg.Run(context.Background(), Call{ID: "c1", Name: "write_doc", Arguments: json.RawMessage(tc.args)})
			if !res.IsError {
				t.Fatalf("got IsError=false, want true; text=%q", res.Text)
			}
			if res.Blocked {
				t.Errorf("schema validation error set Blocked=true")
			}
			if res.Rule != "" {
				t.Errorf("schema validation error set Rule=%q, want empty", res.Rule)
			}
			if called != before {
				t.Errorf("handler ran despite validation failure")
			}
			if strings.Contains(res.Text, "\n") {
				t.Errorf("error text should be single-paragraph, got: %q", res.Text)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(res.Text, sub) {
					t.Errorf("error text %q missing %q", res.Text, sub)
				}
			}
		})
	}

	// Valid empty string content must pass.
	res := reg.Run(context.Background(), Call{ID: "c2", Name: "write_doc", Arguments: json.RawMessage(`{"path":"a.go","content":""}`)})
	if res.IsError {
		t.Fatalf("empty string content was rejected: %s", res.Text)
	}
	if called != 1 {
		t.Fatalf("called = %d, want 1", called)
	}
}

func TestDispatchStrictJSONDecodingAndParameterlessTools(t *testing.T) {
	reg := NewRegistry(bus.New())
	var called int
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "ping",
			Description: "parameterless tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
		Handler: func(context.Context, Call) Result {
			called++
			return Result{Text: "pong"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "nested",
			Description: "nested tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"string"}},"additionalProperties":false}},"additionalProperties":false}`),
		},
		Handler: func(context.Context, Call) Result {
			called++
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Empty and whitespace arguments are treated as {} for parameterless tools.
	for _, raw := range []json.RawMessage{nil, json.RawMessage(""), json.RawMessage("   "), json.RawMessage("{}")} {
		res := reg.Run(context.Background(), Call{ID: "c1", Name: "ping", Arguments: raw})
		if res.IsError {
			t.Fatalf("ping(%q) failed: %s", string(raw), res.Text)
		}
	}
	if called != 4 {
		t.Fatalf("called = %d, want 4", called)
	}

	// Reject null, duplicate keys (top-level and nested), and trailing tokens.
	bad := []struct {
		tool string
		raw  string
		want string
	}{
		{"ping", `null`, "null"},
		{"ping", `{} {}`, "trailing"},
		{"ping", `{"a":1,"a":2}`, "duplicate"},
		{"nested", `{"a":{"b":"1","b":"2"}}`, "duplicate"},
		{"nested", `{"a":{"b":"1"}} extra`, "trailing"},
	}
	for _, tc := range bad {
		before := called
		res := reg.Run(context.Background(), Call{ID: "c2", Name: tc.tool, Arguments: json.RawMessage(tc.raw)})
		if !res.IsError || res.Blocked || res.Rule != "" {
			t.Errorf("%s(%s): got IsError=%v Blocked=%v Rule=%q text=%q", tc.tool, tc.raw, res.IsError, res.Blocked, res.Rule, res.Text)
		}
		if called != before {
			t.Errorf("%s(%s): handler ran despite strict JSON failure", tc.tool, tc.raw)
		}
		if !strings.Contains(strings.ToLower(res.Text), tc.want) {
			t.Errorf("%s(%s): text %q missing %q", tc.tool, tc.raw, res.Text, tc.want)
		}
	}
}

func TestRegisterAndEnforceComplexJSONSchemaKeywords(t *testing.T) {
	reg := NewRegistry(bus.New())
	var called int
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "advanced",
			Description: "uses oneOf, anyOf, pattern, and $defs",
			InputSchema: json.RawMessage(`{
				"$defs": {
					"tag": {"type": "string", "pattern": "^[a-z][a-z0-9-]*$"}
				},
				"type": "object",
				"properties": {
					"tag": {"$ref": "#/$defs/tag"},
					"id": {"type": "string"},
					"slug": {"type": "string"}
				},
				"oneOf": [
					{"required": ["id"]},
					{"required": ["slug"]}
				],
				"additionalProperties": false
			}`),
		},
		Handler: func(context.Context, Call) Result {
			called++
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("Register advanced schema: %v", err)
	}

	// Fails pattern in $defs.
	if res := reg.Run(context.Background(), Call{ID: "1", Name: "advanced", Arguments: json.RawMessage(`{"id":"1","tag":"BAD_TAG"}`)}); !res.IsError {
		t.Fatalf("pattern mismatch was accepted")
	}
	// Fails oneOf (both id and slug given).
	if res := reg.Run(context.Background(), Call{ID: "2", Name: "advanced", Arguments: json.RawMessage(`{"id":"1","slug":"a"}`)}); !res.IsError {
		t.Fatalf("oneOf violation (both) was accepted")
	}
	// Fails oneOf (neither given).
	if res := reg.Run(context.Background(), Call{ID: "3", Name: "advanced", Arguments: json.RawMessage(`{"tag":"ok-1"}`)}); !res.IsError {
		t.Fatalf("oneOf violation (neither) was accepted")
	}
	if called != 0 {
		t.Fatalf("handler ran %d times on invalid calls", called)
	}
	// Valid call passes.
	if res := reg.Run(context.Background(), Call{ID: "4", Name: "advanced", Arguments: json.RawMessage(`{"slug":"my-item","tag":"v1-beta"}`)}); res.IsError {
		t.Fatalf("valid advanced call failed: %s", res.Text)
	}
	if called != 1 {
		t.Fatalf("called = %d, want 1", called)
	}
}

func TestValidateCallBatch(t *testing.T) {
	reg := NewRegistry(bus.New())
	if err := reg.Register(BatchTool("devcouncil_read_file")); err != nil {
		t.Fatal(err)
	}

	// Valid batch with open args object.
	if res := reg.ValidateCall(BatchToolName, json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file","args":{"path":"a.go","anything":123}}]}`)); res != nil {
		t.Fatalf("valid batch failed ValidateCall: %s", res.Text)
	}
	// Invalid batch: unknown top-level key and unknown item key.
	if res := reg.ValidateCall(BatchToolName, json.RawMessage(`{"items":[]}`)); res == nil || !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("invalid batch top-level key: got %+v", res)
	}
	if res := reg.ValidateCall(BatchToolName, json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file","pattern":"x"}]}`)); res == nil || !res.IsError {
		t.Fatalf("invalid batch item key: got %+v", res)
	}
}

func TestDispatchNormalizesBenignArgsAndTagsSchemaErrors(t *testing.T) {
	reg := NewRegistry(bus.New())
	type strictArgs struct {
		Path    string  `json:"path"`
		Limit   int     `json:"limit,omitempty"`
		Ratio   float64 `json:"ratio,omitempty"`
		Verbose bool    `json:"verbose,omitempty"`
		Tag     string  `json:"tag,omitempty"`
	}
	var got strictArgs
	var ran int
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "search_files",
			Description: "search files",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"additionalProperties": false,
				"properties": {
					"path": {"type": "string"},
					"limit": {"type": "integer", "minimum": 1, "maximum": 100},
					"ratio": {"type": "number"},
					"verbose": {"type": "boolean"},
					"tag": {"type": "string"}
				}
			}`),
		},
		Handler: func(_ context.Context, call Call) Result {
			ran++
			dec := json.NewDecoder(strings.NewReader(string(call.Arguments)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&got); err != nil {
				return Errorf("decode failed: %v", err)
			}
			if got.Path == "missing.go" {
				return Errorf("file not found: %s", got.Path)
			}
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Optional null and stringified scalars normalize and decode cleanly into Go struct.
	res := reg.Run(context.Background(), Call{
		ID:        "c1",
		Name:      "search_files",
		Arguments: json.RawMessage(`{"path":"main.go","limit":"25","ratio":"0.75","verbose":"true","tag":null}`),
	})
	if res.IsError {
		t.Fatalf("normalized call failed: %s", res.Text)
	}
	if res.SchemaError {
		t.Fatalf("successful call set SchemaError=true")
	}
	if ran != 1 || got.Path != "main.go" || got.Limit != 25 || got.Ratio != 0.75 || !got.Verbose || got.Tag != "" {
		t.Fatalf("handler received unexpected args: ran=%d got=%+v", ran, got)
	}

	// Ordinary runtime handler error must NOT set SchemaError.
	rtErr := reg.Run(context.Background(), Call{
		ID:        "c2",
		Name:      "search_files",
		Arguments: json.RawMessage(`{"path":"missing.go"}`),
	})
	if !rtErr.IsError {
		t.Fatalf("expected runtime error")
	}
	if rtErr.SchemaError {
		t.Fatalf("ordinary runtime error must not set SchemaError=true")
	}

	// Genuine schema rejections must set SchemaError=true.
	for _, raw := range []string{
		`{"path":null}`,
		`{"path":"a.go","limit":"1.5"}`,
		`{"path":"a.go","ratio":"nope"}`,
		`{"path":"a.go","unknown":1}`,
	} {
		invalid := reg.Run(context.Background(), Call{
			ID:        "c3",
			Name:      "search_files",
			Arguments: json.RawMessage(raw),
		})
		if !invalid.IsError || !invalid.SchemaError {
			t.Errorf("args %s: got IsError=%v SchemaError=%v text=%q", raw, invalid.IsError, invalid.SchemaError, invalid.Text)
		}
	}
}

func TestDispatchNormalizesOptionalNullsAndQuotedScalars(t *testing.T) {
	reg := NewRegistry(bus.New())
	var received json.RawMessage
	if err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "search",
			Description: "search with optional filters",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["query"],
				"additionalProperties": false,
				"properties": {
					"query": {"type": "string"},
					"limit": {"type": "integer", "minimum": 1},
					"threshold": {"type": "number"},
					"case_sensitive": {"type": "boolean"},
					"glob": {"type": "string"}
				}
			}`),
		},
		Handler: func(_ context.Context, call Call) Result {
			received = append([]byte(nil), call.Arguments...)
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	res := reg.Run(context.Background(), Call{
		ID:   "c-norm",
		Name: "search",
		Arguments: json.RawMessage(`{
			"query": "hello",
			"limit": "25",
			"threshold": "0.75",
			"case_sensitive": "false",
			"glob": null
		}`),
	})
	if res.IsError {
		t.Fatalf("expected normalized call to pass, got error: %s", res.Text)
	}

	var decoded struct {
		Query         string  `json:"query"`
		Limit         int     `json:"limit"`
		Threshold     float64 `json:"threshold"`
		CaseSensitive bool    `json:"case_sensitive"`
		Glob          *string `json:"glob"`
	}
	if err := json.Unmarshal(received, &decoded); err != nil {
		t.Fatalf("handler received unparseable normalized JSON %q: %v", string(received), err)
	}
	if decoded.Query != "hello" || decoded.Limit != 25 || decoded.Threshold != 0.75 || decoded.CaseSensitive || decoded.Glob != nil {
		t.Fatalf("unexpected normalized payload %q -> %+v", string(received), decoded)
	}
	if strings.Contains(string(received), `"glob"`) {
		t.Errorf("optional null field glob should be omitted from normalized JSON: %s", string(received))
	}

	// Unrecoverable schema failure sets SchemaError=true while keeping Blocked=false and Rule="".
	bad := reg.Run(context.Background(), Call{
		ID:        "c-bad",
		Name:      "search",
		Arguments: json.RawMessage(`{"query": null, "limit": "not-an-int"}`),
	})
	if !bad.IsError || !bad.SchemaError || bad.Blocked || bad.Rule != "" {
		t.Fatalf("unexpected result flags on schema failure: %+v", bad)
	}
}
