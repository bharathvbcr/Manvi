package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func TestValidateContinuationThoughtSummariesAndContent(t *testing.T) {
	const sentinel = "thought-sensitive-canary-value"
	const redacted = "[REDACTED-THOUGHT]"

	t.Run("valid signature-only thought step with empty summary", func(t *testing.T) {
		msg := llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "answer"}},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"thought","signature":"sig-only","summary":[]}`),
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"answer"}]}`),
		}
		if err := validateContinuation(msg, steps); err != nil {
			t.Fatalf("valid signature-only thought step was refused: %v", err)
		}
	})

	t.Run("mismatched StepThought summary fails closed without leaking payload", func(t *testing.T) {
		msg := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "plan using " + redacted},
				llm.TextBlock{Text: "done"},
			},
		}
		cases := map[string]json.RawMessage{
			"summary text block":    json.RawMessage(`{"type":"thought","signature":"sig","summary":[{"type":"text","text":"plan using ` + sentinel + `"}]}`),
			"summary thought field": json.RawMessage(`{"type":"thought","signature":"sig","summary":[{"type":"thought","thought":"plan using ` + sentinel + `"}]}`),
			"summary thought text":  json.RawMessage(`{"type":"thought","signature":"sig","summary":[{"type":"thought","text":"plan using ` + sentinel + `"}]}`),
			"content text block":    json.RawMessage(`{"type":"thought","signature":"sig","content":[{"type":"text","text":"plan using ` + sentinel + `"}]}`),
			"content thought field": json.RawMessage(`{"type":"thought","signature":"sig","content":[{"type":"thought","thought":"plan using ` + sentinel + `"}]}`),
			"content thought text":  json.RawMessage(`{"type":"thought","signature":"sig","content":[{"type":"thought","text":"plan using ` + sentinel + `"}]}`),
		}
		modelOut := json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"done"}]}`)
		for name, thoughtStep := range cases {
			t.Run(name, func(t *testing.T) {
				err := validateContinuation(msg, []json.RawMessage{thoughtStep, modelOut})
				if err == nil {
					t.Fatal("mismatched thought step was accepted")
				}
				if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), redacted) {
					t.Fatalf("diagnostic leaked payload: %v", err)
				}
				if !strings.Contains(err.Error(), "parameter references") {
					t.Fatalf("unexpected diagnostic style: %v", err)
				}
			})
		}
	})

	t.Run("matching StepThought summary and content passes", func(t *testing.T) {
		msg := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "first second"},
				llm.TextBlock{Text: "done"},
			},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"thought","signature":"sig","summary":[{"type":"text","text":"first "}],"content":[{"type":"thought","thought":"second"}]}`),
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"done"}]}`),
		}
		if err := validateContinuation(msg, steps); err != nil {
			t.Fatalf("matching thought summary/content refused: %v", err)
		}
	})

	t.Run("nested DeltaThought inside InputModelOutput", func(t *testing.T) {
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"model_output","content":[{"type":"thought","thought":"step1 "},{"type":"text","text":"hello"},{"type":"thought","text":"step2"}]}`),
		}
		matching := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "step1 step2"},
				llm.TextBlock{Text: "hello"},
			},
		}
		if err := validateContinuation(matching, steps); err != nil {
			t.Fatalf("matching nested DeltaThought refused: %v", err)
		}
		mismatched := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "step1 " + redacted},
				llm.TextBlock{Text: "hello"},
			},
		}
		err := validateContinuation(mismatched, steps)
		if err == nil {
			t.Fatal("mismatched nested DeltaThought was accepted")
		}
		if strings.Contains(err.Error(), "step2") || strings.Contains(err.Error(), redacted) {
			t.Fatalf("diagnostic leaked payload: %v", err)
		}
	})

	t.Run("unknown or unsupported content block types are refused", func(t *testing.T) {
		msg := llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
		}
		modelOut := json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`)
		cases := map[string]struct {
			steps    []json.RawMessage
			wantText string
		}{
			"model_output.content unknown type": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"},{"type":"image","data":"` + sentinel + `"}]}`)},
				wantText: "image",
			},
			"model_output.content empty type": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"},{"text":"` + sentinel + `"}]}`)},
				wantText: "no type",
			},
			"model_output.summary unknown type": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}],"summary":[{"type":"audio","text":"` + sentinel + `"}]}`)},
				wantText: "audio",
			},
			"thought.summary unknown type": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"thought","signature":"sig","summary":[{"type":"encrypted_blob","text":"` + sentinel + `"}]}`), modelOut},
				wantText: "encrypted_blob",
			},
			"thought.summary empty type": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"thought","signature":"sig","summary":[{"text":"` + sentinel + `"}]}`), modelOut},
				wantText: "no type",
			},
			"thought.content unknown type": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"thought","signature":"sig","content":[{"type":"binary","text":"` + sentinel + `"}]}`), modelOut},
				wantText: "binary",
			},
			"function_call unexpected content": {
				steps:    []json.RawMessage{json.RawMessage(`{"type":"function_call","id":"c1","name":"read","arguments":{},"content":[{"type":"text","text":"` + sentinel + `"}]}`), modelOut},
				wantText: "unexpected content blocks",
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				err := validateContinuation(msg, tc.steps)
				if err == nil {
					t.Fatal("unsupported content block was accepted")
				}
				if strings.Contains(err.Error(), sentinel) {
					t.Fatalf("diagnostic leaked payload: %v", err)
				}
				if !strings.Contains(err.Error(), tc.wantText) {
					t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantText)
				}
			})
		}
	})
}

func TestUnmodifiedThoughtStreamsSettleAndReplay(t *testing.T) {
	cases := map[string]struct {
		body          string
		wantReasoning string
		wantText      string
	}{
		"DeltaThought deltas": {
			body: sse(
				[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought","thought":"thinking "}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought","text":"carefully"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig-delta"}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":0}`},
				[2]string{"step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"answer"}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":1}`},
				completedWith("completed"), doneFrame,
			),
			wantReasoning: "thinking carefully",
			wantText:      "answer",
		},
		"step.stop summary": {
			body: sse(
				[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought","thought":"step stop summary"}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":0,"step":{"type":"thought","signature":"sig-stop","summary":[{"type":"text","text":"step stop summary"}]}}`},
				[2]string{"step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"answer"}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":1,"step":{"type":"model_output","content":[{"type":"text","text":"answer"}]}}`},
				completedWith("completed"), doneFrame,
			),
			wantReasoning: "step stop summary",
			wantText:      "answer",
		},
		"interaction.steps snapshot": {
			body: sse(
				[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought","thought":"snapshot summary"}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":0}`},
				[2]string{"step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"answer"}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":1}`},
				[2]string{"interaction.completed", `{"event_type":"interaction.completed","interaction":{"status":"completed","steps":[{"type":"thought","signature":"sig-snap","summary":[{"type":"text","text":"snapshot summary"}]},{"type":"model_output","content":[{"type":"text","text":"answer"}]}]}}`},
				doneFrame,
			),
			wantReasoning: "snapshot summary",
			wantText:      "answer",
		},
		"indexed model_output with nested DeltaThought": {
			body: sse(
				[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`},
				[2]string{"step.delta", `{"event_type":"step.delta","index":0,"step":{"type":"model_output","content":[{"type":"thought","thought":"nested thought"},{"type":"text","text":"answer"}]}}`},
				[2]string{"step.stop", `{"event_type":"step.stop","index":0}`},
				completedWith("completed"), doneFrame,
			),
			wantReasoning: "nested thought",
			wantText:      "answer",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			a, _ := adapterFor(t, tc.body)
			stream, err := a.Stream(adaptertest.Ctx(), request())
			if err != nil {
				t.Fatal(err)
			}
			_, resp, err := adaptertest.Drain(stream)
			if err != nil {
				t.Fatalf("settlement failed: %v", err)
			}
			if got := messageReasoning(resp.Message); got != tc.wantReasoning {
				t.Errorf("reasoning = %q, want %q", got, tc.wantReasoning)
			}
			if got := resp.Message.Text(); got != tc.wantText {
				t.Errorf("text = %q, want %q", got, tc.wantText)
			}
			if resp.Message.Provenance == nil || len(resp.Message.Provenance.ReplayState) == 0 {
				t.Fatal("expected version 2 replay state")
			}

			// Replay in a follow-up request.
			req := request()
			req.Messages = append(req.Messages, resp.Message, llm.Message{
				Role:    llm.RoleUser,
				Content: []llm.ContentBlock{llm.TextBlock{Text: "next"}},
			})
			if _, err := a.buildRequest(req); err != nil {
				t.Fatalf("replay buildRequest failed: %v", err)
			}
		})
	}
}

func TestStreamSettlementRejectsMismatchedThoughtSummaryAndUnknownBlock(t *testing.T) {
	t.Run("step.stop summary disagrees with streamed reasoning", func(t *testing.T) {
		const sentinel = "unstreamed-canary-thought"
		body := sse(
			[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`},
			[2]string{"step.stop", `{"event_type":"step.stop","index":0,"step":{"type":"thought","signature":"sig","summary":[{"type":"text","text":"` + sentinel + `"}]}}`},
			[2]string{"step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`},
			[2]string{"step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"ok"}}`},
			[2]string{"step.stop", `{"event_type":"step.stop","index":1}`},
			completedWith("completed"), doneFrame,
		)
		a, _ := adapterFor(t, body)
		stream, err := a.Stream(adaptertest.Ctx(), request())
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = adaptertest.Drain(stream)
		if err == nil {
			t.Fatal("settlement accepted a step.stop summary absent from neutral reasoning")
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("settlement error leaked sentinel: %v", err)
		}
	})

	t.Run("interaction.steps snapshot with unknown block type", func(t *testing.T) {
		body := sse(
			[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"model_output"}}`},
			[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"text","text":"ok"}}`},
			[2]string{"step.stop", `{"event_type":"step.stop","index":0}`},
			[2]string{"interaction.completed", `{"event_type":"interaction.completed","interaction":{"status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"ok"},{"type":"mystery_part","text":"hidden"}]}]}}`},
			doneFrame,
		)
		a, _ := adapterFor(t, body)
		stream, err := a.Stream(adaptertest.Ctx(), request())
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = adaptertest.Drain(stream)
		if err == nil {
			t.Fatal("settlement accepted an unknown block type in interaction.steps")
		}
		if strings.Contains(err.Error(), "hidden") {
			t.Fatalf("settlement error leaked payload: %v", err)
		}
		if !strings.Contains(err.Error(), "mystery_part") {
			t.Fatalf("settlement error = %q, want block type name", err.Error())
		}
	})
}

func TestScrubbedSessionReasoningFailsClosedOnGeminiReplay(t *testing.T) {
	const sentinel = "gemini-thought-canary-999"
	const redacted = "[REDACTED]"
	scrub := func(s string) string {
		return strings.ReplaceAll(s, sentinel, redacted)
	}

	body := sse(
		[2]string{"step.start", `{"event_type":"step.start","index":0,"step":{"type":"thought"}}`},
		[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought","thought":"inspecting value ` + sentinel + `"}}`},
		[2]string{"step.delta", `{"event_type":"step.delta","index":0,"delta":{"type":"thought_signature","signature":"sig-1"}}`},
		[2]string{"step.stop", `{"event_type":"step.stop","index":0}`},
		[2]string{"step.start", `{"event_type":"step.start","index":1,"step":{"type":"model_output"}}`},
		[2]string{"step.delta", `{"event_type":"step.delta","index":1,"delta":{"type":"text","text":"done"}}`},
		[2]string{"step.stop", `{"event_type":"step.stop","index":1}`},
		completedWith("completed"), doneFrame,
	)

	a, _ := adapterFor(t, body)
	stream, err := a.Stream(adaptertest.Ctx(), request())
	if err != nil {
		t.Fatal(err)
	}
	_, resp, err := adaptertest.Drain(stream)
	if err != nil {
		t.Fatalf("initial stream settlement failed: %v", err)
	}

	userMsg := llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "check it"}},
	}

	t.Run("Log.SetScrubber", func(t *testing.T) {
		log := session.NewLog()
		log.SetScrubber(scrub)
		if _, err := log.Append(session.UserMessage, session.MessageData{Message: userMsg}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(session.AssistantMessage, session.MessageData{Message: resp.Message}); err != nil {
			t.Fatal(err)
		}
		msgs, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if got := messageReasoning(msgs[1]); strings.Contains(got, sentinel) || !strings.Contains(got, redacted) {
			t.Fatalf("expected scrubbed reasoning in projected message, got %q", got)
		}

		req := request()
		req.Messages = append(msgs, llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}},
		})
		_, err = a.buildRequest(req)
		if err == nil {
			t.Fatal("replayed unscrubbed thought summary after Log.SetScrubber redacted ReasoningBlock.Text")
		}
		if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), redacted) {
			t.Fatalf("replay diagnostic leaked payload: %v", err)
		}
		if !strings.Contains(err.Error(), "parameter references") {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	})

	t.Run("RestoreSensitiveLog", func(t *testing.T) {
		plain := session.NewLog()
		if _, err := plain.Append(session.UserMessage, session.MessageData{Message: userMsg}); err != nil {
			t.Fatal(err)
		}
		if _, err := plain.Append(session.AssistantMessage, session.MessageData{Message: resp.Message}); err != nil {
			t.Fatal(err)
		}
		restored, err := session.RestoreSensitiveLog(plain.Events(), scrub)
		if err != nil {
			t.Fatal(err)
		}
		msgs, err := restored.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		if got := messageReasoning(msgs[1]); strings.Contains(got, sentinel) || !strings.Contains(got, redacted) {
			t.Fatalf("expected scrubbed reasoning in restored message, got %q", got)
		}

		req := request()
		req.Messages = append(msgs, llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}},
		})
		_, err = a.buildRequest(req)
		if err == nil {
			t.Fatal("replayed unscrubbed thought summary after RestoreSensitiveLog redacted ReasoningBlock.Text")
		}
		if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), redacted) {
			t.Fatalf("replay diagnostic leaked payload: %v", err)
		}
		if !strings.Contains(err.Error(), "parameter references") {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	})
}
