package openaicompat

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestNormalizeLenientJSONSinglePass(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want map[string]any
	}{
		{
			name: "single-quoted python dict with literals and trailing commas",
			in:   `{'path': 'a.go', 'overwrite': True, 'dry_run': False, 'meta': None, 'tags': ['x', 'y',],}`,
			want: map[string]any{
				"path":      "a.go",
				"overwrite": true,
				"dry_run":   false,
				"meta":      nil,
				"tags":      []any{"x", "y"},
			},
		},
		{
			name: "single-quoted string with escaped single quote and raw double quote",
			in:   `{'msg': 'don\'t say "hello" to True, False, or None,}', 'ok': True,}`,
			want: map[string]any{
				"msg": `don't say "hello" to True, False, or None,}`,
				"ok":  true,
			},
		},
		{
			name: "raw control characters inside single and double quoted strings",
			in:   "{\"a\": \"line1\nline2\r\t\x00\x01\x1f\", 'b': 'col1\tcol2\nrow2\b\f'}",
			want: map[string]any{
				"a": "line1\nline2\r\t\x00\x01\x1f",
				"b": "col1\tcol2\nrow2\b\f",
			},
		},
		{
			name: "multi-byte utf8 and identifier boundaries preserved",
			in:   `{'text': '日本語, True, None', 'True_key': 'False_val', 'flag': True}`,
			want: map[string]any{
				"text":     "日本語, True, None",
				"True_key": "False_val",
				"flag":     true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := normalizeLenientJSON(tc.in)
			if !json.Valid([]byte(out)) {
				t.Fatalf("normalizeLenientJSON produced invalid JSON: %s", out)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("json.Unmarshal failed: %v\nnormalized: %s", err, out)
			}
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(tc.want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("got %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

func TestNormalizeLenientJSONLeavesUnterminatedStringsInvalid(t *testing.T) {
	cases := []string{
		`{'name': 'read_file', 'arguments': {'path': 'unterminated`,
		`{"name": "read_file", "arguments": {"path": "unterminated\`,
		`{'name': 'read_file', 'arguments': {'path': 'unterminated\`,
	}
	for _, in := range cases {
		out := normalizeLenientJSON(in)
		if json.Valid([]byte(out)) {
			t.Errorf("unterminated input %q normalized to valid JSON %q", in, out)
		}
	}
}

func TestNormalizeLenientJSONScalesLinearly(t *testing.T) {
	const items = 8192
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < items; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("{'k':'v\n1','ok':True,'n':None,}")
	}
	b.WriteString(",]")
	payload := b.String()

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	out := normalizeLenientJSON(payload)
	elapsed := time.Since(start)
	runtime.ReadMemStats(&after)

	if !json.Valid([]byte(out)) {
		t.Fatalf("normalized payload is not valid JSON")
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	if allocated > 4<<20 {
		t.Errorf("normalizeLenientJSON allocated %d bytes for %d-byte input", allocated, len(payload))
	}
	if elapsed > 250*time.Millisecond {
		t.Errorf("normalizeLenientJSON took %v for %d-byte input", elapsed, len(payload))
	}
}

func BenchmarkNormalizeLenientJSON(b *testing.B) {
	for _, count := range []int{128, 256, 512} {
		b.Run(fmt.Sprintf("items=%d", count), func(b *testing.B) {
			var sb strings.Builder
			sb.WriteString("[")
			for i := 0; i < count; i++ {
				if i > 0 {
					sb.WriteByte(',')
				}
				sb.WriteString("{'name':'write_file','arguments':{'content':'line1\nline2','overwrite':True,'meta':None,},}")
			}
			sb.WriteString(",]")
			payload := sb.String()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = normalizeLenientJSON(payload)
			}
		})
	}
}

func TestNativeStreamedToolCallNormalizesSingleQuotesAndRawNewlines(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}}
	rawArgs := "{'path': 'a.go', 'content': 'package main\nfunc main() {}\n', 'overwrite': True,}"
	wireArgs, err := json.Marshal(rawArgs)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("repairs under normal stop and sets Repaired flag", func(t *testing.T) {
		a := sseStream(t,
			fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"write_file","arguments":%s}}]}}]}`, wireArgs),
			`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].Name != "write_file" {
			t.Fatalf("calls = %+v, want 1 write_file call", calls)
		}
		if !resp.Decoding.ArgumentsRepaired {
			t.Errorf("expected Decoding.ArgumentsRepaired = true")
		}
		var args map[string]any
		if err := json.Unmarshal(calls[0].Arguments, &args); err != nil {
			t.Fatalf("unmarshal arguments: %v", err)
		}
		if args["path"] != "a.go" || args["content"] != "package main\nfunc main() {}\n" || args["overwrite"] != true {
			t.Errorf("unexpected decoded args: %#v", args)
		}
	})

	t.Run("bypasses repair under StopMaxTokens", func(t *testing.T) {
		a := sseStream(t,
			fmt.Sprintf(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"write_file","arguments":%s}}]}}]}`, wireArgs),
			`data: {"choices":[{"finish_reason":"length"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 valid calls under StopMaxTokens, got %+v", resp.Message.ToolCalls())
		}
		if resp.Decoding.ArgumentsRepaired {
			t.Errorf("expected Decoding.ArgumentsRepaired = false under StopMaxTokens")
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
			t.Fatalf("malformed = %+v, want 1 write_file malformed entry", resp.Malformed)
		}
	})
}

func TestFallbackTaggedAndFencedJSONArraysAndPythonSyntax(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "write_file"}}

	t.Run("tagged python-style array with embedded closing tags and raw newlines", func(t *testing.T) {
		content := "Working.\n<tool_call>\n[\n" +
			"  {'name': 'write_file', 'arguments': {'path': 'a.txt', 'content': 'keep </tool_call> and </think>\nline2', 'overwrite': True,},},\n" +
			"  {'name': 'read_file', 'arguments': {'path': 'b.txt', 'meta': None,},},\n" +
			"]\n</tool_call>"

		// Stream in small chunks to exercise tagFilter streaming state across boundaries.
		var chunks []string
		for i := 0; i < len(content); i += 11 {
			end := min(i+11, len(content))
			chunks = append(chunks, sseContentChunk(t, content[i:end]))
		}
		chunks = append(chunks, `data: {"choices":[{"finish_reason":"stop"}]}`, `data: [DONE]`)

		a := sseFallbackAdapter(t, chunks...)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 2 {
			t.Fatalf("calls = %+v, want 2 calls", calls)
		}
		if calls[0].Name != "write_file" || calls[1].Name != "read_file" {
			t.Fatalf("call names = %q, %q", calls[0].Name, calls[1].Name)
		}
		if resp.Decoding.FallbackFormat != string(FallbackHermes) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackHermes)
		}
		if resp.Message.Text() != "Working." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Working.")
		}
		var first map[string]any
		if err := json.Unmarshal(calls[0].Arguments, &first); err != nil {
			t.Fatalf("unmarshal first args: %v", err)
		}
		if first["content"] != "keep </tool_call> and </think>\nline2" {
			t.Errorf("first content = %q", first["content"])
		}
		if first["overwrite"] != true {
			t.Errorf("first overwrite = %#v, want true", first["overwrite"])
		}
	})

	t.Run("fenced array with embedded triple backticks and no newline after json tag", func(t *testing.T) {
		content := "Writing.\n```json[{'name': 'write_file', 'arguments': {'path': 'doc.md', 'content': '```go\nfmt.Println()\n```'}}, {'name': 'read_file', 'arguments': {'path': 'a.go'}}]\n```"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 2 {
			t.Fatalf("calls = %+v, want 2 calls", calls)
		}
		if calls[0].Name != "write_file" || calls[1].Name != "read_file" {
			t.Fatalf("call names = %q, %q", calls[0].Name, calls[1].Name)
		}
		if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
		}
		var first map[string]any
		if err := json.Unmarshal(calls[0].Arguments, &first); err != nil {
			t.Fatalf("unmarshal first args: %v", err)
		}
		if first["content"] != "```go\nfmt.Println()\n```" {
			t.Errorf("first content = %q", first["content"])
		}
	})

	t.Run("fenced array with unoffered tool stays prose", func(t *testing.T) {
		content := "Example:\n```json\n[{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}},{\"name\":\"unknown_tool\",\"arguments\":{}}]\n```"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 || len(resp.Malformed) != 0 {
			t.Fatalf("expected prose, got calls=%+v malformed=%+v", resp.Message.ToolCalls(), resp.Malformed)
		}
		if resp.Message.Text() != content {
			t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), content)
		}
	})
}

func TestFallbackMalformedSingleQuotedAndArrayReportsAccurateName(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "write_file"}}
	cases := []struct {
		name     string
		content  string
		wantName string
	}{
		{
			name:     "unterminated single-quoted tagged call",
			content:  `<tool_call>{'name': 'write_file', 'arguments': {'path': 'a.go`,
			wantName: "write_file",
		},
		{
			name:     "broken single-quoted array with tool key",
			content:  `<tool_call>[{'tool': 'read_file', 'arguments': {broken}]</tool_call>`,
			wantName: "read_file",
		},
		{
			name:     "array with second call having non-object arguments rejects whole array",
			content:  `<tool_call>[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"write_file","arguments":"bad"}]</tool_call>`,
			wantName: "write_file",
		},
		{
			name:     "unterminated single-quoted fenced array",
			content:  "```json\n[{'name': 'write_file', 'arguments': {'content': '```go\nfmt.Println()\n```",
			wantName: "write_file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.content),
				`data: {"choices":[{"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
			if len(resp.Message.ToolCalls()) != 0 {
				t.Fatalf("expected 0 valid calls, got %+v", resp.Message.ToolCalls())
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("expected 1 malformed call, got %+v", resp.Malformed)
			}
			if resp.Malformed[0].Name != tc.wantName {
				t.Errorf("Malformed[0].Name = %q, want %q", resp.Malformed[0].Name, tc.wantName)
			}
		})
	}
}
