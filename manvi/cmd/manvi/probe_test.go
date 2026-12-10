package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
)

// nonReplayableProvider wraps a replay.Provider and declares reasoning
// non-replayable, matching openaicompat/local adapters.
type nonReplayableProvider struct {
	*replay.Provider
}

// failingStreamProvider serves turn 1 from inner and returns a stream that
// fails mid-stream on turn 2.
type failingStreamProvider struct {
	inner     llm.Provider
	turn2Err  error
	callCount int
}

type failingStream struct {
	sentChunk bool
	err       error
}

func (nonReplayableProvider) ReplayableOn(_, _ string) bool { return false }

func (p *failingStreamProvider) Name() string { return p.inner.Name() }

func (p *failingStreamProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}

func (p *failingStreamProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.callCount++
	if p.callCount == 1 {
		return p.inner.Stream(ctx, req)
	}
	return &failingStream{err: p.turn2Err}, nil
}

func (s *failingStream) Next() (llm.Chunk, error) {
	if !s.sentChunk {
		s.sentChunk = true
		return llm.Chunk{Kind: llm.ChunkText, Text: "partial"}, nil
	}
	return llm.Chunk{}, s.err
}

func (s *failingStream) Response() (llm.Response, error) {
	return llm.Response{}, errors.New("stream did not complete")
}

func (s *failingStream) Close() error { return nil }

func validProbeTurn1(call llm.ToolCallBlock) replay.Turn {
	return replay.Turn{
		Chunks: []llm.Chunk{
			{Kind: llm.ChunkToolCallStart, ToolCallID: call.ID, ToolName: call.Name},
			{Kind: llm.ChunkToolCallDelta, ToolCallID: call.ID, ArgumentsRaw: string(call.Arguments)},
		},
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{call},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 10},
	}
}

func validProbeTurn2(reply string) replay.Turn {
	return replay.Turn{
		Chunks: []llm.Chunk{{Kind: llm.ChunkText, Text: reply}},
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: reply}},
		},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 30, OutputTokens: 5},
	}
}

func probeFixture(providerName string, supportsTools bool, turns ...replay.Turn) *replay.Provider {
	return replay.New(replay.Fixture{
		Provider: providerName,
		Capabilities: []llm.Capability{{
			Provider:          providerName,
			Model:             "test-model",
			ContextWindow:     32768,
			MaxOutputTokens:   4096,
			SupportsTools:     supportsTools,
			SupportsStreaming: true,
		}},
		Turns: turns,
	})
}

func TestProbeProviderValidTwoTurn(t *testing.T) {
	call := llm.ToolCallBlock{
		ID:        "call_1",
		Name:      "manvi_probe_echo",
		Arguments: json.RawMessage(`{"word":"ok"}`),
	}
	p := probeFixture("local", true, validProbeTurn1(call), validProbeTurn2("ok"))

	var out bytes.Buffer
	err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
	if err != nil {
		t.Fatalf("probeProvider returned unexpected error: %v\noutput:\n%s", err, out.String())
	}

	reqs := p.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	if p.Remaining() != 0 {
		t.Fatalf("expected 0 remaining turns, got %d", p.Remaining())
	}

	turn2Msgs := reqs[1].Messages
	if len(turn2Msgs) != 3 {
		t.Fatalf("expected 3 messages in turn-2 history, got %d", len(turn2Msgs))
	}
	if turn2Msgs[2].Role != llm.RoleUser {
		t.Fatalf("expected turn-2 message 2 to have role user, got %q", turn2Msgs[2].Role)
	}
	if len(turn2Msgs[2].Content) != 1 {
		t.Fatalf("expected 1 content block in turn-2 tool result message, got %d", len(turn2Msgs[2].Content))
	}
	res, ok := turn2Msgs[2].Content[0].(llm.ToolResultBlock)
	if !ok {
		t.Fatalf("expected llm.ToolResultBlock, got %T", turn2Msgs[2].Content[0])
	}
	if res.ToolCallID != "call_1" {
		t.Fatalf("expected ToolCallID %q, got %q", "call_1", res.ToolCallID)
	}
	if len(res.Content) != 1 {
		t.Fatalf("expected 1 block inside ToolResultBlock, got %d", len(res.Content))
	}
	tb, ok := res.Content[0].(llm.TextBlock)
	if !ok || tb.Text != "ok" {
		t.Fatalf("expected ToolResultBlock text %q, got %#v", "ok", res.Content[0])
	}

	got := out.String()
	for _, want := range []string{
		"tool call    manvi_probe_echo (parsed by the server)",
		`tool args    {"word":"ok"}`,
		`tool result  "ok"`,
		"OK — local's live wire contract matches",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

func TestProbeProviderWrongToolName(t *testing.T) {
	call := llm.ToolCallBlock{
		ID:        "call_wrong",
		Name:      "other_tool",
		Arguments: json.RawMessage(`{"word":"ok"}`),
	}
	// Include a second turn to prove turn 2 is skipped on turn-1 schema failure.
	p := probeFixture("local", true, validProbeTurn1(call), validProbeTurn2("ok"))

	var out bytes.Buffer
	err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
	if err == nil {
		t.Fatalf("expected error for wrong tool name, got nil\noutput:\n%s", out.String())
	}
	if len(p.Requests()) != 1 {
		t.Fatalf("expected turn 2 to be skipped, got %d requests", len(p.Requests()))
	}
	if p.Remaining() != 1 {
		t.Fatalf("expected 1 unplayed turn, got %d", p.Remaining())
	}
	got := out.String()
	if !strings.Contains(got, "PROBLEM") || !strings.Contains(got, "other_tool") || !strings.Contains(got, "manvi_probe_echo") {
		t.Fatalf("expected problem naming wrong and expected tools:\n%s", got)
	}
	if strings.Contains(got, "  OK ") {
		t.Fatalf("unexpected OK in output:\n%s", got)
	}
}

func TestProbeProviderInvalidWordArguments(t *testing.T) {
	cases := []struct {
		name string
		args string
		want string
	}{
		{name: "missing_word", args: `{}`, want: `missing required string argument "word"`},
		{name: "number_word", args: `{"word":42}`, want: `argument "word" must be a string`},
		{name: "bool_word", args: `{"word":true}`, want: `argument "word" must be a string`},
		{name: "empty_word", args: `{"word":""}`, want: `argument "word" must be a non-empty string`},
		{name: "whitespace_word", args: `{"word":"   "}`, want: `argument "word" must be a non-empty string`},
		{name: "non_object_array", args: `["ok"]`, want: "did not decode as a JSON object"},
		{name: "null_arguments", args: `null`, want: "did not decode as a JSON object"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			call := llm.ToolCallBlock{
				ID:        "call_bad",
				Name:      "manvi_probe_echo",
				Arguments: json.RawMessage(tc.args),
			}
			p := probeFixture("local", true, validProbeTurn1(call), validProbeTurn2("ok"))

			var out bytes.Buffer
			err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
			if err == nil {
				t.Fatalf("expected error for %s, got nil\noutput:\n%s", tc.name, out.String())
			}
			if len(p.Requests()) != 1 {
				t.Fatalf("expected turn 2 to be skipped, got %d requests", len(p.Requests()))
			}
			got := out.String()
			if !strings.Contains(got, "PROBLEM") || !strings.Contains(got, tc.want) {
				t.Fatalf("expected complaint %q in output:\n%s", tc.want, got)
			}
			if strings.Contains(got, "  OK ") {
				t.Fatalf("unexpected OK in output:\n%s", got)
			}
		})
	}
}

func TestProbeProviderStripsNonReplayableReasoningOnTurn2(t *testing.T) {
	call := llm.ToolCallBlock{
		ID:        "call_r1",
		Name:      "manvi_probe_echo",
		Arguments: json.RawMessage(`{"word":"ok"}`),
	}
	turn1 := replay.Turn{
		Chunks: []llm.Chunk{
			{Kind: llm.ChunkReasoning, Text: "thinking about calling echo"},
			{Kind: llm.ChunkToolCallStart, ToolCallID: call.ID, ToolName: call.Name},
			{Kind: llm.ChunkToolCallDelta, ToolCallID: call.ID, ArgumentsRaw: string(call.Arguments)},
		},
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "thinking about calling echo"},
				call,
			},
		},
		StopReason: llm.StopToolUse,
		Usage:      llm.Usage{InputTokens: 20, OutputTokens: 12, ReasoningTokens: 5},
	}
	base := probeFixture("local", true, turn1, validProbeTurn2("ok"))
	p := nonReplayableProvider{Provider: base}

	var out bytes.Buffer
	err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
	if err != nil {
		t.Fatalf("probeProvider returned unexpected error: %v\noutput:\n%s", err, out.String())
	}

	reqs := base.Requests()
	if len(reqs) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	for i, msg := range reqs[1].Messages {
		for _, block := range msg.Content {
			if block.Kind() == llm.KindReasoning {
				t.Fatalf("turn-2 message %d still contains ReasoningBlock after PrepareHistoryFor", i)
			}
		}
	}
	if len(reqs[1].Messages) != 3 {
		t.Fatalf("expected 3 messages in turn-2 history, got %d", len(reqs[1].Messages))
	}
	if calls := reqs[1].Messages[1].ToolCalls(); len(calls) != 1 || calls[0].ID != "call_r1" {
		t.Fatalf("expected assistant tool call preserved in turn-2 history, got %#v", calls)
	}
}

func TestProbeProviderTurn2StreamErrorsScrubbed(t *testing.T) {
	const secretVal = "sk-ant-probe-secret-0123456789abcdef"
	t.Setenv("ANTHROPIC_API_KEY", secretVal)
	secret, err := credentials.NewResolver().Resolve("anthropic")
	if err != nil {
		t.Fatalf("Resolve(anthropic): %v", err)
	}

	call := llm.ToolCallBlock{
		ID:        "call_s1",
		Name:      "manvi_probe_echo",
		Arguments: json.RawMessage(`{"word":"ok"}`),
	}

	t.Run("stream_refused", func(t *testing.T) {
		p := probeFixture("anthropic", true,
			validProbeTurn1(call),
			replay.Turn{Err: "provider rejected key " + secretVal},
		)

		var out bytes.Buffer
		err := probeProvider(context.Background(), &out, p, "anthropic", "test-model", "", secret)
		if err == nil {
			t.Fatal("expected error when turn 2 stream is refused")
		}
		if !strings.Contains(err.Error(), "turn 2") {
			t.Errorf("expected error to mention turn 2, got %q", err.Error())
		}
		if strings.Contains(err.Error(), secretVal) {
			t.Errorf("secret leaked in turn 2 error: %q", err.Error())
		}
		if !strings.Contains(err.Error(), credentials.Redacted) {
			t.Errorf("expected redacted marker in turn 2 error: %q", err.Error())
		}
	})

	t.Run("mid_stream_failure", func(t *testing.T) {
		base := probeFixture("anthropic", true, validProbeTurn1(call))
		p := &failingStreamProvider{
			inner:    base,
			turn2Err: errors.New("broken pipe echoing " + secretVal),
		}

		var out bytes.Buffer
		err := probeProvider(context.Background(), &out, p, "anthropic", "test-model", "", secret)
		if err == nil {
			t.Fatal("expected error when turn 2 fails mid-stream")
		}
		if !strings.Contains(err.Error(), "turn 2") {
			t.Errorf("expected error to mention turn 2, got %q", err.Error())
		}
		if strings.Contains(err.Error(), secretVal) {
			t.Errorf("secret leaked in mid-stream error: %q", err.Error())
		}
		if !strings.Contains(err.Error(), credentials.Redacted) {
			t.Errorf("expected redacted marker in mid-stream error: %q", err.Error())
		}
	})
}

func TestProbeProviderTurn2EmptyReply(t *testing.T) {
	call := llm.ToolCallBlock{
		ID:        "call_e1",
		Name:      "manvi_probe_echo",
		Arguments: json.RawMessage(`{"word":"ok"}`),
	}
	emptyTurn2 := replay.Turn{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{InputTokens: 30, OutputTokens: 1},
	}
	p := probeFixture("local", true, validProbeTurn1(call), emptyTurn2)

	var out bytes.Buffer
	err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
	if err == nil {
		t.Fatalf("expected error for empty turn-2 reply, got nil\noutput:\n%s", out.String())
	}
	if len(p.Requests()) != 2 {
		t.Fatalf("expected 2 requests, got %d", len(p.Requests()))
	}
	got := out.String()
	if !strings.Contains(got, "PROBLEM") || !strings.Contains(got, "turn 2: no assistant text arrived") {
		t.Fatalf("expected empty turn-2 problem in output:\n%s", got)
	}
	if strings.Contains(got, "  OK ") {
		t.Fatalf("unexpected OK in output:\n%s", got)
	}
}

func TestProbeProviderTurn2MalformedAndStopOther(t *testing.T) {
	call := llm.ToolCallBlock{
		ID:        "call_m1",
		Name:      "manvi_probe_echo",
		Arguments: json.RawMessage(`{"word":"ok"}`),
	}

	t.Run("malformed", func(t *testing.T) {
		turn2 := validProbeTurn2("ok")
		turn2.Malformed = []llm.MalformedCall{{Name: "manvi_probe_echo", Reason: "truncated arguments"}}
		p := probeFixture("local", true, validProbeTurn1(call), turn2)

		var out bytes.Buffer
		err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
		if err == nil {
			t.Fatalf("expected error for turn-2 malformed call, got nil\noutput:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "turn 2: 1 tool call(s) could not be reconstructed") {
			t.Fatalf("expected turn-2 malformed problem in output:\n%s", out.String())
		}
	})

	t.Run("stop_other", func(t *testing.T) {
		turn2 := validProbeTurn2("ok")
		turn2.StopReason = llm.StopOther
		p := probeFixture("local", true, validProbeTurn1(call), turn2)

		var out bytes.Buffer
		err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
		if err == nil {
			t.Fatalf("expected error for turn-2 StopOther, got nil\noutput:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "turn 2: the stop reason did not map to a known value") {
			t.Fatalf("expected turn-2 stop reason problem in output:\n%s", out.String())
		}
	})
}

func TestProbeProviderSupportsToolsFalse(t *testing.T) {
	t.Run("valid_text_reply", func(t *testing.T) {
		p := probeFixture("local", false, validProbeTurn2("ok"))

		var out bytes.Buffer
		err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
		if err != nil {
			t.Fatalf("probeProvider returned unexpected error: %v\noutput:\n%s", err, out.String())
		}
		reqs := p.Requests()
		if len(reqs) != 1 {
			t.Fatalf("expected 1 request when SupportsTools=false, got %d", len(reqs))
		}
		if len(reqs[0].Tools) != 0 {
			t.Fatalf("expected no tools offered when SupportsTools=false, got %d", len(reqs[0].Tools))
		}
		got := out.String()
		if strings.Contains(got, "tool call") || strings.Contains(got, "tool result") {
			t.Fatalf("unexpected tool output when SupportsTools=false:\n%s", got)
		}
		if !strings.Contains(got, "OK — local's live wire contract matches") {
			t.Fatalf("expected OK in output:\n%s", got)
		}
	})

	t.Run("empty_text_reply", func(t *testing.T) {
		emptyTurn := replay.Turn{
			Message:    llm.Message{Role: llm.RoleAssistant},
			StopReason: llm.StopEndTurn,
			Usage:      llm.Usage{InputTokens: 10, OutputTokens: 1},
		}
		p := probeFixture("local", false, emptyTurn)

		var out bytes.Buffer
		err := probeProvider(context.Background(), &out, p, "local", "test-model", "", credentials.Secret{})
		if err == nil {
			t.Fatalf("expected error for empty reply when SupportsTools=false, got nil\noutput:\n%s", out.String())
		}
		if len(p.Requests()) != 1 {
			t.Fatalf("expected 1 request, got %d", len(p.Requests()))
		}
		if !strings.Contains(out.String(), "no text arrived") {
			t.Fatalf("expected empty text problem in output:\n%s", out.String())
		}
	})
}
