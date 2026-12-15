package openaicompat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// The chat-completions wire requires `content` on a role:"tool" message, so an
// empty tool output (a command that printed nothing, an empty file) is sent as
// content:"" rather than with the key dropped. Every other role keeps omitting
// an empty content: an assistant message that only carries tool_calls has none.
func TestAToolMessageAlwaysCarriesContent(t *testing.T) {
	cases := []struct {
		name string
		msg  llm.Message
		want string
	}{
		{"empty tool output", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":""}]`},
		{"tool output without content blocks", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1"},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":""}]`},
		{"non-empty tool output", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: "out"}}},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":"out"}]`},
		{"empty error tool output", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":"ERROR: (no output)"}]`},
		{"error tool output without content blocks", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", IsError: true},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":"ERROR: (no output)"}]`},
		{"whitespace-only error tool output", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "  \n\t"}}},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":"ERROR: (no output)"}]`},
		{"non-empty error tool output", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "permission denied"}}},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":"ERROR: permission denied"}]`},
		{"already-prefixed error tool output", llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlock{ToolCallID: "call_1", IsError: true, Content: []llm.ContentBlock{llm.TextBlock{Text: "ERROR: permission denied"}}},
		}}, `[{"role":"tool","tool_call_id":"call_1","content":"ERROR: permission denied"}]`},
		{"assistant with only a call has no content", llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.ToolCallBlock{ID: "call_1", Name: "t", Arguments: json.RawMessage(`{}`)},
		}}, `[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"t","arguments":"{}"}}]}]`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msgs, err := toWireMessages(c.msg, "xai")
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(msgs)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Errorf("wire JSON\n got %s\nwant %s", got, c.want)
			}
		})
	}
}

// TestAnEmptyToolOutputReachesTheServerWithContent drives the same case through
// Stream, so the assertion is on the request body a server would actually see.
func TestAnEmptyToolOutputReachesTheServerWithContent(t *testing.T) {
	var body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		body = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	adapter := New(Options{
		Name: "test-provider", BaseURL: server.URL,
		Validate: func(llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})
	stream, err := adapter.Stream(context.Background(), llm.Request{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "read it"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{}`)}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{ToolCallID: "call_1", Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := stream.Next(); err != nil {
			break
		}
	}
	_ = stream.Close()
	if !strings.Contains(body, `{"role":"tool","tool_call_id":"call_1","content":""}`) {
		t.Errorf("the tool message sent to the server has no content:\n%s", body)
	}
}

// The anthropic adapter settles a text block that never received a delta as
// TextBlock{""}, so a session that moves to this adapter holds assistant turns
// that say nothing. They are omitted, as the anthropic encoder omits them; a
// user message with nothing in it stays refused.
func TestAnAssistantTurnOfOnlyEmptyTextIsOmittedAndAnEmptyUserTurnIsRefused(t *testing.T) {
	msgs, err := toWireMessages(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}}, "xai")
	if err != nil {
		t.Fatalf("an assistant turn of only empty text was refused: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("messages = %+v, want none", msgs)
	}
	if _, err := toWireMessages(llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: ""}}}, "xai"); err == nil {
		t.Error("a user message with no content was accepted")
	}
}

func TestToolErrorFormattingThroughStream(t *testing.T) {
	cases := []struct {
		name      string
		formatter func(string) string
		isError   bool
		text      string
		want      string
	}{
		{
			name:    "default marks an empty error",
			isError: true,
			text:    "",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"ERROR: (no output)"}`,
		},
		{
			name:    "default marks a whitespace-only error",
			isError: true,
			text:    " \t\n ",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"ERROR: (no output)"}`,
		},
		{
			name:    "default marks a non-empty error",
			isError: true,
			text:    "no such file",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"ERROR: no such file"}`,
		},
		{
			name:    "default does not double-prefix an already-prefixed error",
			isError: true,
			text:    "ERROR: no such file",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"ERROR: no such file"}`,
		},
		{
			name:    "default leaves non-error result untouched",
			isError: false,
			text:    "ok",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"ok"}`,
		},
		{
			name:      "opt-out PassthroughToolError sends an empty error unchanged",
			formatter: PassthroughToolError,
			isError:   true,
			text:      "",
			want:      `{"role":"tool","tool_call_id":"call_1","content":""}`,
		},
		{
			name:      "opt-out PassthroughToolError sends a non-empty error unchanged",
			formatter: PassthroughToolError,
			isError:   true,
			text:      "no such file",
			want:      `{"role":"tool","tool_call_id":"call_1","content":"no such file"}`,
		},
		{
			name:      "explicit transport.FormatToolError marks an empty error",
			formatter: transport.FormatToolError,
			isError:   true,
			text:      "",
			want:      `{"role":"tool","tool_call_id":"call_1","content":"ERROR: (no output)"}`,
		},
		{
			name:      "explicit transport.FormatToolError marks a non-empty error",
			formatter: transport.FormatToolError,
			isError:   true,
			text:      "no such file",
			want:      `{"role":"tool","tool_call_id":"call_1","content":"ERROR: no such file"}`,
		},
		{
			name: "custom formatter overrides error result",
			formatter: func(s string) string {
				if s == "" {
					return "[TOOL_ERROR] empty"
				}
				return "[TOOL_ERROR] " + s
			},
			isError: true,
			text:    "boom",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"[TOOL_ERROR] boom"}`,
		},
		{
			name: "custom formatter overrides empty error result",
			formatter: func(s string) string {
				if s == "" {
					return "[TOOL_ERROR] empty"
				}
				return "[TOOL_ERROR] " + s
			},
			isError: true,
			text:    "",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"[TOOL_ERROR] empty"}`,
		},
		{
			name: "custom formatter leaves non-error result untouched",
			formatter: func(s string) string {
				return "[TOOL_ERROR] " + s
			},
			isError: false,
			text:    "ok",
			want:    `{"role":"tool","tool_call_id":"call_1","content":"ok"}`,
		},
		{
			name: "custom formatter leaves empty non-error result untouched",
			formatter: func(s string) string {
				return "[TOOL_ERROR] " + s
			},
			isError: false,
			text:    "",
			want:    `{"role":"tool","tool_call_id":"call_1","content":""}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
				body = string(raw)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			}))
			defer server.Close()

			adapter := New(Options{
				Name:            "test-provider",
				BaseURL:         server.URL,
				Validate:        func(llm.Request) error { return nil },
				Header:          func() (http.Header, error) { return http.Header{}, nil },
				FormatToolError: tc.formatter,
			})
			messages := []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "run"}}},
				{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ToolCallBlock{ID: "call_1", Name: "run_cmd", Arguments: json.RawMessage(`{}`)}}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{
					ToolCallID: "call_1",
					IsError:    tc.isError,
					Content:    []llm.ContentBlock{llm.TextBlock{Text: tc.text}},
				}}},
			}
			stream, err := adapter.Stream(context.Background(), llm.Request{Model: "m", Messages: messages})
			if err != nil {
				t.Fatal(err)
			}
			for {
				if _, err := stream.Next(); err != nil {
					break
				}
			}
			_ = stream.Close()

			if strings.Contains(body, `"is_error"`) {
				t.Errorf("non-standard is_error field sent on wire:\n%s", body)
			}
			if !strings.Contains(body, tc.want) {
				t.Errorf("request body missing %s:\n%s", tc.want, body)
			}
			gotStored := messages[2].Content[0].(llm.ToolResultBlock).Content[0].(llm.TextBlock).Text
			if gotStored != tc.text {
				t.Errorf("input message text mutated: got %q, want %q", gotStored, tc.text)
			}
		})
	}
}

// TestReasoningOnlyBounceWithAssistantPlaceholderPreservesWireAlternation
// verifies that after PrepareHistoryFor strips a non-replayable reasoning-only
// assistant turn, an intervening harness-origin assistant placeholder prevents
// openaicompat from merging the bounce prompt into the prior user message.
func TestReasoningOnlyBounceWithAssistantPlaceholderPreservesWireAlternation(t *testing.T) {
	var wireReq struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&wireReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"final answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()

	adapter := New(Options{
		Name:     "local",
		BaseURL:  server.URL,
		Validate: func(llm.Request) error { return nil },
		Header:   func() (http.Header, error) { return http.Header{}, nil },
	})
	provider := struct {
		*Adapter
		wireTestCapabilities
	}{Adapter: adapter}

	history := []llm.Message{
		{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "fix the bug"}},
		},
		{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.ReasoningBlock{Text: "internal chain of thought"}},
			Provenance: &llm.AssistantProvenance{
				Provider: "local",
				Model:    "qwen-think",
			},
		},
		{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "[no visible response]"}},
		},
		{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "Provide your final answer now."}},
		},
	}

	prepared, drops := llm.PrepareHistoryFor(history, provider, "qwen-think")
	if len(drops) != 1 || !drops[0].Emptied || drops[0].MergedAdjacentUser {
		t.Fatalf("drops = %+v, want single Emptied drop with MergedAdjacentUser=false", drops)
	}

	stream, err := adapter.Stream(context.Background(), llm.Request{
		Model:    "qwen-think",
		Messages: prepared,
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	for {
		if _, err := stream.Next(); err != nil {
			break
		}
	}
	_ = stream.Close()

	if len(wireReq.Messages) != 3 {
		t.Fatalf("wire messages = %+v, want 3 separate [user, assistant, user] messages", wireReq.Messages)
	}
	wantRoles := []string{"user", "assistant", "user"}
	wantContents := []string{"fix the bug", "[no visible response]", "Provide your final answer now."}
	for i := range wantRoles {
		if wireReq.Messages[i].Role != wantRoles[i] {
			t.Errorf("wire message[%d].Role = %q, want %q", i, wireReq.Messages[i].Role, wantRoles[i])
		}
		if wireReq.Messages[i].Content != wantContents[i] {
			t.Errorf("wire message[%d].Content = %q, want %q", i, wireReq.Messages[i].Content, wantContents[i])
		}
	}
}

type wireTestCapabilities struct{}

func (wireTestCapabilities) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: 32768, MaxOutputTokens: 4096}, true
}

func (wireTestCapabilities) ReplayableOn(string, string) bool { return false }
