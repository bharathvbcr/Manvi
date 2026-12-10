package openaicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func sseTextResponse(content, finishReason string) string {
	encoded, err := json.Marshal(content)
	if err != nil {
		panic(err)
	}
	return `data: {"choices":[{"delta":{"content":` + string(encoded) + `},"finish_reason":"` + finishReason + `"}]}` + "\n\n" +
		"data: [DONE]\n\n"
}

func sseWireCallResponse(id, name, args, finishReason string) string {
	encodedArgs, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	return `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"` + id + `","function":{"name":"` + name + `","arguments":` + string(encodedArgs) + `}}]},"finish_reason":"` + finishReason + `"}]}` + "\n\n" +
		"data: [DONE]\n\n"
}

// Structured wire calls and <tool_call> fallback candidates both pass through
// llm.SettleCall in (*stream).Response and produce consistent MalformedCall.Reason
// strings.
func TestFallbackAndWireSettlementProduceConsistentMalformedReasons(t *testing.T) {
	cases := []struct {
		name         string
		wireArgs     string
		fallbackText string
		finishReason string
		wantSubstr   string
	}{
		{
			name:         "non-object string arguments",
			wireArgs:     `"not an object"`,
			fallbackText: `<tool_call>{"name":"read_file","arguments":"not an object"}</tool_call>`,
			finishReason: "stop",
			wantSubstr:   "not a JSON object",
		},
		{
			name:         "scalar integer arguments",
			wireArgs:     `42`,
			fallbackText: `<tool_call>{"name":"read_file","arguments":42}</tool_call>`,
			finishReason: "stop",
			wantSubstr:   "not a JSON object",
		},
		{
			name:         "truncated JSON on max_tokens",
			wireArgs:     `{"path":"a.go"`,
			fallbackText: `<tool_call>{"name":"read_file","arguments":{"path":"a.go"`,
			finishReason: "length",
			wantSubstr:   "output limit",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wireURL, _ := serveBodies(t, sseWireCallResponse("call_1", "read_file", tc.wireArgs, tc.finishReason))
			wireResp, err := settle(t, adapterAt(wireURL, nil), offered("read_file"))
			if err != nil {
				t.Fatalf("wire settle: %v", err)
			}

			fbURL, _ := serveBodies(t, sseTextResponse(tc.fallbackText, tc.finishReason))
			fbResp, err := settle(t, adapterAt(fbURL, func(o *Options) { o.TextToolFallback = true }), offered("read_file"))
			if err != nil {
				t.Fatalf("fallback settle: %v", err)
			}

			if len(wireResp.Malformed) != 1 || len(fbResp.Malformed) != 1 {
				t.Fatalf("wire malformed=%+v, fb malformed=%+v, want 1 each", wireResp.Malformed, fbResp.Malformed)
			}
			if wireResp.Malformed[0].Reason != fbResp.Malformed[0].Reason {
				t.Errorf("reason mismatch:\n  wire:     %q\n  fallback: %q", wireResp.Malformed[0].Reason, fbResp.Malformed[0].Reason)
			}
			if !strings.Contains(fbResp.Malformed[0].Reason, tc.wantSubstr) {
				t.Errorf("reason = %q, want substring %q", fbResp.Malformed[0].Reason, tc.wantSubstr)
			}
		})
	}
}

// Multi-call <tool_call> response cut off by StopMaxTokens settles the first
// call as complete and the second as CallCutByLimit in Response.Malformed,
// without corrupting StopReason or leaking raw markup.
func TestFallbackMultiCallTruncatedByMaxTokens(t *testing.T) {
	cases := []struct {
		name       string
		content    string
		wantFormat string
	}{
		{
			name: "hermes-json",
			content: `Let me inspect and edit.` +
				`<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>` +
				`<tool_call>{"name":"edit_file","arguments":{"path":"a.go","content":"half`,
			wantFormat: string(FallbackHermes),
		},
		{
			name: "qwen-xml",
			content: `Let me inspect and edit.` +
				`<tool_call><function=read_file><parameter=path>a.go</parameter></function></tool_call>` +
				`<tool_call><function=edit_file><parameter=path>a.go</parameter><parameter=content>half`,
			wantFormat: string(FallbackQwenXML),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := serveBodies(t, sseTextResponse(tc.content, "length"))
			resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("read_file", "edit_file"))
			if err != nil {
				t.Fatalf("settle: %v", err)
			}
			if resp.StopReason != llm.StopMaxTokens {
				t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopMaxTokens)
			}
			if resp.Decoding.FallbackFormat != tc.wantFormat {
				t.Errorf("FallbackFormat = %q, want %q", resp.Decoding.FallbackFormat, tc.wantFormat)
			}
			if got := resp.Message.ToolCalls(); len(got) != 1 || got[0].Name != "read_file" {
				t.Errorf("ToolCalls = %+v, want 1 complete read_file call", got)
			}
			if len(resp.Malformed) != 1 || resp.Malformed[0].Name != "edit_file" {
				t.Fatalf("Malformed = %+v, want 1 entry for edit_file", resp.Malformed)
			}
			if !strings.Contains(resp.Malformed[0].Reason, "output limit") {
				t.Errorf("Malformed[0].Reason = %q, want output limit explanation", resp.Malformed[0].Reason)
			}
			if strings.Contains(resp.Message.Text(), "<tool_call>") {
				t.Errorf("raw <tool_call> markup leaked into visible text: %q", resp.Message.Text())
			}
		})
	}
}

// Closed <tool_call> blocks with broken JSON, scalar/array arguments, or
// truncated XML fail llm.SettleCall and report through Response.Malformed.
func TestFallbackClosedToolCallMalformedCases(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"broken json", `<tool_call>{"name":"read_file","arguments":{"path":</tool_call>`},
		{"not json at all", `<tool_call>not json at all</tool_call>`},
		{"scalar number", `<tool_call>{"name":"read_file","arguments":123}</tool_call>`},
		{"array arguments", `<tool_call>{"name":"read_file","arguments":[1,2]}</tool_call>`},
		{"non-object string", `<tool_call>{"name":"read_file","arguments":"hello"}</tool_call>`},
		{"truncated xml param", `<tool_call><function=read_file><parameter=path>a.go</tool_call>`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := serveBodies(t, sseTextResponse(tc.content, "stop"))
			resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("read_file"))
			if err != nil {
				t.Fatalf("settle: %v", err)
			}
			if len(resp.Message.ToolCalls()) != 0 {
				t.Errorf("got %d complete calls, want 0", len(resp.Message.ToolCalls()))
			}
			if len(resp.Malformed) != 1 {
				t.Fatalf("Malformed = %+v, want 1 entry", resp.Malformed)
			}
			if strings.Contains(resp.Message.Text(), "<tool_call>") {
				t.Errorf("raw <tool_call> markup remained in text: %q", resp.Message.Text())
			}
		})
	}
}

// Explicit JSON null in "arguments" or "parameters" normalizes to {} before
// settlement so valid zero-argument calls succeed.
func TestFallbackNullArgumentsNormalizeToEmptyObject(t *testing.T) {
	for _, payload := range []string{
		`<tool_call>{"name":"list_tools","arguments":null}</tool_call>`,
		`<tool_call>{"name":"list_tools","parameters":null}</tool_call>`,
	} {
		url, _ := serveBodies(t, sseTextResponse(payload, "stop"))
		resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("list_tools"))
		if err != nil {
			t.Fatalf("settle(%s): %v", payload, err)
		}
		if len(resp.Malformed) != 0 {
			t.Fatalf("unexpected malformed for %s: %+v", payload, resp.Malformed)
		}
		calls := resp.Message.ToolCalls()
		if len(calls) != 1 || calls[0].Name != "list_tools" || string(calls[0].Arguments) != "{}" {
			t.Fatalf("calls = %+v, want 1 list_tools({})", calls)
		}
		if resp.StopReason != llm.StopToolUse {
			t.Errorf("StopReason = %q, want %q", resp.StopReason, llm.StopToolUse)
		}
	}
}

// JSON literal / trailing-comma repair runs on StopEndTurn and is skipped on
// StopMaxTokens, matching structured wire settlement.
func TestFallbackSkipsJSONRepairOnMaxTokens(t *testing.T) {
	payload := `<tool_call>{"name":"read_file","arguments":{"flag": True,}}</tool_call>`

	t.Run("repairs on stop", func(t *testing.T) {
		url, _ := serveBodies(t, sseTextResponse(payload, "stop"))
		resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("read_file"))
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if len(resp.Malformed) != 0 || len(resp.Message.ToolCalls()) != 1 {
			t.Fatalf("calls=%+v malformed=%+v, want 1 repaired call", resp.Message.ToolCalls(), resp.Malformed)
		}
		if !resp.Decoding.ArgumentsRepaired {
			t.Error("Decoding.ArgumentsRepaired = false, want true")
		}
	})

	t.Run("skips repair on length", func(t *testing.T) {
		url, _ := serveBodies(t, sseTextResponse(payload, "length"))
		resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), offered("read_file"))
		if err != nil {
			t.Fatalf("settle: %v", err)
		}
		if len(resp.Message.ToolCalls()) != 0 || len(resp.Malformed) != 1 {
			t.Fatalf("calls=%+v malformed=%+v, want 0 calls and 1 malformed on StopMaxTokens", resp.Message.ToolCalls(), resp.Malformed)
		}
	})
}

// Chat-only mode (len(tools) == 0) never emits malformed records or forwards
// unoffered <tool_call> blocks, and prose/fenced JSON examples produce zero
// false-positive malformed records even when tools are offered.
func TestFallbackZeroFalsePositivesOnProseFencesAndChatOnly(t *testing.T) {
	cases := []struct {
		name    string
		content string
		tools   []llm.ToolSchema
	}{
		{
			name:    "chat-only valid unoffered tag",
			content: `<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>`,
			tools:   nil,
		},
		{
			name:    "chat-only broken tag",
			content: `<tool_call>{broken}</tool_call>`,
			tools:   nil,
		},
		{
			name:    "prose mentioning <tool_call> with tools offered",
			content: `The template uses a <tool_call> block when calling a tool.`,
			tools:   offered("read_file"),
		},
		{
			name:    "fenced JSON with unoffered name",
			content: "```json\n{\"name\": \"my-pkg\", \"version\": \"1.0.0\"}\n```",
			tools:   offered("read_file"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := serveBodies(t, sseTextResponse(tc.content, "stop"))
			resp, err := settle(t, adapterAt(url, func(o *Options) { o.TextToolFallback = true }), tc.tools)
			if err != nil {
				t.Fatalf("settle: %v", err)
			}
			if len(resp.Message.ToolCalls()) != 0 || len(resp.Malformed) != 0 {
				t.Fatalf("calls=%+v malformed=%+v, want zero calls and zero malformed", resp.Message.ToolCalls(), resp.Malformed)
			}
			if resp.Message.Text() != tc.content {
				t.Errorf("text = %q, want unchanged %q", resp.Message.Text(), tc.content)
			}
		})
	}
}

// RecoverFromText runs the same extraction and settlement pipeline with
// StopEndTurn and exposes malformed entries in Recovery.Malformed.
func TestRecoverFromTextExposesMalformed(t *testing.T) {
	raw := `Working on it.` +
		`<tool_call>{"name":"read_file","arguments":{"path":"a.go"}}</tool_call>` +
		`<tool_call>{"name":"edit_file","arguments":42}</tool_call>`
	rec := RecoverFromText(raw, offered("read_file", "edit_file"), false)
	if rec.Text != "Working on it." {
		t.Errorf("Text = %q, want %q", rec.Text, "Working on it.")
	}
	if len(rec.Calls) != 1 || rec.Calls[0].Name != "read_file" {
		t.Fatalf("Calls = %+v, want 1 read_file call", rec.Calls)
	}
	if len(rec.Malformed) != 1 || rec.Malformed[0].Name != "edit_file" {
		t.Fatalf("Malformed = %+v, want 1 edit_file malformed entry", rec.Malformed)
	}
	if !strings.Contains(rec.Malformed[0].Reason, "not a JSON object") {
		t.Errorf("Malformed[0].Reason = %q, want 'not a JSON object'", rec.Malformed[0].Reason)
	}
}
