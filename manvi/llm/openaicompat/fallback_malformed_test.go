package openaicompat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func sseFallbackAdapter(t *testing.T, frames ...string) *Adapter {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = w.Write([]byte(f + "\n\n"))
		}
	}))
	t.Cleanup(srv.Close)
	return New(Options{
		Name:             "local",
		BaseURL:          srv.URL,
		TextToolFallback: true,
		Validate:         func(llm.Request) error { return nil },
		Header:           func() (http.Header, error) { return http.Header{}, nil },
	})
}

func sseContentChunk(t *testing.T, content string) string {
	t.Helper()
	b, err := json.Marshal(content)
	if err != nil {
		t.Fatalf("marshal content: %v", err)
	}
	return `data: {"choices":[{"delta":{"content":` + string(b) + `}}]}`
}

func TestFallbackUnterminatedToolCallReportsMalformedAndStripsMarkup(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}}
	cases := []struct {
		name     string
		content  string
		wantName string
		wantText string
	}{
		{
			name:     "truncated json under max_tokens",
			content:  `Working on it. <tool_call>{"name":"write_file","arguments":{"path":"a.go","content":"pack`,
			wantName: "write_file",
			wantText: "Working on it.",
		},
		{
			name:     "truncated xml under max_tokens",
			content:  "Reading now.\n<tool_call>\n<function=write_file>\n<parameter=path>\na.go",
			wantName: "write_file",
			wantText: "Reading now.",
		},
		{
			name:     "bare opening tag",
			content:  "Starting <tool_call>",
			wantName: "",
			wantText: "Starting",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.content),
				`data: {"choices":[{"finish_reason":"length"}]}`,
				`data: [DONE]`,
			)
			s, err := a.Stream(t.Context(), llm.Request{Model: "m", Tools: offered})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			defer func() { _ = s.Close() }()
			for {
				if _, err := s.Next(); err != nil {
					break
				}
			}

			first, err := s.Response()
			if err != nil {
				t.Fatalf("Response: %v", err)
			}
			if first.StopReason != llm.StopMaxTokens {
				t.Errorf("StopReason = %q, want %q", first.StopReason, llm.StopMaxTokens)
			}
			if len(first.Message.ToolCalls()) != 0 {
				t.Fatalf("expected 0 valid calls, got %+v", first.Message.ToolCalls())
			}
			if len(first.Malformed) != 1 {
				t.Fatalf("expected 1 malformed call, got %d: %+v", len(first.Malformed), first.Malformed)
			}
			if first.Malformed[0].ID == "" {
				t.Error("malformed call has empty ID")
			}
			if first.Malformed[0].Name != tc.wantName {
				t.Errorf("malformed Name = %q, want %q", first.Malformed[0].Name, tc.wantName)
			}
			if !strings.Contains(first.Malformed[0].Reason, "unterminated <tool_call>") {
				t.Errorf("malformed Reason = %q, want mention of unterminated <tool_call>", first.Malformed[0].Reason)
			}
			if got := first.Message.Text(); got != tc.wantText {
				t.Errorf("Message.Text() = %q, want %q", got, tc.wantText)
			}
			if strings.Contains(first.Message.Text(), "<tool_call>") {
				t.Errorf("raw <tool_call> leaked into Message.Text(): %q", first.Message.Text())
			}

			// Verify Response() idempotence with fallback malformed entries.
			second, err := s.Response()
			if err != nil {
				t.Fatalf("Response (second call): %v", err)
			}
			if len(second.Malformed) != len(first.Malformed) {
				t.Errorf("Response not idempotent: first=%d malformed, second=%d malformed",
					len(first.Malformed), len(second.Malformed))
			}
			if second.Message.Text() != first.Message.Text() || second.StopReason != first.StopReason {
				t.Errorf("Response not idempotent: text/stop changed between calls")
			}
		})
	}
}

func TestFallbackClosedMalformedToolCallsReportBoundedReasons(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	longGarbage := strings.Repeat("x", 400)
	cases := []struct {
		name     string
		content  string
		wantName string
	}{
		{
			name:     "broken json",
			content:  `Checking. <tool_call>{"name":"read_file","arguments":{broken}</tool_call>`,
			wantName: "read_file",
		},
		{
			name:     "scalar arguments",
			content:  `Checking. <tool_call>{"name":"read_file","arguments":42}</tool_call>`,
			wantName: "read_file",
		},
		{
			name:     "non-object string arguments",
			content:  `Checking. <tool_call>{"name":"read_file","arguments":"hello"}</tool_call>`,
			wantName: "read_file",
		},
		{
			name:     "array arguments",
			content:  `Checking. <tool_call>{"name":"read_file","arguments":[1,2]}</tool_call>`,
			wantName: "read_file",
		},
		{
			name:     "unclosed xml parameter tag",
			content:  `Checking. <tool_call><function=read_file><parameter=path>a.go</tool_call>`,
			wantName: "read_file",
		},
		{
			name:     "empty tool_call block",
			content:  `Checking. <tool_call></tool_call>`,
			wantName: "",
		},
		{
			name:     "long broken payload is bounded",
			content:  `Checking. <tool_call>{"name":"read_file","arguments":"` + longGarbage + `"}</tool_call>`,
			wantName: "read_file",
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
				t.Fatalf("expected 1 malformed call, got %d: %+v", len(resp.Malformed), resp.Malformed)
			}
			if resp.Malformed[0].Name != tc.wantName {
				t.Errorf("Name = %q, want %q", resp.Malformed[0].Name, tc.wantName)
			}
			if resp.Malformed[0].Reason == "" {
				t.Error("Reason is empty")
			}
			if len(resp.Malformed[0].Reason) > 256 {
				t.Errorf("Reason was not bounded (%d bytes): %q", len(resp.Malformed[0].Reason), resp.Malformed[0].Reason)
			}
			if strings.Contains(resp.Message.Text(), "<tool_call>") {
				t.Errorf("raw <tool_call> leaked into Message.Text(): %q", resp.Message.Text())
			}
			if resp.Message.Text() != "Checking." {
				t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Checking.")
			}
		})
	}
}

func TestFallbackNullArgumentsNormalizeToEmptyObject(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "status"}}
	cases := []struct {
		name    string
		payload string
	}{
		{"arguments null", `<tool_call>{"name":"status","arguments":null}</tool_call>`},
		{"parameters null", `<tool_call>{"name":"status","parameters":null}</tool_call>`},
		{"python None arguments", `<tool_call>{"name":"status","arguments":None}</tool_call>`},
		{"both arguments and parameters null", `<tool_call>{"name":"status","arguments":null,"parameters":null}</tool_call>`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.payload),
				`data: {"choices":[{"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
			if len(resp.Malformed) != 0 {
				t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
			}
			calls := resp.Message.ToolCalls()
			if len(calls) != 1 {
				t.Fatalf("expected 1 call, got %d", len(calls))
			}
			if calls[0].Name != "status" {
				t.Errorf("Name = %q, want status", calls[0].Name)
			}
			if string(calls[0].Arguments) != "{}" {
				t.Errorf("Arguments = %s, want {}", calls[0].Arguments)
			}
			if resp.StopReason != llm.StopToolUse {
				t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
			}
		})
	}
}

func TestFallbackMixedValidAndMalformedSetsStopToolUse(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "write_file"}}
	cases := []struct {
		name          string
		content       string
		finishReason  string
		wantStop      llm.StopReason
		wantMalformed int
	}{
		{
			name:          "one valid and one unterminated under length",
			content:       `<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call><tool_call>{"name":"write_file","arguments":{"path":"b.go","content":"cut`,
			finishReason:  "length",
			wantStop:      llm.StopMaxTokens,
			wantMalformed: 1,
		},
		{
			name:          "one valid and two broken under stop",
			content:       `Doing both. <tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call><tool_call>{"name":"write_file","arguments":42}</tool_call><tool_call>not json</tool_call>`,
			finishReason:  "stop",
			wantStop:      llm.StopToolUse,
			wantMalformed: 2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.content),
				`data: {"choices":[{"finish_reason":"`+tc.finishReason+`"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
			calls := resp.Message.ToolCalls()
			if len(calls) != 1 || calls[0].Name != "read_file" {
				t.Fatalf("calls = %+v, want 1 read_file call", calls)
			}
			if len(resp.Malformed) != tc.wantMalformed {
				t.Fatalf("malformed = %d (%+v), want %d", len(resp.Malformed), resp.Malformed, tc.wantMalformed)
			}
			if resp.StopReason != tc.wantStop {
				t.Errorf("StopReason = %q, want %q", resp.StopReason, tc.wantStop)
			}
			if strings.Contains(resp.Message.Text(), "<tool_call>") {
				t.Errorf("raw <tool_call> leaked into text: %q", resp.Message.Text())
			}
		})
	}
}

func TestFallbackProseAndFencedExamplesNeverEmitMalformed(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	cases := []struct {
		name  string
		text  string
		tools []llm.ToolSchema
	}{
		{
			name:  "ordinary prose",
			text:  "Everything looks good; no changes needed.",
			tools: offered,
		},
		{
			name:  "fenced json with unoffered name",
			text:  "```json\n{\"name\": \"my-pkg\", \"version\": \"1.0.0\"}\n```",
			tools: offered,
		},
		{
			name:  "fenced broken json",
			text:  "```json\n{not valid json\n```",
			tools: offered,
		},
		{
			name:  "chat-only mode quoting tool_call",
			text:  `To invoke a tool, emit <tool_call>{"name":"read_file","arguments":{}}</tool_call>.`,
			tools: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.text),
				`data: {"choices":[{"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: tc.tools})
			if len(resp.Message.ToolCalls()) != 0 {
				t.Fatalf("unexpected calls: %+v", resp.Message.ToolCalls())
			}
			if len(resp.Malformed) != 0 {
				t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
			}
			if resp.Message.Text() != tc.text {
				t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), tc.text)
			}
		})
	}
}

func TestRecoverFromTextSurfacesFallbackMalformedCalls(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	raw := `<think>planning</think>Trying now. <tool_call>{"name":"read_file","arguments":{"path":"a.go"`

	rec := RecoverFromText(raw, offered, false)
	if rec.Reasoning != "planning" {
		t.Errorf("Reasoning = %q, want %q", rec.Reasoning, "planning")
	}
	if rec.Text != "Trying now." {
		t.Errorf("Text = %q, want %q", rec.Text, "Trying now.")
	}
	if len(rec.Calls) != 0 {
		t.Fatalf("expected 0 calls, got %+v", rec.Calls)
	}
	if len(rec.Malformed) != 1 {
		t.Fatalf("expected 1 malformed call, got %d: %+v", len(rec.Malformed), rec.Malformed)
	}
	if rec.Malformed[0].Name != "read_file" {
		t.Errorf("Malformed[0].Name = %q, want %q", rec.Malformed[0].Name, "read_file")
	}
	if rec.Malformed[0].Reason == "" {
		t.Error("Malformed[0].Reason is empty")
	}
}

func TestFallbackUnterminatedFencedCallReportsMalformedAndStripsMarkup(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}}
	longContent := strings.Repeat("x", 400)
	cases := []struct {
		name     string
		content  string
		wantName string
		wantText string
	}{
		{
			name:     "truncated fenced json with language tag",
			content:  "Working on it.\n```json\n{\"name\":\"write_file\",\"arguments\":{\"path\":\"a.go\",\"content\":\"pack",
			wantName: "write_file",
			wantText: "Working on it.",
		},
		{
			name:     "truncated fenced json without language tag",
			content:  "Starting.\n```\n{\"name\":\"write_file\",\"arguments\":{\"path\":\"a.go\",\"content\":\"pack",
			wantName: "write_file",
			wantText: "Starting.",
		},
		{
			name:     "long truncated fenced json is bounded",
			content:  "Writing.\n```json\n{\"name\":\"write_file\",\"arguments\":{\"path\":\"a.go\",\"content\":\"" + longContent,
			wantName: "write_file",
			wantText: "Writing.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.content),
				`data: {"choices":[{"finish_reason":"length"}]}`,
				`data: [DONE]`,
			)
			s, err := a.Stream(t.Context(), llm.Request{Model: "m", Tools: offered})
			if err != nil {
				t.Fatalf("Stream: %v", err)
			}
			defer func() { _ = s.Close() }()
			for {
				if _, err := s.Next(); err != nil {
					break
				}
			}

			first, err := s.Response()
			if err != nil {
				t.Fatalf("Response: %v", err)
			}
			if first.StopReason != llm.StopMaxTokens {
				t.Errorf("StopReason = %q, want %q", first.StopReason, llm.StopMaxTokens)
			}
			if len(first.Message.ToolCalls()) != 0 {
				t.Fatalf("expected 0 valid calls, got %+v", first.Message.ToolCalls())
			}
			if len(first.Malformed) != 1 {
				t.Fatalf("expected 1 malformed call, got %d: %+v", len(first.Malformed), first.Malformed)
			}
			if first.Malformed[0].ID == "" {
				t.Error("malformed call has empty ID")
			}
			if first.Malformed[0].Name != tc.wantName {
				t.Errorf("malformed Name = %q, want %q", first.Malformed[0].Name, tc.wantName)
			}
			if !strings.Contains(first.Malformed[0].Reason, "unterminated fenced tool call") {
				t.Errorf("malformed Reason = %q, want mention of unterminated fenced tool call", first.Malformed[0].Reason)
			}
			if len(first.Malformed[0].Reason) > 256 {
				t.Errorf("Reason was not bounded (%d bytes): %q", len(first.Malformed[0].Reason), first.Malformed[0].Reason)
			}
			if got := first.Message.Text(); got != tc.wantText {
				t.Errorf("Message.Text() = %q, want %q", got, tc.wantText)
			}
			if strings.Contains(first.Message.Text(), "```") {
				t.Errorf("raw fence leaked into Message.Text(): %q", first.Message.Text())
			}

			second, err := s.Response()
			if err != nil {
				t.Fatalf("Response (second call): %v", err)
			}
			if len(second.Malformed) != len(first.Malformed) || second.Message.Text() != first.Message.Text() {
				t.Errorf("Response not idempotent between calls")
			}
		})
	}
}

func TestFallbackValidFencedCallFollowedByUnterminatedFencedCall(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "write_file"}}

	t.Run("adjacent valid and unterminated fenced calls", func(t *testing.T) {
		content := "Doing both.\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```\n```json\n{\"name\":\"write_file\",\"arguments\":{\"path\":\"b.go\",\"content\":\"cut"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"length"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if resp.StopReason != llm.StopMaxTokens {
			t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopMaxTokens)
		}
		if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].Name != "read_file" {
			t.Fatalf("calls = %+v, want 1 read_file call", calls)
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
			t.Fatalf("malformed = %+v, want 1 write_file malformed call", resp.Malformed)
		}
		if resp.Malformed[0].ID == "" || resp.Malformed[0].ID == calls[0].ID {
			t.Errorf("malformed ID = %q, valid call ID = %q (want distinct non-empty IDs)", resp.Malformed[0].ID, calls[0].ID)
		}
		if resp.Message.Text() != "Doing both." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Doing both.")
		}
		if strings.Contains(resp.Message.Text(), "```") {
			t.Errorf("raw fence leaked into Message.Text(): %q", resp.Message.Text())
		}
	})

	t.Run("prose between valid fenced call and unterminated fenced call fails closed", func(t *testing.T) {
		content := "Example:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```\nAnd another example:\n```json\n{\"name\":\"write_file\",\"arguments\":{\"path\":\"b.go\",\"content\":\"cut"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"length"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 calls when prose separates fences, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("expected 0 malformed calls when prose separates fences, got %+v", resp.Malformed)
		}
		if resp.Message.Text() != content {
			t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), content)
		}
	})
}

func TestFallbackUnterminatedNonToolFenceLeftAsProse(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	cases := []struct {
		name  string
		text  string
		tools []llm.ToolSchema
	}{
		{
			name:  "unclosed json fence with unoffered name",
			text:  "Here is package.json:\n```json\n{\"name\":\"my-pkg\",\"version\":\"1.0",
			tools: offered,
		},
		{
			name:  "unclosed code fence without tool name",
			text:  "Code snippet:\n```go\nfunc main() {\n\tfmt.Println(\"hi",
			tools: offered,
		},
		{
			name:  "unclosed offered tool fence in chat-only mode",
			text:  "Example:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go",
			tools: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.text),
				`data: {"choices":[{"finish_reason":"length"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: tc.tools})
			if len(resp.Message.ToolCalls()) != 0 {
				t.Fatalf("unexpected calls: %+v", resp.Message.ToolCalls())
			}
			if len(resp.Malformed) != 0 {
				t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
			}
			if resp.Message.Text() != tc.text {
				t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), tc.text)
			}
		})
	}
}

func TestFallbackSkipsJSONRepairUnderStopMaxTokens(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	cases := []struct {
		name    string
		content string
	}{
		{
			name:    "trailing comma in tagged call",
			content: `<tool_call>{"name":"read_file","arguments":{"path":"a.go",}}</tool_call>`,
		},
		{
			name:    "stringified arguments in tagged call",
			content: `<tool_call>{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}</tool_call>`,
		},
		{
			name:    "single-quoted python dict in tagged call",
			content: `<tool_call>{'name':'read_file','arguments':{'path':'a.go','flag':True}}</tool_call>`,
		},
		{
			name:    "raw newline inside string in tagged call",
			content: "<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\",\"note\":\"line1\nline2\"}}</tool_call>",
		},
		{
			name:    "single-quoted array in tagged call",
			content: `<tool_call>[{'name':'read_file','arguments':{'path':'a.go'}},{'name':'read_file','arguments':{'path':'b.go'}}]</tool_call>`,
		},
		{
			name:    "truncated array in tagged call",
			content: `<tool_call>[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"read_file","arguments":{"path":"b`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+" under length cap", func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.content),
				`data: {"choices":[{"finish_reason":"length"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
			if len(resp.Message.ToolCalls()) != 0 {
				t.Fatalf("expected 0 valid calls when repair is skipped under StopMaxTokens, got %+v", resp.Message.ToolCalls())
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("expected 1 malformed call, got %d: %+v", len(resp.Malformed), resp.Malformed)
			}
			if resp.Malformed[0].Name != "read_file" {
				t.Errorf("Malformed[0].Name = %q, want %q", resp.Malformed[0].Name, "read_file")
			}
		})

		t.Run(tc.name+" under usage output cap with stop finish_reason", func(t *testing.T) {
			a := sseFallbackAdapter(t,
				sseContentChunk(t, tc.content),
				`data: {"choices":[{"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":64}}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered, MaxTokens: 64})
			if len(resp.Message.ToolCalls()) != 0 {
				t.Fatalf("expected 0 valid calls when usage hits MaxTokens, got %+v", resp.Message.ToolCalls())
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("expected 1 malformed call, got %d: %+v", len(resp.Malformed), resp.Malformed)
			}
		})
	}
}

func TestFallbackClosedMalformedFencedCallsReportMalformed(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	longGarbage := strings.Repeat("x", 400)
	cases := []struct {
		name     string
		content  string
		wantName string
		wantText string
	}{
		{
			name:     "broken json in closed fence",
			content:  "Checking.\n```json\n{\"name\":\"read_file\",\"arguments\":{broken}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "scalar arguments in closed fence",
			content:  "Checking.\n```json\n{\"name\":\"read_file\",\"arguments\":42}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "non-object string arguments in closed fence",
			content:  "Checking.\n```json\n{\"name\":\"read_file\",\"arguments\":\"hello\"}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "array arguments in closed fence",
			content:  "Checking.\n```json\n{\"name\":\"read_file\",\"arguments\":[1,2]}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "uppercase JSON tag in closed malformed fence",
			content:  "Checking.\n```JSON\n{\"name\":\"read_file\",\"arguments\":{broken}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "jsonc tag in closed malformed fence",
			content:  "Checking.\n```jsonc\n{\"name\":\"read_file\",\"arguments\":42}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "JSON5 tag in closed malformed fence",
			content:  "Checking.\n```JSON5\n{\"name\":\"read_file\",\"arguments\":[1]}\n```",
			wantName: "read_file",
			wantText: "Checking.",
		},
		{
			name:     "long broken payload in closed fence is bounded",
			content:  "Checking.\n```json\n{\"name\":\"read_file\",\"arguments\":\"" + longGarbage + "\"}\n```",
			wantName: "read_file",
			wantText: "Checking.",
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
				t.Fatalf("expected 1 malformed call, got %d: %+v", len(resp.Malformed), resp.Malformed)
			}
			if resp.Malformed[0].ID == "" {
				t.Error("malformed call has empty ID")
			}
			if resp.Malformed[0].Name != tc.wantName {
				t.Errorf("Name = %q, want %q", resp.Malformed[0].Name, tc.wantName)
			}
			if resp.Malformed[0].Reason == "" {
				t.Error("Reason is empty")
			}
			if len(resp.Malformed[0].Reason) > 256 {
				t.Errorf("Reason was not bounded (%d bytes): %q", len(resp.Malformed[0].Reason), resp.Malformed[0].Reason)
			}
			if got := resp.Message.Text(); got != tc.wantText {
				t.Errorf("Message.Text() = %q, want %q", got, tc.wantText)
			}
			if strings.Contains(resp.Message.Text(), "```") {
				t.Errorf("raw fence leaked into Message.Text(): %q", resp.Message.Text())
			}
		})
	}
}

func TestFallbackValidFencedCallFollowedByClosedMalformedFencedCall(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "write_file"}}

	t.Run("adjacent valid and closed malformed fenced calls", func(t *testing.T) {
		content := "Doing both.\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```\n```json\n{\"name\":\"write_file\",\"arguments\":{broken}\n```"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if resp.StopReason != llm.StopToolUse {
			t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
		}
		if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].Name != "read_file" {
			t.Fatalf("calls = %+v, want 1 read_file call", calls)
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
			t.Fatalf("malformed = %+v, want 1 write_file malformed call", resp.Malformed)
		}
		if resp.Malformed[0].ID == "" || resp.Malformed[0].ID == calls[0].ID {
			t.Errorf("malformed ID = %q, valid call ID = %q (want distinct non-empty IDs)", resp.Malformed[0].ID, calls[0].ID)
		}
		if resp.Message.Text() != "Doing both." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Doing both.")
		}
		if strings.Contains(resp.Message.Text(), "```") {
			t.Errorf("raw fence leaked into Message.Text(): %q", resp.Message.Text())
		}
	})

	t.Run("closed malformed offered-tool fence followed by prose fails closed", func(t *testing.T) {
		content := "Bad example:\n```json\n{\"name\":\"read_file\",\"arguments\":{broken}\n```\nThat is why the JSON above is invalid."
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 calls, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("expected 0 malformed calls when prose follows, got %+v", resp.Malformed)
		}
		if resp.Message.Text() != content {
			t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), content)
		}
	})

	t.Run("closed malformed offered-tool fence followed by unoffered fence fails closed", func(t *testing.T) {
		content := "```json\n{\"name\":\"read_file\",\"arguments\":{broken}\n```\n```json\n{\"name\":\"my-pkg\",\"version\":\"1.0.0\"}\n```"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 calls, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("expected 0 malformed calls when unoffered fence follows, got %+v", resp.Malformed)
		}
		if resp.Message.Text() != content {
			t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), content)
		}
	})
}

func TestFallbackFencedCaseVariantAndExtendedTags(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}

	for _, tag := range []string{"JSON", "Json", "jsonc", "JSONC", "json5", "JSON5"} {
		t.Run("valid fenced call with "+tag+" tag", func(t *testing.T) {
			content := "Reading.\n```" + tag + "\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```"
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
			if len(calls) != 1 || calls[0].Name != "read_file" {
				t.Fatalf("calls = %+v, want 1 read_file call", calls)
			}
			if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
				t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
			}
			if resp.Message.Text() != "Reading." {
				t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Reading.")
			}
		})

		t.Run("unterminated fenced call with "+tag+" tag", func(t *testing.T) {
			content := "Reading.\n```" + tag + "\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go"
			a := sseFallbackAdapter(t,
				sseContentChunk(t, content),
				`data: {"choices":[{"finish_reason":"length"}]}`,
				`data: [DONE]`,
			)
			resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
			if len(resp.Message.ToolCalls()) != 0 {
				t.Fatalf("expected 0 valid calls, got %+v", resp.Message.ToolCalls())
			}
			if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "read_file" {
				t.Fatalf("malformed = %+v, want 1 read_file malformed call", resp.Malformed)
			}
			if resp.Message.Text() != "Reading." {
				t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Reading.")
			}
		})
	}
}

func TestFallbackRunsWhenWireSettlementProducesZeroValidCalls(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}

	t.Run("stray malformed wire delta does not suppress valid text-channel call", func(t *testing.T) {
		a := sseFallbackAdapter(t,
			// Stray wire fragment with empty name and broken arguments.
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_bad","function":{"name":"","arguments":"{broken"}}]}}]}`,
			sseContentChunk(t, `Reading now. <tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].Name != "read_file" {
			t.Fatalf("calls = %+v, want 1 recovered read_file call", calls)
		}
		if string(calls[0].Arguments) != `{"path":"a.go"}` {
			t.Errorf("Arguments = %s, want %s", calls[0].Arguments, `{"path":"a.go"}`)
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].ID != "wire_bad" {
			t.Fatalf("malformed = %+v, want 1 malformed wire entry with ID wire_bad", resp.Malformed)
		}
		if resp.StopReason != llm.StopToolUse {
			t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
		}
		if resp.Decoding.FallbackFormat != string(FallbackHermes) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackHermes)
		}
		if resp.Message.Text() != "Reading now." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Reading now.")
		}
		// Verify TextBlock precedes ToolCallBlock in msg.Content.
		if len(resp.Message.Content) != 2 {
			t.Fatalf("Content length = %d, want 2 (TextBlock then ToolCallBlock)", len(resp.Message.Content))
		}
		if _, ok := resp.Message.Content[0].(llm.TextBlock); !ok {
			t.Errorf("Content[0] = %T, want llm.TextBlock", resp.Message.Content[0])
		}
		if _, ok := resp.Message.Content[1].(llm.ToolCallBlock); !ok {
			t.Errorf("Content[1] = %T, want llm.ToolCallBlock", resp.Message.Content[1])
		}
	})

	t.Run("valid wire call still suppresses fenced fallback extraction", func(t *testing.T) {
		text := "Example:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"example.go\"}}\n```"
		a := sseFallbackAdapter(t,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_ok","function":{"name":"read_file","arguments":"{\"path\":\"real.go\"}"}}]}}]}`,
			sseContentChunk(t, text),
			`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].ID != "wire_ok" {
			t.Fatalf("calls = %+v, want only wire_ok", calls)
		}
		if resp.Message.Text() != text {
			t.Errorf("Message.Text() = %q, want untouched %q", resp.Message.Text(), text)
		}
		if resp.Decoding.FallbackFormat != "" {
			t.Errorf("FallbackFormat = %q, want empty", resp.Decoding.FallbackFormat)
		}
	})

	t.Run("hosted provider without TextToolFallback keeps text untouched", func(t *testing.T) {
		text := `Reading now. <tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`
		a := sseStream(t,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_bad","function":{"name":"","arguments":"{broken"}}]}}]}`,
			sseContentChunk(t, text),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 valid calls when TextToolFallback is false, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].ID != "wire_bad" {
			t.Fatalf("malformed = %+v, want 1 wire_bad entry", resp.Malformed)
		}
		if resp.Message.Text() != text {
			t.Errorf("Message.Text() = %q, want untouched %q", resp.Message.Text(), text)
		}
	})
}

func TestFallbackUnclosedQuoteInJSONToolCallFallsBackToRawClose(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}, {Name: "read_file"}}
	content := `Trying. <tool_call>{"name":"write_file","arguments":{"content":"unclosed}</tool_call>` +
		`<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`

	a := sseFallbackAdapter(t,
		sseContentChunk(t, content),
		`data: {"choices":[{"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	)
	resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("calls = %+v, want 1 read_file call", calls)
	}
	if string(calls[0].Arguments) != `{"path":"a.go"}` {
		t.Errorf("Arguments = %s, want %s", calls[0].Arguments, `{"path":"a.go"}`)
	}
	if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
		t.Fatalf("malformed = %+v, want 1 write_file malformed entry", resp.Malformed)
	}
	if resp.StopReason != llm.StopToolUse {
		t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
	}
	if resp.Message.Text() != "Trying." {
		t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Trying.")
	}
}

func TestFallbackUnclosedQuoteInProseFenceDoesNotSwallowLaterCall(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}}
	proseFence := "```\n{\"example\": \"unclosed quote\n```"
	content := proseFence + "\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```"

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
	if len(calls) != 1 || calls[0].Name != "read_file" {
		t.Fatalf("calls = %+v, want 1 read_file call", calls)
	}
	if string(calls[0].Arguments) != `{"path":"a.go"}` {
		t.Errorf("Arguments = %s, want %s", calls[0].Arguments, `{"path":"a.go"}`)
	}
	if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
		t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
	}
	if resp.Message.Text() != proseFence {
		t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), proseFence)
	}
}

func TestFallbackUnterminatedFencedJSONWithEmbeddedBackticksReportsMalformed(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}}
	content := "Writing.\n```json\n{\"name\":\"write_file\",\"arguments\":{\"content\":\"```go\\nfmt.Println()\\n```"

	a := sseFallbackAdapter(t,
		sseContentChunk(t, content),
		`data: {"choices":[{"finish_reason":"length"}]}`,
		`data: [DONE]`,
	)
	resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
	if len(resp.Message.ToolCalls()) != 0 {
		t.Fatalf("expected 0 valid calls, got %+v", resp.Message.ToolCalls())
	}
	if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
		t.Fatalf("malformed = %+v, want 1 write_file malformed entry", resp.Malformed)
	}
	if resp.Message.Text() != "Writing." {
		t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Writing.")
	}
}

func TestFallbackJSONArrayBatches(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "write_file"}}

	t.Run("tagged array with embedded closing tag and think tag streamed in chunks", func(t *testing.T) {
		payload := `Batching. <tool_call>[{"name":"write_file","arguments":{"path":"a.md","content":"keep </tool_call> and </think> intact"}},{"name":"read_file","arguments":{"path":"b.go"}}]</tool_call>`
		// Stream in small chunks so tagFilter exercises toolCallModePending -> toolCallModeJSON across chunk boundaries.
		var frames []string
		for i := 0; i < len(payload); i += 7 {
			end := i + 7
			if end > len(payload) {
				end = len(payload)
			}
			frames = append(frames, sseContentChunk(t, payload[i:end]))
		}
		frames = append(frames, `data: {"choices":[{"finish_reason":"stop"}]}`, `data: [DONE]`)

		a := sseFallbackAdapter(t, frames...)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		if resp.StopReason != llm.StopToolUse {
			t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
		}
		if resp.Decoding.FallbackFormat != string(FallbackHermes) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackHermes)
		}
		if resp.Message.Text() != "Batching." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Batching.")
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 2 {
			t.Fatalf("got %d calls, want 2: %+v", len(calls), calls)
		}
		if calls[0].ID == "" || calls[1].ID == "" || calls[0].ID == calls[1].ID {
			t.Errorf("expected distinct non-empty IDs, got %q and %q", calls[0].ID, calls[1].ID)
		}
		if calls[0].Name != "write_file" || calls[1].Name != "read_file" {
			t.Fatalf("call names = [%q, %q], want [write_file, read_file]", calls[0].Name, calls[1].Name)
		}
		var args0 struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(calls[0].Arguments, &args0); err != nil {
			t.Fatalf("unmarshal call 0 args: %v", err)
		}
		if args0.Content != "keep </tool_call> and </think> intact" {
			t.Errorf("call 0 content = %q, want %q", args0.Content, "keep </tool_call> and </think> intact")
		}
	})

	t.Run("fenced array with embedded triple backticks and no space after json tag", func(t *testing.T) {
		content := "Running both.\n```json[{\"name\":\"write_file\",\"arguments\":{\"path\":\"doc.md\",\"content\":\"```go\\nfmt.Println()\\n```\"}},{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\"}}]\n```"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		if resp.Decoding.FallbackFormat != string(FallbackFencedJSON) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackFencedJSON)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 2 || calls[0].Name != "write_file" || calls[1].Name != "read_file" {
			t.Fatalf("calls = %+v, want [write_file, read_file]", calls)
		}
		if resp.Message.Text() != "Running both." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Running both.")
		}
	})

	t.Run("fenced array rejected when any element is unoffered", func(t *testing.T) {
		content := "```json\n[{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}},{\"name\":\"not_offered\",\"arguments\":{}}]\n```"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 calls when array includes unoffered tool, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("expected 0 malformed calls, got %+v", resp.Malformed)
		}
		if resp.Message.Text() != content {
			t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), content)
		}
	})

	t.Run("fenced array followed by prose fails closed", func(t *testing.T) {
		content := "Example:\n```json\n[{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}},{\"name\":\"write_file\",\"arguments\":{\"path\":\"b.go\"}}]\n```\nThis shows a batch."
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 || len(resp.Malformed) != 0 {
			t.Fatalf("expected fail-closed prose, got calls=%+v malformed=%+v", resp.Message.ToolCalls(), resp.Malformed)
		}
		if resp.Message.Text() != content {
			t.Errorf("text was altered: got %q, want %q", resp.Message.Text(), content)
		}
	})

	t.Run("empty array rejected as malformed in tool_call and left as prose in fence", func(t *testing.T) {
		a1 := sseFallbackAdapter(t,
			sseContentChunk(t, `Checking. <tool_call>[]</tool_call>`),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp1, _ := drain(t, a1, llm.Request{Model: "m", Tools: offered})
		if len(resp1.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 calls for empty tagged array, got %+v", resp1.Message.ToolCalls())
		}
		if len(resp1.Malformed) != 1 {
			t.Fatalf("expected 1 malformed entry for empty tagged array, got %+v", resp1.Malformed)
		}

		fenceText := "```json\n[]\n```"
		a2 := sseFallbackAdapter(t,
			sseContentChunk(t, fenceText),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp2, _ := drain(t, a2, llm.Request{Model: "m", Tools: offered})
		if len(resp2.Message.ToolCalls()) != 0 || len(resp2.Malformed) != 0 || resp2.Message.Text() != fenceText {
			t.Fatalf("expected empty fenced array to stay prose, got calls=%+v malformed=%+v text=%q",
				resp2.Message.ToolCalls(), resp2.Malformed, resp2.Message.Text())
		}
	})

	t.Run("array with malformed element rejects entire batch", func(t *testing.T) {
		content := `Trying. <tool_call>[{"name":"read_file","arguments":{"path":"a.go"}},{"name":"write_file","arguments":42}]</tool_call>`
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"stop"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 calls when array element is malformed, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
			t.Fatalf("expected 1 malformed entry naming write_file, got %+v", resp.Malformed)
		}
	})
}

func TestFallbackSingleQuotedPythonDicts(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}, {Name: "read_file"}}

	t.Run("single-quoted python dict with escaped quotes, double quotes, and python literals", func(t *testing.T) {
		content := `<tool_call>{'name': 'write_file', 'arguments': {'path': 'a.go', 'content': 'it\'s a "test"', 'flag': True, 'none': None,}}</tool_call>`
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
		if len(calls) != 1 || calls[0].Name != "write_file" {
			t.Fatalf("calls = %+v, want 1 write_file call", calls)
		}
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
			Flag    bool   `json:"flag"`
			None    any    `json:"none"`
		}
		if err := json.Unmarshal(calls[0].Arguments, &args); err != nil {
			t.Fatalf("unmarshal args: %v (%s)", err, calls[0].Arguments)
		}
		if args.Path != "a.go" || args.Content != `it's a "test"` || !args.Flag || args.None != nil {
			t.Errorf("unexpected decoded args: %+v", args)
		}
	})

	t.Run("apostrophes inside double-quoted strings are preserved", func(t *testing.T) {
		raw := `{"content": "don't rewrite apostrophes", "ok": True}`
		repaired, didRepair := sanitizeJSONArgumentsReport(raw)
		if !didRepair {
			t.Fatal("expected repaired=true")
		}
		var args struct {
			Content string `json:"content"`
			OK      bool   `json:"ok"`
		}
		if err := json.Unmarshal(repaired, &args); err != nil {
			t.Fatalf("unmarshal repaired: %v (%s)", err, repaired)
		}
		if args.Content != "don't rewrite apostrophes" || !args.OK {
			t.Errorf("unexpected args: %+v", args)
		}
	})

	t.Run("malformed single-quoted call recovers best-effort tool name", func(t *testing.T) {
		cases := []struct {
			name     string
			content  string
			wantName string
		}{
			{
				name:     "truncated single-quoted name key",
				content:  `Working. <tool_call>{'name': 'write_file', 'arguments': {'path': 'a.go`,
				wantName: "write_file",
			},
			{
				name:     "broken single-quoted tool key",
				content:  `Working. <tool_call>{'tool': 'read_file', 'arguments': {broken}</tool_call>`,
				wantName: "read_file",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a := sseFallbackAdapter(t,
					sseContentChunk(t, tc.content),
					`data: {"choices":[{"finish_reason":"length"}]}`,
					`data: [DONE]`,
				)
				resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
				if len(resp.Message.ToolCalls()) != 0 {
					t.Fatalf("expected 0 valid calls, got %+v", resp.Message.ToolCalls())
				}
				if len(resp.Malformed) != 1 || resp.Malformed[0].Name != tc.wantName {
					t.Fatalf("malformed = %+v, want 1 entry with Name=%q", resp.Malformed, tc.wantName)
				}
			})
		}
	})

	t.Run("single-quoted payload skips repair under StopMaxTokens", func(t *testing.T) {
		content := `<tool_call>{'name': 'read_file', 'arguments': {'path': 'a.go'}}</tool_call>`
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"length"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 valid calls under StopMaxTokens, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "read_file" {
			t.Fatalf("malformed = %+v, want 1 read_file entry", resp.Malformed)
		}
	})
}

func TestFallbackRawControlCharsInStrings(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "write_file"}}

	t.Run("raw newlines, carriage returns, tabs, and NUL inside fallback call string", func(t *testing.T) {
		content := "<tool_call>{\"name\":\"write_file\",\"arguments\":{\"path\":\"main.go\",\"content\":\"package main\r\n\nfunc main() {\n\tprintln(\x00)\n}\"}}</tool_call>"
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
		if len(calls) != 1 || calls[0].Name != "write_file" {
			t.Fatalf("calls = %+v, want 1 write_file call", calls)
		}
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal(calls[0].Arguments, &args); err != nil {
			t.Fatalf("unmarshal args: %v (%s)", err, calls[0].Arguments)
		}
		want := "package main\r\n\nfunc main() {\n\tprintln(\x00)\n}"
		if args.Content != want {
			t.Errorf("content = %q, want %q", args.Content, want)
		}
	})

	t.Run("sanitizeJSONArgumentsReport reports repaired=true for raw control chars and single quotes", func(t *testing.T) {
		cases := []struct {
			name    string
			raw     string
			wantKey string
			wantVal string
		}{
			{
				name:    "raw newline and tab in double-quoted string",
				raw:     "{\"content\": \"line1\n\tline2\"}",
				wantKey: "content",
				wantVal: "line1\n\tline2",
			},
			{
				name:    "single-quoted dict with raw newline",
				raw:     "{'content': 'line1\nline2'}",
				wantKey: "content",
				wantVal: "line1\nline2",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, repaired := sanitizeJSONArgumentsReport(tc.raw)
				if !repaired {
					t.Fatalf("expected repaired=true for %q", tc.raw)
				}
				var m map[string]string
				if err := json.Unmarshal(got, &m); err != nil {
					t.Fatalf("unmarshal repaired: %v (%s)", err, got)
				}
				if m[tc.wantKey] != tc.wantVal {
					t.Errorf("m[%q] = %q, want %q", tc.wantKey, m[tc.wantKey], tc.wantVal)
				}
			})
		}
	})

	t.Run("raw control chars skip repair under StopMaxTokens", func(t *testing.T) {
		content := "<tool_call>{\"name\":\"write_file\",\"arguments\":{\"path\":\"a.go\",\"content\":\"line1\nline2\"}}</tool_call>"
		a := sseFallbackAdapter(t,
			sseContentChunk(t, content),
			`data: {"choices":[{"finish_reason":"length"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Message.ToolCalls()) != 0 {
			t.Fatalf("expected 0 valid calls under StopMaxTokens, got %+v", resp.Message.ToolCalls())
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "write_file" {
			t.Fatalf("malformed = %+v, want 1 write_file entry", resp.Malformed)
		}
	})
}

func TestFallbackMixedWireAndTaggedCalls(t *testing.T) {
	offered := []llm.ToolSchema{{Name: "read_file"}, {Name: "list_files"}}

	t.Run("extracts leaked hermes <tool_call> alongside valid wire call", func(t *testing.T) {
		a := sseFallbackAdapter(t,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			sseContentChunk(t, `Checking directory too. <tool_call>{"name":"list_files","arguments":{"path":"."}}</tool_call>`),
			`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 2 {
			t.Fatalf("expected 2 tool calls (1 wire + 1 fallback), got %d: %+v", len(calls), calls)
		}
		if calls[0].ID != "wire_1" || calls[0].Name != "read_file" || string(calls[0].Arguments) != `{"path":"a.go"}` {
			t.Errorf("wire call = %+v", calls[0])
		}
		if calls[1].Name != "list_files" || string(calls[1].Arguments) != `{"path":"."}` {
			t.Errorf("fallback call = %+v", calls[1])
		}
		if resp.Message.Text() != "Checking directory too." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Checking directory too.")
		}
		if resp.Decoding.FallbackFormat != string(FallbackHermes) {
			t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, FallbackHermes)
		}
		if resp.StopReason != llm.StopToolUse {
			t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
		}
	})

	t.Run("reports malformed leaked <tool_call> alongside valid wire call and strips markup", func(t *testing.T) {
		a := sseFallbackAdapter(t,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			sseContentChunk(t, `Also listing. <tool_call>{"name":"list_files","arguments":{broken}</tool_call>`),
			`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].ID != "wire_1" || calls[0].Name != "read_file" {
			t.Fatalf("expected 1 valid wire call, got %+v", calls)
		}
		if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "list_files" {
			t.Fatalf("expected 1 malformed fallback call for list_files, got %+v", resp.Malformed)
		}
		if resp.Message.Text() != "Also listing." {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), "Also listing.")
		}
		if strings.Contains(resp.Message.Text(), "<tool_call>") {
			t.Errorf("raw <tool_call> leaked into Message.Text(): %q", resp.Message.Text())
		}
	})

	t.Run("preserves fenced JSON as prose alongside valid wire call", func(t *testing.T) {
		prose := "Example payload:\n```json\n{\"name\":\"list_files\",\"arguments\":{\"path\":\".\"}}\n```"
		a := sseFallbackAdapter(t,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			sseContentChunk(t, prose),
			`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
			`data: [DONE]`,
		)
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].ID != "wire_1" || calls[0].Name != "read_file" {
			t.Fatalf("expected only the wire call, got %+v", calls)
		}
		if resp.Message.Text() != prose {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), prose)
		}
		if resp.Decoding.FallbackFormat != "" {
			t.Errorf("FallbackFormat = %q, want empty", resp.Decoding.FallbackFormat)
		}
	})

	t.Run("hosted provider with TextToolFallback false leaves <tool_call> as prose alongside wire call", func(t *testing.T) {
		prose := `Example: <tool_call>{"name":"list_files","arguments":{"path":"."}}</tool_call>`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			frames := []string{
				`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"wire_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
				sseContentChunk(t, prose),
				`data: {"choices":[{"finish_reason":"tool_calls"}]}`,
				`data: [DONE]`,
			}
			for _, f := range frames {
				_, _ = w.Write([]byte(f + "\n\n"))
			}
		}))
		defer srv.Close()

		a := New(Options{
			Name:             "hosted",
			BaseURL:          srv.URL,
			TextToolFallback: false,
			Validate:         func(llm.Request) error { return nil },
			Header:           func() (http.Header, error) { return http.Header{}, nil },
		})
		resp, _ := drain(t, a, llm.Request{Model: "m", Tools: offered})
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed calls: %+v", resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].ID != "wire_1" {
			t.Fatalf("expected only wire call, got %+v", calls)
		}
		if resp.Message.Text() != prose {
			t.Errorf("Message.Text() = %q, want %q", resp.Message.Text(), prose)
		}
	})
}
