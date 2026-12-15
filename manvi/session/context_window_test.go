package session

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestEffectiveContextWindowReplayScopingAndBackwardCompat(t *testing.T) {
	t.Run("legacy log without ContextWindowDiscovered returns not found", func(t *testing.T) {
		legacyEvents := []Event{
			{Seq: 1, Type: TurnStart, Turn: 1},
			{Seq: 2, Type: UserMessage, Turn: 1, Data: mustJSON(t, MessageData{
				Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}}},
			})},
			{Seq: 3, Type: TurnEnd, Turn: 1},
		}
		log, err := RestoreLog(legacyEvents)
		if err != nil {
			t.Fatalf("RestoreLog: %v", err)
		}
		got, ok, err := log.EffectiveContextWindow("local", "qwen-128k")
		if err != nil {
			t.Fatalf("EffectiveContextWindow error: %v", err)
		}
		if ok || got.ContextWindow != 0 {
			t.Fatalf("EffectiveContextWindow on legacy log = (%+v, %v), want (zero, false)", got, ok)
		}
	})

	t.Run("scoped by provider and model and latest event wins", func(t *testing.T) {
		log := NewLog()
		if _, err := log.Append(ContextWindowDiscovered, ContextWindowData{
			Provider:      "local",
			Model:         "qwen-128k",
			ContextWindow: 8192,
			Source:        "overflow_parsed",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ContextWindowDiscovered, ContextWindowData{
			Provider:      "local",
			Model:         "llama-70b",
			ContextWindow: 32768,
			Source:        "probe",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ContextWindowDiscovered, ContextWindowData{
			Provider:      "local",
			Model:         "qwen-128k",
			ContextWindow: 65536,
			Source:        "probe",
		}); err != nil {
			t.Fatal(err)
		}

		// Roundtrip through RestoreLog to verify persistence replay.
		restored, err := RestoreLog(log.Events())
		if err != nil {
			t.Fatalf("RestoreLog: %v", err)
		}

		got, ok, err := restored.EffectiveContextWindow("local", "qwen-128k")
		if err != nil || !ok || got.ContextWindow != 65536 || got.Source != "probe" {
			t.Fatalf("qwen-128k = (%+v, %v, %v), want 65536/probe", got, ok, err)
		}

		gotOther, ok, err := restored.EffectiveContextWindow("local", "llama-70b")
		if err != nil || !ok || gotOther.ContextWindow != 32768 {
			t.Fatalf("llama-70b = (%+v, %v, %v), want 32768", gotOther, ok, err)
		}

		// Unrelated model or provider does not inherit prior caps.
		if _, ok, err := restored.EffectiveContextWindow("local", "other-model"); err != nil || ok {
			t.Fatalf("other-model = (%v, %v), want (false, nil)", ok, err)
		}
		if _, ok, err := restored.EffectiveContextWindow("xai", "qwen-128k"); err != nil || ok {
			t.Fatalf("other provider = (%v, %v), want (false, nil)", ok, err)
		}
	})

	t.Run("validation rejects invalid payloads", func(t *testing.T) {
		log := NewLog()
		for _, bad := range []ContextWindowData{
			{Provider: "", Model: "m", ContextWindow: 8192},
			{Provider: "local", Model: "", ContextWindow: 8192},
			{Provider: "local", Model: "m", ContextWindow: 0},
			{Provider: "local", Model: "m", ContextWindow: -100},
		} {
			if _, err := log.Append(ContextWindowDiscovered, bad); err == nil {
				t.Fatalf("expected error for invalid payload %+v", bad)
			}
		}
	})
}
