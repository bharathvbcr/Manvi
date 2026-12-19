package openaicompat

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestFallbackJSONArrayTaggedAndFenced(t *testing.T) {
	offered := []llm.ToolSchema{
		{Name: "read_file"},
		{Name: "write_file"},
	}

	t.Run("tagged JSON array returns all calls in order", func(t *testing.T) {
		raw := "Running two tools.\n<tool_call>\n" +
			`[{"name":"read_file","arguments":{"path":"a.go"}},{"tool":"write_file","parameters":{"path":"b.go","content":"ok"}}]` +
			"\n</tool_call>"
		cleaned, calls, malformed, format := extractFallbackToolCalls(raw, offered)
		if len(malformed) != 0 {
			t.Fatalf("unexpected malformed: %+v", malformed)
		}
		if format != FallbackHermes {
			t.Fatalf("format = %q, want %q", format, FallbackHermes)
		}
		if cleaned != "Running two tools." {
			t.Errorf("cleaned = %q, want %q", cleaned, "Running two tools.")
		}
		if len(calls) != 2 {
			t.Fatalf("len(calls) = %d, want 2", len(calls))
		}
		if calls[0].Name != "read_file" || string(calls[0].Arguments) != `{"path":"a.go"}` {
			t.Errorf("calls[0] = %+v", calls[0])
		}
		if calls[1].Name != "write_file" || string(calls[1].Arguments) != `{"path":"b.go","content":"ok"}` {
			t.Errorf("calls[1] = %+v", calls[1])
		}
		if calls[0].ID == "" || calls[1].ID == "" || calls[0].ID == calls[1].ID {
			t.Errorf("expected distinct non-empty IDs, got %q and %q", calls[0].ID, calls[1].ID)
		}
	})

	t.Run("fenced JSON array returns all calls in order", func(t *testing.T) {
		raw := "```json\n" +
			`[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"write_file","arguments":{"path":"b.go"}}]` +
			"\n```"
		cleaned, calls, malformed, format := extractFallbackToolCalls(raw, offered)
		if len(malformed) != 0 {
			t.Fatalf("unexpected malformed: %+v", malformed)
		}
		if format != FallbackFencedJSON {
			t.Fatalf("format = %q, want %q", format, FallbackFencedJSON)
		}
		if cleaned != "" {
			t.Errorf("cleaned = %q, want empty", cleaned)
		}
		if len(calls) != 2 {
			t.Fatalf("len(calls) = %d, want 2", len(calls))
		}
		if calls[0].Name != "read_file" || calls[1].Name != "write_file" {
			t.Errorf("unexpected call order: %+v", calls)
		}
	})

	t.Run("fenced JSON array immediately after json tag without whitespace", func(t *testing.T) {
		raw := "```json[{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}]```"
		_, calls, malformed, format := extractFallbackToolCalls(raw, offered)
		if len(malformed) != 0 || format != FallbackFencedJSON || len(calls) != 1 || calls[0].Name != "read_file" {
			t.Fatalf("got calls=%+v malformed=%+v format=%q", calls, malformed, format)
		}
	})

	t.Run("fenced array with embedded backticks in single-quoted string", func(t *testing.T) {
		raw := "```json\n[{'name':'write_file','arguments':{'path':'doc.md','content':'```go\npackage main\n```'}}]\n```"
		_, calls, malformed, format := extractFallbackToolCalls(raw, offered)
		if len(malformed) != 0 {
			t.Fatalf("unexpected malformed: %+v", malformed)
		}
		if format != FallbackFencedJSON || len(calls) != 1 {
			t.Fatalf("got format=%q len(calls)=%d", format, len(calls))
		}
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(calls[0].Arguments, &args); err != nil {
			t.Fatalf("unmarshal args: %v (%s)", err, calls[0].Arguments)
		}
		if args.Content != "```go\npackage main\n```" {
			t.Errorf("content = %q, want fenced go block", args.Content)
		}
	})

	t.Run("fenced array rejected as prose if any element is not offered", func(t *testing.T) {
		raw := "```json\n" +
			`[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"unoffered_tool","arguments":{}}]` +
			"\n```"
		cleaned, calls, malformed, format := extractFallbackToolCalls(raw, offered)
		if len(calls) != 0 || len(malformed) != 0 || format != FallbackNone {
			t.Fatalf("expected prose fallback, got calls=%+v malformed=%+v format=%q", calls, malformed, format)
		}
		if cleaned != raw {
			t.Errorf("prose text was altered: got %q", cleaned)
		}
	})

	t.Run("tagged array rejects entire block if any element is invalid", func(t *testing.T) {
		cases := []struct {
			name    string
			payload string
		}{
			{
				name:    "empty array",
				payload: `<tool_call>[]</tool_call>`,
			},
			{
				name:    "second element missing tool name",
				payload: `<tool_call>[{"name":"read_file","arguments":{"path":"a.go"}},{"arguments":{"path":"b.go"}}]</tool_call>`,
			},
			{
				name:    "second element non-object arguments",
				payload: `<tool_call>[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"write_file","arguments":"not-an-object"}]</tool_call>`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, calls, malformed, format := extractFallbackToolCalls(tc.payload, offered)
				if len(calls) != 0 || format != FallbackNone {
					t.Fatalf("expected 0 calls, got calls=%+v format=%q", calls, format)
				}
				if len(malformed) != 1 {
					t.Fatalf("expected 1 malformed entry, got %+v", malformed)
				}
			})
		}
	})
}

func TestTagFilterProtectsJSONArrayAndSingleQuotedStrings(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}}

	cases := []struct {
		name       string
		payload    string
		wantFirst  string
		wantSecond string
		wantCalls  int
	}{
		{
			name: "double-quoted array with embedded tool_call and think close tags",
			payload: `<tool_call>[{"name":"write_file","arguments":{"path":"a.txt","content":"keep </tool_call> and </think> intact"}},` +
				`{"name":"write_file","arguments":{"path":"b.txt","content":"also </think> here"}}]</tool_call>`,
			wantFirst:  "keep </tool_call> and </think> intact",
			wantSecond: "also </think> here",
			wantCalls:  2,
		},
		{
			name: "single-quoted array with embedded tags and escaped apostrophe",
			payload: `<tool_call>[{'name':'write_file','arguments':{'path':'a.txt','content':'it\'s </tool_call> and </think> intact'}},` +
				`{'name':'write_file','arguments':{'path':'b.txt','content':'second </think> value'}}]</tool_call>`,
			wantFirst:  "it's </tool_call> and </think> intact",
			wantSecond: "second </think> value",
			wantCalls:  2,
		},
	}

	for _, tc := range cases {
		for _, chunkSize := range []int{len(tc.payload), 1, 7} {
			t.Run(tc.name+"/chunk="+string(rune('0'+min(chunkSize, 9))), func(t *testing.T) {
				var f tagFilter
				var visible strings.Builder
				for i := 0; i < len(tc.payload); i += chunkSize {
					end := min(i+chunkSize, len(tc.payload))
					for _, c := range f.feed(tc.payload[i:end]) {
						visible.WriteString(c.text)
					}
				}
				visible.WriteString(f.flush().text)

				if f.prefillSuspected {
					t.Fatalf("embedded </think> inside tool_call triggered prefillSuspected")
				}
				if visible.String() != tc.payload {
					t.Fatalf("tagFilter altered payload:\n got: %q\nwant: %q", visible.String(), tc.payload)
				}

				_, calls, malformed, format := extractFallbackToolCalls(visible.String(), offered)
				if len(malformed) != 0 {
					t.Fatalf("unexpected malformed: %+v", malformed)
				}
				if format != FallbackHermes || len(calls) != tc.wantCalls {
					t.Fatalf("got format=%q len(calls)=%d, want %d", format, len(calls), tc.wantCalls)
				}
				var a1, a2 struct {
					Content string `json:"content"`
				}
				if err := json.Unmarshal(calls[0].Arguments, &a1); err != nil {
					t.Fatalf("unmarshal call 0: %v", err)
				}
				if err := json.Unmarshal(calls[1].Arguments, &a2); err != nil {
					t.Fatalf("unmarshal call 1: %v", err)
				}
				if a1.Content != tc.wantFirst {
					t.Errorf("call 0 content = %q, want %q", a1.Content, tc.wantFirst)
				}
				if a2.Content != tc.wantSecond {
					t.Errorf("call 1 content = %q, want %q", a2.Content, tc.wantSecond)
				}
			})
		}
	}
}

func TestSingleQuotedPythonDictAndControlCharRepair(t *testing.T) {
	t.Run("sanitizeJSONArgumentsReport repairs single quotes and python literals", func(t *testing.T) {
		raw := `{'path': 'a.go', 'enabled': True, 'dry_run': False, 'extra': None, 'msg': 'it\'s "quoted" \\ done', 'keep': "don't"}`
		got, repaired := sanitizeJSONArgumentsReport(raw)
		if !repaired {
			t.Fatalf("expected repaired=true")
		}
		if !json.Valid(got) {
			t.Fatalf("invalid JSON: %s", got)
		}
		var m map[string]any
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if m["path"] != "a.go" || m["enabled"] != true || m["dry_run"] != false || m["extra"] != nil {
			t.Errorf("unexpected decoded values: %#v", m)
		}
		if m["msg"] != `it's "quoted" \ done` {
			t.Errorf("msg = %q, want %q", m["msg"], `it's "quoted" \ done`)
		}
		if m["keep"] != "don't" {
			t.Errorf("keep = %q, want %q", m["keep"], "don't")
		}
	})

	t.Run("sanitizeJSONArgumentsReport escapes raw control characters", func(t *testing.T) {
		raw := "{\"text\": \"line1\nline2\r\n\tindented\x00\x1f\"}"
		got, repaired := sanitizeJSONArgumentsReport(raw)
		if !repaired {
			t.Fatalf("expected repaired=true")
		}
		if !json.Valid(got) {
			t.Fatalf("invalid JSON: %s", got)
		}
		var m struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(got, &m); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		want := "line1\nline2\r\n\tindented\x00\x1f"
		if m.Text != want {
			t.Errorf("text = %q, want %q", m.Text, want)
		}
	})

	t.Run("native streamed tool call repairs single-quoted dict and raw newlines", func(t *testing.T) {
		rawArgs := "{'path': 'main.go', 'flag': True, 'none': None, 'content': 'it\\'s \"ok\"\nline2\tindented'}"
		encodedArgs, _ := json.Marshal(rawArgs)
		frame := `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"write_file","arguments":` + string(encodedArgs) + `}}]},"finish_reason":"tool_calls"}]}`
		a := sseFallbackAdapter(t, frame, `data: [DONE]`)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: []llm.ToolSchema{{Name: "write_file"}}})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 {
			t.Fatalf("expected 1 tool call, got %d", len(calls))
		}
		if !resp.Decoding.ArgumentsRepaired {
			t.Errorf("expected ArgumentsRepaired=true")
		}
		var args struct {
			Path    string `json:"path"`
			Flag    bool   `json:"flag"`
			None    any    `json:"none"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(calls[0].Arguments, &args); err != nil {
			t.Fatalf("unmarshal: %v (%s)", err, calls[0].Arguments)
		}
		if args.Path != "main.go" || !args.Flag || args.None != nil || args.Content != "it's \"ok\"\nline2\tindented" {
			t.Errorf("unexpected decoded args: %+v", args)
		}
	})

	t.Run("does not repair unquoted JS keys or python tuples", func(t *testing.T) {
		for _, raw := range []string{
			`{name: "read_file", arguments: {path: "a.go"}}`,
			`{'coords': (1, 2)}`,
		} {
			got, repaired := sanitizeJSONArgumentsReport(raw)
			if repaired || json.Valid(got) {
				t.Errorf("expected %q to remain unrepaired invalid JSON, got repaired=%v valid=%v (%s)", raw, repaired, json.Valid(got), got)
			}
		}
	})
}

func TestExtractBestEffortNameSingleQuotes(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{
			name:    "single-quoted name key and value",
			payload: `{'name': 'read_file', 'arguments': {'path': 'a.go'`,
			want:    "read_file",
		},
		{
			name:    "single-quoted tool key and value",
			payload: `{'tool': 'write_file', 'arguments': broken}`,
			want:    "write_file",
		},
		{
			name:    "single-quoted array truncated",
			payload: `[{'name': 'read_file', 'arguments': {'path': 'a.go'`,
			want:    "read_file",
		},
		{
			name:    "mixed double key and single value",
			payload: `{"name": 'read_file', "arguments": broken`,
			want:    "read_file",
		},
		{
			name:    "escaped apostrophe in single-quoted name",
			payload: `{'name': 'my\'tool', 'arguments': broken`,
			want:    "my'tool",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractBestEffortName(tc.payload); got != tc.want {
				t.Errorf("extractBestEffortName(%q) = %q, want %q", tc.payload, got, tc.want)
			}
		})
	}
}

func TestRepairJSONStringsIsLinear(t *testing.T) {
	payload := `{'text': '` + strings.Repeat("a\"b\\'c\nd\te", 2000) + `', 'flag': True,}`

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	got := repairJSONLiterals(payload)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if !json.Valid([]byte(got)) {
		t.Fatalf("repaired payload is not valid JSON")
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 4<<20 {
		t.Errorf("repairJSONLiterals allocated %d bytes for a %d-byte payload", allocated, len(payload))
	}
	if elapsed > 250*time.Millisecond {
		t.Errorf("repairJSONLiterals took %v on a %d-byte payload", elapsed, len(payload))
	}
}
