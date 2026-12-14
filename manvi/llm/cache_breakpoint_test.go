package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextBlockCacheBreakpointRoundTripAndClone(t *testing.T) {
	msgs := []Message{
		{
			Role: RoleUser,
			Content: []ContentBlock{
				TextBlock{Text: "shared prefix", CacheBreakpoint: true},
				TextBlock{Text: "persona suffix"},
			},
		},
	}

	raw, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if !strings.Contains(string(raw), `"cache_breakpoint":true`) {
		t.Fatalf("expected cache_breakpoint in marshaled JSON, got %s", string(raw))
	}

	var decoded []Message
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(decoded) != 1 || len(decoded[0].Content) != 2 {
		t.Fatalf("unexpected decoded messages: %+v", decoded)
	}
	first, ok := decoded[0].Content[0].(TextBlock)
	if !ok || first.Text != "shared prefix" || !first.CacheBreakpoint {
		t.Fatalf("first block = %+v, want CacheBreakpoint=true", decoded[0].Content[0])
	}
	second, ok := decoded[0].Content[1].(TextBlock)
	if !ok || second.Text != "persona suffix" || second.CacheBreakpoint {
		t.Fatalf("second block = %+v, want CacheBreakpoint=false", decoded[0].Content[1])
	}

	cloned, err := CloneMessages(msgs)
	if err != nil {
		t.Fatalf("CloneMessages: %v", err)
	}
	cFirst, ok := cloned[0].Content[0].(TextBlock)
	if !ok || !cFirst.CacheBreakpoint {
		t.Fatalf("cloned first block = %+v, want CacheBreakpoint=true", cloned[0].Content[0])
	}
	cSecond, ok := cloned[0].Content[1].(TextBlock)
	if !ok || cSecond.CacheBreakpoint {
		t.Fatalf("cloned second block = %+v, want CacheBreakpoint=false", cloned[0].Content[1])
	}
}
