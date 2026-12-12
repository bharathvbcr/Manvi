package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// ToolSchema is a tool offered to the model.
type ToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// ServiceTier constants identify inference pricing/scheduling tiers.
const (
	ServiceTierStandard = "standard"
	ServiceTierFlex     = "flex"
	ServiceTierBatch    = "batch"
	ServiceTierPriority = "priority"
)

// Request is one model call, in neutral terms.
type Request struct {
	Model string `json:"model"`
	// ServiceTier selects an inference tier such as "flex", "batch", or
	// "priority". Empty means the provider's standard/default tier.
	ServiceTier string `json:"service_tier,omitempty"`
	// System is the assembled system prompt.
	System string `json:"system,omitempty"`
	// Messages is the conversation, already passed through PrepareHistoryFor.
	Messages []Message    `json:"messages"`
	Tools    []ToolSchema `json:"tools,omitempty"`
	// MaxTokens bounds the response. Zero means the adapter's default, which
	// every adapter must define rather than sending an unbounded request.
	MaxTokens int `json:"max_tokens,omitempty"`
	// Effort selects a reasoning tier when the model supports one.
	Effort string `json:"effort,omitempty"`
	// Temperature is a pointer so "unset" is distinguishable from zero.
	Temperature *float64 `json:"temperature,omitempty"`
	// TopP bounds nucleus sampling probability mass.
	TopP *float64 `json:"top_p,omitempty"`
	// TopK caps the candidate set to the k most likely tokens.
	//
	// Open-weight models ship a recommended value alongside the weights —
	// Qwen3's generation_config declares top_k 20 — and it is the main sampling
	// lever those models are tuned around. A harness that cannot send it cannot
	// run them the way they were meant to run.
	TopK *int `json:"top_k,omitempty"`
	// MinP sets minimum token probability relative to the most likely token.
	MinP *float64 `json:"min_p,omitempty"`
	// RepetitionPenalty penalizes repeating token sequences (used by local engines).
	RepetitionPenalty *float64 `json:"repetition_penalty,omitempty"`
	// PresencePenalty and FrequencyPenalty are the OpenAI-vocabulary penalties.
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	// Seed makes a local run reproducible. Hosted providers mostly treat it as
	// best-effort; a local server honours it, which is what makes a failing
	// turn investigable rather than merely re-runnable.
	Seed *int `json:"seed,omitempty"`
	// Stop sequences that terminate generation early.
	Stop []string `json:"stop,omitempty"`
	// KeepAlive is how long a local server keeps the model loaded. It is not
	// part of the neutral JSON form: Anthropic has no such field, and only
	// the OpenAI-compatible wire body emits it. The local adapter fills it
	// from MANVI_LLM_LOCAL_KEEP_ALIVE when the caller left it empty.
	KeepAlive string `json:"-"`
	// NumCtx is the runtime context window to enforce on an Ollama server via
	// options.num_ctx. Like KeepAlive, it is excluded from neutral JSON so
	// session logs and non-Ollama adapters never serialize it.
	NumCtx int `json:"-"`
	// NoToolCalls forbids the model from calling a tool in this request while
	// leaving Tools exactly as they are. It is how a conversation whose tool
	// set is frozen offers nothing for a turn: removing the tools would edit
	// the prefix, tool_choice is outside it. An adapter that has no such
	// control ignores it; the loop refuses a call outside the offered set
	// either way.
	NoToolCalls bool `json:"no_tool_calls,omitempty"`
}

// Capability describes what a model can actually do, so an impossible request
// fails at assembly time instead of arriving as a 400 halfway through a turn.
type Capability struct {
	Provider          string `json:"provider"`
	Model             string `json:"model"`
	ContextWindow     int    `json:"context_window"`
	MaxOutputTokens   int    `json:"max_output_tokens"`
	SupportsTools     bool   `json:"supports_tools"`
	SupportsStreaming bool   `json:"supports_streaming"`
	SupportsImages    bool   `json:"supports_images"`
	SupportsReasoning bool   `json:"supports_reasoning"`
	// MidConversationSystem is set when the model accepts a role:"system"
	// message inside the conversation. It is the append-only way to change
	// instructions after thinking blocks exist, so the loop freezes the
	// top-level system prompt only where this is true.
	MidConversationSystem bool `json:"mid_conversation_system,omitempty"`
	// RejectsSampling is set when the model refuses a request that pins
	// temperature. A caller that would otherwise pin one leaves it unset for
	// such a model: the adapter refuses the request before it is sent rather
	// than dropping the field. It speaks to temperature only: top_p and top_k
	// are separate request fields it makes no claim about. The zero value is
	// the permissive one, so an adapter that says nothing keeps receiving it.
	RejectsSampling bool `json:"rejects_sampling,omitempty"`
	// EffortLevels are the reasoning tiers this model accepts, ordered from
	// least reasoning to most.
	//
	// The order is part of the contract, not a presentation detail: the agent
	// loop raises a stuck turn's tier by one position in this list, so an
	// adapter that listed its levels in any other order would buy *less*
	// thinking for a turn that had already been shown to need more. Every
	// adapter's list is checked against that in llm's own tests.
	EffortLevels []string `json:"effort_levels,omitempty"`
}

// Validate reports why a request cannot be served by this model. A nil error
// means the shape is serviceable; it says nothing about whether the content
// will satisfy the model.
func (c Capability) Validate(req Request) error {
	if len(req.Tools) > 0 && !c.SupportsTools {
		return fmt.Errorf("model %s/%s does not support tools", c.Provider, c.Model)
	}
	if req.Effort != "" {
		if !c.SupportsReasoning {
			return fmt.Errorf("model %s/%s does not support reasoning effort", c.Provider, c.Model)
		}
		if len(c.EffortLevels) > 0 && !slices.Contains(c.EffortLevels, req.Effort) {
			return fmt.Errorf("model %s/%s supports effort %v, not %q",
				c.Provider, c.Model, c.EffortLevels, req.Effort)
		}
	}
	if c.MaxOutputTokens > 0 && req.MaxTokens > c.MaxOutputTokens {
		return fmt.Errorf("model %s/%s caps output at %d tokens, requested %d",
			c.Provider, c.Model, c.MaxOutputTokens, req.MaxTokens)
	}
	for _, msg := range req.Messages {
		if hasImage(msg.Content) && !c.SupportsImages {
			return fmt.Errorf("model %s/%s does not accept images", c.Provider, c.Model)
		}
	}
	return nil
}

// Catalogue is the fixed set of models a hosted adapter serves, by name. The
// adapters answer Capability, Models and the unknown-model refusal from it
// rather than each carrying its own copy of the lookup.
type Catalogue map[string]Capability

// Lookup returns the descriptor for a model, or false when the catalogue does
// not serve it. An unknown model is never given a permissive default.
func (c Catalogue) Lookup(model string) (Capability, bool) {
	m, ok := c[model]
	return m, ok
}

// Models lists every model in the catalogue, sorted, so a listing or a
// refusal that names them reads the same on every run.
func (c Catalogue) Models() []string {
	out := make([]string, 0, len(c))
	for model := range c {
		out = append(out, model)
	}
	slices.Sort(out)
	return out
}

// Validate refuses a request for a model the catalogue does not serve, naming
// the adapter and what it does serve, and otherwise checks the request against
// that model's Capability.
func (c Catalogue) Validate(adapter string, req Request) error {
	m, ok := c.Lookup(req.Model)
	if !ok {
		return fmt.Errorf("%s: unknown model %q (serves %v)", adapter, req.Model, c.Models())
	}
	return m.Validate(req)
}

func hasImage(content []ContentBlock) bool {
	for _, block := range content {
		switch b := block.(type) {
		case ImageBlock:
			return true
		case ToolResultBlock:
			if hasImage(b.Content) {
				return true
			}
		}
	}
	return false
}

// ChunkKind classifies a streaming event.
type ChunkKind string

const (
	ChunkText          ChunkKind = "text"
	ChunkReasoning     ChunkKind = "reasoning"
	ChunkToolCallStart ChunkKind = "tool_call_start"
	ChunkToolCallDelta ChunkKind = "tool_call_delta"
	ChunkDone          ChunkKind = "done"
)

// Chunk is one streaming event in neutral terms.
type Chunk struct {
	Kind ChunkKind `json:"kind"`
	// BlockIndex groups chunks belonging to the same content block.
	BlockIndex int    `json:"block_index"`
	Text       string `json:"text,omitempty"`
	// ToolCall fields, for the tool-call chunk kinds.
	ToolCallID   CallID `json:"tool_call_id,omitempty"`
	ToolName     string `json:"tool_name,omitempty"`
	ArgumentsRaw string `json:"arguments_raw,omitempty"`
}

// StopReason is why generation ended.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	// StopPause is a provider-hosted tool loop that paused before finishing:
	// the turn is not over, and the answer to it is the same history sent back
	// so the provider can continue (Anthropic's pause_turn).
	StopPause StopReason = "pause_turn"
	StopOther StopReason = "other"
)

// Usage is token accounting, recorded per call.
type Usage struct {
	InputTokens        int `json:"input_tokens"`
	OutputTokens       int `json:"output_tokens"`
	CacheReadTokens    int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens   int `json:"cache_write_tokens,omitempty"`
	CacheWrite1hTokens int `json:"cache_write_1h_tokens,omitempty"`
	ReasoningTokens    int `json:"reasoning_tokens,omitempty"`
	// WebSearchRequests is the number of provider-hosted web searches this
	// call was billed for, a charge in addition to its tokens.
	WebSearchRequests int `json:"web_search_requests,omitempty"`
	// SettledCostNanoUSD is the authoritative charge in nano-USD computed and
	// settled by budget.Provider via budget.Prices.Charge.
	SettledCostNanoUSD int64 `json:"settled_cost_nano_usd,omitempty"`
	// PricingSource identifies the authoritative pricer that populated
	// SettledCostNanoUSD (for example "manvi_budget").
	PricingSource string `json:"pricing_source,omitempty"`
	// ServiceTier records the inference tier billed for this call (e.g.
	// "flex", "batch", or empty/"standard").
	ServiceTier string `json:"service_tier,omitempty"`
	// TaskID optionally attributes this call's usage to a task identifier.
	TaskID string `json:"task_id,omitempty"`
	// Throughput, when the server reports it. Zero means it did not.
	//
	// These are the operational signals for a locally served model, where the
	// cost of a step is dominated by whether the prompt prefix was reused. A
	// harness that does not carry them cannot notice that it has started
	// re-prefilling the whole conversation every step.
	OutputTokensPerSecond float64 `json:"output_tokens_per_second,omitempty"`
	PromptTokensPerSecond float64 `json:"prompt_tokens_per_second,omitempty"`
}

// CacheReuse reports the fraction of the prompt served from the server's prefix
// cache, or -1 when the server did not say.
func (u Usage) CacheReuse() float64 {
	if u.InputTokens <= 0 || u.CacheReadTokens <= 0 {
		return -1
	}
	return float64(u.CacheReadTokens) / float64(u.InputTokens)
}

// MalformedCall is a tool call an adapter could not reconstruct from the wire.
//
// It is data rather than an error because the turn should survive it. A local
// server truncates a response far more readily than a hosted one, and a call
// cut off mid-arguments is a recoverable mistake the model can be told about —
// treating it as a transport failure discards every completed step of the turn
// along with it.
type MalformedCall struct {
	ID     CallID `json:"id"`
	Name   string `json:"name,omitempty"`
	Reason string `json:"reason"`
}

// DecodingReport records compensations an adapter had to make to read a
// response. An empty report is the healthy case.
//
// None of this changes the message; all of it changes what an operator should
// do about their server, which is why it travels with the response rather than
// being logged and forgotten inside an adapter.
type DecodingReport struct {
	// FallbackFormat names the text shape a tool call had to be recovered
	// from, meaning the server did not parse tool calls for the model it is
	// serving.
	FallbackFormat string `json:"fallback_format,omitempty"`
	// ReasoningReclassified reports that a prefilled thinking tag was detected
	// and the settled message corrected.
	ReasoningReclassified bool `json:"reasoning_reclassified,omitempty"`
	// PrefillDisproved reports that the server delivered reasoning on its own
	// channel while the adapter had been told to assume a prefilled thinking
	// tag. The declaration was wrong for this server and was dropped for the
	// response; left in place it deletes answers, so it is surfaced rather
	// than compensated for in silence.
	PrefillDisproved bool `json:"prefill_disproved,omitempty"`
	// ArgumentsRepaired reports that a tool call's arguments were not valid
	// JSON as received and were rewritten to be — a code fence stripped, a
	// Python literal or trailing comma repaired — so the tool ran on arguments
	// the model did not literally send.
	ArgumentsRepaired bool `json:"arguments_repaired,omitempty"`
	// UnknownKinds names the block or step types the stream carried that this
	// adapter has no reading for. Their content is absent from the message.
	// Filled through NoteUnknown, which keeps it sorted, distinct and bounded.
	UnknownKinds []string `json:"unknown_kinds,omitempty"`
	// UnknownKindsMore counts the distinct unrecognised types past the bound
	// that UnknownKinds did not list, so a capped list is never read as whole.
	UnknownKindsMore int `json:"unknown_kinds_more,omitempty"`
	// unknownOverflow remembers the names counted in UnknownKindsMore so a
	// repeat is not counted twice. Not part of the wire or the journal.
	unknownOverflow map[string]struct{}
}

// Clean reports whether the response decoded without compensating for anything.
func (d DecodingReport) Clean() bool {
	return d.FallbackFormat == "" && !d.ReasoningReclassified && !d.PrefillDisproved && !d.ArgumentsRepaired &&
		len(d.UnknownKinds) == 0 && d.UnknownKindsMore == 0
}

// Response is the settled result of a stream.
type Response struct {
	Message    Message    `json:"message"`
	StopReason StopReason `json:"stop_reason"`
	Usage      Usage      `json:"usage"`
	// MaxTokensApplied is the output bound this request actually carried, as
	// the adapter resolved it.
	//
	// It is not Capability.MaxOutputTokens. That is the model's ceiling, and
	// the two are different numbers on every provider but one: a request with
	// MaxTokens 0 means "the adapter's default", so anthropic sends 8192 while
	// declaring a 128000 ceiling, and xai and gemini declare no ceiling at all
	// while sending 8192 or nothing. A caller checking whether a response ran
	// to its budget has to compare against the number that was sent, and only
	// the adapter knows it. Zero means the request was genuinely unbounded.
	MaxTokensApplied int `json:"max_tokens_applied,omitempty"`
	// Malformed carries tool calls the adapter could not reconstruct.
	Malformed []MalformedCall `json:"malformed,omitempty"`
	// Decoding reports how the response had to be read.
	Decoding DecodingReport `json:"decoding,omitempty"`
}

// Stream yields chunks until it is exhausted, then settles into a Response.
type Stream interface {
	// Next returns the next chunk. It returns io.EOF when the stream is done.
	Next() (Chunk, error)
	// Response is valid only after Next has returned io.EOF.
	Response() (Response, error)
	// Close releases the stream. Safe to call more than once.
	Close() error
}

// UsageReporter is optionally implemented by a Stream that can report the usage
// it has seen so far before the stream settles. For a stream cut short, the
// prompt side of that usage is final once the provider has sent it.
type UsageReporter interface {
	UsageSoFar() (Usage, bool)
}

// Provider is one model backend behind the seam.
type Provider interface {
	// Name is the adapter's stable identifier, e.g. "anthropic" or "xai". It is
	// what PrepareHistoryFor compares against, so it must match what an adapter
	// writes into AssistantProvenance.Provider.
	Name() string
	// Capability describes a model, or reports that this adapter does not serve
	// it. An adapter must not guess: an unknown model is a false return, not a
	// permissive default, so an unsupported request fails at assembly.
	Capability(model string) (Capability, bool)
	// Stream begins a model call.
	Stream(ctx context.Context, req Request) (Stream, error)
}

// BatchJobStatus describes the lifecycle state of an asynchronous batch job.
type BatchJobStatus string

const (
	BatchStatusSubmitted          BatchJobStatus = "submitted"
	BatchStatusValidating         BatchJobStatus = "validating"
	BatchStatusScheduled          BatchJobStatus = "scheduled"
	BatchStatusInProgress         BatchJobStatus = "in_progress"
	BatchStatusCompleted          BatchJobStatus = "completed"
	BatchStatusPartiallyCompleted BatchJobStatus = "partially_completed"
	BatchStatusFailed             BatchJobStatus = "failed"
	BatchStatusStopping           BatchJobStatus = "stopping"
	BatchStatusStopped            BatchJobStatus = "stopped"
	BatchStatusExpired            BatchJobStatus = "expired"
)

// BatchItem is one prompt entry in a batch submission.
type BatchItem struct {
	RecordID string  `json:"record_id"`
	Request  Request `json:"request"`
}

// BatchRequest describes an asynchronous batch inference job.
type BatchRequest struct {
	Model     string      `json:"model"`
	JobName   string      `json:"job_name,omitempty"`
	Items     []BatchItem `json:"items"`
	InputURI  string      `json:"input_uri,omitempty"`
	OutputURI string      `json:"output_uri,omitempty"`
	RoleARN   string      `json:"role_arn,omitempty"`
}

// BatchJob tracks a submitted asynchronous batch inference job.
type BatchJob struct {
	ID        string         `json:"id"`
	Status    BatchJobStatus `json:"status"`
	Model     string         `json:"model,omitempty"`
	InputURI  string         `json:"input_uri,omitempty"`
	OutputURI string         `json:"output_uri,omitempty"`
	Message   string         `json:"message,omitempty"`
}

// BatchResultItem is the decoded result for one RecordID in a completed batch.
type BatchResultItem struct {
	RecordID string    `json:"record_id"`
	Response *Response `json:"response,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// BatchResult aggregates decoded responses and total usage for a batch job.
type BatchResult struct {
	Job   BatchJob          `json:"job"`
	Items []BatchResultItem `json:"items"`
	Usage Usage             `json:"usage"`
}

// BatchProvider is optionally implemented by providers that support
// asynchronous batch inference jobs (such as AWS Bedrock Batch).
type BatchProvider interface {
	SubmitBatch(ctx context.Context, req BatchRequest) (BatchJob, error)
	GetBatch(ctx context.Context, jobID string) (BatchJob, error)
	FetchBatchResults(ctx context.Context, job BatchJob) (BatchResult, error)
}

// Registry resolves providers by name. It is the cx.llm service.
type Registry struct {
	providers map[string]Provider
	order     []string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{providers: map[string]Provider{}}
}

// Register adds a provider. A duplicate name is an error rather than a silent
// replacement — two adapters answering to one name would make provenance
// ambiguous, and provenance is what decides whether replay state is portable.
func (r *Registry) Register(p Provider) error {
	if _, dup := r.providers[p.Name()]; dup {
		return fmt.Errorf("llm: provider %q is already registered", p.Name())
	}
	r.providers[p.Name()] = p
	r.order = append(r.order, p.Name())
	return nil
}

// Get returns a provider by name.
func (r *Registry) Get(name string) (Provider, bool) {
	p, ok := r.providers[name]
	return p, ok
}

// Names lists registered providers in registration order.
func (r *Registry) Names() []string {
	return append([]string(nil), r.order...)
}

// Resolve returns the provider and validated capability for a call, or an error
// naming exactly what is wrong. This is the assembly-time check that keeps an
// impossible request from becoming a mid-turn 400.
func (r *Registry) Resolve(providerName string, req Request) (Provider, Capability, error) {
	p, ok := r.Get(providerName)
	if !ok {
		return nil, Capability{}, fmt.Errorf("llm: no provider named %q (have %v)", providerName, r.order)
	}
	cap, ok := p.Capability(req.Model)
	if !ok {
		return nil, Capability{}, fmt.Errorf("llm: provider %q does not serve model %q", providerName, req.Model)
	}
	if err := cap.Validate(req); err != nil {
		return nil, Capability{}, err
	}
	return p, cap, nil
}
