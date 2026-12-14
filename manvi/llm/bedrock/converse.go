package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// --- Bedrock ConverseStream request encoding & EventStream decoding ---

type converseBody struct {
	Messages                     []converseMessage        `json:"messages"`
	System                       []converseSystemBlock    `json:"system,omitempty"`
	InferenceConfig              *converseInferenceConfig `json:"inferenceConfig,omitempty"`
	ToolConfig                   *converseToolConfig      `json:"toolConfig,omitempty"`
	ServiceTier                  *converseServiceTier     `json:"serviceTier,omitempty"`
	AdditionalModelRequestFields map[string]any           `json:"additionalModelRequestFields,omitempty"`
}

type converseMessage struct {
	Role    string `json:"role"`
	Content []any  `json:"content"`
}

type converseCachePoint struct {
	Type string `json:"type"`
}

type converseSystemBlock struct {
	Text       string              `json:"text,omitempty"`
	CachePoint *converseCachePoint `json:"cachePoint,omitempty"`
}

type converseInferenceConfig struct {
	MaxTokens     int      `json:"maxTokens,omitempty"`
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"topP,omitempty"`
	StopSequences []string `json:"stopSequences,omitempty"`
}

type converseToolConfig struct {
	Tools []converseToolEntry `json:"tools"`
}

type converseToolEntry struct {
	ToolSpec   *converseToolSpec   `json:"toolSpec,omitempty"`
	CachePoint *converseCachePoint `json:"cachePoint,omitempty"`
}

type converseToolSpec struct {
	Name        string                 `json:"name"`
	Description string                 `json:"description,omitempty"`
	InputSchema converseToolJSONSchema `json:"inputSchema"`
}

type converseToolJSONSchema struct {
	JSON json.RawMessage `json:"json"`
}

type converseServiceTier struct {
	Type string `json:"type"`
}

func (a *Adapter) streamConverse(ctx context.Context, req llm.Request, serviceTier string) (llm.Stream, error) {
	maxTokens := a.AppliedMaxTokens(req)
	bodyBytes, err := encodeConverseBody(req, maxTokens, serviceTier)
	if err != nil {
		return nil, fmt.Errorf("bedrock: encode converse request: %w", err)
	}

	escapedModel := url.PathEscape(req.Model)
	path := fmt.Sprintf("/model/%s/converse-stream", escapedModel)

	resp, err := a.client.Post(ctx, path, json.RawMessage(bodyBytes))
	if err != nil {
		return nil, err
	}

	return &converseEventStream{
		body:             resp.Body,
		model:            req.Model,
		serviceTier:      serviceTier,
		maxTokensApplied: maxTokens,
		toolCalls:        map[int]*pendingToolCall{},
	}, nil
}

func encodeConverseBody(req llm.Request, maxTokens int, serviceTier string) ([]byte, error) {
	msgs := make([]converseMessage, 0, len(req.Messages))
	for _, m := range req.Messages {
		role := string(m.Role)
		if role == string(llm.RoleSystem) {
			continue
		}
		var blocks []any
		for _, blk := range m.Content {
			switch b := blk.(type) {
			case llm.TextBlock:
				blocks = append(blocks, map[string]any{"text": b.Text})
				if b.CacheBreakpoint {
					blocks = append(blocks, map[string]any{
						"cachePoint": map[string]any{"type": "default"},
					})
				}
			case llm.ToolCallBlock:
				var input any = map[string]any{}
				if len(b.Arguments) > 0 {
					_ = json.Unmarshal(b.Arguments, &input)
				}
				blocks = append(blocks, map[string]any{
					"toolUse": map[string]any{
						"toolUseId": string(b.ID),
						"name":      b.Name,
						"input":     input,
					},
				})
			case llm.ToolResultBlock:
				var content []any
				for _, tb := range b.Content {
					if t, ok := tb.(llm.TextBlock); ok {
						content = append(content, map[string]any{"text": t.Text})
					}
				}
				if len(content) == 0 {
					content = append(content, map[string]any{"text": ""})
				}
				status := "success"
				if b.IsError {
					status = "error"
				}
				blocks = append(blocks, map[string]any{
					"toolResult": map[string]any{
						"toolUseId": string(b.ToolCallID),
						"content":   content,
						"status":    status,
					},
				})
			case llm.ImageBlock:
				format := converseImageFormat(b.MediaType)
				blocks = append(blocks, map[string]any{
					"image": map[string]any{
						"format": format,
						"source": map[string]any{
							"bytes": base64.StdEncoding.EncodeToString(b.Data),
						},
					},
				})
			}
		}
		if len(blocks) == 0 {
			blocks = append(blocks, map[string]any{"text": ""})
		}
		msgs = append(msgs, converseMessage{Role: role, Content: blocks})
	}

	var sysBlocks []converseSystemBlock
	if req.System != "" {
		sysBlocks = append(sysBlocks, converseSystemBlock{Text: req.System})
		if req.CacheSystem {
			sysBlocks = append(sysBlocks, converseSystemBlock{
				CachePoint: &converseCachePoint{Type: "default"},
			})
		}
	}

	var toolCfg *converseToolConfig
	if !req.NoToolCalls && len(req.Tools) > 0 {
		entries := make([]converseToolEntry, 0, len(req.Tools)+1)
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			entries = append(entries, converseToolEntry{
				ToolSpec: &converseToolSpec{
					Name:        t.Name,
					Description: t.Description,
					InputSchema: converseToolJSONSchema{JSON: schema},
				},
			})
		}
		if req.CacheTools {
			entries = append(entries, converseToolEntry{
				CachePoint: &converseCachePoint{Type: "default"},
			})
		}
		toolCfg = &converseToolConfig{Tools: entries}
	}

	additional := map[string]any{}
	if thinking := thinkingConfigForEffort(req.Effort, maxTokens); thinking != nil {
		additional["thinking"] = thinking
	}
	if req.TopK != nil {
		additional["top_k"] = *req.TopK
	}
	if len(additional) == 0 {
		additional = nil
	}

	var tierCfg *converseServiceTier
	if serviceTier != "" {
		tierCfg = &converseServiceTier{Type: serviceTier}
	}

	body := converseBody{
		Messages: msgs,
		System:   sysBlocks,
		InferenceConfig: &converseInferenceConfig{
			MaxTokens:     maxTokens,
			Temperature:   req.Temperature,
			TopP:          req.TopP,
			StopSequences: req.Stop,
		},
		ToolConfig:                   toolCfg,
		ServiceTier:                  tierCfg,
		AdditionalModelRequestFields: additional,
	}
	return json.Marshal(body)
}

func converseImageFormat(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpeg", "image/jpg":
		return "jpeg"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	default:
		return "png"
	}
}

type converseEventStream struct {
	body             io.ReadCloser
	model            string
	serviceTier      string
	maxTokensApplied int

	textBuf      strings.Builder
	reasoningBuf strings.Builder
	toolCalls    map[int]*pendingToolCall
	toolOrder    []int
	usage        llm.Usage
	hasUsage     bool
	stopReason   llm.StopReason
	emittedDone  bool
	done         bool
	err          error
}

func (s *converseEventStream) Next() (llm.Chunk, error) {
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	for {
		msg, err := readEventStreamMessage(s.body)
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.done = true
				if !s.emittedDone {
					s.emittedDone = true
					return llm.Chunk{Kind: llm.ChunkDone}, nil
				}
				return llm.Chunk{}, io.EOF
			}
			s.err = err
			s.done = true
			return llm.Chunk{}, err
		}
		if msg.Headers[":message-type"] == "exception" {
			exType := msg.Headers[":exception-type"]
			if exType == "" {
				exType = "unknownException"
			}
			s.err = fmt.Errorf("bedrock: converse-stream exception %s: %s", exType, strings.TrimSpace(string(msg.Payload)))
			s.done = true
			return llm.Chunk{}, s.err
		}
		eventType := msg.Headers[":event-type"]
		chunk, emit := s.applyConverseEvent(eventType, msg.Payload)
		if emit {
			return chunk, nil
		}
	}
}

func (s *converseEventStream) applyConverseEvent(eventType string, payload []byte) (llm.Chunk, bool) {
	switch eventType {
	case "contentBlockStart":
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Start             struct {
				ToolUse *struct {
					ToolUseID string `json:"toolUseId"`
					Name      string `json:"name"`
				} `json:"toolUse"`
			} `json:"start"`
		}
		if json.Unmarshal(payload, &ev) != nil || ev.Start.ToolUse == nil {
			return llm.Chunk{}, false
		}
		tc := &pendingToolCall{id: ev.Start.ToolUse.ToolUseID, name: ev.Start.ToolUse.Name}
		s.toolCalls[ev.ContentBlockIndex] = tc
		s.toolOrder = append(s.toolOrder, ev.ContentBlockIndex)
		return llm.Chunk{
			Kind:       llm.ChunkToolCallStart,
			BlockIndex: ev.ContentBlockIndex,
			ToolCallID: llm.CallID(tc.id),
			ToolName:   tc.name,
		}, true

	case "contentBlockDelta":
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Delta             struct {
				Text             string `json:"text"`
				ReasoningContent *struct {
					Text string `json:"text"`
				} `json:"reasoningContent"`
				ToolUse *struct {
					Input string `json:"input"`
				} `json:"toolUse"`
			} `json:"delta"`
		}
		if json.Unmarshal(payload, &ev) != nil {
			return llm.Chunk{}, false
		}
		if ev.Delta.Text != "" {
			s.textBuf.WriteString(ev.Delta.Text)
			return llm.Chunk{Kind: llm.ChunkText, BlockIndex: ev.ContentBlockIndex, Text: ev.Delta.Text}, true
		}
		if ev.Delta.ReasoningContent != nil && ev.Delta.ReasoningContent.Text != "" {
			s.reasoningBuf.WriteString(ev.Delta.ReasoningContent.Text)
			return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: ev.ContentBlockIndex, Text: ev.Delta.ReasoningContent.Text}, true
		}
		if ev.Delta.ToolUse != nil {
			if tc, ok := s.toolCalls[ev.ContentBlockIndex]; ok {
				tc.args.WriteString(ev.Delta.ToolUse.Input)
				return llm.Chunk{
					Kind:         llm.ChunkToolCallDelta,
					BlockIndex:   ev.ContentBlockIndex,
					ToolCallID:   llm.CallID(tc.id),
					ToolName:     tc.name,
					ArgumentsRaw: ev.Delta.ToolUse.Input,
				}, true
			}
		}

	case "messageStop":
		var ev struct {
			StopReason string `json:"stopReason"`
		}
		if json.Unmarshal(payload, &ev) == nil && ev.StopReason != "" {
			s.stopReason = mapConverseStopReason(ev.StopReason)
		}

	case "metadata":
		var ev struct {
			Usage *struct {
				InputTokens           int `json:"inputTokens"`
				OutputTokens          int `json:"outputTokens"`
				CacheReadInputTokens  int `json:"cacheReadInputTokens"`
				CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
			} `json:"usage"`
			ServiceTier *struct {
				Type string `json:"type"`
			} `json:"serviceTier"`
		}
		if json.Unmarshal(payload, &ev) == nil {
			if ev.Usage != nil {
				s.usage.InputTokens = ev.Usage.InputTokens
				s.usage.OutputTokens = ev.Usage.OutputTokens
				s.usage.CacheReadTokens = ev.Usage.CacheReadInputTokens
				s.usage.CacheWriteTokens = ev.Usage.CacheWriteInputTokens
				s.hasUsage = true
			}
			if ev.ServiceTier != nil && ev.ServiceTier.Type != "" {
				s.serviceTier = strings.ToLower(strings.TrimSpace(ev.ServiceTier.Type))
			}
		}
	}
	return llm.Chunk{}, false
}

func mapConverseStopReason(raw string) llm.StopReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "guardrail_intervened", "content_filtered":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

func (s *converseEventStream) UsageSoFar() (llm.Usage, bool) {
	if !s.hasUsage {
		return llm.Usage{}, false
	}
	u := s.usage
	u.InputTokens += u.CacheReadTokens + u.CacheWriteTokens
	u.ServiceTier = s.serviceTier
	return u, true
}

func (s *converseEventStream) Response() (llm.Response, error) {
	if s.err != nil {
		return llm.Response{}, s.err
	}
	var content []llm.ContentBlock
	if s.reasoningBuf.Len() > 0 {
		content = append(content, llm.ReasoningBlock{Text: s.reasoningBuf.String()})
	}
	if s.textBuf.Len() > 0 {
		content = append(content, llm.TextBlock{Text: s.textBuf.String()})
	}
	for _, idx := range s.toolOrder {
		tc := s.toolCalls[idx]
		raw := strings.TrimSpace(tc.args.String())
		if raw == "" {
			raw = "{}"
		}
		content = append(content, llm.ToolCallBlock{
			ID:        llm.CallID(tc.id),
			Name:      tc.name,
			Arguments: json.RawMessage(raw),
		})
	}
	reason := s.stopReason
	if reason == "" {
		if len(s.toolOrder) > 0 {
			reason = llm.StopToolUse
		} else {
			reason = llm.StopEndTurn
		}
	}
	usage := s.usage
	usage.InputTokens += usage.CacheReadTokens + usage.CacheWriteTokens
	usage.ServiceTier = s.serviceTier
	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    s.model,
			},
		},
		StopReason:       reason,
		Usage:            usage,
		MaxTokensApplied: s.maxTokensApplied,
	}, nil
}

func (s *converseEventStream) Close() error {
	return s.body.Close()
}
