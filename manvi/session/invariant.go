package session

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// InvariantError reports a model request that is not reconstructable from the
// log. It names the first divergence rather than reporting a bare mismatch,
// because "the request does not match the log" is not actionable and "message 3
// is in the request but not in the log" is.
type InvariantError struct {
	MessageIndex int
	Detail       string
	// Injected is the offending message when the request has one the log does
	// not, which is the case that matters: content reached the model that the
	// evidence trail does not describe.
	Injected *llm.Message
}

func (e *InvariantError) Error() string {
	return fmt.Sprintf("session: model-visible-means-logged violated at message %d: %s",
		e.MessageIndex, e.Detail)
}

// AssertModelVisible checks that every message about to be sent is present in
// the log's projection, in order.
//
// The comparison is on model-visible content only. Provenance is deliberately
// excluded: PrepareHistoryFor legitimately strips non-portable replay state on the
// way out, and that transformation is itself logged as provenance/dropped. What
// must never differ is what the model reads.
//
// Call this immediately before dispatching a request. The cost is one
// projection and a structural comparison; the thing it catches is a prompt
// section, a compaction summary, or a steering message that reached the model
// without leaving a record.
//
// This form is strict about tool blocks: a logged tool call or result must
// reach the model as a tool block. A target that takes tool history only as
// text is checked with AssertModelVisibleFor.
func AssertModelVisible(log *Log, request []llm.Message) error {
	return assertModelVisible(log, request, false)
}

// AssertModelVisibleFor is AssertModelVisible for a request built for a target
// whose tool history PrepareHistoryFor lowers to <tool_call>/<tool_response>
// text (llm.RequiresTextOnlyToolHistory). When textOnlyToolHistory is true, a
// sent message that equals the exact lowered form of its logged message is
// accepted; when it is false the check is AssertModelVisible's, so a lowered
// message sent to a target that takes native tool blocks is still reported.
func AssertModelVisibleFor(log *Log, request []llm.Message, textOnlyToolHistory bool) error {
	return assertModelVisible(log, request, textOnlyToolHistory)
}

func assertModelVisible(log *Log, request []llm.Message, acceptLoweredTools bool) error {
	// The uncloned projection: this check only reads it, and it runs on every
	// step, so an owned copy of the whole history here was pure garbage.
	derived, err := log.projected()
	if err != nil {
		return fmt.Errorf("session: cannot verify invariant: %w", err)
	}

	// The request must be a subsequence of the projection, not an index-for-
	// index copy of it. PrepareHistoryFor legitimately omits a message the target
	// cannot carry — an assistant turn whose only content was reasoning has
	// nothing left to send once reasoning is stripped, and sending it hollow is
	// a wire error — so the projection can hold messages the request does not.
	//
	// Advancing through the projection to find each sent message keeps the
	// check strict in the direction that matters: an omission is tolerated,
	// while content the model saw that nothing recorded still finds no match
	// and is reported. Comparing positionally instead would turn the correct
	// omission into a spurious violation on every turn that had to drop one.
	at := 0
	for i, sent := range request {
		matched := false
		var lastErr error
		for at < len(derived) {
			if err := sameVisibleContent(derived[at], sent, acceptLoweredTools); err == nil {
				at++
				matched = true
				break
			} else {
				lastErr = err
			}
			if end, ok := matchCoalescedUser(derived, at, sent, acceptLoweredTools); ok {
				at = end
				matched = true
				break
			}
			at++
		}
		if !matched {
			injected := sent
			detail := fmt.Sprintf("message %d (%s) was sent but no logged message matches it", i, sent.Role)
			if lastErr != nil {
				detail += ": " + lastErr.Error()
			}
			return &InvariantError{
				MessageIndex: i,
				Detail:       detail,
				Injected:     &injected,
			}
		}
	}

	// The log holding more than the request is normal: PrepareHistoryFor may drop
	// a message a target provider cannot carry, and compaction removes history
	// deliberately. Only the reverse — content the model saw that nothing
	// recorded — is a violation.
	return nil
}

// matchCoalescedUser checks whether sent (a text-only RoleUser message) is the
// exact in-order concatenation of a contiguous run of logged text-only
// RoleUser messages starting at derived[start].
//
// Between matched RoleUser messages in the run, only messages that request
// assembly legitimately omits — reasoning-only assistant messages with no
// visible content and mid-conversation system notices — may be skipped. Any
// visible assistant turn, tool result, unlogged block, skipped user turn, or
// reordering causes a mismatch.
func matchCoalescedUser(derived []llm.Message, start int, sent llm.Message, acceptLoweredTools bool) (int, bool) {
	if !isTextOnlyUser(sent) {
		return 0, false
	}
	first := derived[start]
	if acceptLoweredTools {
		first = llm.LowerMessageToolBlocks(first)
	}
	if !isTextOnlyUser(first) {
		return 0, false
	}
	pos := start
	blockIdx := 0
	for pos < len(derived) && blockIdx < len(sent.Content) {
		cur := derived[pos]
		if pos > start && isSkippableBetweenCoalescedUsers(cur) {
			pos++
			continue
		}
		if acceptLoweredTools {
			cur = llm.LowerMessageToolBlocks(cur)
		}
		if !isTextOnlyUser(cur) {
			return 0, false
		}
		if blockIdx+len(cur.Content) > len(sent.Content) {
			return 0, false
		}
		for k, block := range cur.Content {
			if !equalVisibleBlock(block, sent.Content[blockIdx+k]) {
				return 0, false
			}
		}
		blockIdx += len(cur.Content)
		pos++
	}
	if blockIdx != len(sent.Content) {
		return 0, false
	}
	return pos, true
}

func isTextOnlyUser(msg llm.Message) bool {
	if msg.Role != llm.RoleUser || len(msg.Content) == 0 {
		return false
	}
	for _, block := range msg.Content {
		if _, ok := block.(llm.TextBlock); !ok {
			return false
		}
	}
	return true
}

func isSkippableBetweenCoalescedUsers(msg llm.Message) bool {
	if msg.Role == llm.RoleSystem {
		return true
	}
	if msg.Role == llm.RoleAssistant {
		for _, block := range msg.Content {
			if block.Kind() != llm.KindReasoning {
				return false
			}
		}
		return true
	}
	return false
}

// sameVisibleContent compares what a model would read, ignoring provenance.
// PrepareHistoryFor deterministically lowers ToolCallBlock and ToolResultBlock
// entries into <tool_call>/<tool_response> text blocks for text-only-tool
// providers, so when acceptLoweredTools is set (the target requires text-only
// tool history) a sent message that matches the exact lowered form of the
// logged message is accepted.
func sameVisibleContent(logged, sent llm.Message, acceptLoweredTools bool) error {
	if logged.Role == sent.Role && equalVisible(logged.Content, sent.Content) {
		return nil
	}
	if logged.Role != sent.Role {
		return fmt.Errorf("role differs: logged %q, sent %q", logged.Role, sent.Role)
	}
	if acceptLoweredTools {
		if lowered := llm.LowerMessageToolBlocks(logged); equalVisible(lowered.Content, sent.Content) {
			return nil
		}
	}

	loggedVisible := visibleBlocks(logged)
	sentVisible := visibleBlocks(sent)

	if len(loggedVisible) != len(sentVisible) {
		return fmt.Errorf("logged %d visible block(s), sent %d",
			len(loggedVisible), len(sentVisible))
	}
	for i := range sentVisible {
		if loggedVisible[i] != sentVisible[i] {
			// No exemption for compaction. Compaction is a logged event that
			// the projection applies, so a compacted result derives compacted
			// on both sides of this comparison. A difference here means
			// something rewrote history on its way to the model without
			// recording it, which is exactly what this check exists to catch.
			return fmt.Errorf("block %d differs: logged %s, sent %s",
				i, truncate(loggedVisible[i]), truncate(sentVisible[i]))
		}
	}
	return nil
}

// visibleBlocks renders a message's content into comparable strings.
//
// Reasoning blocks are excluded on purpose. PrepareHistoryFor strips them when
// handing history to a provider that cannot replay them, and that removal is
// recorded separately — treating it as an invariant violation would make the
// correct behaviour fail the check.
func visibleBlocks(msg llm.Message) []string {
	var out []string
	for _, block := range msg.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			out = append(out, "text:"+b.Text)
		case llm.ReasoningBlock:
			// see doc comment
		case llm.ImageBlock:
			out = append(out, fmt.Sprintf("image:%s:%x", b.MediaType, sha256.Sum256(b.Data)))
		case llm.ToolCallBlock:
			out = append(out, fmt.Sprintf("tool_call:%s:%s:%s", b.ID, b.Name, canonical(b.Arguments)))
		case llm.ToolResultBlock:
			content := visibleBlocks(llm.Message{Content: b.Content})
			encoded, _ := json.Marshal(content) // a slice of strings is always encodable
			out = append(out, fmt.Sprintf("tool_result:%s:%v:%s", b.ToolCallID, b.IsError, encoded))
		default:
			out = append(out, fmt.Sprintf("unknown:%s", block.Kind()))
		}
	}
	return out
}

// equalVisible is the common case of the comparison above without rendering
// every block to a string: it answers true only when visibleBlocks would render
// both sides identically. Anything else — including a real difference — goes
// back through the rendered comparison, so the verdict and the error describing
// a violation are exactly what they were.
func equalVisible(logged, sent []llm.ContentBlock) bool {
	i, j := 0, 0
	for {
		for i < len(logged) && logged[i].Kind() == llm.KindReasoning {
			i++
		}
		for j < len(sent) && sent[j].Kind() == llm.KindReasoning {
			j++
		}
		if i == len(logged) || j == len(sent) {
			return i == len(logged) && j == len(sent)
		}
		if !equalVisibleBlock(logged[i], sent[j]) {
			return false
		}
		i++
		j++
	}
}

func equalVisibleBlock(logged, sent llm.ContentBlock) bool {
	switch a := logged.(type) {
	case llm.TextBlock:
		b, ok := sent.(llm.TextBlock)
		return ok && a.Text == b.Text
	case llm.ImageBlock:
		b, ok := sent.(llm.ImageBlock)
		return ok && a.MediaType == b.MediaType && bytes.Equal(a.Data, b.Data)
	case llm.ToolCallBlock:
		b, ok := sent.(llm.ToolCallBlock)
		return ok && a.ID == b.ID && a.Name == b.Name &&
			(bytes.Equal(a.Arguments, b.Arguments) || canonical(a.Arguments) == canonical(b.Arguments))
	case llm.ToolResultBlock:
		b, ok := sent.(llm.ToolResultBlock)
		return ok && a.ToolCallID == b.ToolCallID && a.IsError == b.IsError && equalVisible(a.Content, b.Content)
	default:
		return false
	}
}

// canonical re-encodes JSON so key order cannot make identical arguments
// compare as different.
func canonical(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return string(raw)
	}
	return string(encoded)
}

func truncate(s string) string {
	const limit = 80
	if len(s) <= limit {
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf("%q…", s[:limit])
}
