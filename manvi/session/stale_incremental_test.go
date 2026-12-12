package session

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// referenceStripAndWire computes StripStale and Wire using the pure full-replay
// staleSpans + wireState.fold reference implementation so incremental
// projection updates can be verified against it.
func referenceStripAndWire(t *testing.T, l *Log, msgs []llm.Message) ([]llm.Message, []StaleDrop, WireState) {
	t.Helper()
	l.mu.RLock()
	events := append([]Event(nil), l.events...)
	floor := l.wire.through
	boundaries := l.wire.boundaries
	rawWire := cloneWire(l.wire.WireState)
	l.mu.RUnlock()

	hasCompaction := false
	for _, e := range events {
		if e.Type == ToolResultCompacted {
			hasCompaction = true
			break
		}
	}
	edited := hasCompaction || boundaries > 0 || floor > 0
	if !edited {
		return msgs, nil, rawWire
	}

	sp, err := staleSpans(events, floor)
	if err != nil {
		t.Fatalf("staleSpans: %v", err)
	}
	aligned := len(sp.stale) == len(msgs)
	out := make([]llm.Message, len(msgs))
	var drops []StaleDrop
	emptied := false
	for i, msg := range msgs {
		out[i] = msg
		if msg.Role != llm.RoleAssistant || (aligned && !sp.stale[i]) {
			continue
		}
		stripped, n := llm.DropSignedReasoning(msg)
		out[i] = stripped
		if n == 0 {
			continue
		}
		emptied = emptied || emptiedByStrip(msg)
		reason := DropReasonHistoryEdit
		if aligned && i < sp.trimmed {
			reason = DropReasonRetentionTrim
		}
		drops = append(drops, StaleDrop{
			MessageIndex: i,
			Blocks:       n,
			Reason:       reason,
			Suffix:       aligned && i >= sp.prefix,
		})
	}
	if emptied {
		out = withoutNoticesLeftUnanswered(out)
	}

	w := wireState{stale: make(map[int]bool, len(sp.seqs))}
	for i, seqNo := range sp.seqs {
		if sp.stale[i] {
			w.stale[seqNo] = true
		}
	}
	for _, e := range events {
		if err := w.fold(e.Seq, e.Type, e.Data); err != nil {
			t.Fatalf("reference wireState.fold: %v", err)
		}
	}
	return out, drops, cloneWire(w.WireState)
}

func assertParityWithReference(t *testing.T, label string, l *Log) {
	t.Helper()
	msgs, err := l.DeriveMessages()
	if err != nil {
		t.Fatalf("%s: DeriveMessages: %v", label, err)
	}
	gotOut, gotDrops, err := l.StripStale(msgs)
	if err != nil {
		t.Fatalf("%s: StripStale: %v", label, err)
	}
	gotWire := l.Wire()

	wantOut, wantDrops, wantWire := referenceStripAndWire(t, l, msgs)
	if !reflect.DeepEqual(gotOut, wantOut) {
		t.Fatalf("%s: StripStale messages mismatch:\ngot:  %#v\nwant: %#v", label, gotOut, wantOut)
	}
	if !reflect.DeepEqual(gotDrops, wantDrops) {
		t.Fatalf("%s: StripStale drops mismatch:\ngot:  %#v\nwant: %#v", label, gotDrops, wantDrops)
	}
	if !reflect.DeepEqual(gotWire, wantWire) {
		t.Fatalf("%s: Wire mismatch:\ngot:  %#v\nwant: %#v", label, gotWire, wantWire)
	}

	// Also verify misaligned slice behavior matches reference.
	if len(msgs) > 1 {
		short := msgs[:len(msgs)-1]
		gotMisOut, gotMisDrops, err := l.StripStale(short)
		if err != nil {
			t.Fatalf("%s: misaligned StripStale: %v", label, err)
		}
		wantMisOut, wantMisDrops, _ := referenceStripAndWire(t, l, short)
		if !reflect.DeepEqual(gotMisOut, wantMisOut) {
			t.Fatalf("%s: misaligned StripStale messages mismatch", label)
		}
		if !reflect.DeepEqual(gotMisDrops, wantMisDrops) {
			t.Fatalf("%s: misaligned StripStale drops mismatch:\ngot:  %#v\nwant: %#v", label, gotMisDrops, wantMisDrops)
		}
	}
}

// TestIncrementalStaleAndWireParity fuzzes randomized combinations of
// compactions (call-id and ResultSeq), WhyToolsAdded frames, retention trims
// (WhyCarried and assumeTrimmedThrough), hollow assistant replies,
// reasoning-only assistant replies, and unanswered WireNotice sequences,
// asserting exact equivalence with full-replay staleSpans + wireState.fold at
// every step and after RestoreLog.
func TestIncrementalStaleAndWireParity(t *testing.T) {
	rng := rand.New(rand.NewPCG(20260401, 987654321)) // #nosec G404 -- a fixed-seed sweep: reproducing a failing draw is the point, secrecy is not.
	for trial := 0; trial < 40; trial++ {
		l := NewLog()
		mustAppend(t, l, WireFrame, FrameData{
			System: "sys-0",
			Why:    WhyOpened,
			Tools: []llm.ToolSchema{{
				Name:        "read",
				Description: "read file",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			}},
		})

		type recordedResult struct {
			id  llm.CallID
			seq int
		}
		var results []recordedResult
		callN := 0
		noticeN := 0
		toolN := 0

		for step := 0; step < 30; step++ {
			op := rng.IntN(13)
			switch op {
			case 0, 1: // UserMessage
				mustAppend(t, l, UserMessage, MessageData{
					Message: user(fmt.Sprintf("u-%d-%d", trial, step)),
				})
			case 2: // AssistantMessage with signed reasoning + text
				mustAppend(t, l, AssistantMessage, MessageData{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ReasoningBlock{Text: "think", Signature: fmt.Sprintf("sig-%d-%d", trial, step)},
							llm.TextBlock{Text: fmt.Sprintf("a-%d-%d", trial, step)},
						},
					},
				})
			case 3: // AssistantMessage with ONLY signed reasoning (emptiedByStrip == true)
				mustAppend(t, l, AssistantMessage, MessageData{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ReasoningBlock{Text: "only-think", Signature: fmt.Sprintf("sig-only-%d-%d", trial, step)},
						},
					},
				})
			case 4: // Hollow assistant reply (whitespace or unsigned reasoning or empty)
				switch rng.IntN(3) {
				case 0:
					mustAppend(t, l, AssistantMessage, MessageData{
						Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "  \n"}}},
					})
				case 1:
					mustAppend(t, l, AssistantMessage, MessageData{
						Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ReasoningBlock{Text: "unsigned"}}},
					})
				case 2:
					mustAppend(t, l, AssistantMessage, MessageData{
						Message: llm.Message{Role: llm.RoleAssistant},
					})
				}
			case 5, 6: // ToolCall assistant + ToolResult
				id := llm.CallID(fmt.Sprintf("c-%d-%d", trial, callN))
				callN++
				mustAppend(t, l, AssistantMessage, MessageData{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ReasoningBlock{Text: "plan", Signature: fmt.Sprintf("sig-tc-%d-%d", trial, callN)},
							llm.ToolCallBlock{ID: id, Name: "read", Arguments: json.RawMessage(`{}`)},
						},
					},
				})
				ev, err := l.Append(ToolResult, ToolResultData{ToolCallID: id, Text: "result-body"})
				if err != nil {
					t.Fatal(err)
				}
				results = append(results, recordedResult{id: id, seq: ev.Seq})
			case 7: // Extra consecutive ToolResult (pending batching)
				if len(results) > 0 {
					id := llm.CallID(fmt.Sprintf("c-extra-%d-%d", trial, callN))
					callN++
					ev, err := l.Append(ToolResult, ToolResultData{ToolCallID: id, Text: "extra-result"})
					if err != nil {
						t.Fatal(err)
					}
					results = append(results, recordedResult{id: id, seq: ev.Seq})
				}
			case 8: // WireNotice
				noticeN++
				nd := NoticeData{Text: fmt.Sprintf("notice-%d", noticeN)}
				if noticeN%2 == 0 {
					nd.Prompt = fmt.Sprintf("prompt-%d", noticeN)
				} else {
					nd.Offered = []string{"read"}
				}
				appendNotice(t, l, nd)
			case 9: // ToolResultCompacted (by ResultSeq or call-id)
				if len(results) > 0 {
					r := results[rng.IntN(len(results))]
					cd := CompactionData{ToolCallID: r.id, Text: "[short]"}
					if rng.IntN(2) == 0 {
						cd.ResultSeq = r.seq
					}
					mustAppend(t, l, ToolResultCompacted, cd)
				}
			case 10: // WhyToolsAdded frame
				toolN++
				name := fmt.Sprintf("tool_%d", toolN)
				mustAppend(t, l, WireFrame, FrameData{
					System: "sys-0",
					Why:    WhyToolsAdded,
					Added:  []string{name},
					Tools: []llm.ToolSchema{
						{Name: "read", Description: "read", InputSchema: json.RawMessage(`{"type":"object"}`)},
						{Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`)},
					},
				})
			case 11: // Non-history events (StepStart, AssistantChunk, ToolCall)
				mustAppend(t, l, StepStart, nil)
				mustAppend(t, l, AssistantChunk, map[string]any{"text": "chunk"})
				mustAppend(t, l, StepEnd, nil)
			case 12: // Simulate retention trim floor via assumeTrimmedThrough on a restored log
				if step == 15 {
					l.assumeTrimmedThrough(1)
				}
			}
			assertParityWithReference(t, fmt.Sprintf("trial=%d step=%d op=%d", trial, step, op), l)
		}

		// Verify RestoreLog + assumeTrimmedThrough parity as well.
		restored, err := RestoreLog(l.Events())
		if err != nil {
			t.Fatalf("trial=%d RestoreLog: %v", trial, err)
		}
		assertParityWithReference(t, fmt.Sprintf("trial=%d restored", trial), restored)

		restored.assumeTrimmedThrough(2)
		assertParityWithReference(t, fmt.Sprintf("trial=%d restored+assumeTrimmed", trial), restored)

		// Append more events after assumeTrimmedThrough to verify warm incremental updates.
		appendNotice(t, restored, NoticeData{Text: "post-trim notice", Prompt: "post-trim-prompt"})
		assertParityWithReference(t, fmt.Sprintf("trial=%d post-trim-notice", trial), restored)
		mustAppend(t, restored, AssistantMessage, MessageData{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					llm.ReasoningBlock{Text: "after", Signature: "sig-after"},
				},
			},
		})
		assertParityWithReference(t, fmt.Sprintf("trial=%d post-trim-assistant", trial), restored)
		mustAppend(t, restored, UserMessage, MessageData{Message: user("after-user")})
		assertParityWithReference(t, fmt.Sprintf("trial=%d post-trim-user", trial), restored)
	}
}

// TestIncrementalNoFullLogUnmarshalOnSteadyState verifies that StripStale and
// Wire do not re-unmarshal prior events in l.events after appending StepStart,
// AssistantChunk, AssistantMessage, ToolResult, or WireNotice on an edited log.
func TestIncrementalNoFullLogUnmarshalOnSteadyState(t *testing.T) {
	l := NewLog()
	mustAppend(t, l, WireFrame, FrameData{System: "sys", Why: WhyOpened})
	userEv, err := l.Append(UserMessage, MessageData{Message: user("hello")})
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, l, AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "t", Signature: "sig-1"},
				llm.ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{}`)},
			},
		},
	})
	resEv, err := l.Append(ToolResult, ToolResultData{ToolCallID: "c1", Text: "big result"})
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, l, AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "t2", Signature: "sig-2"},
				llm.TextBlock{Text: "done"},
			},
		},
	})
	mustAppend(t, l, ToolResultCompacted, CompactionData{
		ToolCallID: "c1",
		ResultSeq:  resEv.Seq,
		Text:       "[compacted]",
	})

	// Warm the projection once after the compaction.
	msgs, err := l.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	if _, drops, err := l.StripStale(msgs); err != nil || len(drops) == 0 {
		t.Fatalf("warm StripStale: drops=%v err=%v", drops, err)
	}
	if w := l.Wire(); w.Delivered != "sys" {
		t.Fatalf("warm Wire: got %q, want %q", w.Delivered, "sys")
	}

	// Corrupt the raw JSON bytes of the earliest UserMessage event in memory.
	// Any full-log replay or json.Unmarshal of l.events will fail on these bytes.
	l.mu.Lock()
	corrupted := false
	for i := range l.events {
		if l.events[i].Seq == userEv.Seq {
			l.events[i].Data = json.RawMessage(`{corrupt-json`)
			corrupted = true
			break
		}
	}
	l.mu.Unlock()
	if !corrupted {
		t.Fatal("failed to locate target event to corrupt")
	}

	// Sanity check: full-replay staleSpans must fail on the corrupted bytes.
	if _, err := staleSpans(l.snapshot(), 0); err == nil {
		t.Fatal("expected staleSpans to fail on corrupted event data")
	}

	checkWarm := func(step string, wantDelivered string) {
		t.Helper()
		m, err := l.DeriveMessages()
		if err != nil {
			t.Fatalf("%s: DeriveMessages triggered replay: %v", step, err)
		}
		if _, _, err := l.StripStale(m); err != nil {
			t.Fatalf("%s: StripStale triggered full-log unmarshal: %v", step, err)
		}
		if got := l.Wire().Delivered; got != wantDelivered {
			t.Fatalf("%s: Wire().Delivered = %q, want %q", step, got, wantDelivered)
		}
	}

	mustAppend(t, l, StepStart, nil)
	checkWarm("after StepStart", "sys")

	mustAppend(t, l, AssistantChunk, map[string]any{"text": "token"})
	checkWarm("after AssistantChunk", "sys")

	mustAppend(t, l, UserMessage, MessageData{Message: user("next")})
	checkWarm("after UserMessage", "sys")

	appendNotice(t, l, NoticeData{Text: "updated prompt", Prompt: "sys-2"})
	checkWarm("after WireNotice", "sys-2")

	// Reasoning-only assistant reply inside the stale suffix must be treated as
	// emptied without replaying the log, so a following ToolResult reverts Delivered.
	mustAppend(t, l, AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "only-reasoning", Signature: "sig-3"},
			},
		},
	})
	checkWarm("after AssistantMessage (reasoning-only)", "sys-2")

	mustAppend(t, l, ToolResult, ToolResultData{ToolCallID: "c2", Text: "res2"})
	checkWarm("after ToolResult (reverts unanswered notice)", "sys")

	// Normal assistant message with text answers a new notice.
	appendNotice(t, l, NoticeData{Text: "third prompt", Prompt: "sys-3"})
	mustAppend(t, l, AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "t4", Signature: "sig-4"},
				llm.TextBlock{Text: "answered"},
			},
		},
	})
	mustAppend(t, l, UserMessage, MessageData{Message: user("follow-up")})
	checkWarm("after AssistantMessage (answered notice)", "sys-3")
}
