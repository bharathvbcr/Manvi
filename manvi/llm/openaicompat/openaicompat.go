// Package openaicompat is the one implementation of the OpenAI-compatible
// chat-completions wire in this harness.
//
// It exists because "OpenAI-compatible" is now the shape several providers
// speak — xAI's hosted API and every local server worth running (Ollama, MLX,
// vLLM, llama.cpp) — and a second transcription of the same streaming,
// tool-call-accumulation and finish-reason logic is a second place for those to
// drift. What genuinely differs between those providers is not the wire: it is
// which models exist, whether a credential is required, and which optional
// fields the server tolerates. Those are the Options below; everything else is
// shared.
//
// The parts that look like over-care are each a real failure this code has to
// survive:
//
//   - tool-call fragments are keyed by the wire's index, never by arrival
//     order, because a server may interleave two calls and appending by
//     position concatenates one call's arguments onto another's;
//   - arguments are validated as JSON before a call is surfaced, because a
//     truncated stream otherwise produces a tool call with syntactically
//     broken arguments that fails much later and much less legibly;
//   - usage is requested explicitly, because a turn with no token accounting
//     cannot be budgeted afterwards.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// ChatCompletionsPath is the OpenAI-compatible chat endpoint.
const ChatCompletionsPath = "/chat/completions"

// DoneSentinel terminates an OpenAI-compatible SSE stream.
const DoneSentinel = "[DONE]"

// ModelsPath is the OpenAI-compatible model listing endpoint.
const ModelsPath = "/models"

// ToolMode selects how tool definitions are delivered to an OpenAI-compatible
// server for a request.
type ToolMode string

const (
	// ToolModeNative sends tool schemas in the wire "tools" array. When
	// Options.TextToolFallback is true, text recovery remains active as a
	// safety net if the server returns no structured tool_calls.
	ToolModeNative ToolMode = "native"
	// ToolModeTextFallback omits the wire "tools" array, appends deterministic
	// tool instructions and schemas to the system prompt, and relies on
	// TextToolFallback to recover tool calls from assistant text.
	ToolModeTextFallback ToolMode = "text_fallback"
)

// Options configure one provider's use of this wire.
//
// Every field that has a safe default has one, so a caller that omits it gets
// working behaviour rather than a zero value that fails at request time.
type Options struct {
	// Name is the provider identifier used in errors and in the assistant
	// message's provenance. Required: provenance decides whether adapter state
	// is portable, and an empty one would make two providers indistinguishable
	// in a session log.
	Name string
	// BaseURL is the API root. Empty falls back to DefaultBaseURL.
	BaseURL string
	// DefaultBaseURL is used when BaseURL is empty.
	DefaultBaseURL string
	// DefaultMaxTokens bounds a request that did not set its own. An unbounded
	// request is not something a harness should send by default: a runaway
	// generation is billed, or on a local server occupies the only GPU, and
	// neither is interruptible after the fact.
	DefaultMaxTokens int
	// Validate checks an assembled request against the provider's catalogue
	// before it is sent. Required unless ValidateContext is set — a provider
	// that serves anything should say so with a permissive function rather than
	// by leaving both nil, so the choice is visible at the call site rather
	// than implied by a zero value.
	Validate func(llm.Request) error
	// ValidateContext is an optional context-aware alternative to Validate.
	// When set, Stream invokes it with the caller's context instead of Validate.
	ValidateContext func(context.Context, llm.Request) error
	// Header builds the per-request headers, including authorisation. It is a
	// function because a credential must be resolved at request time, not at
	// construction: a harness that caches one cannot pick up a rotated key.
	Header func() (http.Header, error)
	// SendReasoningEffort permits the reasoning_effort field. Servers that do
	// not understand it differ in how they respond — some ignore it, some
	// reject the whole request — so it is opt-in per provider rather than sent
	// whenever a caller happens to set Effort.
	SendReasoningEffort bool
	// SendOllamaNumCtx permits the Ollama-specific options.num_ctx field when
	// Request.NumCtx is positive. Off by default so hosted providers (xAI) and
	// non-Ollama servers never receive Ollama-specific keys.
	SendOllamaNumCtx bool
	// SendConstrainedTools permits local constrained-decoding wire fields
	// (grammar, guided_json) when populated on llm.Request.
	// Off by default so hosted providers (xAI) and default openaicompat
	// adapters never emit them. A grammar is sent only in
	// ToolModeTextFallback, where the body carries no "tools" array: a
	// llama.cpp server refuses a request with both ("Cannot use custom grammar
	// constraints with tools."), and the text-fallback prompt asks for exactly
	// the <tool_call> JSON shape the grammar constrains.
	SendConstrainedTools bool
	// DisableResponseFormat suppresses the wire response_format field even when
	// Request.ResponseFormat is set. False by default so OpenAI-compatible
	// servers that support structured JSON Schema outputs receive it.
	DisableResponseFormat bool
	// StallTimeout abandons a stream that stops producing bytes without
	// ending. It bounds the gap between tokens, not the length of the stream,
	// which is the only bound that works for a local model whose legitimate
	// first-token latency can exceed a hosted model's whole response.
	//
	// Zero means DefaultStallTimeout; negative disables the watchdog.
	StallTimeout time.Duration
	// AssumeReasoningPrefill declares that the server's chat template ends the
	// prompt with an open thinking tag, so generation starts inside it. Off by
	// default: the stream detects it and corrects the settled message, and this
	// only makes the live view right from the first byte as well.
	AssumeReasoningPrefill bool
	// TextToolFallback recovers tool calls a server left in the message text
	// (<tool_call> tags, or a fenced JSON object naming an offered tool) when
	// it delivered none in tool_calls. It is for a local server that is not
	// configured with a tool-call parser for the model it serves, and it is off
	// by default: a hosted provider parses tool calls itself, so anything in
	// its text that looks like a call is the model quoting an example, and
	// running it executes prose. Every recovery is reported in
	// Response.Decoding.FallbackFormat.
	TextToolFallback bool
	// ResolveToolMode selects whether a request sends native wire tools or uses
	// text-fallback-only prompt injection. Nil defaults to ToolModeNative.
	// ToolModeTextFallback is only honored when TextToolFallback is true, so
	// hosted providers with TextToolFallback: false always send native wire tools.
	ResolveToolMode func(ctx context.Context, req llm.Request) ToolMode
	// OnGrammarRejected, when set, is invoked when the server rejects a request's
	// grammar with HTTP 400 or 422 before Stream re-resolves the tool mode and
	// rebuilds the retry payload without the grammar.
	OnGrammarRejected func(ctx context.Context, req llm.Request, status int)
	// FormatToolError formats the content of a failed tool result (IsError: true)
	// for the OpenAI-compatible role:"tool" wire message, which has no native
	// is_error field. Nil defaults to transport.FormatToolError, which marks
	// failed results with "ERROR: " (and empty failures with "ERROR: (no output)").
	// Callers that require raw, unformatted error text can opt out by passing
	// PassthroughToolError (or another identity func(string) string).
	FormatToolError func(string) string
	// HeaderTimeout bounds the wait for response headers: zero keeps the
	// transport's default for the endpoint (see transport.Client) unless
	// StallTimeout is negative (which disables both), and negative disables
	// the bound. It is a time-to-first-byte limit and never cuts off a stream
	// that is already flowing.
	HeaderTimeout time.Duration
	// ProbeRuntimeContext, when set, queries the backend for the active runtime
	// context window of model. Nil disables custom probing.
	ProbeRuntimeContext func(ctx context.Context, model string) (int, bool)
	// EnableRuntimeContextProbe enables built-in short-timeout probing of local
	// OpenAI-compatible runtime metadata endpoints (/props, /health, /models)
	// when ProbeRuntimeContext is nil. Off by default so hosted providers with
	// static catalogues never issue probe requests.
	EnableRuntimeContextProbe bool

	// stallClock drives the stall watchdog. Unexported because production has
	// exactly one clock and a nil value is it; the seam exists so a test can
	// state the gap between frames instead of sleeping for it, which is the
	// difference between an assertion about this package and an assertion
	// about how busy the machine is. See transport.StallClock and
	// TestASlowButLiveStreamOutlivesTheStallTimeout.
	stallClock transport.StallClock
}

// PassthroughToolError returns a failed tool result's text unchanged. Pass it
// as Options.FormatToolError to opt out of the default transport.FormatToolError
// "ERROR: " prefixing when raw error payloads are required on the wire.
func PassthroughToolError(text string) string { return text }

// MaxDecodedResponseBytes bounds how much of one response a stream will hold.
//
// Nothing bounded it before. s.text, s.reasoning and every accumulator's
// arguments grew for as long as the server kept talking, and a server that
// keeps talking also keeps resetting the stall watchdog — so a server ignoring
// its own max_tokens was not a slow turn, it was the harness allocating until
// the machine gave out. Measured: 8,192,000 bytes delivered past any cap and
// every one of them buffered.
//
// 4MiB is the bound because the largest legitimate response is bounded by the
// model's output cap, and even a 128k-token completion at four bytes a token
// is about 512KiB. 4MiB leaves eight times that headroom — a local model
// writing a whole file through a tool call still lands — while stopping a
// runaway in seconds instead of minutes. It counts text, reasoning, all
// tool-call arguments and the per-call bookkeeping together, because a
// per-field cap is evaded by whichever field the runaway happens to be filling.
//
// Exceeding it is an error, never a truncation. Settling 4MiB of a runaway as
// though it were the answer would be exactly the silent corruption the rest of
// this package is written to prevent.
//
// The number is transport.MaxDecodedResponseBytes rather than a fourth copy of
// the same literal: anthropic and gemini bound the same thing, and three
// independent declarations are how they came to disagree about what the bound
// counted. This name stays because callers outside the package use it.
const MaxDecodedResponseBytes = transport.MaxDecodedResponseBytes

// DefaultStallTimeout is generous enough for a cold, large, quantised model to
// finish loading and prefill a long prompt — measured at two minutes for a
// 14.7k-token prompt on a 4-bit 27B — and short enough that a wedged server
// does not consume a thirty-minute turn budget.
const DefaultStallTimeout = 5 * time.Minute

// Adapter speaks the OpenAI-compatible chat-completions API.
type Adapter struct {
	opts   Options
	client *transport.Client
}

// New builds an adapter. It panics on an Options that cannot produce a working
// adapter, because each such case is a programming error at wiring time rather
// than a condition an operator can correct at runtime.
func New(opts Options) *Adapter {
	if opts.Name == "" {
		panic("openaicompat: Name is required; provenance depends on it")
	}
	if opts.Validate == nil && opts.ValidateContext == nil {
		panic("openaicompat: Validate or ValidateContext is required; a provider that serves any model must say so explicitly")
	}
	if opts.Header == nil {
		panic("openaicompat: Header is required; use an empty header for an unauthenticated server")
	}
	if opts.BaseURL == "" {
		opts.BaseURL = opts.DefaultBaseURL
	}
	if opts.DefaultMaxTokens <= 0 {
		opts.DefaultMaxTokens = 8192
	}
	if opts.StallTimeout == 0 {
		opts.StallTimeout = DefaultStallTimeout
	}
	if opts.FormatToolError == nil {
		opts.FormatToolError = transport.FormatToolError
	}
	client := transport.New(opts.Name, opts.BaseURL, opts.Header)
	switch {
	case opts.HeaderTimeout > 0:
		client.ResponseHeaderTimeout = opts.HeaderTimeout
	case opts.HeaderTimeout < 0, opts.HeaderTimeout == 0 && opts.StallTimeout < 0:
		client.ResponseHeaderTimeout = 0
	}
	return &Adapter{opts: opts, client: client}
}

// Name identifies the adapter.
func (a *Adapter) Name() string { return a.opts.Name }

// BaseURL reports the resolved API root, for diagnostics that must show an
// operator which endpoint was actually used.
func (a *Adapter) BaseURL() string { return a.opts.BaseURL }

// Client exposes the underlying transport so a provider can add endpoints this
// package does not model, such as model discovery.
func (a *Adapter) Client() *transport.Client { return a.client }

const (
	defaultRuntimeProbeTimeout = 1500 * time.Millisecond
	maxRuntimeProbeBytes       = 1 << 20
	maxPlausibleRuntimeWindow  = 1 << 24
)

// ProbeRuntimeContext queries the server for the active runtime context window
// of model when runtime probing is enabled on Options. It honours ctx's
// deadline (applying a strict short timeout if ctx has none) and degrades
// silently to (0, false) when the server does not expose runtime metadata.
func (a *Adapter) ProbeRuntimeContext(ctx context.Context, model string) (int, bool) {
	if a == nil || strings.TrimSpace(model) == "" {
		return 0, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRuntimeProbeTimeout)
		defer cancel()
	}
	if a.opts.ProbeRuntimeContext != nil {
		n, ok := a.opts.ProbeRuntimeContext(ctx, model)
		if ok && n > 0 && n <= maxPlausibleRuntimeWindow {
			return n, true
		}
		return 0, false
	}
	if !a.opts.EnableRuntimeContextProbe {
		return 0, false
	}
	return a.probeLocalMetadata(ctx, model)
}

func (a *Adapter) probeLocalMetadata(ctx context.Context, model string) (int, bool) {
	base := strings.TrimRight(a.opts.BaseURL, "/")
	root := strings.TrimSuffix(base, "/v1")

	if root != "" {
		if n, ok := a.probeLlamaProps(ctx, root+"/props"); ok {
			return n, true
		}
		if ctx.Err() != nil {
			return 0, false
		}
		if n, ok := a.probeMLXHealth(ctx, root+"/health", model); ok {
			return n, true
		}
		if ctx.Err() != nil {
			return 0, false
		}
	}
	if base != "" {
		if n, ok := a.probeModelsWindow(ctx, base+ModelsPath, model); ok {
			return n, true
		}
	}
	return 0, false
}

func (a *Adapter) readProbeJSON(ctx context.Context, url string, dst any) bool {
	resp, err := a.client.Probe(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRuntimeProbeBytes))
	if err != nil {
		return false
	}
	return json.Unmarshal(body, dst) == nil
}

func (a *Adapter) probeLlamaProps(ctx context.Context, url string) (int, bool) {
	var props struct {
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
		NCtx int `json:"n_ctx"`
	}
	if !a.readProbeJSON(ctx, url, &props) {
		return 0, false
	}
	n := props.DefaultGenerationSettings.NCtx
	if n <= 0 {
		n = props.NCtx
	}
	if n <= 0 || n > maxPlausibleRuntimeWindow {
		return 0, false
	}
	return n, true
}

func (a *Adapter) probeMLXHealth(ctx context.Context, url, model string) (int, bool) {
	var health struct {
		LoadedModel           string `json:"loaded_model"`
		EffectiveContextLimit int    `json:"effective_context_limit"`
		LoadedContextSize     int    `json:"loaded_context_size"`
	}
	if !a.readProbeJSON(ctx, url, &health) {
		return 0, false
	}
	if health.LoadedModel != "" && health.LoadedModel != model {
		return 0, false
	}
	n := health.EffectiveContextLimit
	if n <= 0 {
		n = health.LoadedContextSize
	}
	if n <= 0 || n > maxPlausibleRuntimeWindow {
		return 0, false
	}
	return n, true
}

func (a *Adapter) probeModelsWindow(ctx context.Context, url, model string) (int, bool) {
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			MaxModelLen   int    `json:"max_model_len"`
			ContextLength int    `json:"context_length"`
		} `json:"data"`
	}
	if !a.readProbeJSON(ctx, url, &list) {
		return 0, false
	}
	for _, entry := range list.Data {
		if entry.ID != model {
			continue
		}
		n := entry.MaxModelLen
		if n <= 0 {
			n = entry.ContextLength
		}
		if n > 0 && n <= maxPlausibleRuntimeWindow {
			return n, true
		}
	}
	return 0, false
}

type wireRequest struct {
	Model         string        `json:"model"`
	Messages      []wireMessage `json:"messages"`
	Tools         []wireTool    `json:"tools,omitempty"`
	ToolChoice    string        `json:"tool_choice,omitempty"`
	Stream        bool          `json:"stream"`
	StreamOptions *streamOpts   `json:"stream_options,omitempty"`
	// Both spellings of the output cap are sent.
	//
	// max_completion_tokens is the current OpenAI field; max_tokens is what
	// llama.cpp and several other local servers actually read. Sending only the
	// new name means those servers silently ignore the cap, and an unbounded
	// generation on a local box occupies the only GPU until it decides to stop.
	// Servers that know both treat them as the same setting, and the values
	// here are always equal, so there is no ambiguity to resolve.
	MaxCompletionTokens int      `json:"max_completion_tokens,omitempty"`
	MaxTokens           int      `json:"max_tokens,omitempty"`
	ReasoningEffort     string   `json:"reasoning_effort,omitempty"`
	Temperature         *float64 `json:"temperature,omitempty"`
	TopP                *float64 `json:"top_p,omitempty"`
	TopK                *int     `json:"top_k,omitempty"`
	MinP                *float64 `json:"min_p,omitempty"`
	RepetitionPenalty   *float64 `json:"repetition_penalty,omitempty"`
	PresencePenalty     *float64 `json:"presence_penalty,omitempty"`
	FrequencyPenalty    *float64 `json:"frequency_penalty,omitempty"`
	Seed                *int     `json:"seed,omitempty"`
	Stop                []string `json:"stop,omitempty"`
	// KeepAlive is an Ollama field. omitempty drops it for every other server
	// when the caller did not set one.
	KeepAlive string `json:"keep_alive,omitempty"`
	// Options carries Ollama-specific runtime parameters (such as num_ctx).
	// Populated only when Options.SendOllamaNumCtx is enabled and Request.NumCtx
	// is positive, so non-Ollama servers never see the key.
	Options *ollamaOptions `json:"options,omitempty"`
	// Grammar carries a llama.cpp GBNF grammar for constrained local decoding.
	// Populated only when Options.SendConstrainedTools is enabled,
	// Request.Grammar is non-empty and the request is in ToolModeTextFallback
	// (no wire "tools", which llama.cpp refuses alongside a grammar).
	Grammar string `json:"grammar,omitempty"`
	// GuidedJSON carries a vLLM XGrammar JSON Schema for constrained local
	// decoding. Populated only when Options.SendConstrainedTools is enabled
	// and Request.GuidedJSON is non-empty.
	GuidedJSON json.RawMessage `json:"guided_json,omitempty"`
	// ResponseFormat carries optional structured-output constraints (such as
	// json_schema). Omitted when nil or disabled on Options.
	ResponseFormat *llm.ResponseFormat `json:"response_format,omitempty"`
}

type ollamaOptions struct {
	NumCtx int `json:"num_ctx,omitempty"`
}

type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireTool struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// MarshalJSON keeps `content` on a tool message when it is empty.
//
// The chat-completions request schema requires `content` on a role "tool"
// message (a string or an array of text parts), and an empty tool output — a
// command that printed nothing, an empty file — is a legitimate result whose
// content is "". omitempty dropped the key, which strict servers refuse. Every
// other role still omits an empty content, which is how an assistant message
// that only carries tool_calls is written.
func (m wireMessage) MarshalJSON() ([]byte, error) {
	type plain wireMessage // drops this method, so the marshal below cannot recurse
	if m.Role != "tool" {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		plain
		Content string `json:"content"`
	}{plain(m), m.Content})
}

type wireToolCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function wireCallFunc `json:"function"`
}

type wireCallFunc struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// UnmarshalJSON accepts function.arguments as either a JSON string (the
// OpenAI specification) or any other valid JSON value (such as objects,
// arrays, numbers, or booleans emitted by some local servers), normalizing
// non-string values into compact JSON text so llm.SettleCall handles
// malformed-call recovery for non-object arguments. Empty or null arguments
// decode to "".
func (f *wireCallFunc) UnmarshalJSON(data []byte) error {
	var raw struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	f.Name = raw.Name
	trimmed := bytes.TrimSpace(raw.Arguments)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		f.Arguments = ""
		return nil
	}
	switch trimmed[0] {
	case '"':
		return json.Unmarshal(trimmed, &f.Arguments)
	default:
		var buf bytes.Buffer
		if err := json.Compact(&buf, trimmed); err != nil {
			return err
		}
		f.Arguments = buf.String()
		return nil
	}
}

// Stream begins a model call.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if a.opts.ValidateContext != nil {
		if err := a.opts.ValidateContext(ctx, req); err != nil {
			return nil, err
		}
	} else if err := a.opts.Validate(req); err != nil {
		return nil, err
	}
	mode := a.resolveToolMode(ctx, req)
	body, err := a.buildRequestWithMode(req, mode)
	if err != nil {
		return nil, err
	}
	// PostStream rather than Post so an error chunk that arrives before any
	// output is retried like the status it stands for; see preflight.
	wait := transport.FirstTokenBudget(a.opts.StallTimeout)
	// bodyclose takes preflight(...), which returns the judge PostStream calls
	// on each response, for a call that yields an unclosed response. The body
	// is respBody, owned and closed by the stream newStream returns.
	respBody, err := a.client.PostStream(ctx, ChatCompletionsPath, body, preflight(wait, a.opts.Name)) //nolint:bodyclose // see above
	formatDropped := false
	grammarDroppedReason := ""
	if err != nil && body.ResponseFormat != nil && isResponseFormatRejection(err) {
		// Some OpenAI-compatible local servers reject response_format with HTTP
		// 400 or 422. Fall back once without response_format rather than
		// failing immediately; if this also fails, surface the error clearly.
		// The settled response says the constraint was dropped
		// (Decoding.ResponseFormatDropped), so a caller relying on it can tell.
		fallbackBody := *body
		fallbackBody.ResponseFormat = nil
		respBody, err = a.client.PostStream(ctx, ChatCompletionsPath, &fallbackBody, preflight(wait, a.opts.Name)) //nolint:bodyclose // see above
		formatDropped = err == nil
	} else if err != nil && body.Grammar != "" && isGrammarRejection(err) {
		// Some llama.cpp builds reject a grammar payload with HTTP 400 or 422.
		// Notify the provider hook, clear the grammar, re-resolve the tool mode
		// (so native-capable models restore wire tools and response_format while
		// completion-only models stay in text-fallback mode), and retry once.
		// Only a rejection that names the grammar is retried: a context-length
		// 400 or an unrelated client error would fail the same way again, and
		// retrying it unconstrained only hides the real cause.
		var te *transport.Error
		status := 0
		if errors.As(err, &te) {
			status = te.Status
		}
		if a.opts.OnGrammarRejected != nil {
			a.opts.OnGrammarRejected(ctx, req, status)
		}
		fallbackReq := req
		fallbackReq.Grammar = ""
		fallbackMode := a.resolveToolMode(ctx, fallbackReq)
		if hasLoweredToolHistory(req.Messages) {
			// History for this turn was already lowered to <tool_call>/
			// <tool_response> text before Stream was called. Keep this single
			// retry in ToolModeTextFallback (without grammar) so
			// formatFallbackToolsPrompt matches the lowered history; OnGrammarRejected
			// has already latched rejection so the next turn switches cleanly
			// to ToolModeNative with structured role:"tool" history.
			fallbackMode = ToolModeTextFallback
		}
		fallbackBody, buildErr := a.buildRequestWithMode(fallbackReq, fallbackMode)
		if buildErr != nil {
			return nil, buildErr
		}
		respBody, err = a.client.PostStream(ctx, ChatCompletionsPath, fallbackBody, preflight(wait, a.opts.Name)) //nolint:bodyclose // see above
		if err == nil {
			body = fallbackBody
			grammarDroppedReason = fmt.Sprintf("server rejected grammar (HTTP %d); retried without grammar", status)
		}
	}
	if err != nil {
		return nil, err
	}
	streamTools := req.Tools
	if req.NoToolCalls {
		streamTools = nil
	}
	st := newStream(respBody, req.Model, streamTools, a.opts, a.appliedMaxTokens(req)).
		withCallIDPrefix(req.CallIDPrefix).
		bindContext(ctx)
	st.responseFormatDropped = formatDropped
	if !a.opts.DisableResponseFormat && req.ResponseFormat != nil && body.ResponseFormat == nil {
		st.responseFormatOmitted = "response_format omitted: this request offers tools in text-prompt tool mode, " +
			"where a JSON Schema would block the <tool_call> output it asks for; the reply was not schema-constrained"
	}
	st.constrainedToolsSkipped = constrainedToolsSkippedFrom(ctx)
	if grammarDroppedReason != "" && st.constrainedToolsSkipped == "" {
		st.constrainedToolsSkipped = grammarDroppedReason
	}
	return st, nil
}

type constrainedToolsSkippedKey struct{}

// WithConstrainedToolsSkipped returns a context that makes the stream Stream
// opens report reason as Decoding.ConstrainedToolsSkipped. The local adapter
// uses it to say why a request went out unconstrained while the
// constrained-decoding experiment was switched on; an empty reason adds
// nothing.
func WithConstrainedToolsSkipped(ctx context.Context, reason string) context.Context {
	if reason == "" {
		return ctx
	}
	return context.WithValue(ctx, constrainedToolsSkippedKey{}, reason)
}

func constrainedToolsSkippedFrom(ctx context.Context) string {
	reason, _ := ctx.Value(constrainedToolsSkippedKey{}).(string)
	return reason
}

// isResponseFormatRejection reports whether err is a non-overflow HTTP 400 or
// 422 client rejection, which local OpenAI-compatible servers emit when they
// do not support response_format / json_schema.
func isResponseFormatRejection(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if transport.HasContextLengthMarker(te.Body) {
		return false
	}
	return te.Status == http.StatusBadRequest || te.Status == http.StatusUnprocessableEntity
}

// isGrammarRejection reports whether err is the server refusing the request's
// grammar: an HTTP 400 or 422 whose body names the grammar and is not a
// context-length overflow. It is deliberately narrower than
// isResponseFormatRejection, because dropping a grammar changes what the
// model may emit, and that is only worth doing when the grammar is what the
// server objected to.
func isGrammarRejection(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if te.Status != http.StatusBadRequest && te.Status != http.StatusUnprocessableEntity {
		return false
	}
	if transport.HasContextLengthMarker(te.Body) {
		return false
	}
	return strings.Contains(strings.ToLower(te.Body), "grammar")
}

func (a *Adapter) resolveToolMode(ctx context.Context, req llm.Request) ToolMode {
	if !a.opts.TextToolFallback || a.opts.ResolveToolMode == nil {
		return ToolModeNative
	}
	if a.opts.ResolveToolMode(ctx, req) == ToolModeTextFallback {
		return ToolModeTextFallback
	}
	return ToolModeNative
}

// AttemptGateSupported declares that every chat-completions HTTP attempt,
// retries included, goes through the shared transport admission gate: Stream's
// only HTTP call is PostStream on a.client, which admits each attempt before
// sending it.
func (*Adapter) AttemptGateSupported() bool { return true }

// AppliedMaxTokens answers budget.MaxTokensReporter: the output cap this
// adapter will actually send on the wire.
func (a *Adapter) AppliedMaxTokens(req llm.Request) int { return a.appliedMaxTokens(req) }

// appliedMaxTokens is the bound this adapter will actually send. One owner, so
// the number on the wire and the number reported back cannot drift.
func (a *Adapter) appliedMaxTokens(req llm.Request) int {
	if req.MaxTokens > 0 {
		return req.MaxTokens
	}
	return a.opts.DefaultMaxTokens
}

func (a *Adapter) buildRequest(req llm.Request) (*wireRequest, error) {
	return a.buildRequestWithMode(req, a.resolveToolMode(context.Background(), req))
}

func (a *Adapter) buildRequestWithMode(req llm.Request, mode ToolMode) (*wireRequest, error) {
	maxTokens := a.appliedMaxTokens(req)
	effort := req.Effort
	if !a.opts.SendReasoningEffort {
		effort = ""
	}
	out := &wireRequest{
		Model:  req.Model,
		Stream: true,
		// Usage is not sent on a stream unless it is asked for, and a turn with
		// no token accounting cannot be budgeted or costed afterwards.
		StreamOptions:       &streamOpts{IncludeUsage: true},
		MaxCompletionTokens: maxTokens,
		MaxTokens:           maxTokens,
		ReasoningEffort:     effort,
		Temperature:         req.Temperature,
		TopP:                req.TopP,
		TopK:                req.TopK,
		MinP:                req.MinP,
		RepetitionPenalty:   req.RepetitionPenalty,
		PresencePenalty:     req.PresencePenalty,
		FrequencyPenalty:    req.FrequencyPenalty,
		Seed:                req.Seed,
		Stop:                req.Stop,
		KeepAlive:           req.KeepAlive,
	}
	if a.opts.SendOllamaNumCtx && req.NumCtx > 0 {
		out.Options = &ollamaOptions{NumCtx: req.NumCtx}
	}
	textFallbackToolsActive := mode == ToolModeTextFallback && !req.NoToolCalls && len(req.Tools) > 0
	if a.opts.SendConstrainedTools && !req.NoToolCalls && len(req.Tools) > 0 {
		if g := strings.TrimSpace(req.Grammar); g != "" && mode == ToolModeTextFallback {
			out.Grammar = g
		}
		if gj := bytes.TrimSpace(req.GuidedJSON); len(gj) > 0 {
			out.GuidedJSON = gj
		}
	}
	// Text-fallback tool steps ask the model to emit <tool_call> XML blocks
	// and may also attach a llama.cpp GBNF grammar. Sending response_format
	// alongside either blocks tool emission or triggers server-side grammar
	// conflicts, so omit it on active text-fallback tool steps and whenever a
	// wire grammar is set. Tool-free requests (including JSON repair passes)
	// and native-tool requests keep response_format unchanged.
	if !a.opts.DisableResponseFormat && req.ResponseFormat != nil && !textFallbackToolsActive && out.Grammar == "" {
		out.ResponseFormat = req.ResponseFormat
	}
	system := req.System
	if textFallbackToolsActive {
		toolPrompt := formatFallbackToolsPrompt(req.Tools)
		if system != "" {
			system += "\n\n" + toolPrompt
		} else {
			system = toolPrompt
		}
	}
	if system != "" {
		out.Messages = append(out.Messages, wireMessage{Role: "system", Content: system})
	}
	wireLowerTools := mode == ToolModeTextFallback && out.Grammar != ""
	for i, msg := range req.Messages {
		if wireLowerTools {
			// Lower structured tool blocks on the wire copy rather than mutating
			// req.Messages so a mid-stream grammar rejection retry can rebuild
			// the request in ToolModeNative with original structured history.
			msg = llm.LowerMessageToolBlocks(msg)
		} else if mode == ToolModeTextFallback {
			for _, block := range msg.Content {
				switch block.(type) {
				case llm.ToolCallBlock, llm.ToolResultBlock:
					return nil, fmt.Errorf("%s: message %d: %s blocks are not sendable in text-fallback mode and must be lowered by PrepareHistoryFor", a.opts.Name, i, block.Kind())
				}
			}
		}
		converted, err := toWireMessagesWithErrorFormatter(msg, a.opts.Name, a.opts.FormatToolError)
		if err != nil {
			return nil, fmt.Errorf("%s: message %d: %w", a.opts.Name, i, err)
		}
		for _, wm := range converted {
			if wm.Role == "user" && len(out.Messages) > 0 && out.Messages[len(out.Messages)-1].Role == "user" {
				out.Messages[len(out.Messages)-1].Content += "\n\n" + wm.Content
				continue
			}
			out.Messages = append(out.Messages, wm)
		}
	}
	if mode != ToolModeTextFallback {
		for _, tool := range req.Tools {
			params := tool.InputSchema
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			out.Tools = append(out.Tools, wireTool{
				Type:     "function",
				Function: wireFunction{Name: tool.Name, Description: tool.Description, Parameters: params},
			})
		}
		if req.NoToolCalls && len(req.Tools) > 0 {
			out.ToolChoice = "none"
		}
	}
	return out, nil
}

// hasLoweredToolHistory reports whether messages already contain Stage 2
// lowered tool history (<tool_call>...</tool_call> in an assistant text block
// or <tool_response>...</tool_response> in a user text block) without any
// remaining structured tool blocks. Stage 2 lowering (llm.LowerMessageToolBlocks)
// rewrites every llm.ToolCallBlock and llm.ToolResultBlock into text, so any
// remaining structured tool block proves the history is not pre-lowered.
func hasLoweredToolHistory(messages []llm.Message) bool {
	foundLoweredTag := false
	for _, msg := range messages {
		for _, block := range msg.Content {
			switch b := block.(type) {
			case llm.ToolCallBlock, llm.ToolResultBlock:
				return false
			case llm.TextBlock:
				switch msg.Role {
				case llm.RoleAssistant:
					if strings.Contains(b.Text, "<tool_call>") &&
						strings.Contains(b.Text, "</tool_call>") {
						foundLoweredTag = true
					}
				case llm.RoleUser:
					if strings.Contains(b.Text, "<tool_response>") &&
						strings.Contains(b.Text, "</tool_response>") {
						foundLoweredTag = true
					}
				}
			}
		}
	}
	return foundLoweredTag
}

// formatFallbackToolsPrompt renders compact, deterministic tool-calling
// instructions for models running in ToolModeTextFallback. Determinism keeps
// prompt prefix caching stable across turns on local engines.
func formatFallbackToolsPrompt(tools []llm.ToolSchema) string {
	var b strings.Builder
	b.WriteString("You may call tools by emitting one or more blocks in this exact format:\n")
	b.WriteString("<tool_call>\n")
	b.WriteString(`{"name": "<tool_name>", "arguments": {<json_arguments>}}`)
	b.WriteString("\n</tool_call>\n")
	b.WriteString("Tool results will be provided in user messages wrapped in <tool_response>...</tool_response> blocks.\n\nAvailable tools:")
	for _, tool := range tools {
		b.WriteString("\n- ")
		b.WriteString(tool.Name)
		if desc := strings.TrimSpace(tool.Description); desc != "" {
			b.WriteString(": ")
			b.WriteString(desc)
		}
		b.WriteString("\n  parameters: ")
		b.WriteString(compactSchemaJSON(tool.InputSchema))
	}
	return b.String()
}

func compactSchemaJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return `{"type":"object","properties":{}}`
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return strings.TrimSpace(string(raw))
}

// toWireMessages converts one neutral message, which may become several.
//
// The shapes genuinely differ here rather than merely being spelled
// differently: a neutral message can carry several tool results, and this API
// requires one message per result, each naming its call id. Flattening them
// into a single message would pair every result with the first call.
func toWireMessages(msg llm.Message, name string) ([]wireMessage, error) {
	return toWireMessagesWithErrorFormatter(msg, name, transport.FormatToolError)
}

func toWireMessagesWithErrorFormatter(msg llm.Message, name string, formatToolError func(string) string) ([]wireMessage, error) {
	var results []wireMessage
	primary := wireMessage{Role: string(msg.Role)}
	var text strings.Builder

	for _, block := range msg.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			if msg.Role == llm.RoleUser && text.Len() > 0 && b.Text != "" {
				text.WriteString("\n\n")
			}
			text.WriteString(b.Text)
		case llm.ReasoningBlock:
			// Reasoning is not replayable on this wire (see each provider's
			// ReplayableOn), and PrepareHistoryFor strips it before a request is
			// assembled. One arriving here means it was not stripped, and
			// sending it as text would silently change the prompt.
			return nil, errors.New("reasoning blocks are not replayable on this provider and must be stripped by PrepareHistoryFor")
		case llm.ImageBlock:
			return nil, errors.New("this adapter does not send images")
		case llm.ToolCallBlock:
			args := string(b.Arguments)
			if args == "" {
				args = "{}"
			}
			primary.ToolCalls = append(primary.ToolCalls, wireToolCall{
				ID: string(b.ID), Type: "function",
				Function: wireCallFunc{Name: b.Name, Arguments: args},
			})
		case llm.ToolResultBlock:
			var body strings.Builder
			for _, inner := range b.Content {
				if t, ok := inner.(llm.TextBlock); ok {
					body.WriteString(t.Text)
				} else {
					return nil, fmt.Errorf("this adapter cannot send non-text tool result content (%T)", inner)
				}
			}
			content := body.String()
			if b.IsError && formatToolError != nil {
				content = formatToolError(content)
			}
			results = append(results, wireMessage{
				Role: "tool", ToolCallID: string(b.ToolCallID), Content: content,
			})
		default:
			return nil, fmt.Errorf("cannot send a %s block", block.Kind())
		}
	}

	primary.Content = text.String()
	var out []wireMessage
	if primary.Content != "" || len(primary.ToolCalls) > 0 {
		out = append(out, primary)
	}
	out = append(out, results...)
	if len(out) == 0 {
		// An assistant turn that said nothing — the anthropic adapter settles a
		// text block that never received a delta as TextBlock{""} — has no
		// wire form here and is omitted, as the anthropic encoder omits it, so a
		// session can move between providers. A user message with nothing in it
		// is the caller's mistake and stays refused.
		if msg.Role == llm.RoleAssistant {
			return nil, nil
		}
		return nil, errors.New("message has no sendable content")
	}
	return out, nil
}
