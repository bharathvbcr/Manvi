package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBatchNormalizesEnvelopeAndInnerArgs(t *testing.T) {
	type readArgs struct {
		Path    string  `json:"path"`
		Limit   int     `json:"limit,omitempty"`
		Ratio   float64 `json:"ratio,omitempty"`
		Verbose bool    `json:"verbose,omitempty"`
		Hint    string  `json:"hint,omitempty"`
	}
	var mu sync.Mutex
	var gotArgs []readArgs

	turns := []replay.Turn{
		toolTurn("b1", tools.BatchToolName, `{
			"calls": [
				{
					"tool": "devcouncil_read_file",
					"args": {"path": "a.go", "limit": "10", "ratio": "0.5", "verbose": "true", "hint": null},
					"max_lines": "2",
					"match": null
				},
				{
					"tool": "devcouncil_read_file",
					"args": "{\"path\":\"b.go\",\"limit\":\"5\",\"verbose\":\"false\",\"hint\":null}",
					"max_lines": null
				}
			]
		}`),
		textTurn("done"),
	}

	h := build(t, turns, nil)
	withBatch(t, h)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			Description: "read a file",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"additionalProperties": false,
				"properties": {
					"path": {"type": "string"},
					"limit": {"type": "integer", "minimum": 1, "maximum": 100},
					"ratio": {"type": "number"},
					"verbose": {"type": "boolean"},
					"hint": {"type": "string"}
				}
			}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var a readArgs
			dec := json.NewDecoder(strings.NewReader(string(call.Arguments)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&a); err != nil {
				return tools.Errorf("decode failed: %v", err)
			}
			mu.Lock()
			gotArgs = append(gotArgs, a)
			mu.Unlock()
			return tools.Result{Text: "line1\nline2\nline3\n"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if out.Final.Text() != "done" {
		t.Fatalf("Final = %q, want done", out.Final.Text())
	}
	resText := toolResults(t, h)["b1"]
	if strings.Contains(resText, "refused") || strings.Contains(resText, "error") {
		t.Fatalf("expected both normalized batch items to succeed, got:\n%s", resText)
	}
	// First item had max_lines: "2", so line3 must be cut.
	if !strings.Contains(resText, "line2") {
		t.Fatalf("expected line2 in batch result, got:\n%s", resText)
	}
	if len(gotArgs) != 2 {
		t.Fatalf("got %d inner calls, want 2", len(gotArgs))
	}
	seen := map[string]readArgs{}
	for _, a := range gotArgs {
		seen[a.Path] = a
	}
	aGo := seen["a.go"]
	if aGo.Limit != 10 || aGo.Ratio != 0.5 || !aGo.Verbose || aGo.Hint != "" {
		t.Errorf("a.go args = %+v, want limit=10 ratio=0.5 verbose=true hint=\"\"", aGo)
	}
	bGo := seen["b.go"]
	if bGo.Limit != 5 || bGo.Verbose || bGo.Hint != "" {
		t.Errorf("b.go args = %+v, want limit=5 verbose=false hint=\"\"", bGo)
	}
}

func TestBatchRejectsInvalidEnvelopeAndTagsSchemaValidationError(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("noop")}, nil)
	withBatch(t, h)
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			Description: "read a file",
			InputSchema: json.RawMessage(`{
				"type": "object",
				"required": ["path"],
				"additionalProperties": false,
				"properties": {
					"path": {"type": "string"},
					"limit": {"type": "integer", "minimum": 1}
				}
			}`),
		},
		ReadOnly:  true,
		Batchable: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatal(err)
	}
	h.loop.offered = schemaNames(h.loop.schemas())

	cases := []struct {
		name string
		raw  string
	}{
		{"fractional string max_lines", `{"calls":[{"tool":"devcouncil_read_file","args":{"path":"a.go"},"max_lines":"1.5"}]}`},
		{"out of range string max_lines", `{"calls":[{"tool":"devcouncil_read_file","args":{"path":"a.go"},"max_lines":"2001"}]}`},
		{"required null inner arg", `{"calls":[{"tool":"devcouncil_read_file","args":{"path":null}}]}`},
		{"fractional string inner integer", `{"calls":[{"tool":"devcouncil_read_file","args":{"path":"a.go","limit":"1.5"}}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out Outcome
			var tally stepTally
			res, _, err := h.loop.runBatch(context.Background(), &out, &tally, tools.Call{
				ID:        "b1",
				Name:      tools.BatchToolName,
				Arguments: json.RawMessage(tc.raw),
			})
			if err != nil {
				t.Fatalf("runBatch error: %v", err)
			}
			if !res.IsError || !res.SchemaValidationError {
				t.Fatalf("%s: got IsError=%v SchemaValidationError=%v text=%q", tc.name, res.IsError, res.SchemaValidationError, res.Text)
			}
		})
	}
}
