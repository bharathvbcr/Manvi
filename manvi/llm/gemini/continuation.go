package gemini

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
)

// The Interactions stateless contract requires every returned step, including
// thought steps, in its original order. See the official function-calling guide
// (Stateless function calling), checked 2026-09-09. Unknown step fields remain
// opaque; thought signatures are never moved to a neighboring function call.
//
// Indexed SSE frames assemble a step. A complete step.stop or interaction.steps
// snapshot, when supplied, is authoritative. Old unindexed journal fixtures
// remain readable through the legacy call-signature path.
type continuation struct {
	order    []*retainedStep
	indexed  map[int]*retainedStep
	complete []json.RawMessage
	bytes    int
}

type retainedStep struct {
	fields  map[string]json.RawMessage
	kind    string
	text    strings.Builder
	thought strings.Builder
	call    *callAccumulator
	final   bool
}

func inputContent(block llm.ContentBlock) (wireContent, error) {
	switch b := block.(type) {
	case llm.TextBlock:
		return wireContent{Type: DeltaText, Text: b.Text}, nil
	case llm.ImageBlock:
		if len(b.Data) == 0 {
			return wireContent{}, errors.New("image has no data")
		}
		switch b.MediaType {
		case "image/png", "image/jpeg", "image/webp", "image/gif", "image/heic", "image/heif", "image/bmp", "image/tiff":
		default:
			return wireContent{}, fmt.Errorf("unsupported image media type %q", b.MediaType)
		}
		return wireContent{Type: "image", MIMEType: b.MediaType, Data: b.Data}, nil
	default:
		return wireContent{}, fmt.Errorf("function result content must be text or image, received %T", block)
	}
}

// continuationEnvelope is what the continuation reads from a frame. It is an
// alias of an unnamed struct, as wireEvent's parts are, because a frame that
// fails this decode is refused with json's own message, which spells this type
// out; see wireEvent.
type continuationEnvelope = struct {
	Index       *int                       `json:"index"`
	Step        map[string]json.RawMessage `json:"step"`
	Interaction *continuationSnapshot      `json:"interaction"`
}

type continuationSnapshot = struct {
	Steps []json.RawMessage `json:"steps"`
}

// observe decodes the envelope from the frame's bytes and retains what it
// carries. It is the path for a frame decodeFrame refused.
func (c *continuation) observe(kind string, raw []byte, ev wireEvent, calls map[int]*callAccumulator) error {
	var envelope continuationEnvelope
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	return c.observeEnvelope(kind, &envelope, ev, calls)
}

// observeEnvelope retains what one frame carries, from an envelope already
// decoded.
func (c *continuation) observeEnvelope(kind string, envelope *continuationEnvelope, ev wireEvent, calls map[int]*callAccumulator) error {
	if envelope.Interaction != nil && len(envelope.Interaction.Steps) > 0 {
		c.complete = envelope.Interaction.Steps
		for _, step := range c.complete {
			c.bytes += len(step)
		}
	}
	if envelope.Index == nil {
		return nil
	}
	index := *envelope.Index
	if index < 0 {
		return errors.New("gemini: negative continuation step index")
	}
	if c.indexed == nil {
		c.indexed = make(map[int]*retainedStep)
	}
	if kind == EventStepStart && ev.Step != nil {
		s := &retainedStep{fields: envelope.Step, kind: ev.Step.Type, call: calls[index]}
		c.indexed[index] = s
		c.order = append(c.order, s)
		c.bytes += transport.RetainedAccumulatorBytes
		for k, v := range s.fields {
			c.bytes += len(k) + len(v)
		}
		return nil
	}
	s := c.indexed[index]
	if s == nil {
		return nil
	} // legacy streams can omit step.start
	if kind == EventStepStop {
		if len(envelope.Step) > 0 {
			s.fields = envelope.Step
			s.final = true
			for k, v := range s.fields {
				c.bytes += len(k) + len(v)
			}
		}
		return nil
	}
	if kind != EventStepDelta {
		return nil
	}
	if ev.Delta == nil {
		// The documented nested form carries content fragments inside step.
		if ev.Step != nil {
			for _, part := range ev.Step.Content {
				switch part.Type {
				case DeltaText:
					s.text.WriteString(part.Text)
					c.bytes += len(part.Text)
				case DeltaThought:
					v := part.Thought
					if v == "" {
						v = part.Text
					}
					s.thought.WriteString(v)
					c.bytes += len(v)
				}
			}
		}
		return nil
	}
	d := ev.Delta
	switch d.Type {
	case DeltaText:
		s.text.WriteString(d.Text)
		c.bytes += len(d.Text)
	case DeltaThought:
		v := d.Thought
		if v == "" {
			v = d.Text
		}
		s.thought.WriteString(v)
		c.bytes += len(v)
	case DeltaThoughtSignature:
		encoded, err := json.Marshal(d.Signature)
		if err != nil {
			return err
		}
		s.fields["signature"] = encoded
		c.bytes += len(encoded)
	case DeltaArguments, DeltaArgumentsDelta:
		// The decoder owns argument framing; this retains its exact accumulator.
		s.call = calls[index]
	default:
		return fmt.Errorf("gemini: cannot preserve continuation delta %q", d.Type)
	}
	return nil
}

// callKey is the identity a snapshot step carries: an id and a name, neither of
// which a server is obliged to keep unique.
type callKey struct{ id, name string }

// droppedCalls are the calls Response withheld as malformed because the output
// limit cut them off. They are not in the settled message, so neither the
// continuation nor the signatures may carry them.
//
// One notion of identity serves both replay paths. The indexed path holds the
// accumulator itself. A snapshot step holds only an id and a name, which two
// calls can share (or both leave empty), so it is matched by occurrence: the
// withheld call is the Nth of its (id, name) in stream order, and the Nth such
// step in the snapshot is the one dropped. Matching on id and name alone dropped
// a whole call that merely shared them.
type droppedCalls struct {
	accs     map[*callAccumulator]struct{}
	ordinals map[callKey]map[int]struct{}
}

// withheldCalls records which of order's calls were withheld.
func withheldCalls(order, withheld []*callAccumulator) *droppedCalls {
	if len(withheld) == 0 {
		return nil
	}
	d := &droppedCalls{
		accs:     make(map[*callAccumulator]struct{}, len(withheld)),
		ordinals: make(map[callKey]map[int]struct{}),
	}
	for _, w := range withheld {
		d.accs[w] = struct{}{}
	}
	seen := map[callKey]int{}
	for _, acc := range order {
		key := callKey{acc.id, acc.name}
		if _, cut := d.accs[acc]; cut {
			if d.ordinals[key] == nil {
				d.ordinals[key] = map[int]struct{}{}
			}
			d.ordinals[key][seen[key]] = struct{}{}
		}
		seen[key]++
	}
	return d
}

// has reports whether acc itself was withheld. Safe on a nil receiver.
func (d *droppedCalls) has(acc *callAccumulator) bool {
	if d == nil {
		return false
	}
	_, cut := d.accs[acc]
	return cut
}

// steps returns the steps to replay, less any call in dropped.
func (c *continuation) steps(dropped *droppedCalls) ([]json.RawMessage, error) {
	if len(c.complete) > 0 {
		kept := make([]json.RawMessage, 0, len(c.complete))
		seen := map[callKey]int{}
		for _, raw := range c.complete {
			if dropped != nil {
				var step struct{ Type, ID, Name string }
				if json.Unmarshal(raw, &step) == nil && step.Type == TypeFunctionCall {
					key := callKey{step.ID, step.Name}
					n := seen[key]
					seen[key]++
					if _, cut := dropped.ordinals[key][n]; cut {
						continue
					}
				}
			}
			cleaned, err := stripThoughtSummary(raw)
			if err != nil {
				return nil, err
			}
			kept = append(kept, cleaned)
		}
		return kept, nil
	}
	var out []json.RawMessage
	for _, s := range c.order {
		if s.kind == TypeFunctionCall && s.call != nil && dropped.has(s.call) {
			continue
		}
		fields := make(map[string]json.RawMessage, len(s.fields))
		for k, v := range s.fields {
			fields[k] = v
		}
		if !s.final {
			if s.call != nil && s.kind == TypeFunctionCall {
				args := strings.TrimSpace(s.call.args.String())
				if args == "" {
					args = "{}"
				}
				if !isJSONObject(json.RawMessage(args)) {
					return nil, errors.New("gemini: continuation contains invalid function arguments")
				}
				fields["arguments"] = json.RawMessage(args)
			}
			if text := s.text.String(); text != "" {
				var content []json.RawMessage
				if len(fields["content"]) > 0 {
					if err := json.Unmarshal(fields["content"], &content); err != nil {
						return nil, err
					}
				}
				block, err := json.Marshal(wireContent{Type: DeltaText, Text: text})
				if err != nil {
					return nil, err
				}
				content = append(content, block)
				fields["content"], err = json.Marshal(content)
				if err != nil {
					return nil, err
				}
			}
		}
		// Human-readable thought summaries live only in the neutral
		// llm.ReasoningBlock so the session privacy scrubber can redact them.
		// Opaque replay state retains the thought signature and any unknown
		// provider fields without duplicating readable summary text.
		if s.kind == StepThought || isThoughtStep(fields) {
			deleteThoughtSummaryFields(fields)
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		out = append(out, raw)
	}
	return out, nil
}

// stripThoughtSummary removes any human-readable summary field from a
// StepThought snapshot while preserving type, signature, and unknown opaque
// fields. Non-thought steps and thought steps without a summary are returned
// unchanged.
func stripThoughtSummary(raw json.RawMessage) (json.RawMessage, error) {
	// Only an object has fields to strip. These steps were decoded from the
	// provider's own reply, so anything else is a JSON value that is not a
	// step this can call a thought, and it replays as it came.
	if !isJSONObject(raw) {
		return raw, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		// Returning raw here would replay the summary this is meant to remove.
		return nil, fmt.Errorf("reading a step's fields: %w", err)
	}
	// A step is a thought if either reading of its type says so: the one the
	// streamed path applies to the same fields (isThoughtStep, which prefers
	// the exact "type" key), or encoding/json's own, which takes the last key
	// that matches "type" in any case and keeps what it read when a later
	// value fails to decode. The two disagree only on an object that repeats
	// its type, and on that object a summary either reading would remove is
	// removed: kept, it would sit in opaque replay state the session's privacy
	// scrubber never reads.
	var step struct{ Type string }
	_ = json.Unmarshal(raw, &step) // a type that is not a string leaves step.Type as far as it was read
	if !isThoughtStep(fields) && step.Type != StepThought {
		return raw, nil
	}
	if !deleteThoughtSummaryFields(fields) {
		return raw, nil
	}
	return json.Marshal(fields)
}

func deleteThoughtSummaryFields(fields map[string]json.RawMessage) bool {
	deleted := false
	for k := range fields {
		if strings.EqualFold(k, "summary") {
			delete(fields, k)
			deleted = true
		}
	}
	return deleted
}

func isThoughtStep(fields map[string]json.RawMessage) bool {
	if raw, ok := fields["type"]; ok {
		var t string
		return json.Unmarshal(raw, &t) == nil && t == StepThought
	}
	for k, raw := range fields {
		if strings.EqualFold(k, "type") {
			var t string
			if json.Unmarshal(raw, &t) == nil && t == StepThought {
				return true
			}
		}
	}
	return false
}

// Replaying opaque fields must not override a caller's changed tool arguments,
// prose, or (in legacy journals) retained thought summaries. That would send a
// request different from the neutral journal.
func validateContinuation(msg llm.Message, steps []json.RawMessage) error {
	var calls []llm.ToolCallBlock
	var text strings.Builder
	var thoughtSummary strings.Builder
	hasThoughtSummary := false
	for _, raw := range steps {
		var step struct {
			Type, ID, Name string
			Arguments      json.RawMessage
			Content        []wireContent
			Summary        []wireContent
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return fmt.Errorf("gemini: invalid continuation step: %w", err)
		}
		if step.Type == "" {
			return errors.New("gemini: continuation step has no type")
		}
		// A step this build has no reading for cannot be compared with the
		// journaled message, and replaying it would send the provider content the
		// journal never held. Refused by name, so the adapter that has fallen
		// behind the wire is the thing the reader is pointed at.
		if !knownStepType(step.Type) {
			return fmt.Errorf("gemini: continuation holds a step of unknown type %q; this adapter cannot verify it against the journaled message, so the turn is refused rather than replayed", llm.TruncateForMessage(step.Type))
		}
		if step.Type == TypeFunctionCall {
			calls = append(calls, llm.ToolCallBlock{ID: llm.CallID(step.ID), Name: step.Name, Arguments: step.Arguments})
		}
		if step.Type == StepThought && len(step.Summary) > 0 {
			hasThoughtSummary = true
			for _, block := range step.Summary {
				if block.Type != DeltaText {
					return fmt.Errorf("gemini: continuation thought step holds unsupported summary block type %q; this adapter cannot verify it against the journaled message, so the turn is refused rather than replayed", llm.TruncateForMessage(block.Type))
				}
				thoughtSummary.WriteString(block.Text)
			}
		}
		if step.Type == InputModelOutput {
			for _, block := range step.Content {
				if block.Type != DeltaText {
					return fmt.Errorf("gemini: continuation model_output step holds unsupported content block type %q; this adapter cannot verify it against the journaled message, so the turn is refused rather than replayed", llm.TruncateForMessage(block.Type))
				}
				text.WriteString(block.Text)
			}
		}
	}
	expected := msg.ToolCalls()
	if len(calls) != len(expected) || text.String() != msg.Text() || (hasThoughtSummary && thoughtSummary.String() != reasoningText(msg)) {
		return errors.New("gemini: private continuation differs from journaled assistant content; use parameter references for sensitive data or start a new history")
	}
	for i, call := range calls {
		if (call.ID != expected[i].ID && string(call.ID) != wireCallID(expected[i].ID)) || call.Name != expected[i].Name || !equalArguments(call.Arguments, expected[i].Arguments) {
			return errors.New("gemini: private continuation differs from journaled tool call; use parameter references for sensitive data or start a new history")
		}
	}
	return nil
}

func reasoningText(msg llm.Message) string {
	var b strings.Builder
	for _, block := range msg.Content {
		if r, ok := block.(llm.ReasoningBlock); ok {
			b.WriteString(r.Text)
		}
	}
	return b.String()
}

// knownStepType reports whether a model step is one the adapter reads: the
// three it requests and journals. The adapter sends no hosted tools, so no
// other step is expected back.
func knownStepType(t string) bool {
	switch t {
	case StepThought, StepModelOutput, StepFunctionCall:
		return true
	default:
		return false
	}
}

func equalArguments(a, b json.RawMessage) bool {
	var left, right map[string]json.RawMessage
	if json.Unmarshal(a, &left) != nil || json.Unmarshal(b, &right) != nil {
		return false
	}
	l, err := json.Marshal(left)
	if err != nil {
		return false
	}
	r, err := json.Marshal(right)
	return err == nil && bytes.Equal(l, r)
}
