package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestRegisterRejectsInvalidInputSchema(t *testing.T) {
	cases := map[string]string{
		"malformed json":         `{"type":"object"`,
		"trailing token":         `{"type":"object"} {"extra":1}`,
		"duplicate key":          `{"type":"object","type":"object"}`,
		"non-object schema":      `["object"]`,
		"null schema":            `null`,
		"unsupported type":       `{"type":"banana"}`,
		"non-object top type":    `{"type":"string"}`,
		"properties not object":  `{"type":"object","properties":[]}`,
		"property not object":    `{"type":"object","properties":{"a":"string"}}`,
		"required not array":     `{"type":"object","required":"a"}`,
		"required elem non-str":  `{"type":"object","required":[1]}`,
		"additionalProps invalid": `{"type":"object","additionalProperties":"yes"}`,
		"items not object":       `{"type":"object","properties":{"xs":{"type":"array","items":"string"}}}`,
		"enum not array":         `{"type":"object","properties":{"a":{"type":"string","enum":"x"}}}`,
		"minimum not number":     `{"type":"object","properties":{"a":{"type":"integer","minimum":"1"}}}`,
		"maximum not number":     `{"type":"object","properties":{"a":{"type":"integer","maximum":true}}}`,
		"minItems negative":      `{"type":"object","properties":{"a":{"type":"array","minItems":-1}}}`,
		"maxItems float":         `{"type":"object","properties":{"a":{"type":"array","maxItems":1.5}}}`,
		"maxLength negative":     `{"type":"object","properties":{"a":{"type":"string","maxLength":-5}}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			r := NewRegistry(bus.New())
			err := r.Register(Tool{
				Schema: llm.ToolSchema{
					Name:        "bad_tool",
					InputSchema: json.RawMessage(raw),
				},
				Handler: func(context.Context, Call) Result { return Result{Text: "ok"} },
			})
			if err == nil {
				t.Fatalf("Register accepted invalid InputSchema %s", raw)
			}
		})
	}
}

func TestRegisterEmptyInputSchemaAllowsFreeFormObjectAndRejectsMalformed(t *testing.T) {
	r := NewRegistry(bus.New())
	var calls atomic.Int32
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{Name: "stub"},
		Handler: func(context.Context, Call) Result {
			calls.Add(1)
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("Register with empty InputSchema failed: %v", err)
	}

	for _, valid := range []string{"", "   \n\t ", "{}", `{"any":"value","n":42}`} {
		res := r.Run(context.Background(), Call{ID: "1", Name: "stub", Arguments: json.RawMessage(valid)})
		if res.IsError {
			t.Fatalf("valid payload %q failed: %s", valid, res.Text)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("handler ran %d times, want 4", calls.Load())
	}

	for _, invalid := range []string{`null`, `[]`, `123`, `"x"`, `{"a":1,"a":2}`, `{"a":1} {"b":2}`} {
		res := r.Run(context.Background(), Call{ID: "1", Name: "stub", Arguments: json.RawMessage(invalid)})
		if !res.IsError || res.Blocked || res.Rule != "" {
			t.Fatalf("invalid payload %q: got %+v, want IsError=true Blocked=false Rule=\"\"", invalid, res)
		}
	}
	if calls.Load() != 4 {
		t.Fatalf("handler ran on invalid payload: %d", calls.Load())
	}
}

func TestSchemaKeywordsEnforcement(t *testing.T) {
	schemaJSON := `{
		"type": "object",
		"properties": {
			"name": {"type": "string", "maxLength": 5},
			"mode": {"type": "string", "enum": ["fast", "safe"]},
			"count": {"type": "integer", "minimum": 1, "maximum": 10},
			"ratio": {"type": "number", "minimum": 0.5, "maximum": 1.5},
			"flag": {"type": "boolean"},
			"tags": {"type": "array", "minItems": 1, "maxItems": 2, "items": {"type": "string"}},
			"meta": {"type": "object"},
			"strict_meta": {
				"type": "object",
				"properties": {"k": {"type": "string"}},
				"required": ["k"]
			},
			"open_meta": {
				"type": "object",
				"properties": {"k": {"type": "string"}},
				"additionalProperties": true
			}
		},
		"required": ["name"]
	}`

	r := NewRegistry(bus.New())
	var calls atomic.Int32
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "demo",
			InputSchema: json.RawMessage(schemaJSON),
		},
		Handler: func(context.Context, Call) Result {
			calls.Add(1)
			return Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	validPayloads := []string{
		`{"name":""}`,
		`{"name":"héllo","mode":"fast","count":1,"ratio":0.5,"flag":true,"tags":["a"],"meta":{"x":1,"y":[2]},"strict_meta":{"k":"v"},"open_meta":{"k":"v","extra":99}}`,
		`{"name":"abcde","count":10,"ratio":1.5,"tags":["a","b"]}`,
		`{"name":"ok","count":1e1}`,
	}
	for _, raw := range validPayloads {
		res := r.Run(context.Background(), Call{ID: "1", Name: "demo", Arguments: json.RawMessage(raw)})
		if res.IsError {
			t.Fatalf("valid payload %s rejected: %s", raw, res.Text)
		}
	}
	if calls.Load() != int32(len(validPayloads)) {
		t.Fatalf("handler ran %d times, want %d", calls.Load(), len(validPayloads))
	}

	invalidCases := []struct {
		name     string
		payload  string
		wantSubs []string
	}{
		{"empty treated as {} missing required", "", []string{"demo", "name"}},
		{"whitespace treated as {} missing required", "   ", []string{"demo", "name"}},
		{"null payload", `null`, []string{"demo", "object"}},
		{"array payload", `[]`, []string{"demo", "object"}},
		{"duplicate top-level key", `{"name":"a","name":"b"}`, []string{"demo", "duplicate key"}},
		{"duplicate nested key", `{"name":"a","meta":{"x":1,"x":2}}`, []string{"demo", "duplicate key", "meta.x"}},
		{"trailing json token", `{"name":"a"} {"name":"b"}`, []string{"demo", "trailing"}},
		{"unknown key and missing required", `{"alias":"a"}`, []string{"demo", "alias", "name", "count", "flag"}},
		{"null string field", `{"name":null}`, []string{"demo", "name", "string", "null"}},
		{"maxLength exceeded", `{"name":"abcdef"}`, []string{"demo", "name", "maxLength", "the limit is 5"}},
		{"enum mismatch", `{"name":"a","mode":"turbo"}`, []string{"demo", "mode", "fast", "safe"}},
		{"integer rejects float", `{"name":"a","count":1.5}`, []string{"demo", "count", "integer"}},
		{"integer rejects string", `{"name":"a","count":"1"}`, []string{"demo", "count", "integer"}},
		{"minimum violated", `{"name":"a","count":0}`, []string{"demo", "count", "1..10"}},
		{"maximum violated", `{"name":"a","count":11}`, []string{"demo", "count", "1..10"}},
		{"number minimum violated", `{"name":"a","ratio":0.1}`, []string{"demo", "ratio"}},
		{"boolean wrong type", `{"name":"a","flag":"true"}`, []string{"demo", "flag", "boolean"}},
		{"minItems violated", `{"name":"a","tags":[]}`, []string{"demo", "tags", "at least 1"}},
		{"maxItems violated", `{"name":"a","tags":["a","b","c"]}`, []string{"demo", "tags", "at most 2"}},
		{"items wrong type", `{"name":"a","tags":["a",42]}`, []string{"demo", "tags[1]", "string"}},
		{"nested missing required", `{"name":"a","strict_meta":{}}`, []string{"demo", "strict_meta.k"}},
		{"nested unknown field", `{"name":"a","strict_meta":{"k":"v","bogus":1}}`, []string{"demo", "strict_meta.bogus", "k"}},
	}

	before := calls.Load()
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			res := r.Run(context.Background(), Call{ID: "1", Name: "demo", Arguments: json.RawMessage(tc.payload)})
			if !res.IsError {
				t.Fatalf("payload %s unexpectedly succeeded", tc.payload)
			}
			if res.Blocked {
				t.Errorf("validation error must have Blocked=false, got true: %s", res.Text)
			}
			if res.Rule != "" {
				t.Errorf("validation error must have Rule=\"\", got %q: %s", res.Rule, res.Text)
			}
			for _, sub := range tc.wantSubs {
				if !strings.Contains(res.Text, sub) {
					t.Errorf("error %q missing expected substring %q", res.Text, sub)
				}
			}
		})
	}
	if calls.Load() != before {
		t.Fatalf("handler was invoked %d time(s) on invalid payloads", calls.Load()-before)
	}
}

func TestValidateCallAndConcurrentDispatch(t *testing.T) {
	r := NewRegistry(bus.New())
	if err := r.Register(BatchTool("devcouncil_read_file")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "custom_tool",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}`),
		},
		CustomArgValidation: true,
		Handler: func(context.Context, Call) Result {
			return Result{Text: "custom-handler-ran"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	if res := r.ValidateCall(BatchToolName, json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file","args":{"path":"a.go"}}]}`)); res != nil {
		t.Fatalf("valid batch call rejected: %+v", res)
	}
	if res := r.ValidateCall(BatchToolName, json.RawMessage(`{"calls":[{"tool":"devcouncil_read_file"}],"extra":true}`)); res == nil || !res.IsError || res.Blocked || res.Rule != "" {
		t.Fatalf("invalid batch call result = %+v, want error with Blocked=false Rule=\"\"", res)
	}
	if res := r.ValidateCall("does_not_exist", json.RawMessage(`{}`)); res == nil || !res.IsError {
		t.Fatalf("unknown tool ValidateCall = %+v, want error", res)
	}
	// CustomArgValidation defers to handler.
	if res := r.ValidateCall("custom_tool", json.RawMessage(`{"bogus":1}`)); res != nil {
		t.Fatalf("CustomArgValidation tool should defer to handler, got %+v", res)
	}
	if res := r.Run(context.Background(), Call{ID: "1", Name: "custom_tool", Arguments: json.RawMessage(`{"bogus":1}`)}); res.IsError || res.Text != "custom-handler-ran" {
		t.Fatalf("CustomArgValidation tool did not reach handler: %+v", res)
	}

	// Subset and MergeMissingFrom preserve compiled validators.
	sub := r.Subset(func(tl Tool) bool { return tl.Schema.Name == BatchToolName })
	if res := sub.ValidateCall(BatchToolName, json.RawMessage(`{"extra":1}`)); res == nil || !res.IsError {
		t.Fatalf("Subset lost compiled validator: %+v", res)
	}
	merged := NewRegistry(bus.New())
	merged.MergeMissingFrom(r)
	if res := merged.ValidateCall(BatchToolName, json.RawMessage(`{"extra":1}`)); res == nil || !res.IsError {
		t.Fatalf("MergeMissingFrom lost compiled validator: %+v", res)
	}

	// Concurrent validation safety under -race.
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				if res := r.ValidateCall(BatchToolName, json.RawMessage(`{"calls":[{"tool":"a","args":{"k":1}}]}`)); res != nil {
					t.Errorf("concurrent valid call failed: %+v", res)
				}
				if res := r.ValidateCall(BatchToolName, json.RawMessage(`{"wrong":1}`)); res == nil || !res.IsError {
					t.Errorf("concurrent invalid call succeeded: %+v", res)
				}
			}
		}()
	}
	wg.Wait()
}
