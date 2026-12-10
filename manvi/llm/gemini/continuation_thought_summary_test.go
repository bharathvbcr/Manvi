package gemini

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
)

func TestContinuationStripsThoughtSummaryFromDeltasAndReplaysAfterScrubbing(t *testing.T) {
	const secret = "sk-thought-secret-998877"
	const streamBody = `event: interaction.created
data: {"interaction":{"id":"","status":"in_progress","object":"interaction","model":"gemini-3.7-flash"},"event_type":"interaction.created"}

event: step.start
data: {"index":0,"step":{"type":"thought","opaque_extension":{"token":"opaque-1"}},"event_type":"step.start"}

event: step.delta
data: {"index":0,"delta":{"type":"thought","thought":"Inspecting secret sk-thought-secret-998877 before calling tool."},"event_type":"step.delta"}

event: step.delta
data: {"index":0,"delta":{"type":"thought_signature","signature":"SIG-THOUGHT-1"},"event_type":"step.delta"}

event: step.stop
data: {"index":0,"event_type":"step.stop"}

event: step.start
data: {"index":1,"step":{"type":"function_call","id":"call_1","name":"read_file","arguments":{}},"event_type":"step.start"}

event: step.delta
data: {"index":1,"delta":{"type":"arguments_delta","arguments":"{\"path\":\"a.go\"}"},"event_type":"step.delta"}

event: step.stop
data: {"index":1,"event_type":"step.stop"}

event: step.start
data: {"index":2,"step":{"type":"model_output"},"event_type":"step.start"}

event: step.delta
data: {"index":2,"delta":{"type":"text","text":"Checking the file."},"event_type":"step.delta"}

event: step.stop
data: {"index":2,"event_type":"step.stop"}

event: interaction.completed
data: {"interaction":{"id":"","status":"requires_action","usage":{"total_input_tokens":10,"total_output_tokens":5,"total_thought_tokens":12}},"event_type":"interaction.completed"}

event: done
data: [DONE]

`
	a, _ := adapterFor(t, streamBody)
	s, err := a.Stream(adaptertest.Ctx(), request())
	if err != nil {
		t.Fatal(err)
	}
	_, resp, err := adaptertest.Drain(s)
	if err != nil {
		t.Fatal(err)
	}

	// Neutral message still receives the reasoning text for UI / scrubber.
	if got := reasoningText(resp.Message); !strings.Contains(got, secret) {
		t.Fatalf("neutral ReasoningBlock.Text = %q, want it to contain reasoning text", got)
	}

	// Opaque ReplayState must not contain the summary field or secret text,
	// while retaining signature and unknown opaque fields.
	if resp.Message.Provenance == nil || len(resp.Message.Provenance.ReplayState) == 0 {
		t.Fatal("expected v2 ReplayState to be populated")
	}
	rawState := string(resp.Message.Provenance.ReplayState)
	if strings.Contains(rawState, secret) {
		t.Fatalf("ReplayState leaked thought secret: %s", rawState)
	}
	if strings.Contains(rawState, `"summary"`) {
		t.Fatalf("ReplayState still contains summary field: %s", rawState)
	}
	if !strings.Contains(rawState, `"signature":"SIG-THOUGHT-1"`) {
		t.Fatalf("ReplayState dropped thought signature: %s", rawState)
	}
	if !strings.Contains(rawState, `"opaque_extension":{"token":"opaque-1"}`) {
		t.Fatalf("ReplayState dropped opaque extension: %s", rawState)
	}

	// Simulate the session scrubber redacting llm.ReasoningBlock.Text in place
	// while leaving ReplayState untouched.
	scrubbed := resp.Message
	scrubbed.Content = append([]llm.ContentBlock(nil), resp.Message.Content...)
	for i, b := range scrubbed.Content {
		if r, ok := b.(llm.ReasoningBlock); ok {
			r.Text = strings.ReplaceAll(r.Text, secret, "[redacted]")
			scrubbed.Content[i] = r
		}
	}

	req := request()
	req.Messages = append(req.Messages,
		scrubbed,
		llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{
					ToolCallID: "call_1",
					Content:    []llm.ContentBlock{llm.TextBlock{Text: "file contents"}},
				},
			},
		},
	)
	body, err := a.buildRequest(req)
	if err != nil {
		t.Fatalf("replay after reasoning scrub failed: %v", err)
	}
	wireBytes, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wireBytes), secret) {
		t.Fatalf("replayed wire request leaked scrubbed thought secret: %s", wireBytes)
	}

	var got struct {
		Input []struct {
			Type            string          `json:"type"`
			Signature       string          `json:"signature"`
			Summary         json.RawMessage `json:"summary"`
			OpaqueExtension json.RawMessage `json:"opaque_extension"`
		} `json:"input"`
	}
	if err := json.Unmarshal(wireBytes, &got); err != nil {
		t.Fatal(err)
	}
	wantTypes := []string{"user_input", "thought", "function_call", "model_output", "function_result"}
	if len(got.Input) != len(wantTypes) {
		t.Fatalf("replayed input len = %d, want %d: %s", len(got.Input), len(wantTypes), wireBytes)
	}
	for i, want := range wantTypes {
		if got.Input[i].Type != want {
			t.Errorf("input[%d].type = %q, want %q", i, got.Input[i].Type, want)
		}
	}
	if got.Input[1].Signature != "SIG-THOUGHT-1" {
		t.Errorf("thought signature = %q, want SIG-THOUGHT-1", got.Input[1].Signature)
	}
	if len(got.Input[1].Summary) > 0 {
		t.Errorf("thought step still carries summary on wire: %s", got.Input[1].Summary)
	}
	if string(got.Input[1].OpaqueExtension) != `{"token":"opaque-1"}` {
		t.Errorf("thought opaque_extension = %s, want preserved", got.Input[1].OpaqueExtension)
	}
}

func TestContinuationStripsThoughtSummaryFromStepStopAndInteractionSnapshot(t *testing.T) {
	const secret = "sk-snapshot-secret-4455"
	tests := []struct {
		name string
		body string
	}{
		{
			name: "step.stop snapshot",
			body: `event: step.start
data: {"index":0,"step":{"type":"thought"},"event_type":"step.start"}

event: step.delta
data: {"index":0,"delta":{"type":"thought","thought":"Inspecting sk-snapshot-secret-4455"},"event_type":"step.delta"}

event: step.stop
data: {"index":0,"step":{"type":"thought","signature":"SIG-STOP","opaque_ext":42,"summary":[{"type":"text","text":"Inspecting sk-snapshot-secret-4455"}]},"event_type":"step.stop"}

event: step.start
data: {"index":1,"step":{"type":"model_output"},"event_type":"step.start"}

event: step.delta
data: {"index":1,"delta":{"type":"text","text":"Done."},"event_type":"step.delta"}

event: step.stop
data: {"index":1,"event_type":"step.stop"}

event: interaction.completed
data: {"interaction":{"status":"completed"},"event_type":"interaction.completed"}

event: done
data: [DONE]

`,
		},
		{
			name: "interaction.steps snapshot",
			body: `event: step.start
data: {"index":0,"step":{"type":"thought"},"event_type":"step.start"}

event: step.delta
data: {"index":0,"delta":{"type":"thought","thought":"Inspecting sk-snapshot-secret-4455"},"event_type":"step.delta"}

event: step.start
data: {"index":1,"step":{"type":"model_output"},"event_type":"step.start"}

event: step.delta
data: {"index":1,"delta":{"type":"text","text":"Done."},"event_type":"step.delta"}

event: interaction.completed
data: {"interaction":{"status":"completed","steps":[{"type":"thought","signature":"SIG-SNAP","opaque_ext":42,"summary":[{"type":"text","text":"Inspecting sk-snapshot-secret-4455"}]},{"type":"model_output","content":[{"type":"text","text":"Done."}]}]},"event_type":"interaction.completed"}

event: done
data: [DONE]

`,
		},
		{
			name: "interaction.steps snapshot with case-variant Summary key",
			body: `event: step.start
data: {"index":0,"step":{"type":"thought"},"event_type":"step.start"}

event: step.delta
data: {"index":0,"delta":{"type":"thought","thought":"Inspecting sk-snapshot-secret-4455"},"event_type":"step.delta"}

event: step.start
data: {"index":1,"step":{"type":"model_output"},"event_type":"step.start"}

event: step.delta
data: {"index":1,"delta":{"type":"text","text":"Done."},"event_type":"step.delta"}

event: interaction.completed
data: {"interaction":{"status":"completed","steps":[{"type":"thought","signature":"SIG-CASE","opaque_ext":42,"Summary":[{"type":"text","text":"Inspecting sk-snapshot-secret-4455"}]},{"type":"model_output","content":[{"type":"text","text":"Done."}]}]},"event_type":"interaction.completed"}

event: done
data: [DONE]

`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := adapterFor(t, tc.body)
			s, err := a.Stream(adaptertest.Ctx(), request())
			if err != nil {
				t.Fatal(err)
			}
			_, resp, err := adaptertest.Drain(s)
			if err != nil {
				t.Fatal(err)
			}
			if got := reasoningText(resp.Message); !strings.Contains(got, secret) {
				t.Fatalf("neutral ReasoningBlock.Text = %q, want it to contain secret", got)
			}
			rawState := string(resp.Message.Provenance.ReplayState)
			if strings.Contains(rawState, secret) {
				t.Fatalf("ReplayState leaked thought secret: %s", rawState)
			}
			if strings.Contains(strings.ToLower(rawState), `"summary"`) {
				t.Fatalf("ReplayState retained summary key: %s", rawState)
			}
			if !strings.Contains(rawState, `"signature":"SIG-`) {
				t.Fatalf("ReplayState dropped signature: %s", rawState)
			}
			if !strings.Contains(rawState, `"opaque_ext":42`) {
				t.Fatalf("ReplayState dropped opaque_ext: %s", rawState)
			}
		})
	}
}

func TestValidateContinuationLegacyThoughtSummaryAndUnknownContentBlocks(t *testing.T) {
	const secret = "sk-legacy-thought-secret"

	t.Run("legacy summary matching neutral reasoning is accepted", func(t *testing.T) {
		msg := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "plan with " + secret},
				llm.TextBlock{Text: "ok"},
			},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"plan with ` + secret + `"}]}`),
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`),
		}
		if err := validateContinuation(msg, steps); err != nil {
			t.Fatalf("matching legacy summary was refused: %v", err)
		}
	})

	t.Run("legacy summary disagreeing with scrubbed reasoning fails closed without disclosing secret", func(t *testing.T) {
		msg := llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "plan with [redacted]"},
				llm.TextBlock{Text: "ok"},
			},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"plan with ` + secret + `"}]}`),
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`),
		}
		err := validateContinuation(msg, steps)
		if err == nil {
			t.Fatal("mismatched legacy thought summary was accepted")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error disclosed secret: %v", err)
		}
		if !strings.Contains(err.Error(), "parameter references") {
			t.Fatalf("unexpected diagnostic: %v", err)
		}
	})

	t.Run("legacy summary with removed reasoning block fails closed", func(t *testing.T) {
		msg := llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"thought","signature":"SIG-1","summary":[{"type":"text","text":"` + secret + `"}]}`),
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`),
		}
		err := validateContinuation(msg, steps)
		if err == nil {
			t.Fatal("legacy thought summary with missing ReasoningBlock was accepted")
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error disclosed secret: %v", err)
		}
	})

	t.Run("unsupported non-text block inside StepThought summary fails closed by name", func(t *testing.T) {
		msg := llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"thought","signature":"SIG-1","summary":[{"type":"image","mime_type":"image/png","data":"AQID"}]}`),
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"}]}`),
		}
		err := validateContinuation(msg, steps)
		if err == nil || !strings.Contains(err.Error(), "image") {
			t.Fatalf("err = %v, want refusal naming unsupported summary block type image", err)
		}
	})

	t.Run("unrecognized non-text block inside model_output content fails closed by name", func(t *testing.T) {
		msg := llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}},
		}
		steps := []json.RawMessage{
			json.RawMessage(`{"type":"model_output","content":[{"type":"text","text":"ok"},{"type":"executable_code","text":"print(1)"}]}`),
		}
		err := validateContinuation(msg, steps)
		if err == nil || !strings.Contains(err.Error(), "executable_code") {
			t.Fatalf("err = %v, want refusal naming unsupported content block type executable_code", err)
		}
	})
}
