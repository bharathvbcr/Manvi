package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

type stream struct {
	// ctx is the request's context, bound by Stream through bindContext. Once
	// it is done, Next and Response report its error rather than serving what
	// is already buffered as though the caller were still waiting.
	ctx   context.Context
	sse   *transport.SSE
	model string
	name  string
	// maxTokensApplied is the output bound this request carried, carried back
	// so the caller can tell a response that ran to its budget from one the
	// server merely labelled "stop". See llm.Response.MaxTokensApplied.
	maxTokensApplied int
	// tools are the schemas the request offered. They are the authority on how
	// to type a parameter recovered from a text-shaped tool call, where the
	// wire carries no types at all.
	tools []llm.ToolSchema

	text      strings.Builder
	reasoning strings.Builder
	assembler callAssembler
	idGen     *callIDGenerator
	filter    tagFilter
	pending   []llm.Chunk

	stopReason llm.StopReason
	usage      llm.Usage
	// finished is set when a choice carried a finish_reason, the wire's own
	// statement that the model stopped. With the [DONE] sentinel it is one of
	// the two ways a stream can legitimately end; a stream that closed with
	// neither was cut off.
	finished bool
	// textFallback is Options.TextToolFallback for this stream.
	textFallback bool
	// repaired records that a tool call's arguments were rewritten to make them
	// valid JSON, so the settled response can say so. See sanitizeJSONArguments.
	repaired bool
	// responseFormatDropped records that the server rejected the request's
	// response_format and the request was sent again without it.
	responseFormatDropped bool
	// responseFormatOmitted is why the request's response_format was left off
	// the wire (a text-prompt tool step). Reported as
	// Decoding.ResponseFormatOmitted.
	responseFormatOmitted string
	// constrainedToolsSkipped is the reason, if any, the local adapter sent
	// this request without constrained tool decoding although the experiment
	// was switched on. Reported as Decoding.ConstrainedToolsSkipped.
	constrainedToolsSkipped string
	done                    bool
	failure                 error
	// fallbackFormat names the shape a tool call had to be recovered from,
	// when the server did not parse it. Empty is the healthy case.
	fallbackFormat FallbackFormat
	// malformed collects calls that could not be reconstructed, so the loop can
	// tell the model rather than the turn dying on a truncated response.
	malformed []MalformedCall
	// settled caches what Response assembled, so asking twice answers twice
	// with the same value. It used to append to s.malformed on every call: a
	// caller that logged, rendered and then persisted one response reported the
	// same broken call three times, and the count grew with the number of
	// readers rather than with the number of faults. A settled response is a
	// value; reading it must not change it.
	settled *llm.Response
	// blockIndex counts emitted blocks so chunks from one logical block share
	// an index, which is what a renderer groups on.
	nextIndex int
	textIndex int
	reasonIdx int
}

// newStream is the only place a stream is built, so every stream that exists
// carries the provider's stall watchdog and prefill declaration.
//
// It takes the whole Options rather than the two fields it reads: the previous
// shape built an unwatched stream here and then replaced its reader in Stream,
// which allocated the reader's megabyte buffer twice and left this constructor
// producing a stream that would wait on a wedged server forever. A caller that
// used it directly — every test that did — was exercising a stream production
// never builds.
func newStream(body io.ReadCloser, model string, tools []llm.ToolSchema, opts Options, maxTokensApplied int) *stream {
	st := &stream{
		sse:              transport.NewSSEWithStall(body, DoneSentinel, opts.StallTimeout, opts.stallClock),
		model:            model,
		name:             opts.Name,
		tools:            tools,
		textIndex:        -1,
		reasonIdx:        -1,
		maxTokensApplied: maxTokensApplied,
	}
	st.assembler.init()
	st.filter.assumePrefill = opts.AssumeReasoningPrefill
	st.textFallback = opts.TextToolFallback
	return st
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content *string `json:"content"`
			// Two spellings, one meaning. DeepSeek, vLLM and omlx send
			// "reasoning_content"; ollama sends "reasoning". Reading only the
			// first threw away every reasoning token ollama produced — with
			// llm.local.supports_reasoning on and an effort tier requested and
			// paid for, the thinking never reached the transcript at all — and
			// it left the prefill contradiction in outOfBandReasoning blind on
			// that server, which is the difference between an answer and an
			// empty turn.
			ReasoningContent *string        `json:"reasoning_content"`
			Reasoning        *string        `json:"reasoning"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			// CachedTokens is how much of the prompt the server served from its
			// prefix cache. On a local server this is the single most useful
			// number the wire carries: it is the difference between a step that
			// re-prefills the whole conversation and one that does not, and
			// without it a harness cannot tell that it is invalidating the
			// cache on every step.
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails *struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	// Timings is not in the OpenAI schema; MLX and llama.cpp both add it, and
	// it is the only throughput signal available to a caller that is not
	// timing the socket itself.
	Timings *struct {
		PredictedPerSecond float64 `json:"predicted_per_second"`
		PromptPerSecond    float64 `json:"prompt_per_second"`
		PromptMS           float64 `json:"prompt_ms"`
		PromptEvalDuration float64 `json:"prompt_eval_duration"`
	} `json:"timings"`
	// PromptEvalDuration is Ollama's top-level prompt evaluation duration in
	// nanoseconds, when forwarded on OpenAI-compatible streams.
	PromptEvalDuration float64    `json:"prompt_eval_duration"`
	Error              *wireError `json:"error"`
}

// wireError is the error field, which is not one shape.
//
// OpenAI documents an object with a message. Local servers do not all agree:
// several send a bare string, and one of them ended a real 10-minute agent turn
// here — the strict struct failed to decode `"error":"..."`, the whole stream
// was abandoned as undecodable, and the work was lost to a difference in how
// the server spelled a message it was only reporting in passing.
//
// So both shapes are accepted, and anything else is kept verbatim rather than
// dropped. An error the harness cannot parse is still an error the operator
// needs to see; discarding it would turn a server-side failure into a silent
// stall.
type wireError struct {
	Message string
	Code    any
	Type    string
}

func (e *wireError) UnmarshalJSON(data []byte) error {
	var asString string
	if err := json.Unmarshal(data, &asString); err == nil {
		e.Message = asString
		return nil
	}
	var asObject struct {
		Message string `json:"message"`
		Code    any    `json:"code"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(data, &asObject); err == nil {
		e.Message, e.Code, e.Type = asObject.Message, asObject.Code, asObject.Type
		if e.Message == "" {
			// An object with no message field still carries the fault; showing
			// the raw JSON beats reporting an empty error.
			e.Message = string(data)
		}
		return nil
	}
	e.Message = string(data)
	return nil
}

// bindContext ties the stream to the request's context.
func (s *stream) bindContext(ctx context.Context) *stream {
	s.ctx = ctx
	s.sse.WithContext(ctx)
	return s
}

// withCallIDPrefix scopes synthetic tool-call IDs minted by this stream (both
// streamed no-ID calls and text-fallback recoveries) to the caller's prefix.
func (s *stream) withCallIDPrefix(prefix string) *stream {
	gen := newCallIDGenerator(prefix)
	s.idGen = gen
	s.assembler.setIDGenerator(gen)
	return s
}

func (s *stream) Next() (llm.Chunk, error) {
	for {
		if s.ctx != nil {
			if err := s.ctx.Err(); err != nil {
				s.failure = err
				return llm.Chunk{}, err
			}
		}
		if len(s.pending) > 0 {
			chunk := s.pending[0]
			if len(s.pending) == 1 {
				// Drained: keep the backing array for the next frame's chunks.
				// Re-slicing past the last element left no capacity, so every
				// frame allocated a fresh one.
				s.pending = s.pending[:0]
			} else {
				s.pending = s.pending[1:]
			}
			return chunk, nil
		}
		if s.failure != nil {
			return llm.Chunk{}, s.failure
		}
		event, err := s.sse.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				// A stream that died mid-flight settles as that failure. Without
				// this the reader's error is known only to whoever called Next,
				// and Response answers "called before the stream was exhausted"
				// — which blames the caller for a server that went silent, and
				// sends an operator looking for a bug in the harness.
				s.failure = transport.StreamReadError(s.name, err)
				return llm.Chunk{}, s.failure
			}
			s.done = true
			if fl := s.filter.flush(); fl.text != "" || fl.reasoning != "" {
				if fl.text != "" {
					if s.textIndex < 0 {
						s.textIndex = s.nextIndex
						s.nextIndex++
					}
					s.text.WriteString(fl.text)
					return llm.Chunk{Kind: llm.ChunkText, BlockIndex: s.textIndex, Text: fl.text}, nil
				}
				if fl.reasoning != "" {
					if s.reasonIdx < 0 {
						s.reasonIdx = s.nextIndex
						s.nextIndex++
					}
					s.reasoning.WriteString(fl.reasoning)
					return llm.Chunk{Kind: llm.ChunkReasoning, BlockIndex: s.reasonIdx, Text: fl.reasoning}, nil
				}
			}
			// io.EOF is a finished stream only when the wire said so: a
			// finish_reason, or the [DONE] sentinel. Without either the
			// connection simply closed, and settling that as StopOther would
			// promote whatever tool calls had arrived — with whatever
			// arguments had arrived — to a turn the agent runs. It is a
			// failure that carries no response; UsageSoFar answers for the
			// budget.
			if !s.finished && !s.sse.Terminated() {
				s.failure = transport.TruncatedStream(s.name, "finish_reason or [DONE]")
				return llm.Chunk{}, s.failure
			}
			if flushed := s.assembler.flush(); len(flushed) > 0 {
				s.pending = append(s.pending, flushed...)
				continue
			}
			return llm.Chunk{}, err
		}

		var chunk wireChunk
		if err := json.Unmarshal(event.Data, &chunk); err != nil {
			s.failure = fmt.Errorf("%s: undecodable stream chunk: %w", s.name, err)
			return llm.Chunk{}, s.failure
		}
		if chunk.Error != nil {
			message := formatWireError(s.name, chunk.Error)
			s.failure = transport.StreamFailure(s.name, message, 0, retryableWireError(chunk.Error))
			return llm.Chunk{}, s.failure
		}
		if chunk.Usage != nil {
			s.usage.InputTokens = chunk.Usage.PromptTokens
			s.usage.OutputTokens = chunk.Usage.CompletionTokens
			if d := chunk.Usage.PromptTokensDetails; d != nil {
				s.usage.CacheReadTokens = d.CachedTokens
			}
			if d := chunk.Usage.CompletionTokensDetails; d != nil {
				s.usage.ReasoningTokens = d.ReasoningTokens
			}
		}
		if chunk.Timings != nil {
			if isFinitePositive(chunk.Timings.PredictedPerSecond) {
				s.usage.OutputTokensPerSecond = chunk.Timings.PredictedPerSecond
			}
			if isFinitePositive(chunk.Timings.PromptPerSecond) {
				s.usage.PromptTokensPerSecond = chunk.Timings.PromptPerSecond
			}
			switch {
			case isFinitePositive(chunk.Timings.PromptMS):
				s.usage.PromptEvalMS = chunk.Timings.PromptMS
			case isFinitePositive(chunk.Timings.PromptEvalDuration):
				s.usage.PromptEvalMS = chunk.Timings.PromptEvalDuration / 1e6
			}
		}
		if s.usage.PromptEvalMS == 0 && isFinitePositive(chunk.PromptEvalDuration) {
			s.usage.PromptEvalMS = chunk.PromptEvalDuration / 1e6
		}
		if len(chunk.Choices) == 0 {
			// A usage-only frame, which is what include_usage produces at the
			// end of the stream.
			continue
		}

		choice := chunk.Choices[0]
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			s.stopReason = mapFinishReason(*choice.FinishReason)
			s.finished = true
		}

		// Every branch below queues rather than returning, and the loop head
		// drains the queue. One delta may legitimately carry reasoning, text
		// and tool-call fragments together; returning from the first branch
		// that matched dropped the rest of that frame on the floor.
		if reasoning := deltaReasoning(choice.Delta.ReasoningContent, choice.Delta.Reasoning); reasoning != "" {
			// The server is separating reasoning itself, so the content
			// channel is not inside an assumed thinking block. See
			// tagFilter.outOfBandReasoning.
			s.filter.outOfBandReasoning()
			if s.reasonIdx < 0 {
				s.reasonIdx = s.nextIndex
				s.nextIndex++
			}
			s.reasoning.WriteString(reasoning)
			s.pending = append(s.pending, llm.Chunk{
				Kind: llm.ChunkReasoning, BlockIndex: s.reasonIdx,
				Text: reasoning,
			})
		}

		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			filtered := s.filter.feed(*choice.Delta.Content)
			for _, fc := range filtered {
				if fc.reasoning != "" {
					if s.reasonIdx < 0 {
						s.reasonIdx = s.nextIndex
						s.nextIndex++
					}
					s.reasoning.WriteString(fc.reasoning)
					s.pending = append(s.pending, llm.Chunk{
						Kind:       llm.ChunkReasoning,
						BlockIndex: s.reasonIdx,
						Text:       fc.reasoning,
					})
				}
				if fc.text != "" {
					if s.textIndex < 0 {
						s.textIndex = s.nextIndex
						s.nextIndex++
					}
					s.text.WriteString(fc.text)
					s.pending = append(s.pending, llm.Chunk{
						Kind:       llm.ChunkText,
						BlockIndex: s.textIndex,
						Text:       fc.text,
					})
				}
			}
		}

		s.applyToolCalls(choice.Delta.ToolCalls)

		// Checked once per frame rather than per write, and by setting the
		// failure rather than returning it, so the chunks this frame already
		// queued still reach the caller before the refusal does — the loop
		// head drains pending first and reports the failure after.
		if over := s.decodedBytes(); over > MaxDecodedResponseBytes && s.failure == nil {
			s.failure = fmt.Errorf(
				"%s: the response exceeded the %d-byte decode limit (%d bytes and still arriving); "+
					"the server is generating past any max_tokens it was given",
				s.name, MaxDecodedResponseBytes, over)
		}
	}
}

// decodedBytes is everything this stream is holding from the response so far.
//
// "Everything" now includes the per-call bookkeeping, not just the content. It
// counted text, reasoning, argument bytes and the filter's carry, and a stream
// of tool_calls fragments that each carried a fresh id and no argument bytes
// created an accumulator, three map entries and a callOrder slot per fragment
// while adding nothing to the total: 400,000 accumulators and 98 MiB of heap
// with this function returning 0 and the 4MiB cap never firing. The cap is
// documented as counting every field together precisely so the runaway cannot
// pick an uncounted one, and an uncounted one is what this was.
//
// Each open call is charged transport.RetainedAccumulatorBytes for the fixed
// cost of existing, plus the id and name it retains, plus its arguments —
// argBytes and callBytes are those tallies, kept as the stream runs. The same
// rule is applied by the anthropic and gemini decoders.
func (s *stream) decodedBytes() int {
	return s.text.Len() + s.reasoning.Len() + s.assembler.retainedBytes() + len(s.filter.carry)
}

// applyToolCalls folds a delta's tool-call fragments into the assembler and
// queues any emitted chunks onto s.pending.
func (s *stream) applyToolCalls(deltas []wireToolCall) {
	chunks := s.assembler.apply(deltas, func() int {
		idx := s.nextIndex
		s.nextIndex++
		return idx
	})
	if len(chunks) > 0 {
		s.pending = append(s.pending, chunks...)
	}
}

// effectiveStopReason returns the stop reason for settling tool calls.
//
// Some OpenAI-compatible servers (such as omlx 0.6.2) emit finish_reason="stop"
// even when generation reached the requested max_tokens cap. Cross-checking
// reported output usage against maxTokensApplied ensures capped streams skip
// JSON repair and classify truncated tool calls as cut by the output limit
// while preserving the wire's raw stopReason on Response.StopReason.
func (s *stream) effectiveStopReason() llm.StopReason {
	if llm.HitOutputCap(s.stopReason, s.usage.OutputTokens, s.maxTokensApplied) {
		return llm.StopMaxTokens
	}
	return s.stopReason
}

func (s *stream) Response() (llm.Response, error) {
	if s.ctx != nil {
		if err := s.ctx.Err(); err != nil {
			return llm.Response{}, err
		}
	}
	if s.failure != nil {
		return llm.Response{}, s.failure
	}
	if !s.done {
		return llm.Response{}, fmt.Errorf("%s: Response called before the stream was exhausted", s.name)
	}
	if s.settled != nil {
		return *s.settled, nil
	}

	msg := llm.Message{
		Role:       llm.RoleAssistant,
		Provenance: &llm.AssistantProvenance{Provider: s.name, Model: s.model},
	}
	if s.reasoning.Len() > 0 {
		// Carried with no signature: this wire documents no way to replay it,
		// so PrepareHistoryFor will strip it on the next turn and report the drop.
		// Recording it here keeps the session log complete.
		msg.Content = append(msg.Content, llm.ReasoningBlock{Text: s.reasoning.String()})
	}

	effectiveStop := s.effectiveStopReason()

	// A call whose arguments did not survive the stream is reported as a
	// malformed call rather than as a failed request.
	//
	// The difference matters most on a local server, which truncates far more
	// readily than a hosted one — mlx-vlm stops at 2048 output tokens by
	// default. Returning an error here ended the whole turn on a response that
	// merely ran out of room, discarding every completed step with it. Carried
	// through as a malformed call, the loop hands the model an error result it
	// can act on: shorten the arguments, or make one call instead of three.
	s.assembler.flush()
	ordered := s.assembler.ordered()
	// Calls are settled first, together, because whether one may dispatch can
	// depend on another: two calls sharing an id are both refused.
	accs := make([]*callAccumulator, len(ordered))
	ids := make([]llm.CallID, len(ordered))
	settlements := make([]llm.CallSettlement, len(ordered))
	for i, acc := range ordered {
		if acc == nil {
			// callOrder holds only slots that were opened; refuse rather than
			// dereference if that ever stops being true.
			settlements[i] = llm.CallSettlement{Verdict: llm.CallUnusable, Reason: "arrived with no accumulated state"}
			accs[i] = &callAccumulator{}
			continue
		}
		accs[i], ids[i] = acc, llm.CallID(acc.id)
		// Local servers rewrite their arguments often enough that the repaired
		// text, not the wire's, is what the rule judges, except when the output
		// limit ended the response: a repair that extracts a first object out of
		// a stream the limit cut is a guess at what the model meant to send, and
		// the rule treats the raw bytes as the cut they are. Empty arguments stay
		// empty: whether an empty payload may be believed is the rule's call,
		// because only it knows how the stream ended.
		raw := acc.args.String()
		args := raw
		if strings.TrimSpace(raw) != "" && effectiveStop != llm.StopMaxTokens {
			repairedArgs, repaired := sanitizeJSONArgumentsReport(raw)
			if repaired {
				s.repaired = true
			}
			args = string(repairedArgs)
		}
		// What a complete call is, is decided once for every adapter; see
		// llm.SettleCall. This wire never frames a call, so the stream's own
		// terminal frame (already required above) is all the framing there is.
		settlements[i] = llm.SettleCall(llm.CallEvidence{
			ID: ids[i], Name: acc.name, Arguments: args,
			Framing: llm.FramingNone, Stop: effectiveStop,
		})
	}
	duplicateIDsRefused := llm.RefuseDuplicateIDs(ids, settlements)
	var wireCalls []llm.ToolCallBlock
	validWireCalls := 0
	for i, acc := range accs {
		settled := settlements[i]
		if settled.Verdict != llm.CallComplete {
			// Reported rather than refused, on this wire only. A local server
			// truncates far more readily than a hosted one (mlx-vlm stops at 2048
			// output tokens by default), and returning an error ended the whole
			// turn on a response that merely ran out of room, discarding every
			// completed step with it. Carried through as a malformed call, the
			// loop hands the model a result it can act on.
			reason := settled.Reason
			if settled.Verdict == llm.CallUnusable {
				reason = "the tool call " + reason
			}
			s.malformed = append(s.malformed, MalformedCall{
				ID: llm.CallID(acc.id), Name: acc.name, Reason: reason,
			})
			continue
		}
		validWireCalls++
		wireCalls = append(wireCalls, llm.ToolCallBlock{
			ID: llm.CallID(acc.id), Name: acc.name, Arguments: settled.Arguments,
		})
	}

	visibleText := s.text.String()
	var fallbackCalls []llm.ToolCallBlock

	// Inspect visible text for fallback tool calls — but only for a server
	// declared not to parse them reliably. A server that does parse them (every
	// hosted provider) never leaves a call in the text, so anything in the text
	// that looks like one is the model quoting an example, and running it would
	// execute prose. When wire settlement already produced valid tool calls,
	// only explicit <tool_call> blocks are extracted so markdown fenced JSON
	// examples alongside a valid wire call stay prose.
	if s.textFallback && len(s.tools) > 0 && visibleText != "" {
		var (
			cleaned     string
			extracted   []llm.ToolCallBlock
			fbMalformed []MalformedCall
			format      FallbackFormat
		)
		if validWireCalls == 0 {
			cleaned, extracted, fbMalformed, format = extractFallbackToolCallsWithIDs(visibleText, s.tools, s.idGen, effectiveStop)
		} else {
			cleaned, extracted, fbMalformed, format = extractTaggedFallbackToolCallsWithIDs(visibleText, s.tools, s.idGen, effectiveStop)
		}
		if len(extracted) > 0 || len(fbMalformed) > 0 {
			visibleText = cleaned
			fallbackCalls = extracted
			s.fallbackFormat = format
			s.malformed = append(s.malformed, fbMalformed...)
		}
	}

	if visibleText != "" {
		msg.Content = append(msg.Content, llm.TextBlock{Text: visibleText})
	}

	for _, wc := range wireCalls {
		msg.Content = append(msg.Content, wc)
	}

	for _, fb := range fallbackCalls {
		msg.Content = append(msg.Content, fb)
	}

	stop := s.stopReason
	if stop == "" {
		stop = llm.StopOther
	}
	// A finish reason of "stop" or "other" alongside tool calls means the turn ends with
	// tools pending; the neutral vocabulary distinguishes those, and the loop
	// branches on it.
	totalCalls := validWireCalls + len(fallbackCalls)
	if totalCalls > 0 && (stop == llm.StopEndTurn || stop == llm.StopOther) {
		stop = llm.StopToolUse
	}
	malformed := make([]llm.MalformedCall, 0, len(s.malformed))
	for _, m := range s.malformed {
		malformed = append(malformed, llm.MalformedCall{ID: m.ID, Name: m.Name, Reason: m.Reason})
	}
	s.settled = &llm.Response{
		Message:          msg,
		StopReason:       stop,
		Usage:            s.usage,
		Malformed:        malformed,
		MaxTokensApplied: s.maxTokensApplied,
		Decoding: llm.DecodingReport{
			FallbackFormat:          string(s.fallbackFormat),
			ArgumentsRepaired:       s.repaired,
			ReasoningReclassified:   s.filter.prefillSuspected,
			PrefillDisproved:        s.filter.prefillDisproved,
			DuplicateIDsRefused:     duplicateIDsRefused,
			ResponseFormatDropped:   s.responseFormatDropped,
			ResponseFormatOmitted:   s.responseFormatOmitted,
			ConstrainedToolsSkipped: s.constrainedToolsSkipped,
		},
	}
	return *s.settled, nil
}

func (s *stream) Close() error { return s.sse.Close() }

// UsageSoFar reports the usage the stream had seen, answering
// budget.UsageReporter. A prompt count is only trustworthy once the server has
// sent one, so a stream that reported none answers false and the caller keeps
// the worst-case reservation.
func (s *stream) UsageSoFar() (llm.Usage, bool) {
	return s.usage, s.usage.InputTokens > 0
}

func mapFinishReason(raw string) llm.StopReason {
	switch raw {
	case "stop", "end_turn":
		return llm.StopEndTurn
	case "tool_calls":
		return llm.StopToolUse
	case "length":
		return llm.StopMaxTokens
	case "content_filter":
		return llm.StopRefusal
	default:
		return llm.StopOther
	}
}

func isFinitePositive(v float64) bool {
	return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

// MalformedCall is a tool call the stream could not reconstruct.
type MalformedCall struct {
	ID     llm.CallID
	Name   string
	Reason string
}
