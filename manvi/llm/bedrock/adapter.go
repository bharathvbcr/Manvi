// Package bedrock implements the llm.Provider seam for Anthropic Claude models
// hosted on Amazon Bedrock Runtime.
package bedrock

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	// Name is the stable provider identifier reported by Adapter.Name().
	Name = "bedrock"
	// DefaultRegion is the AWS region used when neither llm.bedrock.region nor AWS_REGION is set.
	DefaultRegion = "us-east-1"
	// DefaultModel is the default Bedrock inference profile ID for Claude Sonnet.
	DefaultModel = "us.anthropic.claude-sonnet-4-6-v1"
	// AnthropicVersion is the required anthropic_version payload field for Bedrock Claude models.
	AnthropicVersion = "bedrock-2023-05-31"
	// defaultMaxTokens is the output token bound applied when Request.MaxTokens is zero.
	defaultMaxTokens = 8192
)

// Config configures a Bedrock Runtime adapter.
type Config struct {
	// Region is the AWS region (e.g. "us-east-1"). Empty falls back to AWS_REGION / AWS_DEFAULT_REGION / DefaultRegion.
	Region string
	// Endpoint overrides the default https://bedrock-runtime.<region>.amazonaws.com URL (primarily for tests).
	Endpoint string
	// DefaultMaxTokens bounds requests whose MaxTokens is zero.
	DefaultMaxTokens int
	// HTTPClient is optional; defaults to a 5-minute timeout client.
	HTTPClient *http.Client
	// Getenv is optional; defaults to os.Getenv.
	Getenv func(string) string
	// Now is optional; defaults to time.Now.
	Now func() time.Time
}

// Adapter implements llm.Provider for Amazon Bedrock Runtime.
type Adapter struct {
	cfg     Config
	resolve func() (credentials.Secret, error)
}

// New constructs a Bedrock Runtime adapter.
func New(cfg Config, resolve func() (credentials.Secret, error)) *Adapter {
	if cfg.DefaultMaxTokens <= 0 {
		cfg.DefaultMaxTokens = defaultMaxTokens
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 5 * time.Minute}
	}
	if cfg.Getenv == nil {
		cfg.Getenv = os.Getenv
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Adapter{cfg: cfg, resolve: resolve}
}

// Name returns "bedrock".
func (a *Adapter) Name() string { return Name }

// Region returns the effective AWS region for this adapter.
func (a *Adapter) Region() string {
	if r := strings.TrimSpace(a.cfg.Region); r != "" {
		return r
	}
	if r := strings.TrimSpace(a.cfg.Getenv("AWS_REGION")); r != "" {
		return r
	}
	if r := strings.TrimSpace(a.cfg.Getenv("AWS_DEFAULT_REGION")); r != "" {
		return r
	}
	return DefaultRegion
}

// Models returns common Amazon Bedrock Claude model / inference profile IDs.
func Models() []string {
	return []string{
		"us.anthropic.claude-opus-4-6-v1",
		"us.anthropic.claude-sonnet-4-6-v1",
		"us.anthropic.claude-haiku-4-5-20251001-v1:0",
		"anthropic.claude-3-7-sonnet-20250219-v1:0",
		"anthropic.claude-3-5-sonnet-20241022-v2:0",
	}
}

// Capability describes a Bedrock model. Any non-empty Bedrock model or inference
// profile ID is accepted so operators can use regional/cross-region ARNs or new
// Bedrock Claude releases without waiting for a binary update.
func (a *Adapter) Capability(model string) (llm.Capability, bool) {
	return Capability(model)
}

// Capability returns the capability descriptor for a Bedrock model ID.
func Capability(model string) (llm.Capability, bool) {
	m := strings.TrimSpace(model)
	if m == "" {
		return llm.Capability{}, false
	}
	return llm.Capability{
		Provider:          Name,
		Model:             m,
		ContextWindow:     200000,
		MaxOutputTokens:   16384,
		SupportsTools:     true,
		SupportsStreaming: true,
		SupportsImages:    true,
		SupportsReasoning: true,
		EffortLevels:      []string{"low", "medium", "high"},
	}, true
}

// Stream sends a Bedrock Runtime invoke request and yields its response as an llm.Stream.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	cap, ok := a.Capability(req.Model)
	if !ok {
		return nil, fmt.Errorf("bedrock: model id is required")
	}
	if err := cap.Validate(req); err != nil {
		return nil, err
	}

	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = a.cfg.DefaultMaxTokens
	}

	wireReq, err := encodeRequest(req, maxTokens)
	if err != nil {
		return nil, fmt.Errorf("bedrock: encoding request: %w", err)
	}
	payload, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("bedrock: marshalling request: %w", err)
	}

	region := a.Region()
	endpoint := strings.TrimRight(strings.TrimSpace(a.cfg.Endpoint), "/")
	if endpoint == "" {
		endpoint = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	invokeURL := fmt.Sprintf("%s/model/%s/invoke", endpoint, url.PathEscape(strings.TrimSpace(req.Model)))

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, invokeURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("bedrock: building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	if err := a.authenticate(httpReq, payload, region); err != nil {
		return nil, err
	}

	httpResp, err := a.cfg.HTTPClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("bedrock: request failed: %w", err)
	}
	defer func() { _ = httpResp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(httpResp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("bedrock: reading response: %w", err)
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, fmt.Errorf("bedrock: HTTP %d: %s", httpResp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	resp, chunks, err := decodeResponse(respBody, req.Model, maxTokens)
	if err != nil {
		return nil, fmt.Errorf("bedrock: decoding response: %w", err)
	}
	return &memoryStream{chunks: chunks, resp: resp}, nil
}

func (a *Adapter) authenticate(req *http.Request, payload []byte, region string) error {
	// Prefer explicit Bedrock bearer token if provided via resolver or environment.
	if a.resolve != nil {
		secret, err := a.resolve()
		if err != nil {
			return err
		}
		if secret.Present() {
			token, err := secret.Reveal()
			if err != nil {
				return err
			}
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
				return nil
			}
		}
	}
	if token := strings.TrimSpace(a.cfg.Getenv("AWS_BEARER_TOKEN_BEDROCK")); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		return nil
	}

	creds, err := resolveAWSCredentials(a.cfg.Getenv)
	if err != nil {
		return err
	}
	signRequest(req, payload, region, ServiceName, creds, a.cfg.Now())
	return nil
}

// --- wire encoding / decoding (Anthropic Messages on Bedrock) ---

type bedrockRequest struct {
	AnthropicVersion string            `json:"anthropic_version"`
	MaxTokens        int               `json:"max_tokens"`
	System           string            `json:"system,omitempty"`
	Messages         []bedrockMessage  `json:"messages"`
	Tools            []bedrockTool     `json:"tools,omitempty"`
	ToolChoice       map[string]string `json:"tool_choice,omitempty"`
	Temperature      *float64          `json:"temperature,omitempty"`
	TopP             *float64          `json:"top_p,omitempty"`
	TopK             *int              `json:"top_k,omitempty"`
	StopSequences    []string          `json:"stop_sequences,omitempty"`
}

type bedrockMessage struct {
	Role    string           `json:"role"`
	Content []map[string]any `json:"content"`
}

type bedrockTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func encodeRequest(req llm.Request, maxTokens int) (bedrockRequest, error) {
	out := bedrockRequest{
		AnthropicVersion: AnthropicVersion,
		MaxTokens:        maxTokens,
		System:           req.System,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		TopK:             req.TopK,
		StopSequences:    req.Stop,
	}

	for _, t := range req.Tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, bedrockTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: schema,
		})
	}
	if req.NoToolCalls && len(out.Tools) > 0 {
		out.ToolChoice = map[string]string{"type": "none"}
	}

	for _, msg := range req.Messages {
		role := string(msg.Role)
		if msg.Role == llm.RoleSystem {
			if out.System != "" {
				out.System += "\n\n" + msg.Text()
			} else {
				out.System = msg.Text()
			}
			continue
		}
		blocks, err := encodeBlocks(msg.Content)
		if err != nil {
			return bedrockRequest{}, err
		}
		if len(blocks) == 0 {
			continue
		}
		out.Messages = append(out.Messages, bedrockMessage{
			Role:    role,
			Content: blocks,
		})
	}
	return out, nil
}

func encodeBlocks(blocks []llm.ContentBlock) ([]map[string]any, error) {
	var out []map[string]any
	for _, blk := range blocks {
		switch b := blk.(type) {
		case llm.TextBlock:
			out = append(out, map[string]any{
				"type": "text",
				"text": b.Text,
			})
		case llm.ImageBlock:
			out = append(out, map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": b.MediaType,
					"data":       base64.StdEncoding.EncodeToString(b.Data),
				},
			})
		case llm.ToolCallBlock:
			var input any = map[string]any{}
			if len(b.Arguments) > 0 {
				if err := json.Unmarshal(b.Arguments, &input); err != nil {
					return nil, fmt.Errorf("tool call %s arguments: %w", b.Name, err)
				}
			}
			out = append(out, map[string]any{
				"type":  "tool_use",
				"id":    string(b.ID),
				"name":  b.Name,
				"input": input,
			})
		case llm.ToolResultBlock:
			nested, err := encodeBlocks(b.Content)
			if err != nil {
				return nil, err
			}
			item := map[string]any{
				"type":        "tool_result",
				"tool_use_id": string(b.ToolCallID),
				"content":     nested,
			}
			if b.IsError {
				item["is_error"] = true
			}
			out = append(out, item)
		case llm.ReasoningBlock:
			if b.Redacted {
				out = append(out, map[string]any{
					"type": "redacted_thinking",
					"data": b.Signature,
				})
			} else if b.Signature != "" {
				out = append(out, map[string]any{
					"type":      "thinking",
					"thinking":  b.Text,
					"signature": b.Signature,
				})
			}
		}
	}
	return out, nil
}

type bedrockResponse struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Role       string `json:"role"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		Signature string          `json:"signature"`
		Data      string          `json:"data"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
	} `json:"content"`
	Usage struct {
		InputTokens              int `json:"input_tokens"`
		OutputTokens             int `json:"output_tokens"`
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func decodeResponse(body []byte, model string, maxTokens int) (llm.Response, []llm.Chunk, error) {
	var wire bedrockResponse
	if err := json.Unmarshal(body, &wire); err != nil {
		return llm.Response{}, nil, err
	}

	var content []llm.ContentBlock
	var chunks []llm.Chunk
	for idx, blk := range wire.Content {
		switch blk.Type {
		case "text":
			content = append(content, llm.TextBlock{Text: blk.Text})
			if blk.Text != "" {
				chunks = append(chunks, llm.Chunk{Kind: llm.ChunkText, BlockIndex: idx, Text: blk.Text})
			}
		case "thinking":
			content = append(content, llm.ReasoningBlock{Text: blk.Thinking, Signature: blk.Signature})
			if blk.Thinking != "" {
				chunks = append(chunks, llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: idx, Text: blk.Thinking})
			}
		case "redacted_thinking":
			content = append(content, llm.ReasoningBlock{Signature: blk.Data, Redacted: true})
		case "tool_use":
			args := blk.Input
			if len(args) == 0 {
				args = json.RawMessage(`{}`)
			}
			callID := llm.CallID(blk.ID)
			content = append(content, llm.ToolCallBlock{
				ID:        callID,
				Name:      blk.Name,
				Arguments: args,
			})
			chunks = append(chunks,
				llm.Chunk{Kind: llm.ChunkToolCallStart, BlockIndex: idx, ToolCallID: callID, ToolName: blk.Name},
				llm.Chunk{Kind: llm.ChunkToolCallDelta, BlockIndex: idx, ToolCallID: callID, ToolName: blk.Name, ArgumentsRaw: string(args)},
			)
		}
	}
	chunks = append(chunks, llm.Chunk{Kind: llm.ChunkDone})

	resp := llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    model,
			},
		},
		StopReason:       mapStopReason(wire.StopReason),
		MaxTokensApplied: maxTokens,
		Usage: llm.Usage{
			InputTokens:      wire.Usage.InputTokens,
			OutputTokens:     wire.Usage.OutputTokens,
			CacheReadTokens:  wire.Usage.CacheReadInputTokens,
			CacheWriteTokens: wire.Usage.CacheCreationInputTokens,
		},
	}
	return resp, chunks, nil
}

func mapStopReason(raw string) llm.StopReason {
	switch raw {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "refusal":
		return llm.StopRefusal
	case "pause_turn":
		return llm.StopPause
	default:
		return llm.StopOther
	}
}

type memoryStream struct {
	chunks []llm.Chunk
	idx    int
	resp   llm.Response
	closed bool
}

func (s *memoryStream) Next() (llm.Chunk, error) {
	if s.closed || s.idx >= len(s.chunks) {
		return llm.Chunk{}, io.EOF
	}
	c := s.chunks[s.idx]
	s.idx++
	return c, nil
}

func (s *memoryStream) Response() (llm.Response, error) {
	if s.idx < len(s.chunks) && !s.closed {
		return llm.Response{}, errors.New("bedrock: stream not yet exhausted")
	}
	return s.resp, nil
}

func (s *memoryStream) Close() error {
	s.closed = true
	return nil
}
