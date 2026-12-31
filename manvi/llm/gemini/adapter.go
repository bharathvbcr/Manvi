package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// Adapter speaks the interactions API.
type Adapter struct {
	client *transport.Client
	// ThinkingLevel is sent as generation_config.thinking_level when a request
	// asks for reasoning. The request's Effort selects it; this is the fallback
	// for a model that reasons but was given no explicit level.
	DefaultThinkingLevel string
	// EnableCacheHints opts into emitting explicit prompt_cache_key and
	// cache_control fields on Interactions wire requests. Defaults to false so
	// unverified wire fields are never sent to live endpoints unless explicitly
	// enabled or declared by model capability (CachePointMinTokens > 0).
	EnableCacheHints bool
}

// New builds an adapter.
func New(baseURL string, resolve func() (credentials.Secret, error)) *Adapter {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client := transport.New(Name, baseURL, func() (http.Header, error) {
		secret, err := resolve()
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		// A bespoke header rather than an Authorization bearer. Copying the
		// bearer form from another adapter is the single easiest way to get
		// this wrong, and it fails as a 401 that looks like a bad key.
		key, err := secret.Reveal()
		if err != nil {
			return nil, err
		}
		h.Set(APIKeyHeader, key)
		return h, nil
	})
	return &Adapter{client: client}
}

// SetResponseHeaderTimeout sets how long a request may wait for response
// headers before it is abandoned and retried. Zero disables the bound; see
// transport.Client.ResponseHeaderTimeout.
func (a *Adapter) SetResponseHeaderTimeout(d time.Duration) { a.client.ResponseHeaderTimeout = d }

// Name identifies the adapter.
func (a *Adapter) Name() string { return Name }

// Capability describes a model this adapter serves.
func (a *Adapter) Capability(model string) (llm.Capability, bool) { return Capability(model) }

// PriceOf answers budget.Pricer.
func (a *Adapter) PriceOf(model string) (budget.Prices, bool) { return PriceOf(model) }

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

type wireRequest struct {
	Model             string       `json:"model"`
	Input             []wireInput  `json:"input"`
	SystemInstruction string       `json:"system_instruction,omitempty"`
	Tools             []wireTool   `json:"tools,omitempty"`
	GenerationConfig  *wireGenConf `json:"generation_config,omitempty"`
	PromptCacheKey    string       `json:"prompt_cache_key,omitempty"`
	CacheControl      *wireCache   `json:"cache_control,omitempty"`
	// Store is always sent explicitly rather than left to the API's default.
	// See StoreInteractions for why it says what it says, and note what is
	// absent here: there is no previous_interaction_id field, so no request
	// this adapter builds can resume an earlier interaction. That absence is
	// what keeps the session log the complete record of what the model saw.
	Store  bool `json:"store"`
	Stream bool `json:"stream"`
}

type wireCache struct {
	Type         string `json:"type"`
	PrefixBlocks int    `json:"prefix_blocks,omitempty"`
}

type wireGenConf struct {
	ThinkingLevel   string `json:"thinking_level,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
}

type wireTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type wireInput struct {
	// Raw carries a complete provider-owned step without reinterpreting it.
	Raw     json.RawMessage `json:"-"`
	Type    string          `json:"type"`
	Content []wireContent   `json:"content,omitempty"`

	// function_call. The call's own identifier is `id` here.
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	ID        string          `json:"id,omitempty"`

	// Signature authorises replaying a function_call. Without it the call is
	// refused; with it the model can see what it already did.
	Signature string `json:"signature,omitempty"`

	// function_result. The field naming is deliberately asymmetric with
	// function_call above and that asymmetry is the API's, not a slip: a call
	// carries its own `id`, and a result references that call through
	// `call_id`. Sending `id` on a result is rejected outright —
	//
	//	http 400: Unknown parameter 'id' at 'input[2]'
	//
	// — which fails the *second* step of any turn that called a tool, while a
	// single-step probe passes. That is why this went unnoticed: the shape is
	// only reachable once history contains a completed tool call.
	CallID string          `json:"call_id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

type wireContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	Data     []byte `json:"data,omitempty"`
}

func (w wireInput) MarshalJSON() ([]byte, error) {
	if len(w.Raw) > 0 {
		return w.Raw, nil
	}
	type plain wireInput
	return json.Marshal(plain(w))
}

// Input item type discriminators.
const (
	InputUser        = "user_input"
	InputModelOutput = "model_output"
)

// Stream begins a model call.
func (a *Adapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	if err := ValidateRequest(req); err != nil {
		return nil, err
	}
	body, err := a.buildRequest(req)
	if err != nil {
		return nil, err
	}
	// PostStream rather than Post, because a 200 from this endpoint is not yet
	// a success: an overloaded model and some transient backend faults are
	// reported as an `event: error` frame inside an otherwise healthy stream.
	stream, err := a.client.PostStream(ctx, InteractionsPath+"?"+StreamQuery, body, func(resp *http.Response) (transport.StreamAccepted, *transport.Error) {
		return preflight(resp)
	})
	if err != nil {
		return nil, err
	}
	s := newStream(stream, req.Model, req.MaxTokens)
	s.ctx = ctx
	s.sse.WithContext(ctx)
	return s, nil
}

func (a *Adapter) buildRequest(req llm.Request) (*wireRequest, error) {
	out := &wireRequest{
		Model:             req.Model,
		SystemInstruction: req.System,
		Store:             StoreInteractions,
		Stream:            true,
	}
	level := req.Effort
	if level == "" {
		level = a.DefaultThinkingLevel
	}
	if level != "" || req.MaxTokens > 0 {
		out.GenerationConfig = &wireGenConf{ThinkingLevel: level, MaxOutputTokens: req.MaxTokens}
	}
	if !req.OneShot && a.cacheHintsEnabled(req.Model) {
		if req.PromptCacheKey != "" {
			out.PromptCacheKey = req.PromptCacheKey
		}
		if req.CachePrefixBlocks > 0 {
			out.CacheControl = &wireCache{
				Type:         "ephemeral",
				PrefixBlocks: req.CachePrefixBlocks,
			}
		}
	}
	for _, tool := range req.Tools {
		out.Tools = append(out.Tools, wireTool{
			Type: TypeFunction, Name: tool.Name,
			Description: tool.Description, Parameters: tool.InputSchema,
		})
	}

	// Two passes, because what one message may send depends on what the rest of
	// the history contains. See historyShape for the two rules and how they
	// were established.
	shape := historyShape(req.Messages)
	for i, msg := range req.Messages {
		if msg.Provenance != nil && len(msg.Provenance.ReplayState) > 0 && (msg.Provenance.Provider != Name || msg.Provenance.Model != req.Model) {
			return nil, fmt.Errorf("gemini: message %d carries replay state owned by a different provider or model; prepare history before dispatch", i)
		}
		items, err := toWireInputShaped(msg, shape)
		if err != nil {
			return nil, fmt.Errorf("gemini: message %d: %w", i, err)
		}
		out.Input = append(out.Input, items...)
	}
	if len(out.Input) == 0 {
		return nil, errors.New("gemini: every message was dropped; there is nothing to send")
	}
	return out, nil
}

func (a *Adapter) cacheHintsEnabled(model string) bool {
	if a.EnableCacheHints {
		return true
	}
	cap, ok := Capability(model)
	return ok && cap.CachePointMinTokens > 0
}

// historyShape is what one pass over the conversation has to know before any of
// it can be encoded.
//
// Both fields exist because this wire refuses shapes that look obviously
// reasonable, and the refusals are vague enough ("Invalid input received.",
// "Request contains an invalid argument.") that they have to be established by
// experiment rather than read off the error. Measured against the live endpoint
// on 2026-08-19, each cell repeated until it was stable:
//
//	user + function_call + function_result            0/3 accepted
//	user + function_result (no name)                  0/3
//	user + function_result (with name)                3/3
//	user + model_output + function_result             0/2
//	user + function_result + model_output             0/2
//	user + function_result + function_result          2/2
//	user + model_output + user   (no results at all)  3/3
//
// So: a function_call is never replayed as an input item — the result carries
// the call's id and its name, and that is the whole of what goes back — and a
// conversation that contains any tool result may not carry model_output at all,
// anywhere in the input, before or after.
//
// The second rule is a real loss and is worth naming: on a turn that has used a
// tool, the model does not get its own earlier prose back. Nothing can be done
// about that from this side, and it is better than the alternative the harness
// had, which was every such request refused outright.
type historyShapeInfo struct {
	// hasToolResults reports whether any tool result is being sent, which is
	// what makes model_output unsendable.
	hasToolResults bool
	// callNames maps a tool call's id to the function it named, because the
	// result has to carry that name and llm.ToolResultBlock does not hold one.
	callNames map[llm.CallID]string
}

func historyShape(messages []llm.Message) historyShapeInfo {
	shape := historyShapeInfo{callNames: map[llm.CallID]string{}}
	for _, msg := range messages {
		for _, block := range msg.Content {
			switch b := block.(type) {
			case llm.ToolCallBlock:
				shape.callNames[b.ID] = b.Name
			case llm.ToolResultBlock:
				shape.hasToolResults = true
			}
		}
	}
	return shape
}

func toWireInputShaped(msg llm.Message, shape historyShapeInfo) ([]wireInput, error) {
	if msg.Role == llm.RoleSystem {
		return nil, errors.New("system content belongs in Request.System, not in Messages")
	}
	if msg.Role == llm.RoleAssistant && msg.Provenance != nil && len(msg.Provenance.ReplayState) > 0 {
		var state replayState
		if err := json.Unmarshal(msg.Provenance.ReplayState, &state); err != nil {
			return nil, fmt.Errorf("invalid continuation: %w", err)
		}
		if state.Version != 0 {
			if state.Version != 2 || len(state.Steps) == 0 {
				return nil, errors.New("unsupported or empty continuation state")
			}
			if err := validateContinuation(msg, state.Steps); err != nil {
				return nil, err
			}
			items := make([]wireInput, 0, len(state.Steps))
			for _, raw := range state.Steps {
				items = append(items, wireInput{Raw: raw})
			}
			return items, nil
		}
	}
	itemType := InputUser
	if msg.Role == llm.RoleAssistant {
		itemType = InputModelOutput
	}

	var out []wireInput
	primary := wireInput{Type: itemType}
	for _, block := range msg.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			primary.Content = append(primary.Content, wireContent{Type: DeltaText, Text: b.Text})
		case llm.ReasoningBlock:
			// Dropped, and it used to be an error.
			//
			// The refusal made sense while nothing about an assistant turn was
			// replayable: PrepareHistoryFor stripped the whole message, so a
			// reasoning block arriving here meant something upstream had gone
			// wrong. Now the message is kept — it carries the call signatures
			// that let a tool call be replayed at all — and the reasoning
			// travels with it as far as this encoder, which still has nowhere
			// to put it. This wire has no input field for thought text, and
			// sending it as ordinary text would put the model's private
			// reasoning into the prompt as if it had said it aloud.
			//
			// Nothing is lost that could have been sent. The live stream
			// delivers no reasoning text in the first place: a thinking step
			// carries only its signature, and that is preserved.
			continue
		case llm.ToolCallBlock:
			// Replayed, and only with its signature. A call sent back without
			// one is refused outright, so an unsigned call is dropped rather
			// than sent — the turn then continues from the results alone, which
			// is degraded but works, instead of failing the request entirely.
			signature := signatureFor(msg, b.ID)
			if signature == "" {
				continue
			}
			args := b.Arguments
			if len(args) == 0 {
				args = json.RawMessage("{}")
			}
			out = append(out, wireInput{
				Type: TypeFunctionCall, Name: b.Name, Arguments: args,
				ID: wireCallID(b.ID), Signature: signature,
			})
		case llm.ToolResultBlock:
			var content []wireContent
			for _, inner := range b.Content {
				c, err := inputContent(inner)
				if err != nil {
					return nil, err
				}
				content = append(content, c)
			}
			// Merge neighboring text for legacy consumers; image order is retained.
			var merged []wireContent
			for _, c := range content {
				if c.Type == DeltaText && len(merged) > 0 && merged[len(merged)-1].Type == DeltaText {
					merged[len(merged)-1].Text += c.Text
				} else {
					merged = append(merged, c)
				}
			}
			if b.IsError {
				// Carried in the text because no documented example puts an
				// is_error field on this wire, and an unknown parameter here is
				// not a degraded result — it is a refusal of the whole request.
				// The wire text is the prefix followed by the result text,
				// unchanged from before the prefix was centralized.
				if len(merged) > 0 && merged[0].Type == DeltaText {
					merged[0].Text = transport.ToolErrorPrefix + merged[0].Text
				} else {
					merged = append([]wireContent{{Type: DeltaText, Text: transport.ToolErrorPrefix}}, merged...)
				}
			}
			encoded, err := json.Marshal(merged)
			if err != nil {
				return nil, err
			}
			// name is required, and llm.ToolResultBlock does not carry one, so
			// it comes from the call this result answers. A result whose call is
			// not in the history cannot name its function and would be refused;
			// saying so here beats a vague refusal from the server.
			name, ok := shape.callNames[b.ToolCallID]
			if !ok {
				return nil, fmt.Errorf(
					"tool result %q answers a call that is not in this history, so its function "+
						"cannot be named; this wire requires the name on every result", b.ToolCallID)
			}
			out = append(out, wireInput{
				Type: TypeFunctionResult, CallID: wireCallID(b.ToolCallID), Name: name, Result: encoded,
			})
		case llm.ImageBlock:
			c, err := inputContent(b)
			if err != nil {
				return nil, err
			}
			primary.Content = append(primary.Content, c)
		default:
			return nil, fmt.Errorf("cannot send a %s block", block.Kind())
		}
	}

	var items []wireInput
	if len(primary.Content) > 0 {
		// An assistant turn's prose is dropped from a conversation that carries
		// tool results, because this wire refuses model_output alongside them.
		// A user turn is never dropped: it is the instruction, and a request
		// missing it is a different request.
		if itemType != InputModelOutput || !shape.hasToolResults {
			items = append(items, primary)
		}
	}
	items = append(items, out...)
	// No error on an empty result any more. An assistant turn that held only a
	// tool call, or only prose that this history cannot carry, legitimately
	// contributes nothing — and refusing the whole request over it would fail
	// every turn that used a tool. buildRequest checks that something survived.
	return items, nil
}

type stream struct {
	ctx          context.Context
	continuation continuation
	sse          *transport.SSE
	model        string
	// maxTokensApplied is the output bound this request carried, carried back
	// so a caller can tell a response that ran to its budget from one the
	// server merely labelled a normal stop. See llm.Response.MaxTokensApplied.
	maxTokensApplied int

	text      strings.Builder
	reasoning strings.Builder
	// order preserves the sequence tool calls were opened in, so the settled
	// message lists them the way the model produced them rather than in map
	// iteration order.
	order []*callAccumulator

	usage      llm.Usage
	stopReason llm.StopReason
	// completed is set by interaction.completed, the event that carries the
	// interaction's final status and usage. With the `done` event it is one of
	// the two ways this wire says a stream is whole.
	completed bool
	done      bool
	failure   error

	// pending holds chunks a frame produced beyond the one apply returns. A
	// step.delta can carry several content parts and Next yields one chunk per
	// call, so the rest wait here and are drained, in order, before another
	// frame is read.
	pending []llm.Chunk
	// closed is set by Close; Next yields nothing after it.
	closed bool

	nextIndex int
	textIndex int
	reasonIdx int

	// stepKinds and calls are keyed by the stream's own step index, because a
	// step.delta on the live wire carries nothing but that index and a payload.
	// Without them a delta cannot be attributed to anything.
	stepKinds map[int]string
	calls     map[int]*callAccumulator
	// lastSignature is the most recent thought signature seen on this stream.
	// A thinking step precedes the call it produced, so this is set by the time
	// the call opens.
	lastSignature string

	// decodeTwice sends every frame down the two-decode path, skipping the
	// single pass entirely, which is the path frames the single pass refuses
	// still take. Only tests set it: the equivalence test holds the single
	// pass to what that path produces, and the benchmark measures one against
	// the other.
	decodeTwice bool
}

type callAccumulator struct {
	id    string
	name  string
	args  strings.Builder
	block int
	// signature is the thought signature that preceded this call.
	//
	// It is the credential that makes the call replayable. A function_call sent
	// back without one is refused -- "Request contains an invalid argument." --
	// and with one it is accepted, which is the difference between a model that
	// can see what it already did and one that cannot.
	signature string
	// sealed marks a call the stream has said is complete, via the step.stop
	// event that frames it.
	//
	// The event was being discarded, and discarding it left the accumulator
	// with no notion of a finished call: callFor matches on id, so a second
	// call arriving under an id already used appended its arguments to the
	// first one's. Two well-formed calls became one whose arguments were two
	// JSON objects run together, and the turn died reporting them as
	// "incomplete" — a diagnosis that sends the reader to look for a truncated
	// stream that never happened.
	//
	// A server has no obligation to make ids unique across a stream, and this
	// decoder has no way to make it. What it can do is stop treating "same id"
	// as "same call" once the stream has framed the first one as over.
	sealed bool
}

// maxTokensApplied is req.MaxTokens verbatim: this adapter emits
// max_output_tokens only when the caller set one, so zero here is not a
// missing number, it is an unbounded request.
func newStream(body io.ReadCloser, model string, maxTokensApplied int) *stream {
	return &stream{
		ctx:       context.Background(),
		sse:       transport.NewSSEWithStall(body, DoneSentinel, transport.DefaultHostedStallTimeout, nil),
		model:     model,
		textIndex: -1,
		reasonIdx: -1,
		stepKinds: map[int]string{},
		calls:     map[int]*callAccumulator{},

		maxTokensApplied: maxTokensApplied,
	}
}

type wireEvent struct {
	EventType string `json:"event_type"`
	// Index identifies which step a frame belongs to. A step.delta carries no
	// step object at all -- only this index and a delta -- so without it a
	// delta cannot be attributed to the call or the message it continues.
	Index int `json:"index"`
	// Delta is the live stream's payload for step.delta. The documented shape
	// puts content blocks inside `step`; the wire puts them here.
	Delta *wireEventDelta `json:"delta"`
	Step  *wireEventStep  `json:"step"`
	// Interaction is the interaction object on interaction.* frames.
	Interaction *wireEventInteraction `json:"interaction"`
	// Error carries both `status` and `code` because this wire uses whichever
	// it feels like and a reader of one alone gets nothing. preflight decodes
	// both already (see errorInFrame, whose comment records that reading only
	// `status` "reported an empty parenthesis where the reason belonged"); the
	// fix landed there and not here, so an in-stream error frame carrying only
	// `code` still reached the operator as "...try again later. ()".
	Error *wireEventError `json:"error"`
	// Status is the interaction status on an interaction.status_update frame,
	// where it sits at the top level rather than inside `interaction`. Decoding
	// it from the wrong place is how a terminal status arrives as a zero value
	// and the turn ends with StopOther for no visible reason.
	Status string `json:"status"`
}

// The pieces of wireEvent are aliases of unnamed struct types, not named
// types, and that is load-bearing. A frame that fails to decode is reported
// with encoding/json's own message, which spells out the Go type it could not
// fill; naming these types would change the text of every such error, and
// these were unnamed when that text was established. wireFrame shares them so
// the single-decode path fills exactly the fields this struct does.
type (
	wireEventDelta = struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thought   string          `json:"thought"`
		Arguments json.RawMessage `json:"arguments"`
		Signature string          `json:"signature"`
	}
	wireEventStep = struct {
		Type      string          `json:"type"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Content   []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Thought string `json:"thought"`
		} `json:"content"`
	}
	wireEventUsage = struct {
		TotalInputTokens  int `json:"total_input_tokens"`
		TotalOutputTokens int `json:"total_output_tokens"`
		ThoughtTokens     int `json:"total_thought_tokens"`
		// TotalCachedTokens is the Interactions API field (aistudio.google.com/api-reference/interactions-api,
		// read 2026-11-09). generateContent's cached_content_token_count is not read: no
		// recorded fixture or response in this repository carries it, and this API does not
		// document it.
		TotalCachedTokens int `json:"total_cached_tokens,omitempty"`
	}
	wireEventInteraction = struct {
		Status string          `json:"status"`
		Usage  *wireEventUsage `json:"usage"`
	}
	wireEventError = struct {
		Message string `json:"message"`
		Status  string `json:"status"`
		Code    string `json:"code"`
	}
)

// wireFrame decodes a frame once into everything both of its readers need:
// the wireEvent the decoder applies, and the continuationEnvelope the
// continuation retains.
//
// Each frame used to be decoded twice, once into each, and the second pass
// re-read every byte of every text delta — nearly every frame of a response —
// for nothing but its index. The two readers disagree on three keys, and each
// of those gets a type that fills both readings from one pass:
//
//   - index is an int to the decoder and an *int to the continuation, which
//     must tell an absent or null index from zero. See frameIndex.
//   - step is a typed struct to the decoder and a field map to the
//     continuation, whose raw values are replayed to the provider byte for
//     byte. See frameStep.
//   - interaction carries status and usage for the decoder and steps for the
//     continuation; the union below holds all three.
//
// Every other key has the same type here as in wireEvent. The contract is
// narrow: when this decodes without error, the wireEvent and envelope it
// yields are exactly what the two separate decodes would have produced. When
// it fails, nothing is concluded from it — decodeFrame reports that, and the
// caller takes the two-decode path, so a malformed frame is refused with
// precisely the error and at precisely the point it always was.
type wireFrame struct {
	EventType   string            `json:"event_type"`
	Index       frameIndex        `json:"index"`
	Delta       *wireEventDelta   `json:"delta"`
	Step        frameStep         `json:"step"`
	Interaction *frameInteraction `json:"interaction"`
	Error       *wireEventError   `json:"error"`
	Status      string            `json:"status"`
}

type frameInteraction struct {
	Status string            `json:"status"`
	Usage  *wireEventUsage   `json:"usage"`
	Steps  []json.RawMessage `json:"steps"`
}

// frameIndex holds both readings of `index`.
//
// value follows an int field: a number sets it and null leaves it alone.
// present follows an *int field: a number makes it non-nil and null makes it
// nil again. The two differ only for a frame that repeats the key with a null
// after a number, and keeping both is what makes even that frame decode as it
// did.
type frameIndex struct {
	value   int
	present bool
}

func (i *frameIndex) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		i.present = false
		return nil
	}
	// encoding/json has already checked b is one well-formed value. An int
	// field accepts it only if it is a number token that ParseInt reads in
	// full and that fits an int — exactly this — and refuses a string, bool,
	// object or array. Anything refused here sends the frame down the
	// two-decode path, which reports it in json's own words.
	if b[0] != '-' && (b[0] < '0' || b[0] > '9') {
		return errors.New("gemini: index is not a number")
	}
	n, err := strconv.ParseInt(string(b), 10, strconv.IntSize)
	if err != nil {
		return err
	}
	i.value, i.present = int(n), true
	return nil
}

// frameStep holds both readings of `step`: the typed struct the decoder
// switches on, and the field map the continuation keeps.
//
// The step object is the one thing still decoded twice, because its two
// readings genuinely differ — json matches struct fields case-insensitively
// and keeps the last duplicate, which a map cannot reproduce. It appears on
// two frames per step and on the documented delta form, not on the live
// wire's text deltas, which carry no step at all.
//
// Both decodes run on the bytes encoding/json hands over, which are the
// frame's own bytes for this value, so every retained field is the same
// slice of the wire the separate decode retained.
type frameStep struct {
	typed  *wireEventStep
	fields map[string]json.RawMessage
}

func (s *frameStep) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		// Null clears a pointer and a map alike.
		s.typed, s.fields = nil, nil
		return nil
	}
	// A repeated key decodes into what the first occurrence left, for the
	// struct and the map alike, so both are reused rather than replaced.
	if s.typed == nil {
		s.typed = new(wireEventStep)
	}
	if err := json.Unmarshal(b, s.typed); err != nil {
		return err
	}
	return json.Unmarshal(b, &s.fields)
}

// decodeFrame decodes one frame in a single pass. ok is false when that pass
// refused the frame, in which case nothing it produced may be used and the
// caller must decode the frame the two-pass way.
func decodeFrame(data []byte) (ev wireEvent, env continuationEnvelope, ok bool) {
	var f wireFrame
	if err := json.Unmarshal(data, &f); err != nil {
		return wireEvent{}, continuationEnvelope{}, false
	}
	ev = wireEvent{
		EventType: f.EventType,
		Index:     f.Index.value,
		Delta:     f.Delta,
		Step:      f.Step.typed,
		Error:     f.Error,
		Status:    f.Status,
	}
	env.Step = f.Step.fields
	if f.Index.present {
		index := f.Index.value
		env.Index = &index
	}
	if f.Interaction != nil {
		ev.Interaction = &wireEventInteraction{Status: f.Interaction.Status, Usage: f.Interaction.Usage}
		env.Interaction = &continuationSnapshot{Steps: f.Interaction.Steps}
	}
	return ev, env, true
}

func (s *stream) Next() (llm.Chunk, error) {
	for {
		if err := s.ctx.Err(); err != nil {
			return llm.Chunk{}, err
		}
		if s.closed {
			return llm.Chunk{}, errStreamClosed
		}
		// Queued chunks drain before the failure check, deliberately and only
		// for one failure: the byte-limit refusal below is set rather than
		// returned so a chunk its frame produced still reaches the caller first.
		// Every other failure clears the queue where it is set (see fail), so
		// once Next has returned an error it never yields another chunk, and
		// Close clears it too.
		if len(s.pending) > 0 {
			chunk := s.pending[0]
			s.pending = s.pending[1:]
			return chunk, nil
		}
		if s.failure != nil {
			return llm.Chunk{}, s.failure
		}
		event, err := s.sse.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				s.done = true
				// A connection that closes before interaction.completed or
				// done is a truncated interaction, not a finished one: its
				// content is a prefix and its usage was never reported.
				if !s.completed && !s.sse.Terminated() {
					s.failure = transport.TruncatedStream(Name, "interaction.completed")
					return llm.Chunk{}, s.failure
				}
			} else {
				// A stream that died mid-flight settles as that failure, so
				// Response reports the server's silence instead of blaming
				// the caller for exhausting nothing.
				s.failure = err
			}
			return llm.Chunk{}, err
		}

		if event.Name == EventDone || string(bytes.TrimSpace(event.Data)) == DoneSentinel {
			s.done = true
			return llm.Chunk{}, io.EOF
		}

		// One decode serves the decoder and the continuation both. A frame
		// that single pass refuses is decoded the way it always was, twice,
		// so it fails with the same error at the same point; see wireFrame.
		var ev wireEvent
		var envelope continuationEnvelope
		single := false
		if !s.decodeTwice {
			ev, envelope, single = decodeFrame(event.Data)
		}
		if !single {
			if err := json.Unmarshal(event.Data, &ev); err != nil {
				s.failure = fmt.Errorf("gemini: undecodable %s event: %w", event.Name, err)
				return llm.Chunk{}, s.failure
			}
		}
		// The type travels twice — in the SSE event name and in the payload —
		// and they must agree. Believing one over the other when they differ is
		// how a decoder silently misroutes content.
		kind := ev.EventType
		if event.Name != "" {
			if kind != "" && kind != event.Name {
				s.failure = fmt.Errorf("gemini: event name %q disagrees with payload event_type %q",
					event.Name, kind)
				return llm.Chunk{}, s.failure
			}
			kind = event.Name
		}

		chunk, emit, err := s.apply(kind, ev)
		if err != nil {
			return llm.Chunk{}, s.fail(err)
		}
		if !single {
			err = s.continuation.observe(kind, event.Data, ev, s.calls)
		} else {
			err = s.continuation.observeEnvelope(kind, &envelope, ev, s.calls)
		}
		if err != nil {
			// apply may already have queued this frame's later parts; a frame
			// the continuation refuses contributes nothing.
			return llm.Chunk{}, s.fail(err)
		}
		// Checked once per event rather than per write, and by setting the
		// failure rather than returning it, so a chunk this frame produced
		// still reaches the caller before the refusal does.
		if over := s.decodedBytes(); over > maxDecodedResponseBytes && s.failure == nil {
			s.failure = fmt.Errorf(
				"gemini: the response exceeded the %d-byte decode limit (%d bytes and still arriving); "+
					"the server is generating past any max_tokens it was given",
				maxDecodedResponseBytes, over)
		}
		if emit {
			return chunk, nil
		}
	}
}

// maxDecodedResponseBytes bounds how much of one response this stream will
// hold across all accumulators. The stall watchdog bounds silence, not volume.
//
// It is transport.MaxDecodedResponseBytes rather than a local copy of the same
// literal. Three adapters each declaring the number independently is how they
// came to disagree about what it counted; see decodedBytes.
const maxDecodedResponseBytes = transport.MaxDecodedResponseBytes

// decodedBytes is everything this stream is holding from the response so far.
//
// Two things were missing, and both were bytes this stream keeps for the life
// of the response.
//
// Thought signatures. applyStep copies s.lastSignature into every call
// accumulator and signatures() hands them back as replay state, so they are
// retained and they reach the session log — but they were not counted, while
// the sibling anthropic decoder counted exactly the same field. Measured:
// 19.5 MiB of signature bytes retained with this function returning 0 and the
// 4MiB cap never firing. Two decoders bounding one thing must agree on what the
// thing is, or "exceeded the decode limit" means something different per
// provider.
//
// The accumulators themselves. Each is charged
// transport.RetainedAccumulatorBytes for the fixed cost of existing, so a
// runaway that opens calls carrying no arguments trips the same ceiling as one
// that sends content.
//
// It walks s.order rather than s.calls: order holds every accumulator this
// stream has opened, while calls only holds those a step index has been
// registered against, and an uncounted accumulator is the whole defect.
func (s *stream) decodedBytes() int {
	total := s.text.Len() + s.reasoning.Len() + len(s.lastSignature) + s.continuation.bytes
	for _, acc := range s.order {
		if acc == nil {
			continue
		}
		total += transport.RetainedAccumulatorBytes +
			acc.args.Len() + len(acc.signature) + len(acc.id) + len(acc.name)
	}
	return total
}

func (s *stream) apply(kind string, ev wireEvent) (llm.Chunk, bool, error) {
	if ev.Error != nil {
		// status first, code as the fallback, and the parenthesis omitted
		// entirely when neither is set — the same order errorInFrame uses, so
		// the preflight scan and the decoder describe one failure identically.
		// An empty "()" is not a reason; it is a reader that looked in the
		// wrong field and printed the hole.
		reason := ev.Error.Status
		if reason == "" {
			reason = ev.Error.Code
		}
		if reason == "" {
			return llm.Chunk{}, false, fmt.Errorf("gemini: stream error: %s", ev.Error.Message)
		}
		return llm.Chunk{}, false, fmt.Errorf("gemini: stream error: %s (%s)",
			ev.Error.Message, reason)
	}

	switch kind {
	case EventInteractionCompleted:
		s.completed = true
		if ev.Interaction != nil {
			// Usage first: a failed or cancelled interaction was still billed,
			// and UsageSoFar must report what it consumed.
			if u := ev.Interaction.Usage; u != nil {
				s.usage.InputTokens = u.TotalInputTokens
				s.usage.OutputTokens = u.TotalOutputTokens
				s.usage.ReasoningTokens = u.ThoughtTokens
				s.usage.CacheReadTokens = u.TotalCachedTokens
			}
			if err := failedStatus(ev.Interaction.Status); err != nil {
				return llm.Chunk{}, false, err
			}
			s.stopReason = mapStatus(ev.Interaction.Status)
		}
		return llm.Chunk{}, false, nil

	case EventInteractionStatusUpdate:
		// Progress frames, sent repeatedly while the model works. They carry no
		// content, but they do carry a status, and a terminal one here has to
		// be believed: ignoring the frame entirely would discard the only
		// notice on a stream that reports its ending this way. A non-terminal
		// status is left alone so an in_progress frame cannot overwrite a
		// stop reason already settled by a completion frame.
		if err := failedStatus(ev.Status); err != nil {
			return llm.Chunk{}, false, err
		}
		if stop := mapStatus(ev.Status); stop != llm.StopOther {
			s.stopReason = stop
		}
		return llm.Chunk{}, false, nil

	case EventInteractionNeedsInput:
		// The model is waiting on a tool result. That is the tool-use stop
		// reason in neutral terms, and the loop branches on it.
		s.stopReason = llm.StopToolUse
		return llm.Chunk{}, false, nil

	case EventStepStop:
		// The frame that says a call is complete. Nothing is emitted — the
		// arguments already went out as deltas — but the accumulator is closed
		// so a later step carrying the same id starts a new call instead of
		// appending to this one.
		if ev.Step != nil && ev.Step.Type == TypeFunctionCall {
			s.seal(ev.Step.ID, ev.Step.Name)
		} else if acc := s.calls[ev.Index]; acc != nil {
			acc.sealed = true
		}
		return llm.Chunk{}, false, nil

	case EventStepStart:
		if ev.Step == nil {
			return llm.Chunk{}, false, nil
		}
		// The step's own type tells every later delta at this index what it is
		// continuing, because the deltas themselves do not say.
		s.stepKinds[ev.Index] = ev.Step.Type
		return s.applyStep(ev)

	case EventStepDelta:
		// Two shapes. The live stream sends `delta` beside an `index`; the
		// documented form nests content inside `step`. Whichever arrived is
		// decoded, and neither is preferred over the other -- a frame carries
		// one or the other, never both.
		if ev.Delta != nil {
			return s.applyDelta(ev)
		}
		if ev.Step == nil {
			return llm.Chunk{}, false, nil
		}
		return s.applyStep(ev)

	default:
		// interaction.created, interaction.in_progress, and any event added
		// later carry nothing this decoder needs.
		return llm.Chunk{}, false, nil
	}
}

// applyDelta decodes the live stream's step.delta shape: an index naming the
// step, and a delta whose own type says what it carries.
//
// The adapter previously decoded only the documented shape -- content blocks
// nested inside `step` -- and the live wire sends none. The consequence was not
// a degraded answer but no answer at all: model text arrives exclusively as
// `delta.text`, so every turn settled with an empty message and the harness
// reported "the turn ended without an answer". Tool calls appeared to work only
// because step.start names the function; their arguments arrive here too, and
// were being dropped, so every call was dispatched with `{}`.
func (s *stream) applyDelta(ev wireEvent) (llm.Chunk, bool, error) {
	d := ev.Delta
	switch d.Type {
	case DeltaText:
		if d.Text == "" {
			return llm.Chunk{}, false, nil
		}
		if s.textIndex < 0 {
			s.textIndex = s.nextIndex
			s.nextIndex++
		}
		s.text.WriteString(d.Text)
		return llm.Chunk{Kind: llm.ChunkText, BlockIndex: s.textIndex, Text: d.Text}, true, nil

	case DeltaThought:
		thought := d.Thought
		if thought == "" {
			thought = d.Text
		}
		if thought == "" {
			return llm.Chunk{}, false, nil
		}
		if s.reasonIdx < 0 {
			s.reasonIdx = s.nextIndex
			s.nextIndex++
		}
		s.reasoning.WriteString(thought)
		return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: s.reasonIdx, Text: thought}, true, nil

	case DeltaThoughtSignature:
		// Kept, not dropped, and kept out of the transcript.
		//
		// It is opaque and it is not reasoning text, so it is never stored as a
		// reasoning block -- that would put base64 in the transcript and in
		// every later prompt. But it is exactly what makes the call that
		// follows replayable, and discarding it cost more than it looked like:
		// without it the adapter could not send a function_call back at all, so
		// the model was asked to continue from a list of results for calls it
		// could not see. Measured live, that produced runs of responses with no
		// content whatsoever once a few results had accumulated.
		if d.Signature != "" {
			s.lastSignature = d.Signature
		}
		return llm.Chunk{}, false, nil

	case DeltaArgumentsDelta, DeltaArguments:
		acc := s.callAt(ev.Index)
		if acc == nil {
			// A delta for a step that never opened. Dropping it silently would
			// dispatch a call with missing arguments, which is the failure this
			// function exists to remove.
			return llm.Chunk{}, false, fmt.Errorf(
				"gemini: arguments arrived for step %d, which no step.start opened", ev.Index)
		}
		if acc.sealed {
			return llm.Chunk{}, false, fmt.Errorf("gemini: arguments arrived after step %d stopped", ev.Index)
		}
		fragment, err := argumentFragment(d.Arguments)
		if err != nil {
			return llm.Chunk{}, false, fmt.Errorf(
				"gemini: tool call %q sent arguments this decoder cannot read: %w", acc.name, err)
		}
		if fragment == "" {
			return llm.Chunk{}, false, nil
		}
		acc.args.WriteString(fragment)
		return llm.Chunk{
			Kind: llm.ChunkToolCallDelta, BlockIndex: acc.block,
			ToolCallID: llm.CallID(acc.id), ToolName: acc.name,
			ArgumentsRaw: fragment,
		}, true, nil
	}
	return llm.Chunk{}, false, nil
}

// callAt returns the accumulator for a step index, if that step is a call.
func (s *stream) callAt(index int) *callAccumulator {
	return s.calls[index]
}

func (s *stream) applyStep(ev wireEvent) (llm.Chunk, bool, error) {
	step := ev.Step
	switch step.Type {
	case TypeFunctionCall:
		acc := s.callFor(step.ID, step.Name)
		// Registered under the stream's step index as well, because every later
		// delta for this call names only that index.
		s.calls[ev.Index] = acc
		if acc.signature == "" {
			acc.signature = s.lastSignature
		}
		// step.start opens a call with `"arguments": {}` on the live wire --
		// a placeholder, not an empty argument list. Writing it would put `{}`
		// in front of the real arguments that follow as deltas and make the
		// concatenation unreadable; on a call that genuinely takes none, the
		// empty object is supplied at settle time anyway.
		if ev.EventType == EventStepStart && isEmptyObject(step.Arguments) {
			return llm.Chunk{
				Kind: llm.ChunkToolCallStart, BlockIndex: acc.block,
				ToolCallID: llm.CallID(acc.id), ToolName: acc.name,
			}, true, nil
		}
		if len(step.Arguments) > 0 {
			fragment, err := argumentFragment(step.Arguments)
			if err != nil {
				return llm.Chunk{}, false, fmt.Errorf(
					"gemini: tool call %q sent arguments this decoder cannot read: %w", acc.name, err)
			}
			acc.args.WriteString(fragment)
			return llm.Chunk{
				Kind: llm.ChunkToolCallDelta, BlockIndex: acc.block,
				ToolCallID: llm.CallID(acc.id), ToolName: acc.name,
				ArgumentsRaw: fragment,
			}, true, nil
		}
		return llm.Chunk{
			Kind: llm.ChunkToolCallStart, BlockIndex: acc.block,
			ToolCallID: llm.CallID(acc.id), ToolName: acc.name,
		}, true, nil

	default:
		// Every part, not the first: a step's content is an array and the parts
		// after the first were being dropped, from the message and, because the
		// continuation reads them all, into a refusal at Response. The first
		// chunk is returned and the rest queued on s.pending.
		var chunks []llm.Chunk
		for _, content := range step.Content {
			switch content.Type {
			case DeltaText:
				if content.Text == "" {
					continue
				}
				if s.textIndex < 0 {
					s.textIndex = s.nextIndex
					s.nextIndex++
				}
				s.text.WriteString(content.Text)
				chunks = append(chunks, llm.Chunk{Kind: llm.ChunkText, BlockIndex: s.textIndex, Text: content.Text})
			case DeltaThought:
				thought := content.Thought
				if thought == "" {
					thought = content.Text
				}
				if thought == "" {
					continue
				}
				if s.reasonIdx < 0 {
					s.reasonIdx = s.nextIndex
					s.nextIndex++
				}
				s.reasoning.WriteString(thought)
				chunks = append(chunks, llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: s.reasonIdx, Text: thought})
			}
		}
		if len(chunks) == 0 {
			return llm.Chunk{}, false, nil
		}
		s.pending = append(s.pending, chunks[1:]...)
		return chunks[0], true, nil
	}
}

// argumentFragment reads one delta's `arguments` field into the text it
// contributes to the call.
//
// The field arrives in one of two shapes and both are legitimate on a
// streaming API. A short call carries the whole argument object inline, as
// JSON. A long one cannot: an SSE data line has to be valid JSON on its own,
// so half an object is unrepresentable, and the only way to stream one is as
// successive JSON *strings* whose contents concatenate.
//
// This decoder handled the first and mishandled the second in the quietest way
// available. A single string fragment passed json.Valid — a JSON string is
// valid JSON — so a call was dispatched whose Arguments were a quoted string
// rather than an object, and the tool that received it failed to decode its own
// schema. Two or more fragments concatenated into `"..." "..."`, which is not
// valid JSON at all, and killed the turn.
//
// Deciding by shape rather than by configuration is what makes this safe under
// a server that uses either, or both in one stream: a fragment that begins a
// JSON string is unquoted, anything else is raw JSON and is taken as it stands.
func argumentFragment(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", nil
	}
	if trimmed[0] != '"' {
		return string(raw), nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return "", err
	}
	return text, nil
}

// isEmptyObject reports whether raw is `{}` -- the placeholder step.start uses
// where a call's arguments will later arrive as deltas.
func isEmptyObject(raw json.RawMessage) bool {
	return string(bytes.TrimSpace(raw)) == "{}"
}

func (s *stream) callFor(id, name string) *callAccumulator {
	// Searched newest-first so a reused id continues the most recent call
	// under it rather than the oldest, which is the only reading that stays
	// correct once sealed calls can share an id with a live one.
	for i := len(s.order) - 1; i >= 0; i-- {
		acc := s.order[i]
		// A sealed call is finished. A step arriving under its id is a new
		// call that happens to reuse the id, not a continuation.
		if acc.sealed {
			continue
		}
		// A step with no id still belongs to the call it continues, which is
		// the most recent one of that name.
		if (id != "" && acc.id == id) || (id == "" && acc.name == name) {
			if acc.name == "" {
				acc.name = name
			}
			return acc
		}
	}
	acc := &callAccumulator{id: id, name: name, block: s.nextIndex}
	s.nextIndex++
	s.order = append(s.order, acc)
	return acc
}

// seal closes the accumulator a step.stop event frames, so no later step can
// append to it.
func (s *stream) seal(id, name string) {
	for i := len(s.order) - 1; i >= 0; i-- {
		acc := s.order[i]
		if acc.sealed {
			continue
		}
		if (id != "" && acc.id == id) || (id == "" && acc.name == name) {
			acc.sealed = true
			return
		}
	}
}

// anonCallPrefix marks an id this adapter minted for a call the server did not
// identify. See wireCallID.
const anonCallPrefix = "gemini_anon_"

var anonCallSeq atomic.Uint64

// dupCallMarker separates a server id from the suffix that makes a reused one
// distinct in the neutral journal.
const dupCallMarker = "~gemini_dup_"

// wireCallID is the id to put on the wire for a neutral call id: a minted id is
// not the server's, so it is sent as what the server sent, which is nothing for
// an anonymous call and the original id for a reused one.
func wireCallID(id llm.CallID) string {
	s := string(id)
	if strings.HasPrefix(s, anonCallPrefix) {
		return ""
	}
	if i := strings.Index(s, dupCallMarker); i >= 0 {
		return s[:i]
	}
	return s
}

func (s *stream) Response() (llm.Response, error) {
	if err := s.ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	if s.failure != nil {
		return llm.Response{}, s.failure
	}
	if !s.done {
		return llm.Response{}, errors.New("gemini: Response called before the stream was exhausted")
	}

	// An output budget that ends mid-call is the model's own limit, not a broken
	// stream, so the stop reason is read before any call is judged. See the
	// per-call settlement below.
	stop := s.stopReason
	if stop == "" {
		stop = llm.StopOther
	}

	var (
		calls     []llm.ToolCallBlock
		malformed []llm.MalformedCall
		cut       []*callAccumulator
	)
	// Each call is settled by the one rule. A reused id is not refused on this
	// wire; it is made distinct where the calls are built, below.
	ids := make([]llm.CallID, len(s.order))
	settlements := make([]llm.CallSettlement, len(s.order))
	for i, acc := range s.order {
		ids[i] = llm.CallID(acc.id)
		// What a complete call is, is decided once for every adapter; see
		// llm.SettleCall. This wire closes a call with step.stop but accepts a
		// whole JSON object without it, so an unclosed call with no argument
		// bytes is the one case the framing decides. It answers a call by
		// function name when the call carries no id, so the id is optional.
		settlements[i] = llm.SettleCall(llm.CallEvidence{
			ID: ids[i], Name: acc.name, Arguments: acc.args.String(),
			Closed: acc.sealed, Framing: llm.FramingOptional, IDOptional: true, Stop: stop,
		})
	}
	dispatchedID := make(map[string]int, len(s.order))
	for i, acc := range s.order {
		settled := settlements[i]
		switch {
		case settled.Reportable():
			// The model ran out of output budget in the middle of the call. The
			// turn survives: the call is reported as malformed, the loop tells the
			// model it was cut off, and it can ask for less. Returning an error
			// here discarded the prose and every completed step of the turn with
			// it.
			malformed = append(malformed, llm.MalformedCall{
				ID: llm.CallID(acc.id), Name: acc.name, Reason: settled.Reason,
			})
			cut = append(cut, acc)
			continue
		case settled.Verdict == llm.CallUnusable:
			return llm.Response{}, fmt.Errorf("gemini: tool call %q (id %q) %s",
				llm.TruncateForMessage(acc.name), llm.TruncateForMessage(acc.id), settled.Reason)
		}
		// A call the server left without an id still has to be told apart from
		// its siblings: the loop pairs a result with its call by id. The id minted
		// here lives only in the neutral journal; wireCallID removes it again
		// before anything is sent.
		//
		// The same is done for a call that reuses an id an earlier call of this
		// response already dispatched under. This wire does not promise ids are
		// unique across a stream (a sealed call's id may be reused), so refusing
		// the pair would reject well-formed responses the live wire sends;
		// instead the later call's neutral id is made distinct and wireCallID
		// maps it back to what the server sent.
		id := llm.CallID(acc.id)
		switch {
		case acc.id == "":
			id = llm.CallID(fmt.Sprintf("%s%d", anonCallPrefix, anonCallSeq.Add(1)))
		case dispatchedID[acc.id] > 0:
			id = llm.CallID(fmt.Sprintf("%s%s%d", acc.id, dupCallMarker, dispatchedID[acc.id]))
		}
		dispatchedID[acc.id]++
		calls = append(calls, llm.ToolCallBlock{ID: id, Name: acc.name, Arguments: settled.Arguments})
	}

	msg := llm.Message{
		Role:       llm.RoleAssistant,
		Provenance: &llm.AssistantProvenance{Provider: Name, Model: s.model},
	}
	// The signatures travel as adapter-private replay state, which is exactly
	// what AssistantProvenance.ReplayState is for: opaque bytes this adapter
	// needs to send its own history back, carried through the neutral log
	// without the neutral layer interpreting them, and handed back only when
	// the same provider is on both ends.
	withheld := withheldCalls(s.order, cut)
	if sigs := s.signatures(withheld); len(sigs) > 0 {
		encoded, err := json.Marshal(replayState{CallSignatures: sigs})
		if err != nil {
			return llm.Response{}, err
		}
		msg.Provenance.ReplayState = encoded
	}
	// The continuation is built after the calls are judged, and without the ones
	// withheld as malformed: the message does not carry them, so replaying their
	// steps would send the provider a call the journal never held, and the
	// partial arguments of one would fail the continuation's own object check.
	steps, err := s.continuation.steps(withheld)
	if err != nil {
		return llm.Response{}, err
	}
	if len(steps) > 0 {
		encoded, err := json.Marshal(replayState{Version: 2, Steps: steps})
		if err != nil {
			return llm.Response{}, err
		}
		msg.Provenance.ReplayState = encoded
	}
	if s.reasoning.Len() > 0 {
		msg.Content = append(msg.Content, llm.ReasoningBlock{Text: s.reasoning.String()})
	}
	if s.text.Len() > 0 {
		msg.Content = append(msg.Content, llm.TextBlock{Text: s.text.String()})
	}
	for _, call := range calls {
		msg.Content = append(msg.Content, call)
	}

	if len(steps) > 0 {
		if err := validateContinuation(msg, steps); err != nil {
			return llm.Response{}, err
		}
	}
	if len(calls) > 0 && stop == llm.StopEndTurn {
		stop = llm.StopToolUse
	}
	return llm.Response{
		Message: msg, StopReason: stop, Usage: s.usage, MaxTokensApplied: s.maxTokensApplied,
		Malformed: malformed,
	}, nil
}

// isJSONObject reports whether raw is a complete JSON object.
func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	return json.Valid(trimmed)
}

// replayState is what this adapter needs handed back to send its own history.
type replayState struct {
	Version int               `json:"version,omitempty"`
	Steps   []json.RawMessage `json:"steps,omitempty"`
	// CallSignatures maps a tool call's id to the thought signature that
	// authorises replaying it.
	CallSignatures map[string]string `json:"call_signatures,omitempty"`
}

// signatures collects the per-call signatures this stream observed.
//
// A withheld call's signature is not collected: the message does not carry the
// call, and a signature under an id a whole call shares would overwrite that
// call's own.
func (s *stream) signatures(withheld *droppedCalls) map[string]string {
	var out map[string]string
	for _, acc := range s.order {
		if acc.signature == "" || acc.id == "" || withheld.has(acc) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[acc.id] = acc.signature
	}
	return out
}

// signatureFor reads a call's signature back out of a message's replay state.
func signatureFor(msg llm.Message, id llm.CallID) string {
	if msg.Provenance == nil || len(msg.Provenance.ReplayState) == 0 {
		return ""
	}
	var state replayState
	if json.Unmarshal(msg.Provenance.ReplayState, &state) != nil {
		return ""
	}
	var signature string
	for _, raw := range state.Steps {
		var step struct{ Type, ID, Signature string }
		if json.Unmarshal(raw, &step) != nil {
			return ""
		}
		if step.Type == StepThought {
			signature = step.Signature
		}
		if step.Type == TypeFunctionCall && step.ID == string(id) {
			if step.Signature != "" {
				return step.Signature
			}
			return signature
		}
	}
	return state.CallSignatures[string(id)]
}

func (s *stream) Close() error {
	s.closed = true
	s.pending = nil
	return s.sse.Close()
}

// UsageSoFar reports the usage the stream had seen, answering
// budget.UsageReporter. A prompt count is only trustworthy once the server has
// sent one, so a stream that reported none answers false and the caller keeps
// the worst-case reservation.
func (s *stream) UsageSoFar() (llm.Usage, bool) {
	return s.usage, s.usage.InputTokens > 0
}

var errStreamClosed = errors.New("gemini: stream is closed")

// fail records err as the stream's failure and discards any chunks the failed
// frame had queued.
func (s *stream) fail(err error) error {
	s.failure = err
	s.pending = nil
	return err
}

// failedStatus turns an interaction that ended in failure into an error that
// names the status. A failed or cancelled interaction carries whatever content
// it had produced before it stopped; settling that as an answer is how a
// prefix of one reads as the whole.
func failedStatus(status string) error {
	switch status {
	case "failed", "cancelled":
		return fmt.Errorf("gemini: the interaction ended with status %q; its partial output was not used", status)
	}
	return nil
}

func mapStatus(status string) llm.StopReason {
	switch status {
	case "completed":
		return llm.StopEndTurn
	case "requires_action":
		return llm.StopToolUse
	case "incomplete", "max_tokens":
		return llm.StopMaxTokens
	case "failed":
		return llm.StopOther
	default:
		return llm.StopOther
	}
}

// ReplayableOn answers the ReasoningReplayer question for this adapter.
func (a *Adapter) ReplayableOn(fromModel, toModel string) bool {
	return ReplayableOn(fromModel, toModel)
}

// AttemptGateSupported declares that every Interactions HTTP attempt uses the
// shared transport admission gate, including retries and streaming preflight.
func (*Adapter) AttemptGateSupported() bool { return true }
