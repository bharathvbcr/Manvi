package bedrock

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// DefaultMaxTokens bounds a Bedrock ConverseStream request when the caller did
// not set MaxTokens.
const DefaultMaxTokens = 8192

// Adapter speaks the AWS Bedrock ConverseStream API over Manvi's shared
// transport using AWS SigV4 signing.
type Adapter struct {
	baseURL          string
	region           string
	resolve          func() (credentials.Secret, error)
	DefaultMaxTokens int
	// now supplies the signing clock; nil uses time.Now().UTC().
	now func() time.Time
	// httpClient optionally overrides the underlying transport's http.Client
	// (primarily for tests).
	httpClient *http.Client
}

// New constructs a Bedrock adapter. baseURL is optional: when empty, requests
// target https://bedrock-runtime.<region>.amazonaws.com. region is optional and
// falls back to the credential bundle's region or DefaultRegion.
func New(baseURL, region string, resolve func() (credentials.Secret, error)) *Adapter {
	return &Adapter{
		baseURL:          strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		region:           strings.TrimSpace(region),
		resolve:          resolve,
		DefaultMaxTokens: DefaultMaxTokens,
	}
}

// Name identifies the adapter.
func (a *Adapter) Name() string { return Name }

// Capability describes a model this adapter serves.
func (a *Adapter) Capability(model string) (llm.Capability, bool) { return Capability(model) }

// PriceOf answers budget.Pricer.
func (a *Adapter) PriceOf(model string) (budget.Prices, bool) { return PriceOf(model) }

// RejectionUnbilled answers budget.UnbilledRejector for Bedrock HTTP statuses
// that prove the request was refused before model execution.
func (*Adapter) RejectionUnbilled(status int) bool {
	switch status {
	case 400, 401, 402, 403, 404, 413, 429, 503:
		return true
	}
	return false
}

// AttemptGateSupported declares that every Bedrock HTTP attempt goes through
// transport's admission gate.
func (*Adapter) AttemptGateSupported() bool { return true }

// AppliedMaxTokens answers budget.MaxTokensReporter.
func (a *Adapter) AppliedMaxTokens(req llm.Request) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if a.DefaultMaxTokens > 0 {
		return a.DefaultMaxTokens
	}
	return DefaultMaxTokens
}

func (a *Adapter) endpointFor(creds Credentials) string {
	if a.baseURL != "" {
		return a.baseURL
	}
	if creds.Endpoint != "" {
		return strings.TrimRight(creds.Endpoint, "/")
	}
	region := a.region
	if creds.Region != "" {
		region = creds.Region
	}
	if region == "" {
		region = DefaultRegion
	}
	return fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
}

func (a *Adapter) regionFor(creds Credentials) string {
	if creds.Region != "" {
		return creds.Region
	}
	if a.region != "" {
		return a.region
	}
	return DefaultRegion
}

// Stream starts a Bedrock ConverseStream request.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if err := catalogue.Validate(Name, req); err != nil {
		return nil, err
	}
	if a.resolve == nil {
		return nil, errors.New("bedrock: credential resolver is required")
	}

	secret, err := a.resolve()
	if err != nil {
		return nil, err
	}
	creds, err := ResolveCredentials(secret)
	if err != nil {
		return nil, err
	}
	if len(creds.AllowedModels) > 0 && !slices.Contains(creds.AllowedModels, req.Model) {
		return nil, &transport.Error{
			Provider: Name,
			Status:   http.StatusForbidden,
			Body:     fmt.Sprintf("AccessDeniedException: model %q is not in the STS lease allowlist", req.Model),
		}
	}

	maxTokens := a.AppliedMaxTokens(req)
	wireReq, err := buildConverseRequest(req, maxTokens)
	if err != nil {
		return nil, err
	}

	endpoint := a.endpointFor(creds)
	client := transport.New(Name, endpoint, func() (http.Header, error) {
		h := http.Header{}
		h.Set("Accept", "application/vnd.amazon.eventstream")
		return h, nil
	})
	client.RequestIDHeader = "x-amzn-requestid"
	if a.httpClient != nil {
		client.HTTP = a.httpClient
	}
	client.Sign = func(httpReq *http.Request, payload []byte) error {
		// Re-resolve credentials on each attempt so refreshed tokens take effect.
		s, err := a.resolve()
		if err != nil {
			return err
		}
		c, err := ResolveCredentials(s)
		if err != nil {
			return err
		}
		c.Region = a.regionFor(c)
		now := time.Now().UTC()
		if a.now != nil {
			now = a.now().UTC()
		}
		return SignRequest(httpReq, payload, c, sigV4Service, now)
	}

	path := "/model/" + url.PathEscape(req.Model) + "/converse-stream"
	resp, err := client.Post(ctx, path, wireReq)
	if err != nil {
		return nil, err
	}

	return &bedrockStream{
		model:            req.Model,
		maxTokensApplied: maxTokens,
		body:             resp.Body,
		reader:           NewEventStreamReader(resp.Body),
		blocks:           map[int]*blockAccum{},
	}, nil
}

// --- ConverseStream wire request encoding ---

type converseRequest struct {
	Messages                     []converseMessage        `json:"messages"`
	System                       []converseSystemBlock    `json:"system,omitempty"`
	InferenceConfig              *converseInferenceConfig `json:"inferenceConfig,omitempty"`
	ToolConfig                   *converseToolConfig      `json:"toolConfig,omitempty"`
	AdditionalModelRequestFields map[string]any           `json:"additionalModelRequestFields,omitempty"`
}

type converseSystemBlock struct {
	Text string `json:"text"`
}

type converseMessage struct {
	Role    string                `json:"role"`
	Content []converseContentItem `json:"content"`
}

type converseContentItem struct {
	Text             *string                   `json:"text,omitempty"`
	Image            *converseImageBlock       `json:"image,omitempty"`
	ToolUse          *converseToolUse          `json:"toolUse,omitempty"`
	ToolResult       *converseToolResult       `json:"toolResult,omitempty"`
	ReasoningContent *converseReasoningContent `json:"reasoningContent,omitempty"`
}

type converseImageBlock struct {
	Format string              `json:"format"`
	Source converseImageSource `json:"source"`
}

type converseImageSource struct {
	Bytes string `json:"bytes"`
}

type converseToolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type converseToolResult struct {
	ToolUseID string                    `json:"toolUseId"`
	Content   []converseToolResultBlock `json:"content"`
	Status    string                    `json:"status,omitempty"`
}

type converseToolResultBlock struct {
	Text  *string             `json:"text,omitempty"`
	Image *converseImageBlock `json:"image,omitempty"`
}

type converseReasoningContent struct {
	ReasoningText *converseReasoningText `json:"reasoningText,omitempty"`
}

type converseReasoningText struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
}

type converseInferenceConfig struct {
	MaxTokens     int      `json:"maxTokens,omitempty"`
	Temperature   *float64 `json:"temperature,omitempty"`
	TopP          *float64 `json:"topP,omitempty"`
	StopSequences []string `json:"stopSequences,omitempty"`
}

type converseToolConfig struct {
	Tools []converseTool `json:"tools"`
}

type converseTool struct {
	ToolSpec converseToolSpec `json:"toolSpec"`
}

type converseToolSpec struct {
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	InputSchema converseToolSchema `json:"inputSchema"`
}

type converseToolSchema struct {
	JSON json.RawMessage `json:"json"`
}

func buildConverseRequest(req llm.Request, maxTokens int) (converseRequest, error) {
	out := converseRequest{
		InferenceConfig: &converseInferenceConfig{
			MaxTokens:     maxTokens,
			Temperature:   req.Temperature,
			TopP:          req.TopP,
			StopSequences: req.Stop,
		},
	}
	if strings.TrimSpace(req.System) != "" {
		out.System = []converseSystemBlock{{Text: req.System}}
	}

	for _, msg := range req.Messages {
		cm, ok, err := toConverseMessage(msg)
		if err != nil {
			return converseRequest{}, err
		}
		if ok {
			out.Messages = append(out.Messages, cm)
		}
	}

	if len(req.Tools) > 0 && !req.NoToolCalls {
		tools := make([]converseTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.InputSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, converseTool{
				ToolSpec: converseToolSpec{
					Name:        t.Name,
					Description: t.Description,
					InputSchema: converseToolSchema{JSON: schema},
				},
			})
		}
		out.ToolConfig = &converseToolConfig{Tools: tools}
	}

	return out, nil
}

func toConverseMessage(msg llm.Message) (converseMessage, bool, error) {
	role := string(msg.Role)
	if role != "user" && role != "assistant" {
		// Mid-conversation system messages map to user text on Converse.
		role = "user"
	}

	var items []converseContentItem
	for _, block := range msg.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			if b.Text == "" {
				continue
			}
			text := b.Text
			items = append(items, converseContentItem{Text: &text})
		case llm.ImageBlock:
			img, err := toConverseImage(b)
			if err != nil {
				return converseMessage{}, false, err
			}
			items = append(items, converseContentItem{Image: img})
		case llm.ToolCallBlock:
			input := b.Arguments
			if len(input) == 0 {
				input = json.RawMessage(`{}`)
			}
			items = append(items, converseContentItem{
				ToolUse: &converseToolUse{
					ToolUseID: string(b.ID),
					Name:      b.Name,
					Input:     input,
				},
			})
		case llm.ToolResultBlock:
			tr := &converseToolResult{ToolUseID: string(b.ToolCallID)}
			if b.IsError {
				tr.Status = "error"
			}
			for _, sub := range b.Content {
				switch sb := sub.(type) {
				case llm.TextBlock:
					text := sb.Text
					tr.Content = append(tr.Content, converseToolResultBlock{Text: &text})
				case llm.ImageBlock:
					img, err := toConverseImage(sb)
					if err != nil {
						return converseMessage{}, false, err
					}
					tr.Content = append(tr.Content, converseToolResultBlock{Image: img})
				}
			}
			if len(tr.Content) == 0 {
				empty := ""
				tr.Content = append(tr.Content, converseToolResultBlock{Text: &empty})
			}
			items = append(items, converseContentItem{ToolResult: tr})
		case llm.ReasoningBlock:
			if b.Text == "" {
				continue
			}
			items = append(items, converseContentItem{
				ReasoningContent: &converseReasoningContent{
					ReasoningText: &converseReasoningText{
						Text:      b.Text,
						Signature: b.Signature,
					},
				},
			})
		}
	}
	if len(items) == 0 {
		return converseMessage{}, false, nil
	}
	return converseMessage{Role: role, Content: items}, true, nil
}

func toConverseImage(b llm.ImageBlock) (*converseImageBlock, error) {
	format := strings.TrimPrefix(strings.ToLower(b.MediaType), "image/")
	if format == "jpg" {
		format = "jpeg"
	}
	switch format {
	case "png", "jpeg", "gif", "webp":
	default:
		return nil, fmt.Errorf("bedrock: unsupported image media type %q", b.MediaType)
	}
	return &converseImageBlock{
		Format: format,
		Source: converseImageSource{
			Bytes: base64.StdEncoding.EncodeToString(b.Data),
		},
	}, nil
}

// --- ConverseStream EventStream decoding ---

type blockAccum struct {
	index     int
	kind      string // "text", "reasoning", "tool_use"
	text      strings.Builder
	signature strings.Builder
	toolID    string
	toolName  string
	toolArgs  strings.Builder
}

type bedrockStream struct {
	model            string
	maxTokensApplied int
	body             io.ReadCloser
	reader           *EventStreamReader

	mu           sync.Mutex
	closed       bool
	done         bool
	err          error
	stopReason   llm.StopReason
	usage        llm.Usage
	usageSeen    bool
	blocks       map[int]*blockAccum
	blockOrder   []int
	decodedBytes int
}

// UsageSoFar implements budget.UsageReporter.
func (s *bedrockStream) UsageSoFar() (llm.Usage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.usageSeen {
		return llm.Usage{}, false
	}
	return s.usage, true
}

func (s *bedrockStream) addDecodedBytes(n int) error {
	s.decodedBytes += n
	if s.decodedBytes > transport.MaxDecodedResponseBytes {
		return fmt.Errorf("bedrock: response exceeded decode limit of %d bytes", transport.MaxDecodedResponseBytes)
	}
	return nil
}

func (s *bedrockStream) ensureBlock(index int, kind string) (*blockAccum, error) {
	b, ok := s.blocks[index]
	if !ok {
		if err := s.addDecodedBytes(transport.RetainedAccumulatorBytes); err != nil {
			return nil, err
		}
		b = &blockAccum{index: index, kind: kind}
		s.blocks[index] = b
		s.blockOrder = append(s.blockOrder, index)
	} else if b.kind == "" && kind != "" {
		b.kind = kind
	}
	return b, nil
}

func (s *bedrockStream) Next() (llm.Chunk, error) {
	for {
		frame, err := s.reader.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.mu.Lock()
				s.done = true
				s.mu.Unlock()
				return llm.Chunk{}, io.EOF
			}
			s.mu.Lock()
			s.err = err
			s.mu.Unlock()
			return llm.Chunk{}, err
		}

		if frame.MessageType == "exception" {
			tErr := exceptionFrameToError(frame)
			s.mu.Lock()
			s.err = tErr
			s.mu.Unlock()
			return llm.Chunk{}, tErr
		}

		chunk, emit, err := s.handleEvent(frame)
		if err != nil {
			s.mu.Lock()
			s.err = err
			s.mu.Unlock()
			return llm.Chunk{}, err
		}
		if emit {
			return chunk, nil
		}
	}
}

func (s *bedrockStream) handleEvent(frame EventFrame) (llm.Chunk, bool, error) {
	switch frame.EventType {
	case "messageStart":
		return llm.Chunk{}, false, nil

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
		if err := json.Unmarshal(frame.Payload, &ev); err != nil {
			return llm.Chunk{}, false, fmt.Errorf("bedrock: decoding contentBlockStart: %w", err)
		}
		if ev.Start.ToolUse != nil {
			b, err := s.ensureBlock(ev.ContentBlockIndex, "tool_use")
			if err != nil {
				return llm.Chunk{}, false, err
			}
			b.toolID = ev.Start.ToolUse.ToolUseID
			b.toolName = ev.Start.ToolUse.Name
			return llm.Chunk{
				Kind:       llm.ChunkToolCallStart,
				BlockIndex: ev.ContentBlockIndex,
				ToolCallID: llm.CallID(b.toolID),
				ToolName:   b.toolName,
			}, true, nil
		}
		return llm.Chunk{}, false, nil

	case "contentBlockDelta":
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Delta             struct {
				Text    *string `json:"text"`
				ToolUse *struct {
					Input string `json:"input"`
				} `json:"toolUse"`
				ReasoningContent *struct {
					Text      string `json:"text"`
					Signature string `json:"signature"`
				} `json:"reasoningContent"`
			} `json:"delta"`
		}
		if err := json.Unmarshal(frame.Payload, &ev); err != nil {
			return llm.Chunk{}, false, fmt.Errorf("bedrock: decoding contentBlockDelta: %w", err)
		}
		if ev.Delta.Text != nil {
			b, err := s.ensureBlock(ev.ContentBlockIndex, "text")
			if err != nil {
				return llm.Chunk{}, false, err
			}
			if err := s.addDecodedBytes(len(*ev.Delta.Text)); err != nil {
				return llm.Chunk{}, false, err
			}
			b.text.WriteString(*ev.Delta.Text)
			return llm.Chunk{
				Kind:       llm.ChunkText,
				BlockIndex: ev.ContentBlockIndex,
				Text:       *ev.Delta.Text,
			}, true, nil
		}
		if ev.Delta.ToolUse != nil {
			b, err := s.ensureBlock(ev.ContentBlockIndex, "tool_use")
			if err != nil {
				return llm.Chunk{}, false, err
			}
			if err := s.addDecodedBytes(len(ev.Delta.ToolUse.Input)); err != nil {
				return llm.Chunk{}, false, err
			}
			b.toolArgs.WriteString(ev.Delta.ToolUse.Input)
			return llm.Chunk{
				Kind:         llm.ChunkToolCallDelta,
				BlockIndex:   ev.ContentBlockIndex,
				ToolCallID:   llm.CallID(b.toolID),
				ToolName:     b.toolName,
				ArgumentsRaw: ev.Delta.ToolUse.Input,
			}, true, nil
		}
		if ev.Delta.ReasoningContent != nil {
			b, err := s.ensureBlock(ev.ContentBlockIndex, "reasoning")
			if err != nil {
				return llm.Chunk{}, false, err
			}
			if err := s.addDecodedBytes(len(ev.Delta.ReasoningContent.Text) + len(ev.Delta.ReasoningContent.Signature)); err != nil {
				return llm.Chunk{}, false, err
			}
			b.text.WriteString(ev.Delta.ReasoningContent.Text)
			b.signature.WriteString(ev.Delta.ReasoningContent.Signature)
			if ev.Delta.ReasoningContent.Text != "" {
				return llm.Chunk{
					Kind:       llm.ChunkReasoning,
					BlockIndex: ev.ContentBlockIndex,
					Text:       ev.Delta.ReasoningContent.Text,
				}, true, nil
			}
		}
		return llm.Chunk{}, false, nil

	case "contentBlockStop":
		return llm.Chunk{}, false, nil

	case "messageStop":
		var ev struct {
			StopReason string `json:"stopReason"`
		}
		if err := json.Unmarshal(frame.Payload, &ev); err != nil {
			return llm.Chunk{}, false, fmt.Errorf("bedrock: decoding messageStop: %w", err)
		}
		s.mu.Lock()
		s.stopReason = mapStopReason(ev.StopReason)
		s.mu.Unlock()
		return llm.Chunk{Kind: llm.ChunkDone}, true, nil

	case "metadata":
		var ev struct {
			Usage struct {
				InputTokens           int `json:"inputTokens"`
				OutputTokens          int `json:"outputTokens"`
				CacheReadInputTokens  int `json:"cacheReadInputTokens"`
				CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(frame.Payload, &ev); err != nil {
			return llm.Chunk{}, false, fmt.Errorf("bedrock: decoding metadata: %w", err)
		}
		s.mu.Lock()
		s.usage = llm.Usage{
			InputTokens:      ev.Usage.InputTokens + ev.Usage.CacheReadInputTokens + ev.Usage.CacheWriteInputTokens,
			OutputTokens:     ev.Usage.OutputTokens,
			CacheReadTokens:  ev.Usage.CacheReadInputTokens,
			CacheWriteTokens: ev.Usage.CacheWriteInputTokens,
		}
		s.usageSeen = true
		s.mu.Unlock()
		return llm.Chunk{}, false, nil

	default:
		return llm.Chunk{}, false, nil
	}
}

func (s *bedrockStream) Response() (llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return llm.Response{}, s.err
	}
	if !s.done {
		return llm.Response{}, errors.New("bedrock: Response called before stream reached EOF")
	}

	var content []llm.ContentBlock
	var malformed []llm.MalformedCall
	for _, idx := range s.blockOrder {
		b := s.blocks[idx]
		switch b.kind {
		case "text":
			if t := b.text.String(); t != "" {
				content = append(content, llm.TextBlock{Text: t})
			}
		case "reasoning":
			content = append(content, llm.ReasoningBlock{
				Text:      b.text.String(),
				Signature: b.signature.String(),
			})
		case "tool_use":
			rawArgs := strings.TrimSpace(b.toolArgs.String())
			if rawArgs == "" {
				rawArgs = "{}"
			}
			if !json.Valid([]byte(rawArgs)) {
				malformed = append(malformed, llm.MalformedCall{
					ID:     llm.CallID(b.toolID),
					Name:   b.toolName,
					Reason: "invalid JSON arguments",
				})
				continue
			}
			content = append(content, llm.ToolCallBlock{
				ID:        llm.CallID(b.toolID),
				Name:      b.toolName,
				Arguments: json.RawMessage(rawArgs),
			})
		}
	}

	stop := s.stopReason
	if stop == "" {
		stop = llm.StopEndTurn
	}

	return llm.Response{
		Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: content,
			Provenance: &llm.AssistantProvenance{
				Provider: Name,
				Model:    s.model,
			},
		},
		StopReason:       stop,
		Usage:            s.usage,
		MaxTokensApplied: s.maxTokensApplied,
		Malformed:        malformed,
	}, nil
}

func (s *bedrockStream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}

func mapStopReason(r string) llm.StopReason {
	switch r {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	case "content_filtered", "guardrail_intervened":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

func exceptionFrameToError(frame EventFrame) *transport.Error {
	status := http.StatusInternalServerError
	switch strings.ToLower(frame.ExceptionType) {
	case "accessdeniedexception":
		status = http.StatusForbidden
	case "validationexception":
		status = http.StatusBadRequest
	case "throttlingexception":
		status = http.StatusTooManyRequests
	case "modeltimeoutexception":
		status = http.StatusRequestTimeout
	case "serviceunavailableexception":
		status = http.StatusServiceUnavailable
	}
	body := strings.TrimSpace(string(frame.Payload))
	if frame.ExceptionType != "" {
		if body != "" {
			body = frame.ExceptionType + ": " + body
		} else {
			body = frame.ExceptionType
		}
	}
	return &transport.Error{
		Provider: Name,
		Status:   status,
		Body:     body,
	}
}
