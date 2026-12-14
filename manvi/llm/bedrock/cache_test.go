package bedrock

import (
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestEncodeConverseBodyCachePoints(t *testing.T) {
	req := llm.Request{
		Model:       DefaultModel,
		System:      "Shared system rules.",
		CacheSystem: true,
		CacheTools:  true,
		ServiceTier: llm.ServiceTierFlex,
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "Shared diff context", CacheBreakpoint: true},
					llm.TextBlock{Text: "Persona instructions"},
				},
			},
		},
		Tools: []llm.ToolSchema{
			{Name: "read_file", Description: "Read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	}

	raw, err := encodeConverseBody(req, 2048, llm.ServiceTierFlex)
	if err != nil {
		t.Fatalf("encodeConverseBody: %v", err)
	}

	var body struct {
		System []struct {
			Text       string `json:"text,omitempty"`
			CachePoint *struct {
				Type string `json:"type"`
			} `json:"cachePoint,omitempty"`
		} `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Text       string `json:"text,omitempty"`
				CachePoint *struct {
					Type string `json:"type"`
				} `json:"cachePoint,omitempty"`
			} `json:"content"`
		} `json:"messages"`
		ToolConfig *struct {
			Tools []struct {
				ToolSpec *struct {
					Name string `json:"name"`
				} `json:"toolSpec,omitempty"`
				CachePoint *struct {
					Type string `json:"type"`
				} `json:"cachePoint,omitempty"`
			} `json:"tools"`
		} `json:"toolConfig"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal converse body: %v", err)
	}

	// System: text block followed by cachePoint.
	if len(body.System) != 2 {
		t.Fatalf("system len = %d, want 2: %s", len(body.System), string(raw))
	}
	if body.System[0].Text != "Shared system rules." || body.System[0].CachePoint != nil {
		t.Fatalf("system[0] = %+v", body.System[0])
	}
	if body.System[1].CachePoint == nil || body.System[1].CachePoint.Type != "default" {
		t.Fatalf("system[1] = %+v, want cachePoint default", body.System[1])
	}

	// Message content: [shared text, cachePoint, persona text].
	if len(body.Messages) != 1 || len(body.Messages[0].Content) != 3 {
		t.Fatalf("messages[0].content len = %d, want 3: %s", len(body.Messages[0].Content), string(raw))
	}
	c := body.Messages[0].Content
	if c[0].Text != "Shared diff context" || c[0].CachePoint != nil {
		t.Fatalf("content[0] = %+v", c[0])
	}
	if c[1].CachePoint == nil || c[1].CachePoint.Type != "default" {
		t.Fatalf("content[1] = %+v, want cachePoint default", c[1])
	}
	if c[2].Text != "Persona instructions" || c[2].CachePoint != nil {
		t.Fatalf("content[2] = %+v", c[2])
	}

	// Tools: toolSpec followed by cachePoint.
	if body.ToolConfig == nil || len(body.ToolConfig.Tools) != 2 {
		t.Fatalf("toolConfig.tools = %+v, want 2 entries", body.ToolConfig)
	}
	if body.ToolConfig.Tools[0].ToolSpec == nil || body.ToolConfig.Tools[0].ToolSpec.Name != "read_file" {
		t.Fatalf("tools[0] = %+v", body.ToolConfig.Tools[0])
	}
	if body.ToolConfig.Tools[1].CachePoint == nil || body.ToolConfig.Tools[1].CachePoint.Type != "default" {
		t.Fatalf("tools[1] = %+v, want cachePoint default", body.ToolConfig.Tools[1])
	}
}

func TestEncodeConverseBodyOmitsCachePointsWhenUnmarkedOrEmpty(t *testing.T) {
	req := llm.Request{
		Model:       DefaultModel,
		System:      "",
		CacheSystem: true, // empty system must not emit dangling cachePoint
		CacheTools:  true, // NoToolCalls=true must not emit dangling toolConfig/cachePoint
		NoToolCalls: true,
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "hello"},
				},
			},
		},
		Tools: []llm.ToolSchema{
			{Name: "ignored", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	}

	raw, err := encodeConverseBody(req, 1024, llm.ServiceTierFlex)
	if err != nil {
		t.Fatalf("encodeConverseBody: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, exists := parsed["system"]; exists {
		t.Fatalf("expected system omitted when empty, got %v", parsed["system"])
	}
	if _, exists := parsed["toolConfig"]; exists {
		t.Fatalf("expected toolConfig omitted when NoToolCalls=true, got %v", parsed["toolConfig"])
	}
	msgs := parsed["messages"].([]any)
	content := msgs[0].(map[string]any)["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("expected 1 content block without cachePoint, got %d: %s", len(content), string(raw))
	}
}

func TestEncodeAnthropicBedrockBodyCacheControl(t *testing.T) {
	req := llm.Request{
		Model:       DefaultModel,
		System:      "Shared system rules.",
		CacheSystem: true,
		CacheTools:  true,
		Messages: []llm.Message{
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock{Text: "Shared prefix", CacheBreakpoint: true},
					llm.TextBlock{Text: "Tail instruction"},
				},
			},
		},
		Tools: []llm.ToolSchema{
			{Name: "first_tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
			{Name: "second_tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
		},
	}

	raw, err := EncodeAnthropicBedrockBody(req, 2048)
	if err != nil {
		t.Fatalf("EncodeAnthropicBedrockBody: %v", err)
	}

	var body struct {
		System []struct {
			Type         string `json:"type"`
			Text         string `json:"text"`
			CacheControl *struct {
				Type string `json:"type"`
			} `json:"cache_control,omitempty"`
		} `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type         string `json:"type"`
				Text         string `json:"text"`
				CacheControl *struct {
					Type string `json:"type"`
				} `json:"cache_control,omitempty"`
			} `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Name         string `json:"name"`
			CacheControl *struct {
				Type string `json:"type"`
			} `json:"cache_control,omitempty"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal anthropic bedrock body: %v (raw=%s)", err, string(raw))
	}

	if len(body.System) != 1 || body.System[0].Type != "text" || body.System[0].Text != "Shared system rules." {
		t.Fatalf("system = %+v", body.System)
	}
	if body.System[0].CacheControl == nil || body.System[0].CacheControl.Type != "ephemeral" {
		t.Fatalf("system[0].cache_control = %+v, want ephemeral", body.System[0].CacheControl)
	}

	if len(body.Messages) != 1 || len(body.Messages[0].Content) != 2 {
		t.Fatalf("messages = %+v", body.Messages)
	}
	c0, c1 := body.Messages[0].Content[0], body.Messages[0].Content[1]
	if c0.CacheControl == nil || c0.CacheControl.Type != "ephemeral" {
		t.Fatalf("content[0].cache_control = %+v, want ephemeral", c0.CacheControl)
	}
	if c1.CacheControl != nil {
		t.Fatalf("content[1].cache_control = %+v, want nil", c1.CacheControl)
	}

	if len(body.Tools) != 2 {
		t.Fatalf("tools len = %d, want 2", len(body.Tools))
	}
	if body.Tools[0].CacheControl != nil {
		t.Fatalf("tools[0].cache_control = %+v, want nil", body.Tools[0].CacheControl)
	}
	if body.Tools[1].CacheControl == nil || body.Tools[1].CacheControl.Type != "ephemeral" {
		t.Fatalf("tools[1].cache_control = %+v, want ephemeral", body.Tools[1].CacheControl)
	}
}

func TestEncodeAnthropicBedrockBodyPlainSystemWhenUncached(t *testing.T) {
	raw, err := EncodeAnthropicBedrockBody(llm.Request{
		Model:  DefaultModel,
		System: "Plain system prompt",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hi"}}},
		},
	}, 1024)
	if err != nil {
		t.Fatalf("EncodeAnthropicBedrockBody: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	sys, ok := parsed["system"].(string)
	if !ok || sys != "Plain system prompt" {
		t.Fatalf("system = %#v, want plain string", parsed["system"])
	}
}
