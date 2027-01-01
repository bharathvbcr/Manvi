package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Public returns an owned event suitable for UI and export. Adapter-private
// continuation data is deliberately absent; this is not a resumable journal.
func (e Event) Public() (Event, error) {
	if (e.Type == UserMessage || e.Type == AssistantMessage) && len(e.Data) > 0 {
		raw, err := rewritePayload(e.Data, nil, true, nil, false, 0)
		if err != nil {
			return Event{}, err
		}
		if len(raw) > 0 && raw[0] != '{' && raw[0] != '[' {
			raw = append(json.RawMessage(nil), raw...)
		}
		e.Data = raw
		return e, nil
	}
	return cloneEvent(e), nil
}

// PublicEvents omits opaque provider continuation state. Events and Store keep
// the private resumable journal; applications must restrict its retention.
func (l *Log) PublicEvents() ([]Event, error) {
	// Not Events(): Public returns an owned event on its own, so copying
	// every payload first only to copy or replace it again was waste.
	events, err := l.materializeAll(false)
	if err != nil {
		return nil, err
	}
	for i := range events {
		e, err := events[i].Public()
		if err != nil {
			return nil, fmt.Errorf("session: public event %d: %w", events[i].Seq, err)
		}
		events[i] = e
	}
	return events, nil
}

// scrubPayload is how a payload is scrubbed on its way into a log, for both
// the live append and a sensitive restore, so the two cannot differ. It also
// reports whether the scrubber rewrote any string in the payload, which is what
// a restore needs to know to keep later signed reasoning valid.
func scrubPayload(t Type, raw json.RawMessage, scrub func(string) string) (json.RawMessage, bool, error) {
	rewrote := false
	watching := func(s string) string {
		out := scrub(s)
		if out != s {
			rewrote = true
		}
		return out
	}
	if t == AssistantMessage {
		var err error
		if raw, err = dropScrubbedSignedReasoning(raw, watching); err != nil {
			return nil, false, err
		}
	}
	out, err := rewritePayload(raw, watching, false, nil, false, 0)
	if err != nil {
		return nil, false, err
	}
	if t == AssistantMessage && rewrote {
		if out, err = dropReplayState(out); err != nil {
			return nil, false, err
		}
	}
	return out, rewrote, nil
}

// marshalSized encodes v into a pre-sized JSON buffer without the trailing
// newline json.NewEncoder adds, preserving encoding/json's exact HTML-escaped
// output.
func marshalSized(v any, hint int) (json.RawMessage, error) {
	if hint < 64 {
		hint = 64
	}
	buf := bytes.NewBuffer(make([]byte, 0, hint))
	enc := json.NewEncoder(buf)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return json.RawMessage(out), nil
}

// jsonStringExtraBytes returns the additional bytes required by writeJSONString
// beyond len(s) (excluding the surrounding quotes), in a zero-allocation pass.
func jsonStringExtraBytes(s string) int {
	extra := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			switch b {
			case '\\', '"', '\n', '\r', '\t':
				extra++
			default:
				extra += 5 // \u00xx
			}
			i++
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			extra += 5 // \ufffd replaces 1 byte
		} else if c == '\u2028' || c == '\u2029' {
			extra += 3 // \u2028 (6 bytes) replaces 3 UTF-8 bytes
		}
		i += size
	}
	return extra
}

// encodeToolResultData marshals a text-only ToolResultData directly into one
// exact-sized buffer, producing bytes identical to encoding/json.Marshal
// without any buffer growth copies.
func encodeToolResultData(data ToolResultData) (json.RawMessage, error) {
	if len(data.Content) > 0 || data.ExecPlacement != nil {
		return json.Marshal(data)
	}
	callID := string(data.ToolCallID)
	exact := len(`{"tool_call_id":"","text":""}`) +
		len(callID) + jsonStringExtraBytes(callID) +
		len(data.Text) + jsonStringExtraBytes(data.Text)
	if data.IsError {
		exact += len(`,"is_error":true`)
	}
	var buf bytes.Buffer
	buf.Grow(exact)
	buf.WriteString(`{"tool_call_id":`)
	writeJSONString(&buf, callID)
	buf.WriteString(`,"text":`)
	writeJSONString(&buf, data.Text)
	if data.IsError {
		buf.WriteString(`,"is_error":true`)
	}
	buf.WriteByte('}')
	return json.RawMessage(buf.Bytes()), nil
}

// scrubToolResultData performs single-pass typed scrubbing on a ToolResultData
// without marshaling or unmarshaling intermediate JSON trees. It returns ok=false
// if the scrubber mutates wire block-kind tokens (such as an unarmed scrubber),
// letting the caller fall back to the streaming JSON rewriter for exact parity.
func scrubToolResultData(data ToolResultData, scrub func(string) string) (ToolResultData, bool, bool) {
	if scrub == nil {
		if len(data.Content) > 0 {
			data.Content = cloneContentShallow(data.Content)
		}
		if data.ExecPlacement != nil {
			data.ExecPlacement = data.ExecPlacement.Clone()
		}
		return data, false, true
	}
	if len(data.Content) > 0 {
		if scrub(string(llm.KindText)) != string(llm.KindText) || scrub(string(llm.KindImage)) != string(llm.KindImage) {
			return ToolResultData{}, false, false
		}
	}
	rewrote := false
	watch := func(s string) string {
		if s == "" {
			out := scrub(s)
			if out != s {
				rewrote = true
			}
			return out
		}
		out := scrub(s)
		if out != s {
			rewrote = true
		}
		return out
	}
	data.ToolCallID = llm.CallID(watch(string(data.ToolCallID)))
	data.Text = watch(data.Text)
	if data.ExecPlacement != nil {
		cleaned, changed := data.ExecPlacement.Scrub(scrub)
		data.ExecPlacement = cleaned
		if changed {
			rewrote = true
		}
	}
	if len(data.Content) > 0 {
		cloned := make(llm.Content, len(data.Content))
		for i, block := range data.Content {
			switch b := block.(type) {
			case llm.TextBlock:
				b.Text = watch(b.Text)
				cloned[i] = b
			case llm.ImageBlock:
				b.MediaType = watch(b.MediaType)
				if len(b.Data) > 0 {
					b.Data = append([]byte(nil), b.Data...)
				}
				cloned[i] = b
			default:
				return ToolResultData{}, false, false
			}
		}
		data.Content = cloned
	}
	return data, rewrote, true
}

func cloneContentShallow(in llm.Content) llm.Content {
	out := make(llm.Content, len(in))
	for i, block := range in {
		switch b := block.(type) {
		case llm.ImageBlock:
			if len(b.Data) > 0 {
				b.Data = append([]byte(nil), b.Data...)
			}
			out[i] = b
		case llm.ToolCallBlock:
			if len(b.Arguments) > 0 {
				b.Arguments = append(json.RawMessage(nil), b.Arguments...)
			}
			out[i] = b
		case llm.ToolResultBlock:
			if len(b.Content) > 0 {
				b.Content = cloneContentShallow(b.Content)
			}
			out[i] = b
		default:
			out[i] = block
		}
	}
	return out
}

// scrubMessageData performs single-pass typed scrubbing on a MessageData,
// preserving signed reasoning redaction, opaque image/signature/replay_state
// handling, free-form tool argument key+value scrubbing, and replay_state
// eviction when any string in an AssistantMessage is rewritten.
func scrubMessageData(t Type, data MessageData, scrub func(string) string) (MessageData, bool, bool) {
	if scrub == nil {
		for _, block := range data.Message.Content {
			if tb, ok := block.(llm.ToolCallBlock); ok && len(bytes.TrimSpace(tb.Arguments)) > 0 {
				if _, err := rewritePayload(tb.Arguments, nil, false, nil, true, 5); err != nil {
					return MessageData{}, false, false
				}
			}
		}
		if len(data.Message.Content) > 0 {
			data.Message.Content = cloneContentShallow(data.Message.Content)
		}
		if data.Message.Provenance != nil {
			p := *data.Message.Provenance
			if len(p.ReplayState) > 0 {
				p.ReplayState = append(json.RawMessage(nil), p.ReplayState...)
			}
			data.Message.Provenance = &p
		}
		return data, false, true
	}
	// If the scrubber rewrites wire enum strings (e.g. an unarmed scrubber that
	// replaces every string), fall back to the streaming JSON rewriter for exact parity.
	for _, token := range []string{
		string(data.Message.Role),
		string(llm.KindText),
		string(llm.KindReasoning),
		string(llm.KindImage),
		string(llm.KindToolCall),
		string(llm.KindToolResult),
	} {
		if token != "" && scrub(token) != token {
			return MessageData{}, false, false
		}
	}

	rewrote := false
	watch := func(s string) string {
		out := scrub(s)
		if out != s {
			rewrote = true
		}
		return out
	}

	// Signed reasoning check for AssistantMessage: drop the entire signed run if
	// any signed block's text would be modified by the scrubber.
	srcContent := data.Message.Content
	dropSigned := false
	signedRun := 0
	if t == AssistantMessage && len(srcContent) > 0 {
		for _, block := range srcContent {
			rb, ok := block.(llm.ReasoningBlock)
			if !ok || rb.Signature == "" {
				continue
			}
			signedRun++
			if rb.Text != "" && watch(rb.Text) != rb.Text {
				dropSigned = true
			} else if rb.Text == "" && watch("") != "" {
				dropSigned = true
			}
		}
	}

	var dstContent []llm.ContentBlock
	if len(srcContent) > 0 {
		capHint := len(srcContent)
		if dropSigned {
			capHint -= signedRun
		}
		dstContent = make([]llm.ContentBlock, 0, capHint)
		for _, block := range srcContent {
			switch b := block.(type) {
			case llm.TextBlock:
				b.Text = watch(b.Text)
				dstContent = append(dstContent, b)
			case llm.ReasoningBlock:
				if t == AssistantMessage && b.Signature != "" {
					if dropSigned {
						continue
					}
					// Signed block whose text was unchanged: keep as-is (signature is opaque).
					dstContent = append(dstContent, b)
				} else {
					b.Text = watch(b.Text)
					dstContent = append(dstContent, b)
				}
			case llm.ImageBlock:
				b.MediaType = watch(b.MediaType)
				if len(b.Data) > 0 {
					b.Data = append([]byte(nil), b.Data...)
				}
				dstContent = append(dstContent, b)
			case llm.ToolCallBlock:
				b.ID = llm.CallID(watch(string(b.ID)))
				b.Name = watch(b.Name)
				if len(bytes.TrimSpace(b.Arguments)) > 0 {
					// MessageData -> message -> content -> [i] -> arguments sits at depth 4,
					// so the value inside arguments starts at depth 5.
					rewritten, err := rewritePayload(b.Arguments, watch, false, nil, true, 5)
					if err != nil {
						return MessageData{}, false, false
					}
					b.Arguments = rewritten
				}
				dstContent = append(dstContent, b)
			case llm.ToolResultBlock:
				b.ToolCallID = llm.CallID(watch(string(b.ToolCallID)))
				if len(b.Content) > 0 {
					inner := make([]llm.ContentBlock, len(b.Content))
					for j, ib := range b.Content {
						switch x := ib.(type) {
						case llm.TextBlock:
							x.Text = watch(x.Text)
							inner[j] = x
						case llm.ImageBlock:
							x.MediaType = watch(x.MediaType)
							if len(x.Data) > 0 {
								x.Data = append([]byte(nil), x.Data...)
							}
							inner[j] = x
						default:
							return MessageData{}, false, false
						}
					}
					b.Content = inner
				}
				dstContent = append(dstContent, b)
			default:
				return MessageData{}, false, false
			}
		}
	}
	data.Message.Content = dstContent
	if dropSigned {
		data.ReasoningRedacted = signedRun
	}

	if data.Message.Provenance != nil {
		p := *data.Message.Provenance
		p.Provider = watch(p.Provider)
		p.Model = watch(p.Model)
		if len(p.ReplayState) > 0 {
			p.ReplayState = append(json.RawMessage(nil), p.ReplayState...)
		}
		data.Message.Provenance = &p
	}
	if data.Origin != "" {
		data.Origin = Origin(watch(string(data.Origin)))
	}

	if t == AssistantMessage && rewrote && data.Message.Provenance != nil {
		st := bytes.TrimSpace(data.Message.Provenance.ReplayState)
		if len(st) > 0 && !bytes.Equal(st, []byte("null")) {
			data.Message.Provenance.ReplayState = nil
			data.ReplayStateRedacted = true
		}
	}
	return data, rewrote, true
}

// messageHasPrivateContinuation reports whether data carries any adapter-private
// continuation fields (reasoning signature or provenance replay_state) that
// Public() strips.
func messageHasPrivateContinuation(data MessageData) bool {
	if data.Message.Provenance != nil && len(bytes.TrimSpace(data.Message.Provenance.ReplayState)) > 0 {
		return true
	}
	for _, block := range data.Message.Content {
		if rb, ok := block.(llm.ReasoningBlock); ok && rb.Signature != "" {
			return true
		}
	}
	return false
}

// stripMessagePrivateContinuation returns a copy of data with reasoning
// signatures and provenance replay_state removed, suitable for observers and
// Public().
func stripMessagePrivateContinuation(data MessageData) MessageData {
	if data.Message.Provenance != nil && len(data.Message.Provenance.ReplayState) > 0 {
		p := *data.Message.Provenance
		p.ReplayState = nil
		data.Message.Provenance = &p
	}
	if len(data.Message.Content) > 0 {
		cloned := make([]llm.ContentBlock, len(data.Message.Content))
		for i, block := range data.Message.Content {
			if rb, ok := block.(llm.ReasoningBlock); ok && rb.Signature != "" {
				rb.Signature = ""
				cloned[i] = rb
				continue
			}
			cloned[i] = block
		}
		data.Message.Content = cloned
	}
	return data
}

// dropReplayState removes message.provenance.replay_state whole without parsing
// its provider-specific contents and marks replay_state_redacted on the event
// payload. If replay_state is absent or null, raw is returned unchanged.
func dropReplayState(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return raw, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, err
	}
	msgRaw, ok := payload["message"]
	if !ok {
		return raw, nil
	}
	msgTrimmed := bytes.TrimSpace(msgRaw)
	if len(msgTrimmed) == 0 || msgTrimmed[0] != '{' {
		return raw, nil
	}
	var message map[string]json.RawMessage
	if err := json.Unmarshal(msgTrimmed, &message); err != nil {
		return nil, err
	}
	provRaw, ok := message["provenance"]
	if !ok {
		return raw, nil
	}
	provTrimmed := bytes.TrimSpace(provRaw)
	if len(provTrimmed) == 0 || provTrimmed[0] != '{' {
		return raw, nil
	}
	var provenance map[string]json.RawMessage
	if err := json.Unmarshal(provTrimmed, &provenance); err != nil {
		return nil, err
	}
	state, ok := provenance["replay_state"]
	if !ok {
		return raw, nil
	}
	stateTrimmed := bytes.TrimSpace(state)
	if len(stateTrimmed) == 0 || bytes.Equal(stateTrimmed, []byte("null")) {
		return raw, nil
	}
	delete(provenance, "replay_state")
	var err error
	if message["provenance"], err = json.Marshal(provenance); err != nil {
		return nil, err
	}
	if payload["message"], err = json.Marshal(message); err != nil {
		return nil, err
	}
	payload["replay_state_redacted"] = json.RawMessage("true")
	return json.Marshal(payload)
}

// dropPrefixInvalidatedReasoning removes the signed reasoning from an assistant
// message and adds the count to its reasoning_redacted. A restore uses it for
// the messages after one it rewrote; see RestoreSensitiveLog.
func dropPrefixInvalidatedReasoning(raw json.RawMessage) (json.RawMessage, error) {
	var data MessageData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	msg, n := llm.DropSignedReasoning(data.Message)
	if n == 0 {
		return raw, nil
	}
	data.Message = msg
	data.ReasoningRedacted += n
	return json.Marshal(data)
}

// dropScrubbedSignedReasoning removes the signed reasoning from an assistant
// message whose reasoning the scrubber would change, and records how many
// blocks went in the payload's reasoning_redacted.
func dropScrubbedSignedReasoning(raw json.RawMessage, scrub func(string) string) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return raw, nil
	}
	// Fast path: if no "signature" token appears anywhere in the raw bytes,
	// there cannot be any signed reasoning blocks to drop.
	if !bytes.Contains(trimmed, []byte(`"signature"`)) {
		return raw, nil
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return nil, err
	}
	message, content := messageBlocks(payload)
	if message == nil || content == nil {
		return raw, nil
	}

	type head struct {
		Kind      string `json:"kind"`
		Text      string `json:"text"`
		Signature string `json:"signature"`
	}
	signed := make([]bool, len(content))
	changed, run := false, 0
	for i, block := range content {
		var h head
		if json.Unmarshal(block, &h) != nil || h.Kind != string(llm.KindReasoning) || h.Signature == "" {
			continue
		}
		signed[i] = true
		run++
		if scrub(h.Text) != h.Text {
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}

	kept := make([]json.RawMessage, 0, len(content)-run)
	for i, block := range content {
		if !signed[i] {
			kept = append(kept, block)
		}
	}
	var err error
	if message["content"], err = json.Marshal(kept); err != nil {
		return nil, err
	}
	if payload["message"], err = json.Marshal(message); err != nil {
		return nil, err
	}
	if payload["reasoning_redacted"], err = json.Marshal(run); err != nil {
		return nil, err
	}
	return json.Marshal(payload)
}

// messageBlocks splits a message payload into the message object and its
// content blocks. Both are nil when the payload does not hold them.
func messageBlocks(payload map[string]json.RawMessage) (message map[string]json.RawMessage, content []json.RawMessage) {
	if json.Unmarshal(payload["message"], &message) != nil || json.Unmarshal(message["content"], &content) != nil {
		return nil, nil
	}
	return message, content
}

// rewritePayload rewrites a JSON payload in a single streaming pass into a
// pre-sized bytes.Buffer without recursively unmarshaling and remarshaling
// intermediate map/slice trees.
//
// free is true inside a tool call's arguments, whose keys are the model's own
// and not part of the record's schema; see renameKeys.
func rewritePayload(raw json.RawMessage, scrub func(string) string, public bool, path []string, free bool, depth int) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("session: empty JSON value")
	}
	// Bare scalar fast path matching original rewritePayload semantics.
	if raw[0] != '{' && raw[0] != '[' {
		if depth > 128 {
			return nil, errors.New("session: payload nesting exceeds 128")
		}
		if raw[0] == '"' {
			if scrub == nil {
				if !json.Valid(raw) {
					return nil, errors.New("session: invalid JSON value")
				}
				return raw, nil
			}
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, err
			}
			var out bytes.Buffer
			out.Grow(len(raw) + 16)
			writeJSONString(&out, scrub(value))
			return out.Bytes(), nil
		}
		if !json.Valid(raw) {
			return nil, errors.New("session: invalid JSON value")
		}
		return raw, nil
	}

	r := jsonRewriter{
		src:    raw,
		scrub:  scrub,
		public: public,
	}
	r.out.Grow(len(raw) + 32)
	end, err := r.rewriteValue(0, path, free, depth)
	if err != nil {
		return nil, err
	}
	end = skipWS(raw, end)
	if end != len(raw) {
		return nil, errors.New("session: invalid JSON value")
	}
	return r.out.Bytes(), nil
}

type jsonRewriter struct {
	src    []byte
	scrub  func(string) string
	public bool
	out    bytes.Buffer
}

type objField struct {
	origKey string
	outKey  string
	valPos  int
	valEnd  int
	opaque  bool
}

func skipWS(b []byte, pos int) int {
	for pos < len(b) {
		switch b[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		default:
			return pos
		}
	}
	return pos
}

func scanStringEnd(b []byte, pos int) (int, bool, error) {
	if pos >= len(b) || b[pos] != '"' {
		return 0, false, errors.New("session: expected JSON string")
	}
	pos++
	hasEscape := false
	for pos < len(b) {
		c := b[pos]
		if c == '"' {
			return pos + 1, hasEscape, nil
		}
		if c == '\\' {
			hasEscape = true
			pos += 2
			if pos > len(b) {
				return 0, false, errors.New("session: unterminated JSON string escape")
			}
			continue
		}
		if c < 0x20 {
			return 0, false, errors.New("session: invalid control character in JSON string")
		}
		pos++
	}
	return 0, false, errors.New("session: unterminated JSON string")
}

func scanValueEnd(b []byte, pos int, depth int) (int, error) {
	if depth > 128 {
		return 0, errors.New("session: payload nesting exceeds 128")
	}
	pos = skipWS(b, pos)
	if pos >= len(b) {
		return 0, errors.New("session: empty JSON value")
	}
	switch b[pos] {
	case '"':
		end, _, err := scanStringEnd(b, pos)
		return end, err
	case '{':
		pos = skipWS(b, pos+1)
		if pos < len(b) && b[pos] == '}' {
			return pos + 1, nil
		}
		for {
			pos = skipWS(b, pos)
			if pos >= len(b) || b[pos] != '"' {
				return 0, errors.New("session: invalid JSON object key")
			}
			kEnd, _, err := scanStringEnd(b, pos)
			if err != nil {
				return 0, err
			}
			pos = skipWS(b, kEnd)
			if pos >= len(b) || b[pos] != ':' {
				return 0, errors.New("session: expected ':' in JSON object")
			}
			pos, err = scanValueEnd(b, pos+1, depth+1)
			if err != nil {
				return 0, err
			}
			pos = skipWS(b, pos)
			if pos >= len(b) {
				return 0, errors.New("session: unterminated JSON object")
			}
			if b[pos] == '}' {
				return pos + 1, nil
			}
			if b[pos] != ',' {
				return 0, errors.New("session: expected ',' or '}' in JSON object")
			}
			pos++
		}
	case '[':
		pos = skipWS(b, pos+1)
		if pos < len(b) && b[pos] == ']' {
			return pos + 1, nil
		}
		for {
			var err error
			pos, err = scanValueEnd(b, pos, depth+1)
			if err != nil {
				return 0, err
			}
			pos = skipWS(b, pos)
			if pos >= len(b) {
				return 0, errors.New("session: unterminated JSON array")
			}
			if b[pos] == ']' {
				return pos + 1, nil
			}
			if b[pos] != ',' {
				return 0, errors.New("session: expected ',' or ']' in JSON array")
			}
			pos++
		}
	default:
		start := pos
		for pos < len(b) {
			switch b[pos] {
			case ' ', '\t', '\r', '\n', ',', ']', '}':
				goto done
			default:
				pos++
			}
		}
	done:
		if !json.Valid(b[start:pos]) {
			return 0, errors.New("session: invalid JSON value")
		}
		return pos, nil
	}
}

func decodeJSONString(raw []byte, hasEscape bool) (string, error) {
	if !hasEscape {
		s := raw[1 : len(raw)-1]
		if utf8.Valid(s) {
			return string(s), nil
		}
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return out, nil
}

func (r *jsonRewriter) rewriteValue(pos int, path []string, free bool, depth int) (int, error) {
	if depth > 128 {
		return 0, errors.New("session: payload nesting exceeds 128")
	}
	pos = skipWS(r.src, pos)
	if pos >= len(r.src) {
		return 0, errors.New("session: empty JSON value")
	}
	switch r.src[pos] {
	case '{':
		return r.rewriteObject(pos, path, free, depth)
	case '[':
		return r.rewriteArray(pos, path, free, depth)
	case '"':
		end, hasEscape, err := scanStringEnd(r.src, pos)
		if err != nil {
			return 0, err
		}
		tok := r.src[pos:end]
		if r.scrub == nil {
			if hasEscape && !json.Valid(tok) {
				return 0, errors.New("session: invalid JSON string")
			}
			r.out.Write(tok)
			return end, nil
		}
		val, err := decodeJSONString(tok, hasEscape)
		if err != nil {
			return 0, err
		}
		scrubbed := r.scrub(val)
		if scrubbed == val && !hasEscape && !needsHTMLEscape(tok) && utf8.Valid(tok) {
			r.out.Write(tok)
			return end, nil
		}
		writeJSONString(&r.out, scrubbed)
		return end, nil
	default:
		start := pos
		for pos < len(r.src) {
			switch r.src[pos] {
			case ' ', '\t', '\r', '\n', ',', ']', '}':
				goto donePrim
			default:
				pos++
			}
		}
	donePrim:
		if !json.Valid(r.src[start:pos]) {
			return 0, errors.New("session: invalid JSON value")
		}
		r.out.Write(r.src[start:pos])
		return pos, nil
	}
}

func needsHTMLEscape(b []byte) bool {
	for _, c := range b {
		if c == '<' || c == '>' || c == '&' {
			return true
		}
	}
	return false
}

func (r *jsonRewriter) rewriteArray(pos int, path []string, free bool, depth int) (int, error) {
	r.out.WriteByte('[')
	pos = skipWS(r.src, pos+1)
	if pos < len(r.src) && r.src[pos] == ']' {
		r.out.WriteByte(']')
		return pos + 1, nil
	}
	childPath := append(path, "[]")
	first := true
	for {
		if !first {
			r.out.WriteByte(',')
		}
		first = false
		var err error
		pos, err = r.rewriteValue(pos, childPath, free, depth+1)
		if err != nil {
			return 0, err
		}
		pos = skipWS(r.src, pos)
		if pos >= len(r.src) {
			return 0, errors.New("session: unterminated JSON array")
		}
		if r.src[pos] == ']' {
			r.out.WriteByte(']')
			return pos + 1, nil
		}
		if r.src[pos] != ',' {
			return 0, errors.New("session: expected ',' or ']' in JSON array")
		}
		pos++
	}
}

func (r *jsonRewriter) rewriteObject(pos int, path []string, free bool, depth int) (int, error) {
	pos = skipWS(r.src, pos+1)
	if pos < len(r.src) && r.src[pos] == '}' {
		if isContentPath(path) {
			return 0, errors.New("session: content block missing kind")
		}
		r.out.WriteString("{}")
		return pos + 1, nil
	}

	// Scan field spans once without unmarshaling values. Duplicate keys take the
	// last value (matching encoding/json.Unmarshal into map[string]json.RawMessage).
	var fields []objField
	var seenIdx map[string]int
	for {
		pos = skipWS(r.src, pos)
		if pos >= len(r.src) || r.src[pos] != '"' {
			return 0, errors.New("session: invalid JSON object key")
		}
		kEnd, kEsc, err := scanStringEnd(r.src, pos)
		if err != nil {
			return 0, err
		}
		key, err := decodeJSONString(r.src[pos:kEnd], kEsc)
		if err != nil {
			return 0, err
		}
		pos = skipWS(r.src, kEnd)
		if pos >= len(r.src) || r.src[pos] != ':' {
			return 0, errors.New("session: expected ':' in JSON object")
		}
		valPos := skipWS(r.src, pos+1)
		valEnd, err := scanValueEnd(r.src, valPos, depth+1)
		if err != nil {
			return 0, err
		}
		if len(fields) >= 8 && seenIdx == nil {
			seenIdx = make(map[string]int, len(fields)+4)
			for i, f := range fields {
				seenIdx[f.origKey] = i
			}
		}
		dup := -1
		if seenIdx != nil {
			if idx, ok := seenIdx[key]; ok {
				dup = idx
			}
		} else {
			for i := range fields {
				if fields[i].origKey == key {
					dup = i
					break
				}
			}
		}
		if dup >= 0 {
			fields[dup].valPos = valPos
			fields[dup].valEnd = valEnd
		} else {
			if seenIdx != nil {
				seenIdx[key] = len(fields)
			}
			fields = append(fields, objField{
				origKey: key,
				outKey:  key,
				valPos:  valPos,
				valEnd:  valEnd,
			})
		}
		pos = skipWS(r.src, valEnd)
		if pos >= len(r.src) {
			return 0, errors.New("session: unterminated JSON object")
		}
		if r.src[pos] == '}' {
			pos++
			break
		}
		if r.src[pos] != ',' {
			return 0, errors.New("session: expected ',' or '}' in JSON object")
		}
		pos++
	}

	var blockKind string
	if isContentPath(path) {
		foundKind := false
		for _, f := range fields {
			if f.origKey == "kind" {
				if err := json.Unmarshal(r.src[f.valPos:f.valEnd], &blockKind); err != nil {
					return 0, err
				}
				foundKind = true
				break
			}
		}
		if !foundKind {
			return 0, errors.New("session: content block missing kind")
		}
	}

	// Mark opaque keys and filter out private continuation keys when public=true.
	kept := fields[:0]
	for _, f := range fields {
		if opaqueKey(blockKind, path, f.origKey) {
			if r.public && blockKind != "image" {
				continue
			}
			f.opaque = true
		}
		kept = append(kept, f)
	}
	fields = kept

	// Rename non-kept keys if scrubber is installed, preserving exact renameKeys
	// collision suffix ordering (#2, #3, ...) in byte order of original keys.
	if r.scrub != nil {
		renameFieldKeys(fields, r.scrub, func(key string) bool {
			return opaqueKey(blockKind, path, key) || (!free && schemaKeys[key])
		})
	}

	// Emit object in deterministic sorted key order (matching json.Marshal(map)).
	if len(fields) > 1 {
		sort.Slice(fields, func(i, j int) bool { return fields[i].outKey < fields[j].outKey })
	}

	r.out.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			r.out.WriteByte(',')
		}
		writeJSONString(&r.out, f.outKey)
		r.out.WriteByte(':')
		if f.opaque {
			// Preserve opaque value bytes verbatim without decoding or scrubbing.
			r.out.Write(r.src[f.valPos:f.valEnd])
			continue
		}
		childPath := append(path, f.origKey)
		childFree := free || (f.origKey == "arguments" && (len(path) == 0 || blockKind == "tool_call"))
		if _, err := r.rewriteValue(f.valPos, childPath, childFree, depth+1); err != nil {
			return 0, err
		}
	}
	r.out.WriteByte('}')
	return pos, nil
}

// renameFieldKeys applies the exact renameKeys semantics to a slice of scanned
// object fields without allocating a map when no key changes.
func renameFieldKeys(fields []objField, scrub func(string) string, keep func(string) bool) {
	type move struct {
		idx       int
		key, name string
	}
	var moves []move
	for i := range fields {
		k := fields[i].origKey
		if keep(k) {
			continue
		}
		if name := scrub(k); name != k {
			moves = append(moves, move{idx: i, key: k, name: name})
		}
	}
	if len(moves) == 0 {
		return
	}
	sort.Slice(moves, func(i, j int) bool { return moves[i].key < moves[j].key })

	taken := make(map[string]bool, len(fields))
	movedIdx := make(map[int]bool, len(moves))
	for _, m := range moves {
		movedIdx[m.idx] = true
	}
	for i := range fields {
		if !movedIdx[i] {
			taken[fields[i].outKey] = true
		}
	}

	next := make(map[string]int)
	for _, m := range moves {
		candidate := m.name
		if taken[candidate] {
			n := max(next[m.name], 2)
			for {
				candidate = fmt.Sprintf("%s#%d", m.name, n)
				n++
				if !taken[candidate] {
					break
				}
			}
			next[m.name] = n
		}
		taken[candidate] = true
		fields[m.idx].outKey = candidate
	}
}

// writeJSONString appends s as a JSON string literal to dst, matching
// encoding/json.Marshal's escaping (including HTML escaping of <, >, & and
// U+2028/U+2029).
func writeJSONString(dst *bytes.Buffer, s string) {
	const hexChars = "0123456789abcdef"
	dst.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 0x20 && b != '\\' && b != '"' && b != '<' && b != '>' && b != '&' {
				i++
				continue
			}
			if start < i {
				dst.WriteString(s[start:i])
			}
			switch b {
			case '\\', '"':
				dst.WriteByte('\\')
				dst.WriteByte(b)
			case '\n':
				dst.WriteString(`\n`)
			case '\r':
				dst.WriteString(`\r`)
			case '\t':
				dst.WriteString(`\t`)
			default:
				dst.WriteString(`\u00`)
				dst.WriteByte(hexChars[b>>4])
				dst.WriteByte(hexChars[b&0xF])
			}
			i++
			start = i
			continue
		}
		c, size := utf8.DecodeRuneInString(s[i:])
		if c == utf8.RuneError && size == 1 {
			if start < i {
				dst.WriteString(s[start:i])
			}
			dst.WriteString(`\ufffd`)
			i += size
			start = i
			continue
		}
		if c == '\u2028' || c == '\u2029' {
			if start < i {
				dst.WriteString(s[start:i])
			}
			dst.WriteString(`\u202`)
			dst.WriteByte(hexChars[c&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		dst.WriteString(s[start:])
	}
	dst.WriteByte('"')
}

// opaqueKey reports whether the walk leaves this key's value alone: image
// bytes, a reasoning signature, and an adapter's replay state are continuation
// data the scrubber must not touch. Their names are not renamed either.
func opaqueKey(blockKind string, path []string, key string) bool {
	return (blockKind == "image" && key == "data") ||
		(blockKind == "reasoning" && key == "signature") ||
		(len(path) == 2 && path[0] == "message" && path[1] == "provenance" && key == "replay_state")
}

// schemaKeys is every key the session record's own readers look up, in one
// place: the fields of each event payload and of the llm types a message is
// built from, read off their json tags, and the wire keys of llm's codec, which
// its unexported block type owns.
var schemaKeys = collectSchemaKeys(
	[]string{"kind", "role", "content", "provenance"},
	SystemPromptData{}, NullResponseData{}, StreamRetryData{}, VerifyReportData{}, PromptAssembledData{}, StepEndData{}, TurnEndData{},
	ToolActivationData{}, ToolDeactivationData{}, LeaseChangedData{},
	MessageData{}, ToolCallData{}, ToolResultData{}, DenialData{}, QualificationData{}, GrantData{},
	tools.ExecPlacement{}, tools.ExecPhasePlacement{},
	DropData{}, CompactionData{}, EvictionData{}, StepStartData{}, MalformedCallData{}, MalformedRecoveryData{}, DecodingData{}, ContextWindowData{}, OverflowData{},
	FrameData{}, NoticeData{}, llm.ToolSchema{},
	llm.TextBlock{}, llm.ReasoningBlock{}, llm.ImageBlock{}, llm.ToolCallBlock{}, llm.ToolResultBlock{},
	llm.AssistantProvenance{}, llm.Drop{}, llm.Usage{},
)

func collectSchemaKeys(wire []string, payloads ...any) map[string]bool {
	keys := make(map[string]bool)
	for _, key := range wire {
		keys[key] = true
	}
	for _, payload := range payloads {
		t := reflect.TypeOf(payload)
		for i := 0; i < t.NumField(); i++ {
			if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
				keys[name] = true
			}
		}
	}
	return keys
}

// Only canonical content blocks are opaque; an arbitrary tool argument object
// claiming kind:image must still have its textual fields scrubbed.
func isContentPath(path []string) bool {
	if len(path) > 0 && path[0] == "message" {
		path = path[1:]
	}
	if len(path) < 2 || len(path)%2 != 0 {
		return false
	}
	for i := 0; i < len(path); i += 2 {
		if path[i] != "content" || path[i+1] != "[]" {
			return false
		}
	}
	return true
}
