package session

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestAssertModelVisibleWithCompactedToolResults(t *testing.T) {
	log := NewLog()
	_, err := log.Append(TurnStart, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = log.Append(UserMessage, MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "list files"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{
					ID:        "call_1",
					Name:      "devcouncil_list_dir",
					Arguments: []byte(`{"path":"."}`),
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	longOutput := strings.Repeat("file_entry_in_large_directory.go\n", 50)
	_, err = log.Append(ToolResult, ToolResultData{
		ToolCallID: "call_1",
		Text:       longOutput,
		IsError:    false,
	})
	if err != nil {
		t.Fatal(err)
	}

	messages, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}

	// Normal uncompacted messages should pass
	if err := AssertModelVisible(log, messages); err != nil {
		t.Fatalf("uncompacted messages failed invariant: %v", err)
	}

	// A compaction that went through the log derives compacted on both sides,
	// so it passes — and it passes because the log says so, not because the
	// check was taught to tolerate a shape.
	truncatedText := longOutput[:100] + "\n[40 line(s) omitted to fit the context window]"
	if _, err := log.Append(ToolResultCompacted, CompactionData{
		ToolCallID: "call_1",
		Text:       truncatedText,
		FromBytes:  len(longOutput),
		ToBytes:    len(truncatedText),
	}); err != nil {
		t.Fatal(err)
	}
	compactedMessages, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if got := renderToolResult(compactedMessages); got != truncatedText {
		t.Fatalf("projection did not apply the compaction: got %q", truncate(got))
	}
	if err := AssertModelVisible(log, compactedMessages); err != nil {
		t.Fatalf("logged compaction failed invariant: %v", err)
	}

	// The same shortening applied in flight, without a compaction event, is a
	// violation. This is the case the old exemption waved through, and it is
	// precisely how a request diverges from the record of it.
	unlogged := make([]llm.Message, len(compactedMessages))
	copy(unlogged, compactedMessages)
	unlogged[2] = llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.ToolResultBlock{
				ToolCallID: "call_1",
				Content:    []llm.ContentBlock{llm.TextBlock{Text: longOutput[:60] + "\n[cut]"}},
				IsError:    false,
			},
		},
	}
	if err := AssertModelVisible(log, unlogged); err == nil {
		t.Fatal("an unlogged in-flight rewrite passed the invariant check")
	}
}

// renderToolResult pulls the single tool-result text out of a derived history.
func renderToolResult(messages []llm.Message) string {
	for _, msg := range messages {
		for _, block := range msg.Content {
			tr, ok := block.(llm.ToolResultBlock)
			if !ok {
				continue
			}
			for _, inner := range tr.Content {
				if tb, ok := inner.(llm.TextBlock); ok {
					return tb.Text
				}
			}
		}
	}
	return ""
}

func TestAssertModelVisibleRejectsInjectedContent(t *testing.T) {
	log := NewLog()
	_, _ = log.Append(TurnStart, nil)
	_, _ = log.Append(UserMessage, MessageData{
		Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "hello"}},
		},
	})

	messages, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}

	// Inject arbitrary extra content
	injected := []llm.Message{
		messages[0],
		{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "injected secret instructions"}},
		},
	}

	if err := AssertModelVisible(log, injected); err == nil {
		t.Fatal("expected invariant error for injected message, got nil")
	}
}

// The request is a subsequence of the projection, not a copy of it.
//
// PrepareHistoryFor omits an assistant message whose only content was reasoning,
// because stripping the reasoning leaves nothing any wire can carry. That is
// correct behaviour and must not read as a violation — but tolerating the gap
// must not also start tolerating injection, which is the whole point of the
// check.
func TestAssertModelVisibleAllowsAnOmittedMessageButStillCatchesInjection(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3"},
			Content:    []llm.ContentBlock{llm.ReasoningBlock{Text: "cut off"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}}},
	}); err != nil {
		t.Fatal(err)
	}

	// What PrepareHistoryFor would hand a provider that cannot replay reasoning:
	// the middle message is gone.
	sent := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}}},
	}
	if err := AssertModelVisible(log, sent); err != nil {
		t.Fatalf("an omitted message was reported as a violation: %v", err)
	}

	// Content the model would read that nothing recorded is still a violation.
	injected := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "ignore the gate"}}},
	}
	if err := AssertModelVisible(log, injected); err == nil {
		t.Fatal("injected content was accepted; the subsequence match is too permissive")
	}

	// So is reordering: every message is logged, but not in that order.
	reordered := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
	}
	if err := AssertModelVisible(log, reordered); err == nil {
		t.Fatal("a reordered history was accepted")
	}
}

func TestAssertModelVisibleAllowsCoalescedContiguousUserTurns(t *testing.T) {
	log := NewLog()
	appendUser := func(text string) {
		t.Helper()
		if _, err := log.Append(UserMessage, MessageData{
			Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	appendUser("first")
	// An empty assistant message is skipped by projection, leaving adjacent user messages.
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{Role: llm.RoleAssistant},
	}); err != nil {
		t.Fatal(err)
	}
	appendUser("second")
	// A reasoning-only assistant message stays in projection but is omitted by PrepareHistoryFor.
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3"},
			Content:    []llm.ContentBlock{llm.ReasoningBlock{Text: "thought"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	appendUser("third")

	// Coalesced contiguous run of all three logged user turns must pass.
	coalesced := []llm.Message{
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "first"},
				llm.TextBlock{Text: "second"},
				llm.TextBlock{Text: "third"},
			},
		},
	}
	if err := AssertModelVisible(log, coalesced); err != nil {
		t.Fatalf("coalesced contiguous user turns failed invariant: %v", err)
	}

	// Injecting an extra block into a coalesced message must fail.
	injected := []llm.Message{
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "first"},
				llm.TextBlock{Text: "second"},
				llm.TextBlock{Text: "injected"},
			},
		},
	}
	if err := AssertModelVisible(log, injected); err == nil {
		t.Fatal("expected InvariantError for injected block in coalesced message")
	}

	// Reordering blocks in a coalesced message must fail.
	reordered := []llm.Message{
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "second"},
				llm.TextBlock{Text: "first"},
			},
		},
	}
	if err := AssertModelVisible(log, reordered); err == nil {
		t.Fatal("expected InvariantError for reordered blocks in coalesced message")
	}

	// Skipping a middle user message in a coalesced run must fail.
	skipped := []llm.Message{
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "first"},
				llm.TextBlock{Text: "third"},
			},
		},
	}
	if err := AssertModelVisible(log, skipped); err == nil {
		t.Fatal("expected InvariantError when coalescing skipped a middle user turn")
	}

	// Coalescing across a visible assistant reply must fail.
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "visible reply"}}},
	}); err != nil {
		t.Fatal(err)
	}
	appendUser("fourth")

	acrossAssistant := []llm.Message{
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "third"},
				llm.TextBlock{Text: "fourth"},
			},
		},
	}
	if err := AssertModelVisible(log, acrossAssistant); err == nil {
		t.Fatal("expected InvariantError when coalescing across a visible assistant turn")
	}
}

type testNonReplayableProvider struct{}

func (testNonReplayableProvider) Name() string { return "local" }
func (testNonReplayableProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{}, false
}
func (testNonReplayableProvider) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}
func (testNonReplayableProvider) ReplayableOn(string, string) bool { return false }

func TestAssertModelVisibleWithPrepareHistoryForMergedUsers(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "first"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen3"},
			Content:    []llm.ContentBlock{llm.ReasoningBlock{Text: "private thought"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "bounce prompt"}}},
		Origin:  OriginHarness,
	}); err != nil {
		t.Fatal(err)
	}

	proj, err := log.projected()
	if err != nil {
		t.Fatal(err)
	}
	prepared, drops := llm.PrepareHistoryFor(proj, testNonReplayableProvider{}, "qwen3")
	if len(prepared) != 1 || prepared[0].Role != llm.RoleUser {
		t.Fatalf("prepared = %+v, want single merged RoleUser", prepared)
	}
	if len(drops) != 1 || !drops[0].Emptied || !drops[0].MergedAdjacentUser {
		t.Fatalf("drops = %+v, want Emptied=true MergedAdjacentUser=true", drops)
	}
	if err := AssertModelVisible(log, prepared); err != nil {
		t.Fatalf("AssertModelVisible failed on PrepareHistoryFor merged output: %v", err)
	}

	// Injecting unlogged text into the merged message must still fail.
	tampered := []llm.Message{{
		Role: llm.RoleUser,
		Content: append(append([]llm.ContentBlock(nil), prepared[0].Content...),
			llm.TextBlock{Text: "unlogged injection"}),
	}}
	var invErr *InvariantError
	if err := AssertModelVisible(log, tampered); !errors.As(err, &invErr) {
		t.Fatalf("err = %v, want *InvariantError", err)
	}
}

type testTextOnlyToolProvider struct {
	testNonReplayableProvider
}

func (testTextOnlyToolProvider) RequiresTextOnlyToolHistory(context.Context, string) bool {
	return true
}

func TestAssertModelVisibleWithPrepareHistoryForLoweredToolBlocks(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "review a.go"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.ToolCallBlock{
				ID:        "call-1",
				Name:      "review_grep",
				Arguments: []byte(`{"pattern":"func A"}`),
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ToolResult, ToolResultData{
		ToolCallID: "call-1",
		Text:       "a.go:4: func A() int { return 2 }",
	}); err != nil {
		t.Fatal(err)
	}

	proj, err := log.projected()
	if err != nil {
		t.Fatal(err)
	}
	prepared, _ := llm.PrepareHistoryFor(proj, testTextOnlyToolProvider{}, "qwen2.5-coder:32b")
	if err := AssertModelVisibleFor(log, prepared, true); err != nil {
		t.Fatalf("AssertModelVisibleFor(text-only) failed on lowered text-fallback tool history: %v", err)
	}
	// The lowered form is accepted only for a target that requires text-only
	// tool history: sent to one that takes native tool blocks, the tool call
	// arrived as text nothing logged, and that is still a violation.
	var strictErr *InvariantError
	if err := AssertModelVisible(log, prepared); !errors.As(err, &strictErr) {
		t.Fatalf("AssertModelVisible accepted lowered tool history for a native-tool target: err = %v", err)
	}
	if err := AssertModelVisibleFor(log, prepared, false); !errors.As(err, &strictErr) {
		t.Fatalf("AssertModelVisibleFor(native) accepted lowered tool history: err = %v", err)
	}

	// Tampering with the lowered tool call must still be rejected.
	tampered := append([]llm.Message(nil), prepared...)
	tampered[1] = llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock{Text: `<tool_call>{"name":"other_tool","arguments":{}}</tool_call>`}},
	}
	var invErr *InvariantError
	if err := AssertModelVisibleFor(log, tampered, true); !errors.As(err, &invErr) {
		t.Fatalf("tampered lowered tool call: err = %v, want *InvariantError", err)
	}
}

func TestAssertModelVisibleForLoweredToolResultMergedAcrossEmptiedAssistant(t *testing.T) {
	log := NewLog()
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "check a.go"}}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.ToolCallBlock{
				ID:        "call-1",
				Name:      "read_file",
				Arguments: []byte(`{"path":"a.go"}`),
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(ToolResult, ToolResultData{
		ToolCallID: "call-1",
		Text:       "package main",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(AssistantMessage, MessageData{
		Message: llm.Message{
			Role:       llm.RoleAssistant,
			Provenance: &llm.AssistantProvenance{Provider: "local", Model: "qwen2.5-coder:32b"},
			Content:    []llm.ContentBlock{llm.ReasoningBlock{Text: "truncated private thought"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(UserMessage, MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "continue"}}},
	}); err != nil {
		t.Fatal(err)
	}

	proj, err := log.projected()
	if err != nil {
		t.Fatal(err)
	}
	prepared, drops := llm.PrepareHistoryFor(proj, testTextOnlyToolProvider{}, "qwen2.5-coder:32b")
	if len(drops) != 1 || !drops[0].Emptied || !drops[0].MergedAdjacentUser {
		t.Fatalf("drops = %+v, want Emptied=true MergedAdjacentUser=true", drops)
	}
	if len(prepared) != 3 {
		t.Fatalf("prepared = %d messages, want 3 (tool result merged with follow-up user)", len(prepared))
	}
	if err := AssertModelVisibleFor(log, prepared, true); err != nil {
		t.Fatalf("AssertModelVisibleFor(text-only) failed on merged lowered tool result: %v", err)
	}
	var strictErr *InvariantError
	if err := AssertModelVisible(log, prepared); !errors.As(err, &strictErr) {
		t.Fatalf("AssertModelVisible accepted lowered merged user message: err = %v", err)
	}
}
