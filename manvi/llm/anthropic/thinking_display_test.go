package anthropic

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
)

func TestAdaptiveThinkingDisplaySerialization(t *testing.T) {
	req := llm.Request{
		Model:     "claude-opus-5-5",
		MaxTokens: 100,
		Messages:  []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}}},
	}

	t.Run("default adapter sends summarized", func(t *testing.T) {
		a := New("", nil)
		body, err := a.buildRequest(req)
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		raw, err := json.Marshal(body.Thinking)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(raw), `{"type":"adaptive","display":"summarized"}`; got != want {
			t.Fatalf("thinking JSON = %s, want %s", got, want)
		}
	})

	t.Run("zero ThinkingDisplay defaults to summarized", func(t *testing.T) {
		a := New("", nil)
		a.ThinkingDisplay = ThinkingDisplayDefault
		body, err := a.buildRequest(req)
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		raw, err := json.Marshal(body.Thinking)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(raw), `{"type":"adaptive","display":"summarized"}`; got != want {
			t.Fatalf("thinking JSON = %s, want %s", got, want)
		}
	})

	t.Run("explicit omitted display", func(t *testing.T) {
		a := New("", nil)
		a.ThinkingDisplay = ThinkingDisplayOmitted
		body, err := a.buildRequest(req)
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		raw, err := json.Marshal(body.Thinking)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(raw), `{"type":"adaptive","display":"omitted"}`; got != want {
			t.Fatalf("thinking JSON = %s, want %s", got, want)
		}
	})

	t.Run("disabled thinking omits display", func(t *testing.T) {
		a := New("", nil)
		a.Thinking = ThinkingDisabled
		a.ThinkingDisplay = ThinkingDisplayOmitted
		body, err := a.buildRequest(llm.Request{
			Model:     "claude-opus-5",
			MaxTokens: 100,
			Messages:  req.Messages,
		})
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		raw, err := json.Marshal(body.Thinking)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(raw), `{"type":"disabled"}`; got != want {
			t.Fatalf("thinking JSON = %s, want %s", got, want)
		}
	})

	t.Run("unknown display is rejected", func(t *testing.T) {
		a := New("", nil)
		a.ThinkingDisplay = ThinkingDisplay("verbose")
		if _, err := a.buildRequest(req); err == nil {
			t.Fatal("expected error for unknown ThinkingDisplay")
		}
	})

	t.Run("non-reasoning model omits thinking even with display set", func(t *testing.T) {
		a := New("", nil)
		a.ThinkingDisplay = ThinkingDisplayOmitted
		body, err := a.buildRequest(llm.Request{
			Model:     "claude-haiku-4-5",
			MaxTokens: 100,
			Messages:  req.Messages,
		})
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		if body.Thinking != nil {
			t.Fatalf("haiku 4.5 thinking = %+v, want nil", body.Thinking)
		}
	})
}

func TestThinkingLifecycleChunksPreserveReplayFidelity(t *testing.T) {
	sse := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":5}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG-OMITTED"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"ENC-DATA=="}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"checking tests"}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"SIG-SUM"}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: content_block_start
data: {"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"done"}}

event: content_block_stop
data: {"type":"content_block_stop","index":3}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}

event: message_stop
data: {"type":"message_stop"}

`
	adapter, _ := adapterFor(t, sse)
	s, err := adapter.Stream(adaptertest.Ctx(), request())
	if err != nil {
		t.Fatal(err)
	}
	chunks, resp, err := adaptertest.Drain(s)
	if err != nil {
		t.Fatal(err)
	}

	var reasoningChunks []llm.Chunk
	for _, c := range chunks {
		if c.Kind == llm.ChunkReasoning {
			reasoningChunks = append(reasoningChunks, c)
		}
	}
	wantChunks := []llm.Chunk{
		{Kind: llm.ChunkReasoning, BlockIndex: 0, ReasoningState: llm.ReasoningStarted},
		{Kind: llm.ChunkReasoning, BlockIndex: 0, ReasoningState: llm.ReasoningOmitted},
		{Kind: llm.ChunkReasoning, BlockIndex: 1, ReasoningState: llm.ReasoningRedacted},
		{Kind: llm.ChunkReasoning, BlockIndex: 2, ReasoningState: llm.ReasoningStarted},
		{Kind: llm.ChunkReasoning, BlockIndex: 2, Text: "checking tests"},
	}
	if len(reasoningChunks) != len(wantChunks) {
		t.Fatalf("reasoning chunks = %+v, want %+v", reasoningChunks, wantChunks)
	}
	for i, want := range wantChunks {
		if reasoningChunks[i] != want {
			t.Errorf("chunk[%d] = %+v, want %+v", i, reasoningChunks[i], want)
		}
	}

	// Verify assembled ReasoningBlocks and replayed wire JSON are completely unmodified.
	if len(resp.Message.Content) != 4 {
		t.Fatalf("content blocks = %d, want 4", len(resp.Message.Content))
	}
	b0, ok := resp.Message.Content[0].(llm.ReasoningBlock)
	if !ok || b0.Text != "" || b0.Signature != "SIG-OMITTED" || b0.Redacted {
		t.Fatalf("block 0 = %#v, want empty omitted ReasoningBlock", resp.Message.Content[0])
	}
	b1, ok := resp.Message.Content[1].(llm.ReasoningBlock)
	if !ok || b1.Text != "" || b1.Signature != "ENC-DATA==" || !b1.Redacted {
		t.Fatalf("block 1 = %#v, want redacted ReasoningBlock", resp.Message.Content[1])
	}
	b2, ok := resp.Message.Content[2].(llm.ReasoningBlock)
	if !ok || b2.Text != "checking tests" || b2.Signature != "SIG-SUM" || b2.Redacted {
		t.Fatalf("block 2 = %#v, want summarized ReasoningBlock", resp.Message.Content[2])
	}

	body := sendHistory(t, []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
		resp.Message,
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "next"}}},
	})
	assertWireIsValid(t, body)
	for _, want := range []string{
		`{"type":"thinking","thinking":"","signature":"SIG-OMITTED"}`,
		`{"type":"redacted_thinking","data":"ENC-DATA=="}`,
		`{"type":"thinking","thinking":"checking tests","signature":"SIG-SUM"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("replayed request missing %s:\n%s", want, body)
		}
	}
}

// An empty thinking_delta only keeps the connection open while Claude thinks: it
// comes before the summary, between its pieces and after it. Only a block that
// ends without text had none.
func TestEmptyThinkingDeltaDoesNotMeanOmitted(t *testing.T) {
	const start = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`
	const sig = `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"S"}}`
	const stop = `{"type":"content_block_stop","index":0}`
	delta := func(text string) string {
		return `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"` + text + `"}}`
	}
	started := llm.Chunk{Kind: llm.ChunkReasoning, ReasoningState: llm.ReasoningStarted}
	text := func(s string) llm.Chunk { return llm.Chunk{Kind: llm.ChunkReasoning, Text: s} }
	omitted := llm.Chunk{Kind: llm.ChunkReasoning, ReasoningState: llm.ReasoningOmitted}
	for _, tc := range []struct {
		name   string
		events []string
		want   []llm.Chunk
	}{
		{"before the summary", []string{start, delta(""), delta(""), delta("plan"), sig, stop}, []llm.Chunk{started, text("plan")}},
		{"between its pieces and after it", []string{start, delta("a"), delta(""), delta("b"), delta(""), sig, stop}, []llm.Chunk{started, text("a"), text("b")}},
		{"no summary", []string{start, delta(""), delta(""), sig, stop}, []llm.Chunk{started, omitted}},
		{"no summary and no delta", []string{start, sig, stop}, []llm.Chunk{started, omitted}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := append([]string{`{"type":"message_start","message":{"usage":{"input_tokens":5}}}`}, tc.events...)
			events = append(events, `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`, `{"type":"message_stop"}`)
			adapter, _ := adapterFor(t, "data: "+strings.Join(events, "\n\ndata: ")+"\n\n")
			s, err := adapter.Stream(adaptertest.Ctx(), request())
			if err != nil {
				t.Fatal(err)
			}
			chunks, _, err := adaptertest.Drain(s)
			if err != nil {
				t.Fatal(err)
			}
			var got []llm.Chunk
			for _, c := range chunks {
				if c.Kind == llm.ChunkReasoning {
					got = append(got, c)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("chunks = %+v, want %+v", got, tc.want)
			}
		})
	}
}
