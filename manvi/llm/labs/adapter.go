package labs

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Attestation and metering header names shared with the Waylode Labs gateway.
const (
	HeaderSessionID        = "X-Manvi-Session-ID"
	HeaderHarnessVersion   = "X-Manvi-Harness-Version"
	HeaderTimestamp        = "X-Manvi-Timestamp"
	HeaderNonce            = "X-Manvi-Nonce"
	HeaderSignature        = "X-Manvi-Signature"
	HeaderRemainingNanoUSD = "X-Labs-Remaining-Nano-USD"
	HeaderSpentNanoUSD     = "X-Labs-Spent-Nano-USD"
	HeaderCapNanoUSD       = "X-Labs-Cap-Nano-USD"
)

// Environment variable names configuring the Labs gateway endpoint and session.
const (
	EnvGatewayURL = "MANVI_LABS_GATEWAY_URL"
	EnvSessionID  = "MANVI_LABS_SESSION_ID"
)

// DefaultMaxTokens bounds generation when Request.MaxTokens is zero.
const DefaultMaxTokens = 8192

// DefaultHarnessVersion is sent in X-Manvi-Harness-Version when unset.
const DefaultHarnessVersion = "manvi-labs/1"

// Balance is the server-authoritative Labs grant balance reported by the
// Waylode gateway. It is strictly read-only on the client.
type Balance struct {
	RemainingNanoUSD int64 `json:"remaining_nano_usd"`
	SpentNanoUSD     int64 `json:"spent_nano_usd"`
	CapNanoUSD       int64 `json:"cap_nano_usd"`
	ReadOnly         bool  `json:"read_only"`
}

// GrantExhaustedError reports HTTP 402 from the Waylode Labs gateway when a
// user reaches the hard $20.00 Bedrock grant cap.
type GrantExhaustedError struct {
	RemainingNanoUSD int64
	CapNanoUSD       int64
	Detail           string
}

func (e *GrantExhaustedError) Error() string {
	capUSD := budget.USD(e.CapNanoUSD)
	if e.CapNanoUSD <= 0 {
		capUSD = budget.USD(HardGrantCapNanoUSD)
	}
	msg := fmt.Sprintf("labs: your %s Waylode Labs Bedrock grant is exhausted (remaining: %s). "+
		"Switch to your own API key (BYOK) with `manvi use anthropic`, `manvi use gemini`, `manvi use xai`, or `manvi use local`",
		capUSD, budget.USD(max(e.RemainingNanoUSD, 0)))
	if e.Detail != "" {
		return msg + " (" + e.Detail + ")"
	}
	return msg
}

// Adapter speaks the Waylode Labs metered Bedrock gateway protocol over
// manvi/llm/transport.
type Adapter struct {
	client           *transport.Client
	resolve          func() (credentials.Secret, error)
	sessionID        string
	harnessVersion   string
	DefaultMaxTokens int
	now              func() time.Time
	nonce            func() (string, error)

	balMu       sync.RWMutex
	lastBalance Balance
	hasBalance  bool
}

// Options configures a Labs adapter.
type Options struct {
	BaseURL        string
	SessionID      string
	HarnessVersion string
	Resolve        func() (credentials.Secret, error)
}

// New constructs a Labs adapter pointing at baseURL (or DefaultBaseURL when
// empty). resolve provides the Manvi-scoped session token from locked memory.
func New(baseURL, sessionID, harnessVersion string, resolve func() (credentials.Secret, error)) *Adapter {
	root := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if root == "" {
		root = DefaultBaseURL
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = randomHex(16)
	}
	hv := strings.TrimSpace(harnessVersion)
	if hv == "" {
		hv = DefaultHarnessVersion
	}
	a := &Adapter{
		resolve:          resolve,
		sessionID:        sid,
		harnessVersion:   hv,
		DefaultMaxTokens: DefaultMaxTokens,
		now:              time.Now,
		nonce:            defaultNonce,
	}
	a.client = transport.New(Name, root, nil)
	return a
}

// Name identifies the adapter.
func (a *Adapter) Name() string { return Name }

// Capability describes a model this adapter serves.
func (a *Adapter) Capability(model string) (llm.Capability, bool) { return Capability(model) }

// PriceOf answers budget.Pricer.
func (a *Adapter) PriceOf(model string) (budget.Prices, bool) { return PriceOf(model) }

// RejectionUnbilled answers budget.UnbilledRejector: these statuses are refused
// by the gateway before Bedrock performs billable work.
func (*Adapter) RejectionUnbilled(status int) bool {
	switch status {
	case http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusTooManyRequests,
		http.StatusServiceUnavailable,
		529:
		return true
	}
	return false
}

// AttemptGateSupported declares that every request goes through transport's
// admission gate.
func (*Adapter) AttemptGateSupported() bool { return true }

// SetResponseHeaderTimeout sets the response header timeout on the underlying
// transport client.
func (a *Adapter) SetResponseHeaderTimeout(d time.Duration) {
	a.client.ResponseHeaderTimeout = d
}

// LastBalance returns the most recent server-authoritative balance parsed from
// gateway response headers.
func (a *Adapter) LastBalance() (Balance, bool) {
	a.balMu.RLock()
	defer a.balMu.RUnlock()
	return a.lastBalance, a.hasBalance
}

func (a *Adapter) recordBalanceHeaders(h http.Header) (Balance, bool) {
	remRaw := strings.TrimSpace(h.Get(HeaderRemainingNanoUSD))
	if remRaw == "" {
		return Balance{}, false
	}
	rem, err := strconv.ParseInt(remRaw, 10, 64)
	if err != nil {
		return Balance{}, false
	}
	bal := Balance{
		RemainingNanoUSD: rem,
		CapNanoUSD:       HardGrantCapNanoUSD,
		ReadOnly:         true,
	}
	if spentRaw := strings.TrimSpace(h.Get(HeaderSpentNanoUSD)); spentRaw != "" {
		if spent, err := strconv.ParseInt(spentRaw, 10, 64); err == nil {
			bal.SpentNanoUSD = spent
		}
	}
	if capRaw := strings.TrimSpace(h.Get(HeaderCapNanoUSD)); capRaw != "" {
		if capVal, err := strconv.ParseInt(capRaw, 10, 64); err == nil && capVal > 0 {
			bal.CapNanoUSD = capVal
		}
	}
	a.balMu.Lock()
	a.lastBalance = bal
	a.hasBalance = true
	a.balMu.Unlock()
	return bal, true
}

// FetchBalance queries the gateway's read-only balance endpoint using the
// session token and attestation headers.
func (a *Adapter) FetchBalance(ctx context.Context) (Balance, error) {
	headers, err := a.attestHeaders(http.MethodGet, BalancePath, nil)
	if err != nil {
		return Balance{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.client.BaseURL+BalancePath, nil)
	if err != nil {
		return Balance{}, err
	}
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	resp, err := a.client.HTTP.Do(req)
	if err != nil {
		return Balance{}, fmt.Errorf("labs: querying balance: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	a.recordBalanceHeaders(resp.Header)
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return Balance{}, fmt.Errorf("labs: balance endpoint returned http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var bal Balance
	if err := json.Unmarshal(body, &bal); err != nil {
		if b, ok := a.LastBalance(); ok {
			return b, nil
		}
		return Balance{}, fmt.Errorf("labs: decoding balance response: %w", err)
	}
	bal.ReadOnly = true
	if bal.CapNanoUSD <= 0 {
		bal.CapNanoUSD = HardGrantCapNanoUSD
	}
	a.balMu.Lock()
	a.lastBalance = bal
	a.hasBalance = true
	a.balMu.Unlock()
	return bal, nil
}

// Stream begins a metered Bedrock model call via the Waylode Labs gateway.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if err := ValidateRequest(req); err != nil {
		return nil, err
	}
	wireReq, err := a.buildRequest(req)
	if err != nil {
		return nil, err
	}
	payload, err := json.Marshal(wireReq)
	if err != nil {
		return nil, fmt.Errorf("labs: encoding request: %w", err)
	}

	// Shallow-copy the transport client so this request's Header callback binds
	// the exact body SHA-256 while generating a fresh timestamp and nonce on
	// every retry attempt.
	clientCopy := *a.client
	clientCopy.Header = func() (http.Header, error) {
		return a.attestHeaders(http.MethodPost, MessagesPath, payload)
	}

	accept := func(resp *http.Response) (transport.StreamAccepted, *transport.Error) {
		a.recordBalanceHeaders(resp.Header)
		return transport.StreamAccepted{Body: resp.Body}, nil
	}

	body, err := clientCopy.PostStream(ctx, MessagesPath, json.RawMessage(payload), accept)
	if err != nil {
		var te *transport.Error
		if errors.As(err, &te) && te.Status == http.StatusPaymentRequired {
			bal, _ := a.LastBalance()
			detail := extractErrorDetail(te.Body)
			return nil, &GrantExhaustedError{
				RemainingNanoUSD: bal.RemainingNanoUSD,
				CapNanoUSD:       bal.CapNanoUSD,
				Detail:           detail,
			}
		}
		return nil, err
	}
	return newStream(body, req.Model, a.appliedMaxTokens(req)), nil
}

func extractErrorDetail(raw string) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(raw), &parsed) == nil {
		if parsed.Error.Message != "" {
			return parsed.Error.Message
		}
		if parsed.Message != "" {
			return parsed.Message
		}
	}
	return strings.TrimSpace(raw)
}

// attestHeaders builds Authorization + Manvi harness session attestation
// headers with a fresh nonce and HMAC-SHA256 signature computed inside
// secret.RevealBytes so the raw token never leaves locked memory into strings.
func (a *Adapter) attestHeaders(method, path string, body []byte) (http.Header, error) {
	if a.resolve == nil {
		return nil, errors.New("labs: no credential resolver configured")
	}
	secret, err := a.resolve()
	if err != nil {
		return nil, err
	}
	if !secret.Present() {
		return nil, errors.New("labs: missing MANVI_LABS_TOKEN")
	}
	nonce, err := a.nonce()
	if err != nil {
		return nil, fmt.Errorf("labs: generating request nonce: %w", err)
	}
	ts := strconv.FormatInt(a.now().Unix(), 10)
	bodySum := sha256.Sum256(body)
	canonical := CanonicalAttestationString(method, path, a.sessionID, ts, nonce, hex.EncodeToString(bodySum[:]))

	h := make(http.Header, 7)
	err = secret.RevealBytes(func(token []byte) error {
		mac := hmac.New(sha256.New, token)
		_, _ = mac.Write([]byte(canonical))
		sig := hex.EncodeToString(mac.Sum(nil))

		h.Set("Authorization", "Bearer "+string(token))
		h.Set(HeaderSessionID, a.sessionID)
		h.Set(HeaderHarnessVersion, a.harnessVersion)
		h.Set(HeaderTimestamp, ts)
		h.Set(HeaderNonce, nonce)
		h.Set(HeaderSignature, sig)
		h.Set("Accept", "text/event-stream")
		return nil
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

// CanonicalAttestationString returns the canonical string signed by
// X-Manvi-Signature. Both Manvi and the Waylode gateway use this exact layout.
func CanonicalAttestationString(method, path, sessionID, timestamp, nonce, bodySHA256Hex string) string {
	return strings.Join([]string{
		strings.ToUpper(method),
		path,
		sessionID,
		timestamp,
		nonce,
		bodySHA256Hex,
	}, "\n")
}

func defaultNonce() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("manvi-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func (a *Adapter) appliedMaxTokens(req llm.Request) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	if a.DefaultMaxTokens > 0 {
		return a.DefaultMaxTokens
	}
	return DefaultMaxTokens
}

// Wire request types (Anthropic Messages compatible for Bedrock Claude).
type wireRequest struct {
	Model       string          `json:"model"`
	Messages    []wireMessage   `json:"messages"`
	MaxTokens   int             `json:"max_tokens"`
	System      string          `json:"system,omitempty"`
	Tools       []wireTool      `json:"tools,omitempty"`
	Stream      bool            `json:"stream"`
	Temperature *float64        `json:"temperature,omitempty"`
	ToolChoice  *wireToolChoice `json:"tool_choice,omitempty"`
	Effort      string          `json:"effort,omitempty"`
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

func (a *Adapter) buildRequest(req llm.Request) (*wireRequest, error) {
	out := &wireRequest{
		Model:       req.Model,
		MaxTokens:   a.appliedMaxTokens(req),
		System:      req.System,
		Stream:      true,
		Temperature: req.Temperature,
		Effort:      req.Effort,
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
	for i, msg := range req.Messages {
		converted, keep, err := toWireMessage(msg)
		if err != nil {
			return nil, fmt.Errorf("labs: message %d: %w", i, err)
		}
		if keep {
			out.Messages = append(out.Messages, converted)
		}
	}
	if len(out.Messages) == 0 {
		return nil, errors.New("labs: no message has sendable content")
	}
	return out, nil
}

func toWireMessage(msg llm.Message) (wireMessage, bool, error) {
	out := wireMessage{Role: string(msg.Role)}
	for _, block := range msg.Content {
		wb, ok, err := toWireBlock(block)
		if err != nil {
			return wireMessage{}, false, err
		}
		if ok {
			out.Content = append(out.Content, wb)
		}
	}
	if len(out.Content) == 0 {
		if msg.Role == llm.RoleAssistant {
			return wireMessage{}, false, nil
		}
		return wireMessage{}, false, errors.New("message has no sendable content")
	}
	return out, true, nil
}

func toWireBlock(block llm.ContentBlock) (wireBlock, bool, error) {
	switch b := block.(type) {
	case llm.TextBlock:
		if b.Text == "" {
			return wireBlock{}, false, nil
		}
		return wireBlock{Type: "text", Text: b.Text}, true, nil
	case llm.ImageBlock:
		return wireBlock{
			Type: "image",
			Source: &wireSource{
				Type:      "base64",
				MediaType: b.MediaType,
				Data:      base64.StdEncoding.EncodeToString(b.Data),
			},
		}, true, nil
	case llm.ToolCallBlock:
		input := b.Arguments
		if len(input) == 0 {
			input = json.RawMessage("{}")
		}
		return wireBlock{
			Type:  "tool_use",
			ID:    string(b.ID),
			Name:  b.Name,
			Input: input,
		}, true, nil
	case llm.ToolResultBlock:
		var inner []wireBlock
		for _, c := range b.Content {
			wb, ok, err := toWireBlock(c)
			if err != nil {
				return wireBlock{}, false, err
			}
			if ok {
				inner = append(inner, wb)
			}
		}
		if len(inner) == 0 {
			inner = []wireBlock{{Type: "text", Text: "(no output)"}}
		}
		return wireBlock{
			Type:      "tool_result",
			ToolUseID: string(b.ToolCallID),
			Content:   inner,
			IsError:   b.IsError,
		}, true, nil
	case llm.ReasoningBlock:
		// Thinking blocks are not replayed across gateway turns unless preserved.
		return wireBlock{}, false, nil
	default:
		return wireBlock{}, false, fmt.Errorf("unsupported block type %T", block)
	}
}

// SSE stream decoder.
type wireEvent struct {
	Type         string             `json:"type"`
	Index        int                `json:"index"`
	Message      *wireMessageStart  `json:"message,omitempty"`
	ContentBlock *wireContentBlock  `json:"content_block,omitempty"`
	Delta        *wireDelta         `json:"delta,omitempty"`
	Usage        *wireUsage         `json:"usage,omitempty"`
	Error        *wireError         `json:"error,omitempty"`
}

type wireMessageStart struct {
	Usage wireUsage `json:"usage"`
}

type wireContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type wireDelta struct {
	Type        string `json:"type"`
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	StopReason  string `json:"stop_reason,omitempty"`
}

type wireUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

type wireError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type accumulator struct {
	kind     string
	text     strings.Builder
	toolID   string
	toolName string
	args     strings.Builder
}

type stream struct {
	sse       *transport.SSE
	model     string
	maxTokens int

	blocks     map[int]*accumulator
	order      []int
	usage      llm.Usage
	promptSeen bool
	stopReason llm.StopReason
	stopped    bool
	done       bool
	failure    error
}

func newStream(body io.ReadCloser, model string, maxTokens int) *stream {
	return &stream{
		sse:       transport.NewSSE(body, ""),
		model:     model,
		maxTokens: maxTokens,
		blocks:    make(map[int]*accumulator),
	}
}

func (s *stream) Close() error { return s.sse.Close() }

// UsageSoFar answers budget.UsageReporter.
func (s *stream) UsageSoFar() (llm.Usage, bool) {
	if !s.promptSeen {
		return llm.Usage{}, false
	}
	return s.usage, true
}

func (s *stream) Next() (llm.Chunk, error) {
	if s.failure != nil {
		return llm.Chunk{}, s.failure
	}
	if s.done {
		return llm.Chunk{}, io.EOF
	}
	for {
		ev, err := s.sse.Next()
		if err != nil {
			s.done = true
			if errors.Is(err, io.EOF) {
				if !s.stopped {
					s.failure = transport.TruncatedStream(Name, "message_stop")
					return llm.Chunk{}, s.failure
				}
				return llm.Chunk{}, io.EOF
			}
			s.failure = err
			return llm.Chunk{}, err
		}
		var parsed wireEvent
		if err := json.Unmarshal(ev.Data, &parsed); err != nil {
			s.failure = fmt.Errorf("labs: undecodable %s event: %w", ev.Name, err)
			return llm.Chunk{}, s.failure
		}
		chunk, emit, err := s.apply(parsed)
		if err != nil {
			s.failure = err
			return llm.Chunk{}, err
		}
		if emit {
			return chunk, nil
		}
	}
}

func (s *stream) apply(ev wireEvent) (llm.Chunk, bool, error) {
	switch ev.Type {
	case "error":
		msg := "unspecified"
		if ev.Error != nil {
			msg = ev.Error.Type + ": " + ev.Error.Message
		}
		return llm.Chunk{}, false, fmt.Errorf("labs: stream error: %s", msg)
	case "message_start":
		if ev.Message != nil {
			s.usage = mergeUsage(s.usage, ev.Message.Usage)
			s.promptSeen = s.usage.InputTokens+s.usage.CacheReadTokens+s.usage.CacheWriteTokens > 0
		}
		return llm.Chunk{}, false, nil
	case "content_block_start":
		if ev.ContentBlock == nil {
			return llm.Chunk{}, false, errors.New("labs: content_block_start without a block")
		}
		acc := &accumulator{kind: ev.ContentBlock.Type}
		s.blocks[ev.Index] = acc
		s.order = append(s.order, ev.Index)
		switch ev.ContentBlock.Type {
		case "tool_use":
			acc.toolID = ev.ContentBlock.ID
			acc.toolName = ev.ContentBlock.Name
			return llm.Chunk{
				Kind:       llm.ChunkToolCallStart,
				BlockIndex: ev.Index,
				ToolCallID: llm.CallID(acc.toolID),
				ToolName:   acc.toolName,
			}, true, nil
		case "text":
			if ev.ContentBlock.Text != "" {
				acc.text.WriteString(ev.ContentBlock.Text)
				return llm.Chunk{Kind: llm.ChunkText, BlockIndex: ev.Index, Text: ev.ContentBlock.Text}, true, nil
			}
		}
		return llm.Chunk{}, false, nil
	case "content_block_delta":
		acc := s.blocks[ev.Index]
		if acc == nil || ev.Delta == nil {
			return llm.Chunk{}, false, fmt.Errorf("labs: delta for unstarted block %d", ev.Index)
		}
		switch ev.Delta.Type {
		case "text_delta":
			acc.text.WriteString(ev.Delta.Text)
			return llm.Chunk{Kind: llm.ChunkText, BlockIndex: ev.Index, Text: ev.Delta.Text}, true, nil
		case "thinking_delta":
			acc.text.WriteString(ev.Delta.Thinking)
			return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: ev.Index, Text: ev.Delta.Thinking}, true, nil
		case "input_json_delta":
			acc.args.WriteString(ev.Delta.PartialJSON)
			return llm.Chunk{
				Kind:         llm.ChunkToolCallDelta,
				BlockIndex:   ev.Index,
				ToolCallID:   llm.CallID(acc.toolID),
				ToolName:     acc.toolName,
				ArgumentsRaw: ev.Delta.PartialJSON,
			}, true, nil
		}
		return llm.Chunk{}, false, nil
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			s.stopReason = mapStopReason(ev.Delta.StopReason)
		}
		if ev.Usage != nil {
			s.usage = mergeUsage(s.usage, *ev.Usage)
		}
		return llm.Chunk{}, false, nil
	case "message_stop":
		s.stopped = true
		return llm.Chunk{Kind: llm.ChunkDone}, true, nil
	case "ping", "content_block_stop":
		return llm.Chunk{}, false, nil
	default:
		return llm.Chunk{}, false, nil
	}
}

func (s *stream) Response() (llm.Response, error) {
	if s.failure != nil {
		return llm.Response{}, s.failure
	}
	if !s.done && !s.stopped {
		return llm.Response{}, errors.New("labs: Response called before stream was exhausted")
	}
	var content []llm.ContentBlock
	var malformed []llm.MalformedCall
	for _, idx := range s.order {
		acc := s.blocks[idx]
		switch acc.kind {
		case "text":
			if acc.text.Len() > 0 {
				content = append(content, llm.TextBlock{Text: acc.text.String()})
			}
		case "thinking":
			if acc.text.Len() > 0 {
				content = append(content, llm.ReasoningBlock{Text: acc.text.String()})
			}
		case "tool_use":
			raw := strings.TrimSpace(acc.args.String())
			if raw == "" {
				raw = "{}"
			}
			if !json.Valid([]byte(raw)) {
				malformed = append(malformed, llm.MalformedCall{
					ID:     llm.CallID(acc.toolID),
					Name:   acc.toolName,
					Reason: "invalid JSON tool arguments",
				})
				continue
			}
			content = append(content, llm.ToolCallBlock{
				ID:        llm.CallID(acc.toolID),
				Name:      acc.toolName,
				Arguments: json.RawMessage(raw),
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
		StopReason: s.stopReason,
		Usage:      s.usage,
		Malformed:  malformed,
	}, nil
}

func mergeUsage(base llm.Usage, next wireUsage) llm.Usage {
	if next.InputTokens > 0 {
		base.InputTokens = next.InputTokens
	}
	if next.OutputTokens > 0 {
		base.OutputTokens = next.OutputTokens
	}
	if next.CacheCreationInputTokens > 0 {
		base.CacheWriteTokens = next.CacheCreationInputTokens
	}
	if next.CacheReadInputTokens > 0 {
		base.CacheReadTokens = next.CacheReadInputTokens
	}
	return base
}

func mapStopReason(raw string) llm.StopReason {
	switch raw {
	case "end_turn":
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
