package labs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// MessagesPath is the streaming inference endpoint served by waylode-bedrock-proxy
// over the Unix domain socket.
const MessagesPath = "/v1/messages"

// HealthPath is the readiness endpoint served by waylode-bedrock-proxy.
const HealthPath = "/healthz"

// proxyHostURL is a synthetic authority used only in HTTP/1.1 requests sent
// over the local Unix domain socket. The custom DialContext ignores it and
// dials the Unix socket path directly.
const proxyHostURL = "http://labs-vm.local"

const (
	defaultMaxTokens = 8192
	maxSSELineBytes  = 4 * 1024 * 1024
)

// CreditExhaustedError reports that the user's central $20.00 Labs Bedrock
// credit cap has been reached (HTTP 402 from the VM proxy). It is never
// retried.
type CreditExhaustedError struct {
	Message string
	Cause   *transport.Error
}

func (e *CreditExhaustedError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: credit exhausted (http 402): %s", Name, e.Message)
	}
	return fmt.Sprintf("%s: credit exhausted (http 402): Labs $20.00 Bedrock spend cap reached", Name)
}

func (e *CreditExhaustedError) Unwrap() error { return e.Cause }

// Retryable is always false: an exhausted cap must halt immediately.
func (*CreditExhaustedError) Retryable() bool { return false }

// LedgerUnavailableError reports that the VM proxy failed closed because the
// Waylode central credit ledger could not be reached (HTTP 503).
type LedgerUnavailableError struct {
	Message string
	Cause   *transport.Error
}

func (e *LedgerUnavailableError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: central credit ledger unavailable (http 503): %s", Name, e.Message)
	}
	return fmt.Sprintf("%s: central credit ledger unavailable (http 503): failing closed", Name)
}

func (e *LedgerUnavailableError) Unwrap() error { return e.Cause }

// Retryable is false so fail-closed refusals do not spin against an unreachable
// central ledger.
func (*LedgerUnavailableError) Retryable() bool { return false }

// Adapter speaks to the VM-local waylode-bedrock-proxy over a restricted Unix
// domain socket. It never holds AWS credentials and refuses non-socket paths.
type Adapter struct {
	socketPath       string
	httpClient       *http.Client
	client           *transport.Client
	DefaultMaxTokens int
}

// ValidateSocketPath verifies that raw is an absolute Unix socket path and not
// a network URL or relative path.
func ValidateSocketPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		p = DefaultSocketPath
	}
	lower := strings.ToLower(p)
	if strings.Contains(lower, "://") {
		return "", fmt.Errorf("%s: proxy address %q must be a local Unix domain socket path, not a URL", Name, p)
	}
	if strings.ContainsAny(p, "\x00\r\n") {
		return "", fmt.Errorf("%s: proxy socket path contains control characters", Name)
	}
	if p == DefaultSocketPath {
		return DefaultSocketPath, nil
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s: proxy socket path %q must be absolute", Name, p)
	}
	return filepath.Clean(p), nil
}

// CheckSocketAvailable verifies that socketPath exists and is a Unix domain
// socket. On a local laptop where no sandboxed Labs VM proxy exists, this
// returns a clear refusal.
func CheckSocketAvailable(socketPath string) error {
	clean, err := ValidateSocketPath(socketPath)
	if err != nil {
		return err
	}
	info, err := os.Stat(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s: metered Bedrock proxy socket %q not found — labs-vm runs only inside a Waylode sandboxed Labs VM, not on a local laptop", Name, clean)
		}
		return fmt.Errorf("%s: cannot access metered Bedrock proxy socket %q: %w", Name, clean, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("%s: %q is not a Unix domain socket", Name, clean)
	}
	return nil
}

// New constructs a labs-vm adapter bound to socketPath. The socket path is
// validated immediately; socket presence is checked on every Stream call so
// constructing the adapter never silently falls back to a network endpoint.
func New(socketPath string, resolve func() (credentials.Secret, error)) (*Adapter, error) {
	clean, err := ValidateSocketPath(socketPath)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	tr := &http.Transport{
		Proxy: nil, // Never honour HTTP_PROXY/HTTPS_PROXY for a local Unix socket.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", clean)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   false,
	}
	httpClient := &http.Client{Transport: tr}
	client := transport.New(Name, proxyHostURL, func() (http.Header, error) {
		if resolve == nil {
			return nil, fmt.Errorf("%s: %s is required for metered labs-vm runs (failing closed)", Name, TokenEnvVar)
		}
		secret, rerr := resolve()
		if rerr != nil {
			var missing *credentials.ErrMissing
			if errors.As(rerr, &missing) {
				return nil, fmt.Errorf("%s: %s is required for metered labs-vm runs (failing closed): %w", Name, TokenEnvVar, rerr)
			}
			return nil, fmt.Errorf("%s: resolving session token: %w", Name, rerr)
		}
		if !secret.Present() {
			return nil, fmt.Errorf("%s: %s is required for metered labs-vm runs (failing closed)", Name, TokenEnvVar)
		}
		token, revErr := secret.Reveal()
		if revErr != nil {
			return nil, fmt.Errorf("%s: revealing session token: %w", Name, revErr)
		}
		token = strings.TrimSpace(token)
		if token == "" {
			return nil, fmt.Errorf("%s: %s is empty (failing closed)", Name, TokenEnvVar)
		}
		h := http.Header{}
		h.Set("Accept", "text/event-stream")
		h.Set(SessionTokenHeader, token)
		return h, nil
	})
	client.HTTP = httpClient
	client.RequestIDHeader = "X-Request-Id"
	// Do not retry proxy refusals (402 credit exhausted, 503 ledger_unavailable
	// fail-closed); every attempt still passes through transport.Client's
	// admission gate.
	client.Retry = transport.RetryPolicy{MaxAttempts: 1}
	return &Adapter{
		socketPath:       clean,
		httpClient:       httpClient,
		client:           client,
		DefaultMaxTokens: defaultMaxTokens,
	}, nil
}

// Name identifies the adapter.
func (*Adapter) Name() string { return Name }

// SocketPath returns the cleaned Unix domain socket path this adapter dials.
func (a *Adapter) SocketPath() string { return a.socketPath }

// Capability describes a catalogued model served by labs-vm.
func (*Adapter) Capability(model string) (llm.Capability, bool) { return Capability(model) }

// PriceOf answers budget.Pricer.
func (*Adapter) PriceOf(model string) (budget.Prices, bool) { return PriceOf(model) }

// AttemptGateSupported declares that every Labs VM proxy HTTP attempt passes
// through transport.Client's admission gate.
func (*Adapter) AttemptGateSupported() bool { return true }

// RejectionUnbilled answers budget.UnbilledRejector: whether an HTTP status
// proves the request was refused before the model processed it. 500 and 504
// are excluded because they can fail after processing began.
func (*Adapter) RejectionUnbilled(status int) bool {
	switch status {
	case 400, 401, 402, 403, 404, 413, 429, 503:
		return true
	}
	return false
}

// AppliedMaxTokens returns the max_tokens bound sent for req.
func (a *Adapter) AppliedMaxTokens(req llm.Request) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if a.DefaultMaxTokens > 0 {
		return a.DefaultMaxTokens
	}
	return defaultMaxTokens
}

// ProbeHealth checks GET /healthz over the Unix domain socket.
func (a *Adapter) ProbeHealth(ctx context.Context) error {
	if err := CheckSocketAvailable(a.socketPath); err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, proxyHostURL+HealthPath, nil)
	if err != nil {
		return err
	}
	resp, err := a.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("%s: proxy health check failed: %w", Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: proxy health check returned http %d: %s", Name, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Stream sends one metered inference turn over the Unix domain socket and
// returns a streaming reader. Prompt bodies are serialized directly into the
// request stream and never written to disk or logged.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if err := catalogue().Validate(Name, req); err != nil {
		return nil, err
	}
	if req.Temperature != nil {
		return nil, fmt.Errorf("%s: model %q rejects pinned temperature", Name, req.Model)
	}
	if err := CheckSocketAvailable(a.socketPath); err != nil {
		return nil, err
	}

	payload, err := a.buildWireRequest(req)
	if err != nil {
		return nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("%s: encoding request: %w", Name, err)
	}

	resp, err := a.client.Post(ctx, MessagesPath, json.RawMessage(bodyBytes))
	if err != nil {
		var terr *transport.Error
		if errors.As(err, &terr) {
			rawBody := []byte(terr.Body)
			msg := extractProxyErrorMessage(rawBody)
			if terr.Status == http.StatusPaymentRequired {
				return nil, &CreditExhaustedError{Message: msg, Cause: terr}
			}
			if terr.Status == http.StatusServiceUnavailable && isLedgerUnavailable(rawBody) {
				return nil, &LedgerUnavailableError{Message: msg, Cause: terr}
			}
		}
		return nil, err
	}

	stream := newSSEStream(resp.Body, req.Model, a.AppliedMaxTokens(req))
	stream.usage.ServiceTier = strings.ToLower(strings.TrimSpace(req.ServiceTier))
	return stream, nil
}

type proxyErrorEnvelope struct {
	Type  string `json:"type"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func extractProxyErrorMessage(raw []byte) string {
	var env proxyErrorEnvelope
	if json.Unmarshal(raw, &env) == nil && env.Error != nil && env.Error.Message != "" {
		return env.Error.Message
	}
	return strings.TrimSpace(string(raw))
}

func isLedgerUnavailable(raw []byte) bool {
	var env proxyErrorEnvelope
	if json.Unmarshal(raw, &env) == nil && env.Error != nil {
		return env.Error.Type == "ledger_unavailable"
	}
	return strings.Contains(strings.ToLower(string(raw)), "ledger")
}

// --- Wire request encoding (Anthropic Messages shape for Bedrock proxy) ---

type wireRequest struct {
	Model        string          `json:"model"`
	Messages     []wireMessage   `json:"messages"`
	MaxTokens    int             `json:"max_tokens"`
	System       string          `json:"system,omitempty"`
	Tools        []wireTool      `json:"tools,omitempty"`
	ToolChoice   *wireToolChoice `json:"tool_choice,omitempty"`
	Stream       bool            `json:"stream"`
	ServiceTier  string          `json:"service_tier,omitempty"`
	OutputConfig *wireOutputConf `json:"output_config,omitempty"`
}

type wireOutputConf struct {
	Effort string `json:"effort,omitempty"`
}

type wireToolChoice struct {
	Type string `json:"type"`
}

type wireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type wireMessage struct {
	Role    string      `json:"role"`
	Content []wireBlock `json:"content"`
}

type wireBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	Signature string          `json:"signature,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   []wireBlock     `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Source    *wireSource     `json:"source,omitempty"`
}

type wireSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

func (a *Adapter) buildWireRequest(req llm.Request) (*wireRequest, error) {
	out := &wireRequest{
		Model:       req.Model,
		MaxTokens:   a.AppliedMaxTokens(req),
		System:      req.System,
		Stream:      true,
		ServiceTier: strings.ToLower(strings.TrimSpace(req.ServiceTier)),
	}
	if req.Effort != "" {
		out.OutputConfig = &wireOutputConf{Effort: req.Effort}
	}
	if req.NoToolCalls && len(req.Tools) > 0 {
		out.ToolChoice = &wireToolChoice{Type: "none"}
	}
	for _, t := range req.Tools {
		out.Tools = append(out.Tools, wireTool{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}
	for _, msg := range req.Messages {
		role := string(msg.Role)
		if msg.Role == llm.RoleSystem {
			role = string(llm.RoleUser)
		}
		blocks, err := encodeBlocks(msg.Content)
		if err != nil {
			return nil, err
		}
		out.Messages = append(out.Messages, wireMessage{
			Role:    role,
			Content: blocks,
		})
	}
	return out, nil
}

func encodeBlocks(blocks []llm.ContentBlock) ([]wireBlock, error) {
	out := make([]wireBlock, 0, len(blocks))
	for _, block := range blocks {
		switch b := block.(type) {
		case llm.TextBlock:
			out = append(out, wireBlock{Type: "text", Text: b.Text})
		case llm.ReasoningBlock:
			out = append(out, wireBlock{Type: "thinking", Thinking: b.Text, Signature: b.Signature})
		case llm.ImageBlock:
			out = append(out, wireBlock{
				Type: "image",
				Source: &wireSource{
					Type:      "base64",
					MediaType: b.MediaType,
					Data:      base64.StdEncoding.EncodeToString(b.Data),
				},
			})
		case llm.ToolCallBlock:
			args := b.Arguments
			if len(bytes.TrimSpace(args)) == 0 {
				args = json.RawMessage("{}")
			}
			out = append(out, wireBlock{
				Type:  "tool_use",
				ID:    string(b.ID),
				Name:  b.Name,
				Input: args,
			})
		case llm.ToolResultBlock:
			sub, err := encodeBlocks(b.Content)
			if err != nil {
				return nil, err
			}
			out = append(out, wireBlock{
				Type:      "tool_result",
				ToolUseID: string(b.ToolCallID),
				Content:   sub,
				IsError:   b.IsError,
			})
		default:
			return nil, fmt.Errorf("%s: unsupported content block %T", Name, block)
		}
	}
	return out, nil
}

// --- SSE stream decoder ---

type sseBlockState struct {
	kind      string
	text      strings.Builder
	signature strings.Builder
	callID    llm.CallID
	toolName  string
	args      strings.Builder
}

type sseStream struct {
	body       io.ReadCloser
	scanner    *bufio.Scanner
	model      string
	maxTokens  int
	closed     bool
	done       bool
	err        error
	usage      llm.Usage
	promptSeen bool
	stopReason llm.StopReason
	blocks     map[int]*sseBlockState
	blockOrder []int
	queue      []llm.Chunk
}

func newSSEStream(body io.ReadCloser, model string, maxTokens int) *sseStream {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 0, 64*1024), maxSSELineBytes)
	return &sseStream{
		body:       body,
		scanner:    sc,
		model:      model,
		maxTokens:  maxTokens,
		stopReason: llm.StopEndTurn,
		blocks:     map[int]*sseBlockState{},
	}
}

func (s *sseStream) Next() (llm.Chunk, error) {
	if len(s.queue) > 0 {
		ch := s.queue[0]
		s.queue = s.queue[1:]
		return ch, nil
	}
	if s.done {
		if s.err != nil {
			return llm.Chunk{}, s.err
		}
		return llm.Chunk{}, io.EOF
	}

	var eventName string
	var dataBuf bytes.Buffer

	for s.scanner.Scan() {
		line := strings.TrimRight(s.scanner.Text(), "\r")
		if line == "" {
			if dataBuf.Len() > 0 {
				if err := s.handleEvent(eventName, dataBuf.Bytes()); err != nil {
					s.err = err
					s.done = true
					_ = s.Close()
					return llm.Chunk{}, err
				}
				eventName = ""
				dataBuf.Reset()
				if len(s.queue) > 0 {
					ch := s.queue[0]
					s.queue = s.queue[1:]
					return ch, nil
				}
				if s.done {
					return llm.Chunk{}, io.EOF
				}
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "event:"); ok {
			eventName = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutPrefix(line, "data:"); ok {
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(strings.TrimSpace(rest))
		}
	}

	if err := s.scanner.Err(); err != nil {
		s.err = fmt.Errorf("%s: reading stream: %w", Name, err)
		s.done = true
		_ = s.Close()
		return llm.Chunk{}, s.err
	}
	if dataBuf.Len() > 0 {
		if err := s.handleEvent(eventName, dataBuf.Bytes()); err != nil {
			s.err = err
			s.done = true
			_ = s.Close()
			return llm.Chunk{}, err
		}
		if len(s.queue) > 0 {
			ch := s.queue[0]
			s.queue = s.queue[1:]
			return ch, nil
		}
	}
	s.done = true
	_ = s.Close()
	return llm.Chunk{}, io.EOF
}

func (s *sseStream) handleEvent(eventName string, data []byte) error {
	var raw struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message *struct {
			Usage *struct {
				InputTokens              int `json:"input_tokens"`
				OutputTokens             int `json:"output_tokens"`
				CacheReadInputTokens     int `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		ContentBlock *struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta *struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("%s: malformed stream event %q: %w", Name, eventName, err)
	}
	evType := raw.Type
	if evType == "" {
		evType = eventName
	}

	switch evType {
	case "ping", "content_block_stop":
		return nil
	case "message_start":
		if raw.Message != nil && raw.Message.Usage != nil {
			s.usage.InputTokens = raw.Message.Usage.InputTokens
			s.usage.OutputTokens = raw.Message.Usage.OutputTokens
			s.usage.CacheReadTokens = raw.Message.Usage.CacheReadInputTokens
			s.usage.CacheWriteTokens = raw.Message.Usage.CacheCreationInputTokens
			s.promptSeen = s.usage.InputTokens+s.usage.CacheReadTokens+s.usage.CacheWriteTokens > 0
		}
		return nil
	case "content_block_start":
		if raw.ContentBlock == nil {
			return nil
		}
		st := &sseBlockState{
			kind:     raw.ContentBlock.Type,
			callID:   llm.CallID(raw.ContentBlock.ID),
			toolName: raw.ContentBlock.Name,
		}
		if raw.ContentBlock.Text != "" {
			st.text.WriteString(raw.ContentBlock.Text)
		}
		s.blocks[raw.Index] = st
		s.blockOrder = append(s.blockOrder, raw.Index)
		if st.kind == "tool_use" {
			s.queue = append(s.queue, llm.Chunk{
				Kind:       llm.ChunkToolCallStart,
				BlockIndex: raw.Index,
				ToolCallID: st.callID,
				ToolName:   st.toolName,
			})
		}
		return nil
	case "content_block_delta":
		if raw.Delta == nil {
			return nil
		}
		st := s.blocks[raw.Index]
		if st == nil {
			st = &sseBlockState{kind: "text"}
			s.blocks[raw.Index] = st
			s.blockOrder = append(s.blockOrder, raw.Index)
		}
		switch raw.Delta.Type {
		case "text_delta":
			st.text.WriteString(raw.Delta.Text)
			s.queue = append(s.queue, llm.Chunk{
				Kind:       llm.ChunkText,
				BlockIndex: raw.Index,
				Text:       raw.Delta.Text,
			})
		case "thinking_delta":
			st.text.WriteString(raw.Delta.Thinking)
			s.queue = append(s.queue, llm.Chunk{
				Kind:       llm.ChunkReasoning,
				BlockIndex: raw.Index,
				Text:       raw.Delta.Thinking,
			})
		case "signature_delta":
			st.signature.WriteString(raw.Delta.Signature)
		case "input_json_delta":
			st.args.WriteString(raw.Delta.PartialJSON)
			s.queue = append(s.queue, llm.Chunk{
				Kind:         llm.ChunkToolCallDelta,
				BlockIndex:   raw.Index,
				ToolCallID:   st.callID,
				ToolName:     st.toolName,
				ArgumentsRaw: raw.Delta.PartialJSON,
			})
		}
		return nil
	case "message_delta":
		if raw.Delta != nil && raw.Delta.StopReason != "" {
			s.stopReason = mapStopReason(raw.Delta.StopReason)
		}
		if raw.Usage != nil {
			if raw.Usage.InputTokens > 0 {
				s.usage.InputTokens = raw.Usage.InputTokens
			}
			if raw.Usage.OutputTokens > 0 {
				s.usage.OutputTokens = raw.Usage.OutputTokens
			}
			if raw.Usage.CacheReadInputTokens > 0 {
				s.usage.CacheReadTokens = raw.Usage.CacheReadInputTokens
			}
			if raw.Usage.CacheCreationInputTokens > 0 {
				s.usage.CacheWriteTokens = raw.Usage.CacheCreationInputTokens
			}
		}
		return nil
	case "message_stop":
		s.done = true
		s.queue = append(s.queue, llm.Chunk{Kind: llm.ChunkDone})
		return nil
	case "error":
		msg := "stream error"
		if raw.Error != nil && raw.Error.Message != "" {
			msg = raw.Error.Message
		}
		return fmt.Errorf("%s: stream error: %s", Name, msg)
	default:
		return nil
	}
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

func (s *sseStream) Response() (llm.Response, error) {
	if !s.done {
		return llm.Response{}, errors.New("labs-vm: Response called before stream ended")
	}
	if s.err != nil {
		return llm.Response{}, s.err
	}
	content := make([]llm.ContentBlock, 0, len(s.blockOrder))
	for _, idx := range s.blockOrder {
		st := s.blocks[idx]
		if st == nil {
			continue
		}
		switch st.kind {
		case "text":
			content = append(content, llm.TextBlock{Text: st.text.String()})
		case "thinking":
			content = append(content, llm.ReasoningBlock{
				Text:      st.text.String(),
				Signature: st.signature.String(),
			})
		case "tool_use":
			rawArgs := strings.TrimSpace(st.args.String())
			if rawArgs == "" {
				rawArgs = "{}"
			}
			content = append(content, llm.ToolCallBlock{
				ID:        st.callID,
				Name:      st.toolName,
				Arguments: json.RawMessage(rawArgs),
			})
		}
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
		StopReason:       s.stopReason,
		Usage:            wholePrompt(s.usage),
		MaxTokensApplied: s.maxTokens,
	}, nil
}

// UsageSoFar reports the usage seen so far, answering budget.UsageReporter.
// The prompt counts are final once message_start has arrived; the output
// count is whatever the stream reached, and a caller bounding a cut-short
// attempt must not treat it as final.
func (s *sseStream) UsageSoFar() (llm.Usage, bool) {
	return wholePrompt(s.usage), s.promptSeen
}

// wholePrompt restates usage in llm.Usage's terms. Anthropic's wire
// input_tokens counts only uncached input tokens, while llm.Usage.InputTokens
// is the whole prompt (matching anthropic.wholePrompt).
func wholePrompt(u llm.Usage) llm.Usage {
	u.InputTokens += u.CacheReadTokens + u.CacheWriteTokens
	return u
}

func (s *sseStream) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.body != nil {
		return s.body.Close()
	}
	return nil
}
