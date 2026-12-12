package llm_test

import (
	"context"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/adaptertest"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/llm/xai"
)

type silentTestProvider struct{ name string }

func (s silentTestProvider) Name() string { return s.name }
func (s silentTestProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{Provider: s.name}, true
}
func (s silentTestProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}

func TestMessageReasoningReplayableMatchesPrepareHistoryFor(t *testing.T) {
	localAdapter := local.New(local.Config{BaseURL: "http://127.0.0.1:0"}, adaptertest.Secret("k"))
	xaiAdapter := xai.New("http://127.0.0.1:0", adaptertest.Secret("k"))
	anthropicAdapter := anthropic.New("http://127.0.0.1:0", adaptertest.Secret("k"))
	silentAdapter := silentTestProvider{name: "legacy"}

	msgWith := func(role llm.Role, prov *llm.AssistantProvenance) llm.Message {
		return llm.Message{
			Role:       role,
			Provenance: prov,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "chain of thought", Signature: "sig"},
				llm.TextBlock{Text: "visible answer"},
			},
		}
	}

	cases := []struct {
		name        string
		msg         llm.Message
		target      llm.Provider
		targetModel string
		want        bool
	}{
		{
			name:        "nil provider preserves legacy behavior",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "local", Model: "qwen3"}),
			target:      nil,
			targetModel: "qwen3",
			want:        true,
		},
		{
			name:        "user message is never stripped",
			msg:         msgWith(llm.RoleUser, &llm.AssistantProvenance{Provider: "local", Model: "qwen3"}),
			target:      localAdapter,
			targetModel: "qwen3",
			want:        true,
		},
		{
			name:        "assistant without provenance is never stripped",
			msg:         msgWith(llm.RoleAssistant, nil),
			target:      localAdapter,
			targetModel: "qwen3",
			want:        true,
		},
		{
			name:        "local same model is not replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "local", Model: "qwen3"}),
			target:      localAdapter,
			targetModel: "qwen3",
			want:        local.ReplayableOn("qwen3", "qwen3"),
		},
		{
			name:        "xai same model is not replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "xai", Model: "grok-4.6"}),
			target:      xaiAdapter,
			targetModel: "grok-4.6",
			want:        xai.ReplayableOn("grok-4.6", "grok-4.6"),
		},
		{
			name:        "anthropic same reasoning model is replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "anthropic", Model: "claude-opus-5"}),
			target:      anthropicAdapter,
			targetModel: "claude-opus-5",
			want:        anthropic.ReplayableOn("claude-opus-5", "claude-opus-5"),
		},
		{
			name:        "anthropic sibling reasoning model is replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "anthropic", Model: "claude-opus-5"}),
			target:      anthropicAdapter,
			targetModel: "claude-opus-4-8",
			want:        anthropic.ReplayableOn("claude-opus-5", "claude-opus-4-8"),
		},
		{
			name:        "anthropic non-reasoning target model is not replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "anthropic", Model: "claude-opus-5"}),
			target:      anthropicAdapter,
			targetModel: "claude-haiku-4-5",
			want:        anthropic.ReplayableOn("claude-opus-5", "claude-haiku-4-5"),
		},
		{
			name:        "cross-provider local to anthropic is not replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "local", Model: "qwen3"}),
			target:      anthropicAdapter,
			targetModel: "claude-opus-5",
			want:        false,
		},
		{
			name:        "cross-provider anthropic to local is not replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "anthropic", Model: "claude-opus-5"}),
			target:      localAdapter,
			targetModel: "qwen3",
			want:        false,
		},
		{
			name:        "cross-provider anthropic to xai is not replayable",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "anthropic", Model: "claude-opus-5"}),
			target:      xaiAdapter,
			targetModel: "grok-4.6",
			want:        false,
		},
		{
			name:        "provider without ReasoningReplayer replays same model",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "legacy", Model: "m1"}),
			target:      silentAdapter,
			targetModel: "m1",
			want:        true,
		},
		{
			name:        "provider without ReasoningReplayer drops different model",
			msg:         msgWith(llm.RoleAssistant, &llm.AssistantProvenance{Provider: "legacy", Model: "m1"}),
			target:      silentAdapter,
			targetModel: "m2",
			want:        false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := llm.MessageReasoningReplayable(tc.msg, tc.target, tc.targetModel)
			if got != tc.want {
				t.Fatalf("MessageReasoningReplayable = %v, want %v", got, tc.want)
			}

			// Verify PrepareHistoryFor agrees on whether reasoning is kept.
			out, drops := llm.PrepareHistoryFor([]llm.Message{tc.msg}, tc.target, tc.targetModel)
			keptReasoning := false
			for _, m := range out {
				for _, b := range m.Content {
					if b.Kind() == llm.KindReasoning {
						keptReasoning = true
					}
				}
			}
			if keptReasoning != got {
				t.Fatalf("PrepareHistoryFor keptReasoning=%v (drops=%v), but MessageReasoningReplayable=%v",
					keptReasoning, drops, got)
			}
		})
	}
}
