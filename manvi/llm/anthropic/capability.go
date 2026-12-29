// Package anthropic holds the Anthropic provider's capability catalogue and
// the request rules that would otherwise surface as a 400 mid-turn.
//
// Everything here is transcribed from Anthropic's current API documentation,
// not from recollection. That distinction matters more than usual: this surface
// changed materially in 2025–2026 — sampling parameters were removed, manual
// thinking budgets were removed, thinking became on-by-default on Opus 5 — and
// a plausible-looking constant written from memory produces a 400 halfway
// through a turn rather than a compile error.
//
// The transport is deliberately not here. This package answers "is this request
// serviceable, and what does this model do", which is knowledge the harness
// needs whether it speaks HTTP itself or through an SDK.
package anthropic

import (
	"fmt"
	"slices"
	"sync"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
)

// Name is the adapter's stable identifier. It is what lands in
// AssistantProvenance.Provider, and therefore what decides whether reasoning
// state is portable — so it must not drift.
const Name = "anthropic"

// Effort levels, passed as output_config.effort. Not every model accepts every
// level, so the per-model capability is authoritative rather than this list.
const (
	EffortLow    = "low"
	EffortMedium = "medium"
	EffortHigh   = "high"
	EffortXHigh  = "xhigh"
	EffortMax    = "max"
)

// MidConversationSystem below follows the claude-api skill's
// shared/platform-availability.md row "Mid-conversation system messages" (Opus
// 5, Opus 5.5, Opus 4.8, Fable 5, Fable 5.1, Sonnet 5.5; not Sonnet 5) and
// shared/model-migration.md, "Migrating to Claude Haiku 5.5" (supported, no beta
// header). Claude Haiku 4.5 is in neither, so it is treated as unsupported. Opus
// 5.6 and Sonnet 5.6 are in the supportedModels of platform.claude.com's
// mid-conversation-system-messages page (read 2026-12-21).
//
// catalogue is the verified model set. Context windows and output caps are the
// documented figures; an unlisted model is unknown rather than assumed, so a
// typo in a config fails at assembly instead of at the API.
var catalogue = llm.Catalogue{
	"claude-fable-5-1": {
		Provider: Name, Model: "claude-fable-5-1",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-opus-5-6": {
		Provider: Name, Model: "claude-opus-5-6",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-opus-5-5": {
		Provider: Name, Model: "claude-opus-5-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-sonnet-5-6": {
		Provider: Name, Model: "claude-sonnet-5-6",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-sonnet-5-5": {
		Provider: Name, Model: "claude-sonnet-5-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-haiku-5-5": {
		Provider: Name, Model: "claude-haiku-5-5",
		// Unlike Haiku 4.5, the 5.5 generation has the family's 1M/128K limits
		// and reasons; its price steps up above a 100K-token prompt (see prices).
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-opus-5": {
		Provider: Name, Model: "claude-opus-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-opus-4-8": {
		Provider: Name, Model: "claude-opus-4-8",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-sonnet-5": {
		Provider: Name, Model: "claude-sonnet-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true,
		EffortLevels:      []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-fable-5": {
		Provider: Name, Model: "claude-fable-5",
		ContextWindow: 1_000_000, MaxOutputTokens: 128_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: true, MidConversationSystem: true,
		EffortLevels: []string{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
	},
	"claude-haiku-4-5": {
		Provider: Name, Model: "claude-haiku-4-5",
		// Haiku is the outlier on both axes — 200K context and a 64K output
		// cap, where the rest of the family is 1M/128K. The fan-out tier is
		// exactly where a wrong constant does damage, because a searcher is
		// handed a narrow question and a large context by default.
		ContextWindow: 200_000, MaxOutputTokens: 64_000,
		SupportsTools: true, SupportsStreaming: true, SupportsImages: true,
		SupportsReasoning: false,
	},
}

// anthropicPrices are loaded on first lookup from the shared versioned JSON
// pricing catalog embedded in package budget
// (manvi/llm/budget/pricing_catalog.json), filtered to the models served by
// this adapter's catalogue. Rates are in nano-USD per token ($1/MTok = 1000).
var anthropicPrices = sync.OnceValue(loadAnthropicPrices)

func loadAnthropicPrices() map[string]budget.Prices {
	cat, err := budget.DefaultCatalog()
	if err != nil {
		panic(fmt.Sprintf("anthropic: load shared pricing catalog: %v", err))
	}
	served := make(map[string]bool, len(catalogue))
	for model := range catalogue {
		served[model] = true
	}
	return cat.PricesForProvider(Name, served)
}

// PriceOf returns what a model costs, for budget metering.
func PriceOf(model string) (budget.Prices, bool) {
	p, ok := anthropicPrices()[model]
	return p, ok
}

// ThinkingMode is how a request configures reasoning.
type ThinkingMode string

const (
	// ThinkingAdaptive lets the model decide when and how much to think.
	ThinkingAdaptive ThinkingMode = "adaptive"
	// ThinkingDisabled turns reasoning off. Availability is model- and
	// effort-dependent — see ValidateThinking.
	ThinkingDisabled ThinkingMode = "disabled"
	// ThinkingDefault omits the parameter. What that means differs by model,
	// and silently: on Opus 4.8 and 4.7, omitting `thinking` meant no thinking;
	// on Opus 5 it means adaptive. Since max_tokens caps thinking *plus*
	// response text, a request carried over unchanged can now truncate
	// mid-answer with nothing in the request looking wrong.
	ThinkingDefault ThinkingMode = ""
)

// ThinkingDisplay controls whether adaptive thinking returns summarized
// reasoning text or omits it from the stream.
type ThinkingDisplay string

const (
	// ThinkingDisplayDefault resolves to ThinkingDisplaySummarized so reasoning
	// progress is visible during long adaptive thinking phases.
	ThinkingDisplayDefault ThinkingDisplay = ""
	// ThinkingDisplaySummarized streams summarized reasoning text.
	ThinkingDisplaySummarized ThinkingDisplay = "summarized"
	// ThinkingDisplayOmitted omits reasoning text from the stream.
	ThinkingDisplayOmitted ThinkingDisplay = "omitted"
)

// alwaysThinking lists models where reasoning cannot be turned off at all.
//
// Sonnet 5.5 belongs here too: it rejects {type: "disabled"} and turns thinking
// off only through a separate "between_tools" mode this adapter does not send.
// Opus 5.6 and Sonnet 5.6 reject both.
var alwaysThinking = map[string]bool{
	"claude-fable-5":    true,
	"claude-fable-5-1":  true,
	"claude-opus-5-5":   true,
	"claude-opus-5-6":   true,
	"claude-sonnet-5-5": true,
	"claude-sonnet-5-6": true,
}

// served is the catalogue above and whatever a host declared (DeclareModel).
var served = &llm.Served{Adapter: Name, Shipped: catalogue}

// Capability returns the descriptor for a model, or false when this adapter
// does not serve it. An unknown model is never given a permissive default.
//
// Every model in it rejects a pinned temperature, which is what ValidateRequest
// checks, so the descriptor says so and a caller reads that rather than
// learning it from the refusal.
func Capability(model string) (llm.Capability, bool) {
	c, ok := served.Lookup(model)
	c.RejectsSampling = ok
	for _, m := range cachePointMinTokens {
		if ok && m.model == model {
			c.CachePointMinTokens, c.CachePointInMessages = m.tokens, true
		}
	}
	return c, ok
}

// cachePointMinTokens is the shortest prefix each model caches, from the
// "Cache limitations" table of Anthropic's prompt caching page. A shorter one
// is served normally and cached nothing. A model that is not listed, a declared
// one included, claims nothing.
// It is an array because a map would be built on every start of manvi.
var cachePointMinTokens = [...]struct {
	model  string
	tokens int
}{
	{"claude-fable-5-1", 512},
	{"claude-fable-5", 512},
	{"claude-opus-5-6", 512},
	{"claude-opus-5-5", 512},
	{"claude-opus-5", 512},
	{"claude-sonnet-5-6", 512},
	{"claude-sonnet-5-5", 512},
	{"claude-haiku-5-5", 512},
	{"claude-opus-4-8", 1024},
	{"claude-sonnet-5", 1024},
	{"claude-haiku-4-5", 4096},
}

// DeclareModel adds a model a host read from the provider's own list to what
// this adapter serves, for the life of the process. The shipped catalogue wins
// for a model it lists (llm.Served).
func DeclareModel(c llm.Capability) error { return served.Declare(c) }

// Models lists every model this adapter serves, declared ones included.
func Models() []string { return served.Models() }

// ValidateThinking reports why a thinking configuration is not serviceable.
//
// Two rules, both of which return a 400 from the API rather than degrading:
//
//   - Reasoning cannot be disabled at all on models where it is always on.
//   - Where it can be disabled, that is only permitted at effort "high" or
//     lower; pairing disabled thinking with "xhigh" or "max" is rejected.
//
// The check is per request, so a conversation that raises effort on a later
// turn while still disabling thinking fails on that turn even though earlier
// turns succeeded. That is why this lives on the request path and not on
// construction.
func ValidateThinking(model string, mode ThinkingMode, effort string) error {
	if mode != ThinkingDisabled {
		return nil
	}
	if alwaysThinking[model] {
		return fmt.Errorf("anthropic: %s always reasons; omit the thinking parameter rather than disabling it", model)
	}
	if effort == EffortXHigh || effort == EffortMax {
		return fmt.Errorf(
			"anthropic: %s rejects disabled thinking at effort %q (permitted at %q or lower)",
			model, effort, EffortHigh)
	}
	return nil
}

// RemovedParameters names request fields that current models reject outright.
// They are listed rather than silently dropped: a harness that quietly discards
// a temperature the caller set is a harness whose output nobody can explain.
var RemovedParameters = []string{"temperature", "top_p", "top_k"}

// ValidateRequest checks an assembled request against everything this adapter
// knows will fail, before it is sent.
func ValidateRequest(req llm.Request, mode ThinkingMode) error {
	return validateRequest(req, mode, false)
}

// validateRequest is ValidateRequest, plus whether a trailing assistant message
// that carries hosted-tool state is a paused turn to continue (the hosted web
// search tool is on this request) rather than a prefill.
func validateRequest(req llm.Request, mode ThinkingMode, continuePaused bool) error {
	if err := served.Validate(req); err != nil {
		return err
	}
	if req.Temperature != nil {
		return fmt.Errorf(
			"anthropic: %v are not accepted by current models; steer with prompting instead",
			RemovedParameters)
	}
	if err := ValidateThinking(req.Model, mode, req.Effort); err != nil {
		return err
	}
	// Both checks read the messages as they will be sent: an assistant message
	// with nothing the encoder can send is omitted, which changes what a system
	// message follows and what the last message is.
	sent := sentMessages(req.Messages)
	if err := validateSystemMessages(req.Model, sent); err != nil {
		return err
	}
	// A last-assistant-turn prefill is rejected by every current model. It is
	// worth catching here because the replacement is structural (structured
	// output, or a system-prompt instruction) rather than a parameter tweak.
	if n := len(sent); n > 0 && sent[n-1].Role == llm.RoleAssistant && (!continuePaused || !hasServerState(sent[n-1])) {
		return fmt.Errorf("anthropic: %s rejects a trailing assistant message (prefill); "+
			"use a structured output format or a system-prompt instruction instead", req.Model)
	}
	return nil
}

// ReplayableOn reports whether reasoning produced by (fromModel) can be sent
// back to (toModel) intact.
//
// Anthropic's rule is that thinking blocks are echoed back unchanged and the API
// decides what the current model can read: a block it cannot read is dropped
// before the model sees it, the request succeeds, and the dropped block is not
// billed (claude-api skill, shared/model-migration.md, "Breaking change 3" of
// Claude Opus 5.5, Claude Sonnet 5.5 and Claude Fable 5.1: "Keep passing blocks
// back unchanged when you switch models; don't strip them yourself").
//
// Stripping on a switch is not neutral. It is a client-side edit of earlier
// turns, and it removes reasoning the new model could have read (Claude Opus 5.5
// reads Claude Sonnet 5.5's, and the other way round on the Claude API). It also
// loses the reasoning on a switch back: no earlier model reads an Opus 5.6 or
// Sonnet 5.6 block, but 5.6 reads its own again when the request still carries it
// behind an unchanged prefix. Blocks behind a client-side edit (a compaction, an
// eviction, a changed tool set) are gone by then: session.StripStale removes them
// from every later request, whichever model it goes to.
// So any two models are replayable, with one exception that is about the target and
// not the switch: a model that does not reason is sent no thinking
// configuration, and handing it history full of thinking blocks is not a case
// the docs cover, so it keeps getting history without them.
//
// The harness's neutral layer implements the general form of this in
// llm.PrepareHistoryFor; this function is the provider-specific statement of
// it, kept here so the rule has one owner per provider rather than being
// inferred at the call site. The escalation ladder (cmd/manvi/escalate.go) does
// not strip: its re-run is a fresh conversation, so nothing it sends was signed
// against another prefix.
func ReplayableOn(fromModel, toModel string) bool {
	if fromModel == "" || toModel == "" {
		return false
	}
	if fromModel == toModel {
		return true
	}
	target, ok := Capability(toModel)
	return ok && target.SupportsReasoning
}

// sentMessages is msgs as the encoder will send them: an assistant message that
// does not survive encoding (llm.Message.HasSendableContent: empty or
// whitespace text, thinking cut off before its signature) is omitted, and the
// API merges the user turns around it. It is the same predicate toWireMessage
// applies, so placement is judged on the sequence that goes out, not on the one
// the caller built: a notice whose answering turn is omitted is followed by a
// user message on the wire, and that is a 400.
func sentMessages(msgs []llm.Message) []llm.Message {
	if !slices.ContainsFunc(msgs, func(m llm.Message) bool {
		return m.Role == llm.RoleAssistant && !m.HasSendableContent()
	}) {
		return msgs
	}
	return slices.DeleteFunc(slices.Clone(msgs), func(m llm.Message) bool {
		return m.Role == llm.RoleAssistant && !m.HasSendableContent()
	})
}

// validateSystemMessages checks the placement rules of mid-conversation
// system messages (shared/prompt-caching.md, "Mid-conversation system
// messages"): the model must support them, they cannot open the conversation,
// they must follow a user message and be the last entry or be followed by an
// assistant turn, and their content is text only. A message
// that broke one would be a 400 mid-turn; an initial prompt belongs in
// Request.System. msgs is the sequence that will be sent (sentMessages).
func validateSystemMessages(model string, msgs []llm.Message) error {
	for i, msg := range msgs {
		if msg.Role != llm.RoleSystem {
			continue
		}
		if c, ok := Capability(model); !ok || !c.MidConversationSystem {
			return fmt.Errorf("anthropic: %s does not accept role:system messages; use Request.System", model)
		}
		if i == 0 {
			return fmt.Errorf("anthropic: message 0 is a system message; the initial prompt belongs in Request.System")
		}
		if msgs[i-1].Role != llm.RoleUser {
			return fmt.Errorf("anthropic: system message %d must follow a user message, follows %s", i, msgs[i-1].Role)
		}
		if i+1 < len(msgs) && msgs[i+1].Role != llm.RoleAssistant {
			return fmt.Errorf("anthropic: system message %d must be the last message or be followed by an assistant turn, is followed by %s", i, msgs[i+1].Role)
		}
		for _, block := range msg.Content {
			if _, ok := block.(llm.TextBlock); !ok {
				return fmt.Errorf("anthropic: system message %d holds %T; its content is text only", i, block)
			}
		}
	}
	return nil
}
