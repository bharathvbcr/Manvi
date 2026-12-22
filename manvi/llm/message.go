// Package llm is the provider seam's definition: the provider-neutral message
// vocabulary every adapter maps to and from, and the one mechanism that keeps
// that neutrality from destroying provider-private state.
//
// The hard problem in a multi-provider harness is not writing two HTTP clients.
// It is that provider-private state has to survive a round trip through a
// neutral log. Anthropic requires thinking blocks to be echoed back unchanged
// on the same model; other providers drop them or reject them. A naive neutral
// log silently discards that state and you get quality loss that is very hard
// to trace, or a 400.
//
// The fix is AssistantProvenance.ReplayState: opaque adapter-private bytes,
// handed to an adapter only when it owns both the provider that produced the
// history and the provider about to receive it. Otherwise it is dropped — and
// the drop is *reported*, so cross-provider handoff is explicitly lossy rather
// than accidentally lossy.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// BlockKind identifies a content block's type on the wire.
type BlockKind string

const (
	KindText       BlockKind = "text"
	KindReasoning  BlockKind = "reasoning"
	KindImage      BlockKind = "image"
	KindToolCall   BlockKind = "tool_call"
	KindToolResult BlockKind = "tool_result"
)

// ContentBlock is one piece of a message. Every adapter maps to and from these.
type ContentBlock interface {
	Kind() BlockKind
}

// TextBlock is visible assistant or user text.
type TextBlock struct {
	Text string `json:"text"`
}

func (TextBlock) Kind() BlockKind { return KindText }

// ReasoningBlock is model thinking, distinct from visible text.
//
// Signature carries whatever the producing provider needs in order to accept
// the block back. It is opaque here on purpose: the neutral layer must not
// interpret it, only carry it or drop it.
type ReasoningBlock struct {
	Text      string `json:"text"`
	Signature string `json:"signature,omitempty"`
	// Redacted marks reasoning the provider returned in encrypted form.
	Redacted bool `json:"redacted,omitempty"`
}

func (ReasoningBlock) Kind() BlockKind { return KindReasoning }

// ImageBlock is image input.
type ImageBlock struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data"`
}

func (ImageBlock) Kind() BlockKind { return KindImage }

// CallID identifies a tool call so its result can be paired with it.
type CallID string

// ToolCallBlock is the model asking for a tool.
type ToolCallBlock struct {
	ID        CallID          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func (ToolCallBlock) Kind() BlockKind { return KindToolCall }

// ToolResultBlock is the harness answering one.
type ToolResultBlock struct {
	ToolCallID CallID         `json:"tool_call_id"`
	Content    []ContentBlock `json:"content"`
	IsError    bool           `json:"is_error,omitempty"`
}

func (ToolResultBlock) Kind() BlockKind { return KindToolResult }

// ResultKey names one tool result within a history: the call it answers and
// which of the results answering that id it is, counted from 1 in history order.
//
// A call id alone is not an identity. A provider may reuse one across responses
// ("call_0" is what several OpenAI-compatible local servers emit), and anything
// that remembers something about a result, such as that it was compacted, has to
// remember which of them.
type ResultKey struct {
	ID         CallID
	Occurrence int
}

// Role is who a message is from.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// AssistantProvenance records which provider produced an assistant message and
// carries that adapter's lossless replay state.
type AssistantProvenance struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// ReplayState is opaque adapter-private data needed to replay the response
	// losslessly. Handed to an adapter ONLY when it owns both the historical and
	// the target provider. Otherwise: dropped, and the drop is reported.
	ReplayState json.RawMessage `json:"replay_state,omitempty"`
}

// Message is one turn of conversation.
type Message struct {
	Role       Role                 `json:"role"`
	Content    []ContentBlock       `json:"content"`
	Provenance *AssistantProvenance `json:"provenance,omitempty"`
}

// Text returns the concatenated visible text of a message, ignoring reasoning
// and tool blocks.
func (m Message) Text() string {
	out := ""
	for _, block := range m.Content {
		if t, ok := block.(TextBlock); ok {
			out += t.Text
		}
	}
	return out
}

// ToolCalls returns the tool calls in a message.
func (m Message) ToolCalls() []ToolCallBlock {
	var out []ToolCallBlock
	for _, block := range m.Content {
		if call, ok := block.(ToolCallBlock); ok {
			out = append(out, call)
		}
	}
	return out
}

// Drop records provider-private state that was removed from history because the
// target adapter does not own it.
type Drop struct {
	MessageIndex int    `json:"message_index"`
	FromProvider string `json:"from_provider"`
	FromModel    string `json:"from_model"`
	ToProvider   string `json:"to_provider"`
	// ToModel is the model the history was being prepared for.
	//
	// Carried so a reader can tell the two reasons a drop happens apart. A
	// drop where the from and to pair are identical is not a handoff at all:
	// it is a provider that cannot replay its own reasoning, which for a
	// stateless adapter is permanent and expected and happens on every step of
	// every turn. A drop across a differing pair is a real crossing, and is the
	// one an operator can do something about. Reporting both as "lost state in
	// handoff", and marking both degraded, made the degraded signal fire on
	// 100% of steps against a reasoning model — which is how a signal that is
	// supposed to mean "look at this" comes to mean nothing.
	ToModel string `json:"to_model,omitempty"`
	// Blocks names the block kinds removed, e.g. "reasoning".
	Blocks []string `json:"blocks,omitempty"`
	// ReplayState is true when opaque adapter state was discarded.
	ReplayState bool `json:"replay_state"`
	// Emptied reports that removing the non-portable blocks left the message
	// with no content at all, so the message itself was omitted from the
	// history rather than sent as a hollow one no wire accepts.
	Emptied bool `json:"emptied,omitempty"`
	// MergedAdjacentUser reports that omitting this emptied assistant message
	// left adjacent user messages that were merged into a single RoleUser
	// message to preserve strict role alternation on the wire.
	MergedAdjacentUser bool `json:"merged_adjacent_user,omitempty"`
}

// SameTarget reports whether this drop happened while preparing history for
// the very model that produced it. Nothing crossed; the adapter simply has no
// documented way to replay its own model-internal state.
func (d Drop) SameTarget() bool {
	// An unnamed target is not evidence of sameness. A Drop whose provenance
	// nobody recorded has to fall to the louder reading — reporting a real
	// crossing as a routine property of one model is the failure that matters
	// here, and the reverse is only noise.
	if d.ToProvider == "" || d.ToModel == "" || d.FromProvider == "" || d.FromModel == "" {
		return false
	}
	return d.FromProvider == d.ToProvider && d.FromModel == d.ToModel
}

func (d Drop) String() string {
	if d.SameTarget() {
		if d.Emptied && d.MergedAdjacentUser {
			return fmt.Sprintf("message %d: %s/%s cannot replay its own %v; the emptied message was omitted and adjacent user messages were merged",
				d.MessageIndex, d.FromProvider, d.FromModel, d.Blocks)
		}
		return fmt.Sprintf("message %d: %s/%s cannot replay its own %v",
			d.MessageIndex, d.FromProvider, d.FromModel, d.Blocks)
	}
	if d.Emptied {
		if d.MergedAdjacentUser {
			return fmt.Sprintf("message %d: %s/%s left no content portable to %s; the message was omitted and adjacent user messages were merged (blocks=%v replay_state=%v)",
				d.MessageIndex, d.FromProvider, d.FromModel, d.ToProvider, d.Blocks, d.ReplayState)
		}
		return fmt.Sprintf("message %d: %s/%s left no content portable to %s; the message was omitted (blocks=%v replay_state=%v)",
			d.MessageIndex, d.FromProvider, d.FromModel, d.ToProvider, d.Blocks, d.ReplayState)
	}
	return fmt.Sprintf("message %d: %s/%s state not portable to %s (blocks=%v replay_state=%v)",
		d.MessageIndex, d.FromProvider, d.FromModel, d.ToProvider, d.Blocks, d.ReplayState)
}

// ReasoningReplayer is implemented by an adapter that can say whether reasoning
// one of its models produced may be sent back on a later request.
//
// It exists because "same provider and same model" is not the same question as
// "replayable". A hosted API that signs its thinking blocks can replay them; an
// OpenAI-compatible wire has no mechanism to carry them at all, so replaying
// reasoning to the very model that produced it is still wrong — and the wire
// adapter rejects such a message outright, which turns a successful step into a
// failed turn on the step after it.
//
// An adapter that does not implement this is treated as replay-on-same-model,
// which is the behaviour that predates the interface.
type ReasoningReplayer interface {
	ReplayableOn(fromModel, toModel string) bool
}

// HostedFramer is implemented by an adapter that adds something of its own to
// the system prompt or the tools of a request, such as a provider-hosted tool.
// HostedFrame identifies what it adds to req, and is empty when it adds nothing:
// two requests with equal answers get the same additions. A provider that binds
// thinking to history binds these too, so the conversation records them beside
// the tools it declared.
type HostedFramer interface {
	HostedFrame(req Request) string
}

// HostedFrameOf is p's HostedFrame, empty when p adds nothing.
func HostedFrameOf(p Provider, req Request) string {
	if f, ok := p.(HostedFramer); ok {
		return f.HostedFrame(req)
	}
	return ""
}

// TextOnlyToolHistory is implemented by an adapter that can report whether a
// target model requires historical tool calls and tool results to be lowered
// into plain text blocks instead of native tool wire roles.
//
// Completion-only local models run in ToolModeTextFallback: tool schemas are
// injected into the system prompt and <tool_call> blocks are recovered from
// assistant text, so replaying native assistant.tool_calls or role:"tool"
// messages on later turns fails on servers that do not support native tools.
// Lowering tool history in PrepareHistoryFor keeps wire serialization, token
// budgeting, and history inspection aligned on the exact text sent to the model.
//
// The answer may need network discovery (a local server's model listing), so
// it takes the caller's context: a cancelled turn stops waiting on it. A
// wrapping provider forwards ctx unchanged through RequiresTextOnlyToolHistory.
//
// An adapter that does not implement this interface is treated as supporting
// native tool history blocks (returning false).
type TextOnlyToolHistory interface {
	RequiresTextOnlyToolHistory(ctx context.Context, model string) bool
}

// RequiresTextOnlyToolHistory reports whether target/targetModel requires
// historical ToolCallBlock and ToolResultBlock entries to be lowered into text
// blocks by PrepareHistoryFor. ctx bounds any discovery the target does to
// answer; a nil ctx is treated as context.Background().
func RequiresTextOnlyToolHistory(ctx context.Context, target Provider, targetModel string) bool {
	if target == nil {
		return false
	}
	p, ok := target.(TextOnlyToolHistory)
	if !ok {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return p.RequiresTextOnlyToolHistory(ctx, targetModel)
}

// RequestTextOnlyToolHistory is an optional extension of TextOnlyToolHistory
// for adapters whose wire tool mode depends on the specific request being sent
// (such as offered tool schemas or NoToolCalls), not only on the target model.
//
// A wrapping provider forwards ctx and req unchanged through
// RequiresTextOnlyToolHistoryForRequest.
//
// An adapter that does not implement this interface falls back to
// TextOnlyToolHistory via RequiresTextOnlyToolHistory(ctx, target, req.Model).
type RequestTextOnlyToolHistory interface {
	RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req Request) bool
}

// RequiresTextOnlyToolHistoryForRequest reports whether req requires historical
// ToolCallBlock and ToolResultBlock entries to be lowered into text blocks for
// target. When target implements RequestTextOnlyToolHistory, it is consulted
// with req; otherwise this falls back to RequiresTextOnlyToolHistory(ctx,
// target, req.Model). A nil ctx is treated as context.Background().
func RequiresTextOnlyToolHistoryForRequest(ctx context.Context, target Provider, req Request) bool {
	if target == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if p, ok := target.(RequestTextOnlyToolHistory); ok {
		return p.RequiresTextOnlyToolHistoryForRequest(ctx, req)
	}
	return RequiresTextOnlyToolHistory(ctx, target, req.Model)
}

// providerAnthropic is the name the Anthropic adapter reports. It is repeated
// here, not imported, because the adapter imports this package; a test in
// llm/anthropic holds the two together.
const providerAnthropic = "anthropic"

// BindsThinkingToHistory reports whether a provider signs each thinking block
// to the conversation that produced it: the system prompt, the tools and every
// message before the block. Where it does, editing an earlier turn client-side
// invalidates every later block (a 400 for an enforced account), and the way to
// shrink a conversation is the provider's own server-side context editing, which
// the check does not count as an edit because it compares the conversation as
// sent (shared/model-migration.md, "Breaking change 3").
//
// One predicate for both consequences, because they are one fact: a provider
// that binds thinking to history is a provider whose history the harness must
// not rewrite, and whose rewrites must strip what they invalidated. Every other
// provider keeps client-side compaction as it was.
func BindsThinkingToHistory(provider string) bool {
	return provider == providerAnthropic
}

// DropSignedReasoning removes from msg the reasoning a provider binds to the
// conversation that produced it, a block that carries a signature (an encrypted
// block carries its data there), and returns how many went. It is the other
// way history loses reasoning, beside PrepareHistoryFor's model mismatch: there
// the model cannot read the block, here the history before it no longer matches
// the one it was signed against. Reasoning with no signature is left alone.
func DropSignedReasoning(msg Message) (Message, int) {
	kept := make([]ContentBlock, 0, len(msg.Content))
	dropped := 0
	for _, block := range msg.Content {
		if r, ok := block.(ReasoningBlock); ok && r.Signature != "" {
			dropped++
			continue
		}
		kept = append(kept, block)
	}
	if dropped == 0 {
		return msg, 0
	}
	msg.Content = kept
	return msg, dropped
}

// BlockSendable reports whether a block has a wire form that carries anything:
// text with something other than whitespace, reasoning that is redacted or has
// the signature that makes it replayable, and every other kind of block. A
// text block with no text and thinking cut off before its signature arrived
// are the blocks an adapter has to drop, because journals on disk hold them
// and no wire accepts them.
func BlockSendable(block ContentBlock) bool {
	switch b := block.(type) {
	case TextBlock:
		return strings.TrimSpace(b.Text) != ""
	case ReasoningBlock:
		return b.Redacted || b.Signature != ""
	default:
		return true
	}
}

// HasSendableContent reports whether the message survives encoding: at least
// one of its blocks is BlockSendable. An assistant message that does not is
// omitted from the wire, so it neither answers a mid-conversation system
// message nor separates it from the next user message. This is the one
// predicate the log's projection, its wire state, the stale-reasoning pass and
// the Anthropic encoder share, so they agree on which messages exist.
func (m Message) HasSendableContent() bool {
	return slices.ContainsFunc(m.Content, BlockSendable)
}

// MessageReasoningReplayable reports whether msg's reasoning blocks and
// provenance replay state will be kept when sent to target/targetModel.
//
// This is the single replayability rule shared by PrepareHistoryFor (wire
// stripping) and agent compaction token counting. A nil target, a non-assistant
// message, or an assistant message without provenance is treated as replayable
// because PrepareHistoryFor leaves it untouched.
func MessageReasoningReplayable(msg Message, target Provider, targetModel string) bool {
	if target == nil || msg.Role != RoleAssistant || msg.Provenance == nil {
		return true
	}
	if msg.Provenance.Provider != target.Name() {
		return false
	}
	if replayer, ok := target.(ReasoningReplayer); ok {
		return replayer.ReplayableOn(msg.Provenance.Model, targetModel)
	}
	return msg.Provenance.Model == targetModel
}

// ReplayHistory holds the output of Stage 1 history preparation: non-replayable
// reasoning blocks and emptied assistant messages have been stripped, while
// ToolCallBlock and ToolResultBlock entries remain structured so pre-send
// passes such as compaction planning can inspect them.
//
// Call LowerToolHistory or LowerToolHistoryContext right before wire
// serialization when the target requires text-only tool history.
type ReplayHistory struct {
	Messages []Message
	Drops    []Drop

	// emptiedBefore maps an index in Messages to the indices in Drops of
	// emptied assistant messages that immediately preceded it. Stage 2 uses
	// this to set Drop.MergedAdjacentUser if lowering turns the preceding
	// message into a text-only user message that then merges with Messages[i].
	emptiedBefore map[int][]int
}

// FilterReplayHistoryFor runs Stage 1 of history preparation: it strips
// non-replayable reasoning blocks and ReplayState, drops assistant messages
// emptied by that stripping, and coalesces adjacent text-only user messages,
// while leaving ToolCallBlock and ToolResultBlock entries structured.
func FilterReplayHistoryFor(messages []Message, target Provider, targetModel string) ReplayHistory {
	if target == nil {
		// A nil provider is a programming error, not a history transformation.
		// Returning nil here silently discarded every message — the turn then
		// went out with no context at all and nothing said why. Hand the
		// messages back untouched and let the caller fail on the nil provider
		// it actually has.
		return ReplayHistory{Messages: messages}
	}
	return filterReplayHistory(messages, target, targetModel)
}

// LowerToolHistory runs Stage 2 of history preparation using context.Background():
// when target requires text-only tool history for targetModel, it lowers
// ToolCallBlock and ToolResultBlock entries via LowerMessageToolBlocks and
// normalizes any newly adjacent text-only user messages.
func (h ReplayHistory) LowerToolHistory(target Provider, targetModel string) ([]Message, []Drop) {
	return h.LowerToolHistoryContext(context.Background(), target, targetModel)
}

// LowerToolHistoryContext runs Stage 2 of history preparation, propagating ctx
// to context-aware provider checks such as TextOnlyToolHistory. When
// RequiresTextOnlyToolHistory is false (or target is nil), h.Messages and
// h.Drops are returned untouched.
func (h ReplayHistory) LowerToolHistoryContext(ctx context.Context, target Provider, targetModel string) ([]Message, []Drop) {
	if target == nil {
		return h.Messages, h.Drops
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !RequiresTextOnlyToolHistory(ctx, target, targetModel) {
		return h.Messages, h.Drops
	}
	return lowerToolHistory(h.Messages, h.Drops, h.emptiedBefore)
}

// LowerToolHistoryForRequest runs Stage 2 of history preparation using the
// request-aware check RequiresTextOnlyToolHistoryForRequest. When target does
// not require text-only tool history for req (or target is nil), h.Messages and
// h.Drops are returned untouched.
func (h ReplayHistory) LowerToolHistoryForRequest(ctx context.Context, target Provider, req Request) ([]Message, []Drop) {
	if target == nil {
		return h.Messages, h.Drops
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if !RequiresTextOnlyToolHistoryForRequest(ctx, target, req) {
		return h.Messages, h.Drops
	}
	return lowerToolHistory(h.Messages, h.Drops, h.emptiedBefore)
}

// PrepareHistoryFor adapts a message history for a target adapter and model.
//
// An assistant message keeps its ReplayState and its reasoning blocks only when
// the target adapter owns the provider that produced it, and only when that
// adapter says the reasoning is replayable. An adapter that does not implement
// ReasoningReplayer is treated as replayable on the exact model that produced
// the reasoning only, so a sibling model on the same provider drops it. An
// adapter that does implement it is asked, and its answer decides: Anthropic
// replays to any model that reasons (anthropic.ReplayableOn), because the API
// itself drops what the target cannot read. A different provider always drops.
//
// Returns the adapted history and every drop, so the caller can log what was
// lost rather than discovering it as a quality regression.
func PrepareHistoryFor(messages []Message, target Provider, targetModel string) ([]Message, []Drop) {
	return PrepareHistoryForContext(context.Background(), messages, target, targetModel)
}

// PrepareHistoryForContext adapts a message history for a target adapter and
// model, propagating ctx to context-aware provider checks such as
// TextOnlyToolHistory.
func PrepareHistoryForContext(ctx context.Context, messages []Message, target Provider, targetModel string) ([]Message, []Drop) {
	if target == nil {
		return messages, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return FilterReplayHistoryFor(messages, target, targetModel).LowerToolHistoryContext(ctx, target, targetModel)
}

func filterReplayHistory(messages []Message, target Provider, targetModel string) ReplayHistory {
	out := make([]Message, 0, len(messages))
	var drops []Drop
	var pendingEmptied []int
	var emptiedBefore map[int][]int
	targetProvider := target.Name()

	appendNormalized := func(msg Message) {
		if len(out) > 0 && isTextOnlyUser(out[len(out)-1]) && isTextOnlyUser(msg) {
			prev := out[len(out)-1]
			merged := make([]ContentBlock, 0, len(prev.Content)+len(msg.Content))
			merged = append(merged, prev.Content...)
			merged = append(merged, msg.Content...)
			out[len(out)-1] = Message{
				Role:    RoleUser,
				Content: merged,
			}
			for _, idx := range pendingEmptied {
				drops[idx].MergedAdjacentUser = true
			}
			pendingEmptied = pendingEmptied[:0]
			return
		}
		if len(out) > 0 && len(pendingEmptied) > 0 {
			if emptiedBefore == nil {
				emptiedBefore = make(map[int][]int)
			}
			copied := make([]int, len(pendingEmptied))
			copy(copied, pendingEmptied)
			emptiedBefore[len(out)] = copied
		}
		out = append(out, msg)
		pendingEmptied = pendingEmptied[:0]
	}

	for i, msg := range messages {
		if msg.Role != RoleAssistant || msg.Provenance == nil || MessageReasoningReplayable(msg, target, targetModel) {
			appendNormalized(msg)
			continue
		}

		drop := Drop{
			MessageIndex: i,
			FromProvider: msg.Provenance.Provider,
			FromModel:    msg.Provenance.Model,
			ToProvider:   targetProvider,
			ToModel:      targetModel,
		}

		// Not replayable here: the exact model that produced it (no
		// ReasoningReplayer), or whatever the adapter's ReplayableOn refused.
		filtered := make([]ContentBlock, 0, len(msg.Content))
		for _, block := range msg.Content {
			if block.Kind() == KindReasoning {
				drop.Blocks = append(drop.Blocks, string(KindReasoning))
				continue
			}
			filtered = append(filtered, block)
		}
		if len(msg.Provenance.ReplayState) > 0 {
			drop.ReplayState = true
		}

		// Stripping reasoning can empty the message, and an assistant message
		// with no content is not something any wire can carry: the
		// OpenAI-compatible encoder refuses it and the turn dies with "message
		// has no sendable content".
		//
		// It is reachable, not theoretical. A local server that is cut off
		// inside a <think> block yields a message whose only block is
		// reasoning, and llm/local reports reasoning as never replayable — so
		// the step that ran out of room poisons every later request in the
		// session, including after a --resume, because the message is in the
		// log for good.
		//
		// Such a message carries nothing the target can read, so it is dropped
		// rather than sent hollow. If dropping it leaves two adjacent user
		// messages, appendNormalized merges them into one RoleUser message and
		// marks this drop with MergedAdjacentUser so callers and logs can trace
		// why they were combined. session.AssertModelVisible allows for both
		// the omission and the contiguous user merge.
		if len(filtered) == 0 {
			drop.Emptied = true
			drops = append(drops, drop)
			pendingEmptied = append(pendingEmptied, len(drops)-1)
			continue
		}

		kept := msg
		kept.Content = filtered
		// The provenance itself is preserved so the log still records who
		// produced the message; only the non-portable payload goes.
		kept.Provenance = &AssistantProvenance{
			Provider: msg.Provenance.Provider,
			Model:    msg.Provenance.Model,
		}
		appendNormalized(kept)

		if len(drop.Blocks) > 0 || drop.ReplayState {
			drops = append(drops, drop)
		}
	}
	return ReplayHistory{
		Messages:      out,
		Drops:         drops,
		emptiedBefore: emptiedBefore,
	}
}

func lowerToolHistory(messages []Message, drops []Drop, emptiedBefore map[int][]int) ([]Message, []Drop) {
	out := make([]Message, 0, len(messages))
	outDrops := drops
	clonedDrops := false

	for i, msg := range messages {
		msg = LowerMessageToolBlocks(msg)
		if len(out) > 0 && isTextOnlyUser(out[len(out)-1]) && isTextOnlyUser(msg) {
			prev := out[len(out)-1]
			merged := make([]ContentBlock, 0, len(prev.Content)+len(msg.Content))
			merged = append(merged, prev.Content...)
			merged = append(merged, msg.Content...)
			out[len(out)-1] = Message{
				Role:    RoleUser,
				Content: merged,
			}
			if idxs := emptiedBefore[i]; len(idxs) > 0 {
				if !clonedDrops {
					outDrops = make([]Drop, len(drops))
					copy(outDrops, drops)
					clonedDrops = true
				}
				for _, idx := range idxs {
					outDrops[idx].MergedAdjacentUser = true
				}
			}
			continue
		}
		out = append(out, msg)
	}
	return out, outDrops
}

// LowerMessageToolBlocks rewrites ToolCallBlock entries into <tool_call>
// TextBlock content and ToolResultBlock entries into <tool_response> TextBlock
// content without mutating msg.Content. Messages with no tool blocks are
// returned untouched.
func LowerMessageToolBlocks(msg Message) Message {
	hasToolBlock := false
	for _, block := range msg.Content {
		switch block.(type) {
		case ToolCallBlock, ToolResultBlock:
			hasToolBlock = true
		}
		if hasToolBlock {
			break
		}
	}
	if !hasToolBlock {
		return msg
	}

	lowered := make([]ContentBlock, 0, len(msg.Content))
	prevWasLoweredCall := false
	for _, block := range msg.Content {
		switch b := block.(type) {
		case ToolCallBlock:
			text := formatTextToolCall(b)
			if msg.Role == RoleAssistant && len(lowered) > 0 {
				if prev, ok := lowered[len(lowered)-1].(TextBlock); ok && prev.Text != "" && !strings.HasSuffix(prev.Text, "\n") {
					text = "\n" + text
				}
			}
			lowered = append(lowered, TextBlock{Text: text})
			prevWasLoweredCall = true
		case ToolResultBlock:
			text, extras := formatTextToolResult(b)
			lowered = append(lowered, TextBlock{Text: text})
			lowered = append(lowered, extras...)
			prevWasLoweredCall = false
		case TextBlock:
			if msg.Role == RoleAssistant && prevWasLoweredCall && b.Text != "" && !strings.HasPrefix(b.Text, "\n") {
				b = TextBlock{Text: "\n" + b.Text}
			}
			lowered = append(lowered, b)
			prevWasLoweredCall = false
		default:
			lowered = append(lowered, block)
			prevWasLoweredCall = false
		}
	}
	out := msg
	out.Content = lowered
	return out
}

type textToolCallPayload struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// formatTextToolCall renders a ToolCallBlock in the deterministic <tool_call>
// JSON format expected by text-fallback models and prompt instructions.
func formatTextToolCall(call ToolCallBlock) string {
	args := normalizeToolCallArguments(call.Arguments)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(textToolCallPayload{
		Name:      call.Name,
		Arguments: args,
	}); err != nil {
		// Fallback should be unreachable because args is valid JSON.
		return fmt.Sprintf("<tool_call>\n{\"name\":%q,\"arguments\":{}}\n</tool_call>", call.Name)
	}
	payload := strings.TrimRight(buf.String(), "\n")
	return "<tool_call>\n" + payload + "\n</tool_call>"
}

func normalizeToolCallArguments(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage(`{}`)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err == nil {
		return json.RawMessage(compact.Bytes())
	}
	// Preserve malformed raw arguments deterministically as a JSON string
	// rather than failing or dropping them.
	if encoded, err := json.Marshal(string(trimmed)); err == nil {
		return json.RawMessage(encoded)
	}
	return json.RawMessage(`{}`)
}

// formatTextToolResult renders a ToolResultBlock in the deterministic
// <tool_response> format paired with <tool_call> in text-fallback mode. Any
// non-text inner blocks (such as images) are returned separately so capability
// validation still observes them.
func formatTextToolResult(result ToolResultBlock) (string, []ContentBlock) {
	var body strings.Builder
	var extras []ContentBlock
	for _, inner := range result.Content {
		if t, ok := inner.(TextBlock); ok {
			body.WriteString(t.Text)
		} else {
			extras = append(extras, inner)
		}
	}
	content := body.String()
	if result.IsError {
		if content == "" {
			content = "ERROR:"
		} else {
			content = "ERROR: " + content
		}
	}
	if content == "" {
		return "<tool_response>\n</tool_response>", extras
	}
	if strings.HasSuffix(content, "\n") {
		return "<tool_response>\n" + content + "</tool_response>", extras
	}
	return "<tool_response>\n" + content + "\n</tool_response>", extras
}

// isTextOnlyUser reports whether msg is a RoleUser message containing one or
// more TextBlock items and no other block kinds. Messages carrying
// ToolResultBlock or ImageBlock items are excluded so OpenAI-compatible wire
// serialization (which emits tool results as separate role:"tool" messages)
// and multimodal turns remain intact.
func isTextOnlyUser(msg Message) bool {
	if msg.Role != RoleUser || len(msg.Content) == 0 {
		return false
	}
	for _, block := range msg.Content {
		if _, ok := block.(TextBlock); !ok {
			return false
		}
	}
	return true
}
