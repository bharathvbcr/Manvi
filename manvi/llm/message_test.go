package llm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func assistantWith(provider, model string, blocks ...ContentBlock) Message {
	return Message{
		Role:       RoleAssistant,
		Content:    blocks,
		Provenance: &AssistantProvenance{Provider: provider, Model: model, ReplayState: json.RawMessage(`{"sig":"abc"}`)},
	}
}

// TestReplayStateSurvivesTheSameModel is the property the whole provenance
// mechanism exists for: an adapter gets its own lossless state back.
func TestReplayStateSurvivesTheSameModel(t *testing.T) {
	history := []Message{
		{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "think"}}},
		assistantWith("anthropic", "m1",
			ReasoningBlock{Text: "internal", Signature: "sig"},
			TextBlock{Text: "answer"}),
	}

	out, drops := PrepareHistoryFor(history, silentProvider{name: "anthropic"}, "m1")
	if len(drops) != 0 {
		t.Fatalf("same provider and model must drop nothing, got %v", drops)
	}
	if len(out[1].Content) != 2 {
		t.Fatal("reasoning must survive on the model that produced it")
	}
	if len(out[1].Provenance.ReplayState) == 0 {
		t.Fatal("replay state must survive on the same model")
	}
}

// TestCrossProviderHandoffIsExplicitlyLossy is the other half. The drop is
// reported so the loop can log it — an accidental drop and a deliberate one
// look identical downstream, so the difference has to be recorded here.
func TestCrossProviderHandoffIsExplicitlyLossy(t *testing.T) {
	history := []Message{
		assistantWith("anthropic", "m1",
			ReasoningBlock{Text: "internal", Signature: "sig"},
			TextBlock{Text: "answer"}),
	}

	out, drops := PrepareHistoryFor(history, silentProvider{name: "gemini"}, "g1")
	if len(drops) != 1 {
		t.Fatalf("expected one reported drop, got %d", len(drops))
	}
	drop := drops[0]
	if drop.FromProvider != "anthropic" || drop.ToProvider != "gemini" {
		t.Fatalf("drop = %+v", drop)
	}
	if !drop.ReplayState || len(drop.Blocks) != 1 || drop.Blocks[0] != string(KindReasoning) {
		t.Fatalf("drop must name what was lost, got %+v", drop)
	}

	if len(out[0].Content) != 1 {
		t.Fatal("reasoning must be stripped for a provider that cannot replay it")
	}
	if out[0].Content[0].Kind() != KindText {
		t.Fatal("visible text must survive")
	}
	if len(out[0].Provenance.ReplayState) != 0 {
		t.Fatal("replay state must not cross a provider boundary")
	}
	if out[0].Provenance.Provider != "anthropic" {
		t.Fatal("provenance itself is preserved so the record still says who produced it")
	}
}

// TestSameProviderDifferentModelAlsoDrops: providers tie thinking state to a
// specific model. Replaying it onto a sibling is the failure this prevents.
func TestSameProviderDifferentModelAlsoDrops(t *testing.T) {
	history := []Message{assistantWith("anthropic", "m1", ReasoningBlock{Text: "x"})}
	_, drops := PrepareHistoryFor(history, silentProvider{name: "anthropic"}, "m2")
	if len(drops) != 1 {
		t.Fatalf("a sibling model must not inherit reasoning state, got %d drops", len(drops))
	}
}

func TestUserMessagesAreNeverTouched(t *testing.T) {
	history := []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "hi"}}}}
	out, drops := PrepareHistoryFor(history, silentProvider{name: "gemini"}, "g1")
	if len(drops) != 0 || len(out[0].Content) != 1 {
		t.Fatal("user messages carry no provider state and must pass through unchanged")
	}
}

func TestPrepareHistoryCoalescesAdjacentTextOnlyUserMessages(t *testing.T) {
	u1 := Message{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "first"}}}
	u2 := Message{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "second"}}}
	u3 := Message{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "third"}}}

	out, drops := PrepareHistoryFor([]Message{u1, u2, u3}, silentProvider{name: "local"}, "qwen3")
	if len(drops) != 0 {
		t.Fatalf("unexpected drops: %+v", drops)
	}
	if len(out) != 1 || out[0].Role != RoleUser {
		t.Fatalf("expected 1 coalesced user message, got %+v", out)
	}
	if len(out[0].Content) != 3 {
		t.Fatalf("expected 3 text blocks in order, got %d", len(out[0].Content))
	}
	for i, want := range []string{"first", "second", "third"} {
		tb, ok := out[0].Content[i].(TextBlock)
		if !ok || tb.Text != want {
			t.Fatalf("block %d = %#v, want TextBlock{%q}", i, out[0].Content[i], want)
		}
	}
	// Original message slice must not be mutated.
	if len(u1.Content) != 1 {
		t.Fatalf("coalescing mutated caller's message Content slice: %+v", u1.Content)
	}
}

func TestPrepareHistoryDoesNotMergeToolResultsOrImagesIntoUserText(t *testing.T) {
	toolResult := Message{
		Role: RoleUser,
		Content: []ContentBlock{
			ToolResultBlock{
				ToolCallID: "call_1",
				Content:    []ContentBlock{TextBlock{Text: "ok"}},
			},
		},
	}
	textUser := Message{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "next"}}}
	imageUser := Message{Role: RoleUser, Content: []ContentBlock{ImageBlock{MediaType: "image/png", Data: []byte{1}}}}

	out, _ := PrepareHistoryFor([]Message{toolResult, textUser, imageUser}, silentProvider{name: "local"}, "qwen3")
	if len(out) != 3 {
		t.Fatalf("tool result and image user messages must stay separate, got %d messages", len(out))
	}
}

type nonReplayableStub struct{ silentProvider }

func (nonReplayableStub) ReplayableOn(string, string) bool { return false }

type textOnlyToolStub struct {
	nonReplayableStub
	textOnlyModels map[string]bool
}

func (s textOnlyToolStub) RequiresTextOnlyToolHistory(_ context.Context, model string) bool {
	return s.textOnlyModels[model]
}

func TestPrepareHistoryLowersToolHistoryForTextOnlyProviders(t *testing.T) {
	target := textOnlyToolStub{
		nonReplayableStub: nonReplayableStub{silentProvider: silentProvider{name: "local"}},
		textOnlyModels:    map[string]bool{"gemma-chat": true},
	}

	assistantMsg := Message{
		Role: RoleAssistant,
		Content: []ContentBlock{
			TextBlock{Text: "Let me inspect main.go."},
			ToolCallBlock{
				ID:        "call_1",
				Name:      "read_file",
				Arguments: json.RawMessage("{\n  \"path\": \"main.go\",\n  \"expr\": \"a && b > c\"\n}"),
			},
			ToolCallBlock{
				ID:   "call_2",
				Name: "list_dir",
			},
		},
		Provenance: &AssistantProvenance{Provider: "local", Model: "gemma-chat"},
	}
	toolResultMsg := Message{
		Role: RoleUser,
		Content: []ContentBlock{
			ToolResultBlock{
				ToolCallID: "call_1",
				Content:    []ContentBlock{TextBlock{Text: "package main\n"}},
			},
			ToolResultBlock{
				ToolCallID: "call_2",
				Content:    []ContentBlock{TextBlock{Text: "permission denied"}},
				IsError:    true,
			},
		},
	}
	followUpUser := Message{
		Role:    RoleUser,
		Content: []ContentBlock{TextBlock{Text: "Summarize what you found."}},
	}

	history := []Message{
		{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "check main.go"}}},
		assistantMsg,
		toolResultMsg,
		followUpUser,
	}

	first, drops := PrepareHistoryFor(history, target, "gemma-chat")
	second, _ := PrepareHistoryFor(history, target, "gemma-chat")
	if len(drops) != 0 {
		t.Fatalf("unexpected drops: %+v", drops)
	}

	// Lowered toolResultMsg and followUpUser must merge into a single RoleUser turn.
	if len(first) != 3 {
		t.Fatalf("expected 3 messages after lowering and user merge, got %d: %+v", len(first), first)
	}
	if first[1].Role != RoleAssistant {
		t.Fatalf("message 1 role = %q, want assistant", first[1].Role)
	}
	wantAssistant := "Let me inspect main.go.\n" +
		"<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"main.go\",\"expr\":\"a && b > c\"}}\n</tool_call>\n" +
		"<tool_call>\n{\"name\":\"list_dir\",\"arguments\":{}}\n</tool_call>"
	if got := first[1].Text(); got != wantAssistant {
		t.Fatalf("lowered assistant text =\n%s\nwant:\n%s", got, wantAssistant)
	}
	if len(first[1].ToolCalls()) != 0 {
		t.Fatalf("lowered assistant message still has ToolCallBlock: %+v", first[1].Content)
	}

	if first[2].Role != RoleUser {
		t.Fatalf("message 2 role = %q, want user", first[2].Role)
	}
	if len(first[2].Content) != 3 {
		t.Fatalf("expected 3 merged user text blocks (2 tool responses + follow-up), got %d: %+v", len(first[2].Content), first[2].Content)
	}
	wantResp0 := "<tool_response>\npackage main\n</tool_response>"
	wantResp1 := "<tool_response>\nERROR: permission denied\n</tool_response>"
	for i, want := range []string{wantResp0, wantResp1, "Summarize what you found."} {
		tb, ok := first[2].Content[i].(TextBlock)
		if !ok || tb.Text != want {
			t.Fatalf("merged user block %d = %#v, want TextBlock{%q}", i, first[2].Content[i], want)
		}
	}

	// Determinism: repeated calls produce identical output.
	b1, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(b1) != string(b2) {
		t.Fatalf("PrepareHistoryFor output is not deterministic:\n%s\nvs\n%s", b1, b2)
	}

	// Pure transformation: caller slices must remain unmutated.
	if len(history[1].ToolCalls()) != 2 {
		t.Fatalf("PrepareHistoryFor mutated caller assistant message: %+v", history[1].Content)
	}
	if _, ok := history[2].Content[0].(ToolResultBlock); !ok {
		t.Fatalf("PrepareHistoryFor mutated caller tool result message: %+v", history[2].Content)
	}

	// Native model on the same adapter receives unchanged neutral tool blocks.
	nativeOut, _ := PrepareHistoryFor(history, target, "qwen3-native")
	if len(nativeOut) != 4 {
		t.Fatalf("native model expected 4 unmerged messages, got %d", len(nativeOut))
	}
	if len(nativeOut[1].ToolCalls()) != 2 {
		t.Fatalf("native model lost ToolCallBlock: %+v", nativeOut[1].Content)
	}
	if _, ok := nativeOut[2].Content[0].(ToolResultBlock); !ok {
		t.Fatalf("native model lost ToolResultBlock: %+v", nativeOut[2].Content)
	}
}

func TestPrepareHistoryCrossProviderHandoffStripsReasoningAndLowersTools(t *testing.T) {
	target := textOnlyToolStub{
		nonReplayableStub: nonReplayableStub{silentProvider: silentProvider{name: "local"}},
		textOnlyModels:    map[string]bool{"gemma-chat": true},
	}

	history := []Message{
		{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "check file"}}},
		assistantWith("anthropic", "claude-opus-5",
			ReasoningBlock{Text: "private thoughts", Signature: "sig"},
			ToolCallBlock{ID: "toolu_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)}),
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlock{ToolCallID: "toolu_1", Content: []ContentBlock{TextBlock{Text: "ok"}}},
		}},
	}

	out, drops := PrepareHistoryFor(history, target, "gemma-chat")
	if len(drops) != 1 || drops[0].FromProvider != "anthropic" || !drops[0].ReplayState {
		t.Fatalf("expected 1 cross-provider reasoning drop, got %+v", drops)
	}
	if len(out) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(out))
	}
	if len(out[1].Content) != 1 {
		t.Fatalf("expected only lowered tool call text block, got %+v", out[1].Content)
	}
	if tb, ok := out[1].Content[0].(TextBlock); !ok || tb.Text != "<tool_call>\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n</tool_call>" {
		t.Fatalf("unexpected lowered assistant block: %#v", out[1].Content[0])
	}
	if tb, ok := out[2].Content[0].(TextBlock); !ok || tb.Text != "<tool_response>\nok\n</tool_response>" {
		t.Fatalf("unexpected lowered tool result block: %#v", out[2].Content[0])
	}
}

func TestPrepareHistoryEmptiedAssistantMergesAdjacentUsersAndRecordsDrop(t *testing.T) {
	target := nonReplayableStub{silentProvider: silentProvider{name: "local"}}

	u1 := Message{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "fix the bug"}}}
	emptied := assistantWith("local", "qwen3", ReasoningBlock{Text: "internal thoughts"})
	u2 := Message{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "provide final answer"}}}

	out, drops := PrepareHistoryFor([]Message{u1, emptied, u2}, target, "qwen3")
	if len(out) != 1 || out[0].Role != RoleUser {
		t.Fatalf("expected strictly [user], got %+v", out)
	}
	if len(out[0].Content) != 2 {
		t.Fatalf("expected 2 merged text blocks, got %d", len(out[0].Content))
	}
	if got := out[0].Content[0].(TextBlock).Text; got != "fix the bug" {
		t.Fatalf("block 0 = %q, want %q", got, "fix the bug")
	}
	if got := out[0].Content[1].(TextBlock).Text; got != "provide final answer" {
		t.Fatalf("block 1 = %q, want %q", got, "provide final answer")
	}
	if len(drops) != 1 {
		t.Fatalf("expected 1 drop, got %d: %+v", len(drops), drops)
	}
	if !drops[0].Emptied || !drops[0].MergedAdjacentUser {
		t.Fatalf("drop = %+v, want Emptied=true and MergedAdjacentUser=true", drops[0])
	}
	if !strings.Contains(drops[0].String(), "merged") {
		t.Fatalf("drop.String() = %q, want mention of merged user messages", drops[0].String())
	}
	if len(u1.Content) != 1 {
		t.Fatalf("caller u1.Content mutated: %+v", u1.Content)
	}

	// Emptied assistant at the end of history does not merge user messages.
	outEnd, dropsEnd := PrepareHistoryFor([]Message{u1, emptied}, target, "qwen3")
	if len(outEnd) != 1 || len(dropsEnd) != 1 || !dropsEnd[0].Emptied || dropsEnd[0].MergedAdjacentUser {
		t.Fatalf("trailing emptied drop: out=%+v drops=%+v, want Emptied=true MergedAdjacentUser=false", outEnd, dropsEnd)
	}

	// Emptied assistant followed by a visible assistant does not merge user messages.
	visibleAssistant := Message{Role: RoleAssistant, Content: []ContentBlock{TextBlock{Text: "ok"}}}
	outMid, dropsMid := PrepareHistoryFor([]Message{u1, emptied, visibleAssistant, u2}, target, "qwen3")
	if len(outMid) != 3 || len(dropsMid) != 1 || !dropsMid[0].Emptied || dropsMid[0].MergedAdjacentUser {
		t.Fatalf("non-adjacent emptied drop: out=%+v drops=%+v, want Emptied=true MergedAdjacentUser=false", outMid, dropsMid)
	}
}

func TestTwoStageHistoryPreparationMatchesPrepareHistoryForContext(t *testing.T) {
	target := textOnlyToolStub{
		nonReplayableStub: nonReplayableStub{silentProvider: silentProvider{name: "local"}},
		textOnlyModels:    map[string]bool{"gemma-chat": true},
	}

	t.Run("emptied assistant between tool result and follow-up user sets MergedAdjacentUser", func(t *testing.T) {
		history := []Message{
			{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "inspect main.go"}}},
			assistantWith("local", "gemma-chat",
				ReasoningBlock{Text: "plan tool call"},
				ToolCallBlock{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"main.go"}`)}),
			{Role: RoleUser, Content: []ContentBlock{
				ToolResultBlock{ToolCallID: "call_1", Content: []ContentBlock{TextBlock{Text: "package main"}}},
			}},
			assistantWith("local", "gemma-chat", ReasoningBlock{Text: "truncated thinking only"}),
			{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "continue"}}},
		}

		// Stage 1 must strip non-replayable reasoning and the emptied assistant
		// while preserving ToolCallBlock and ToolResultBlock in structured form.
		stage1 := FilterReplayHistoryFor(history, target, "gemma-chat")
		if len(stage1.Messages) != 4 {
			t.Fatalf("stage 1 messages = %d, want 4 (structured tool result not merged yet)", len(stage1.Messages))
		}
		if len(stage1.Messages[1].ToolCalls()) != 1 {
			t.Fatalf("stage 1 lost ToolCallBlock: %+v", stage1.Messages[1].Content)
		}
		if _, ok := stage1.Messages[2].Content[0].(ToolResultBlock); !ok {
			t.Fatalf("stage 1 lost ToolResultBlock: %+v", stage1.Messages[2].Content)
		}
		if len(stage1.Drops) != 2 || !stage1.Drops[1].Emptied || stage1.Drops[1].MergedAdjacentUser {
			t.Fatalf("stage 1 drops = %+v, want drop[1] Emptied=true MergedAdjacentUser=false before lowering", stage1.Drops)
		}

		// Stage 2 lowers tool blocks, merges the lowered tool result with the
		// follow-up user message, and sets MergedAdjacentUser without mutating
		// stage1.Drops.
		gotMsgs, gotDrops := stage1.LowerToolHistoryContext(context.Background(), target, "gemma-chat")
		if stage1.Drops[1].MergedAdjacentUser {
			t.Fatal("LowerToolHistoryContext mutated stage1.Drops in place")
		}
		if len(gotMsgs) != 3 {
			t.Fatalf("stage 2 messages = %d, want 3 after lowering + user merge", len(gotMsgs))
		}
		if len(gotDrops) != 2 || !gotDrops[1].Emptied || !gotDrops[1].MergedAdjacentUser {
			t.Fatalf("stage 2 drops = %+v, want drop[1] Emptied=true MergedAdjacentUser=true", gotDrops)
		}

		// Composed PrepareHistoryForContext must match Stage 1 + Stage 2 identically.
		wantMsgs, wantDrops := PrepareHistoryForContext(context.Background(), history, target, "gemma-chat")
		gotJSON, err := json.Marshal(struct {
			M []Message
			D []Drop
		}{gotMsgs, gotDrops})
		if err != nil {
			t.Fatal(err)
		}
		wantJSON, err := json.Marshal(struct {
			M []Message
			D []Drop
		}{wantMsgs, wantDrops})
		if err != nil {
			t.Fatal(err)
		}
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("two-stage output differs from PrepareHistoryForContext:\ngot:  %s\nwant: %s", gotJSON, wantJSON)
		}
	})

	t.Run("emptied assistant between image tool result and follow-up user does not merge", func(t *testing.T) {
		history := []Message{
			{Role: RoleUser, Content: []ContentBlock{
				ToolResultBlock{
					ToolCallID: "call_img",
					Content: []ContentBlock{
						TextBlock{Text: "screenshot"},
						ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
					},
				},
			}},
			assistantWith("local", "gemma-chat", ReasoningBlock{Text: "thinking only"}),
			{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "describe it"}}},
		}

		gotMsgs, gotDrops := PrepareHistoryForContext(context.Background(), history, target, "gemma-chat")
		if len(gotMsgs) != 2 {
			t.Fatalf("expected 2 unmerged messages (hoisted ImageBlock blocks merge), got %d", len(gotMsgs))
		}
		if len(gotDrops) != 1 || !gotDrops[0].Emptied || gotDrops[0].MergedAdjacentUser {
			t.Fatalf("drops = %+v, want Emptied=true MergedAdjacentUser=false", gotDrops)
		}
	})

	t.Run("emptied assistant between text user and following tool result sets MergedAdjacentUser", func(t *testing.T) {
		history := []Message{
			{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "first"}}},
			assistantWith("local", "gemma-chat", ReasoningBlock{Text: "thinking only"}),
			{Role: RoleUser, Content: []ContentBlock{
				ToolResultBlock{ToolCallID: "call_2", Content: []ContentBlock{TextBlock{Text: "ok"}}},
			}},
		}

		gotMsgs, gotDrops := PrepareHistoryForContext(context.Background(), history, target, "gemma-chat")
		if len(gotMsgs) != 1 || gotMsgs[0].Role != RoleUser || len(gotMsgs[0].Content) != 2 {
			t.Fatalf("expected 1 merged user message with 2 blocks, got %+v", gotMsgs)
		}
		if len(gotDrops) != 1 || !gotDrops[0].Emptied || !gotDrops[0].MergedAdjacentUser {
			t.Fatalf("drops = %+v, want Emptied=true MergedAdjacentUser=true", gotDrops)
		}
	})
}

func TestPrepareHistoryPreservesAlternatingHistoryUntouched(t *testing.T) {
	history := []Message{
		{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "hello"}}},
		{Role: RoleAssistant, Content: []ContentBlock{TextBlock{Text: "hi"}}},
		{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "bye"}}},
	}
	out, drops := PrepareHistoryFor(history, silentProvider{name: "anthropic"}, "claude")
	if len(drops) != 0 {
		t.Fatalf("unexpected drops: %+v", drops)
	}
	if len(out) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(out))
	}
}

func TestContentBlockRoundTrip(t *testing.T) {
	original := Message{
		Role: RoleAssistant,
		Content: []ContentBlock{
			TextBlock{Text: "visible"},
			ReasoningBlock{Text: "thinking", Signature: "sig", Redacted: true},
			ImageBlock{MediaType: "image/png", Data: []byte{1, 2, 3}},
			ToolCallBlock{ID: "c1", Name: "read", Arguments: json.RawMessage(`{"p":"a"}`)},
			ToolResultBlock{ToolCallID: "c1", Content: []ContentBlock{TextBlock{Text: "out"}}, IsError: true},
		},
		Provenance: &AssistantProvenance{Provider: "anthropic", Model: "m1"},
	}

	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Message
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}

	if len(decoded.Content) != len(original.Content) {
		t.Fatalf("round trip lost blocks: %d -> %d", len(original.Content), len(decoded.Content))
	}
	for i := range original.Content {
		if decoded.Content[i].Kind() != original.Content[i].Kind() {
			t.Fatalf("block %d changed kind: %s -> %s", i,
				original.Content[i].Kind(), decoded.Content[i].Kind())
		}
	}
	reasoning := decoded.Content[1].(ReasoningBlock)
	if reasoning.Signature != "sig" || !reasoning.Redacted {
		t.Fatalf("reasoning fields lost: %+v", reasoning)
	}
	result := decoded.Content[4].(ToolResultBlock)
	if !result.IsError || len(result.Content) != 1 {
		t.Fatalf("nested tool result lost: %+v", result)
	}
}

// TestUnknownBlockKindIsAnError: silently skipping a block a newer binary wrote
// would make an old binary's replay quietly differ from the original run.
func TestUnknownBlockKindIsAnError(t *testing.T) {
	var msg Message
	err := json.Unmarshal([]byte(`{"role":"assistant","content":[{"kind":"hologram"}]}`), &msg)
	if err == nil {
		t.Fatal("an unknown block kind must be an error, not a skipped block")
	}
}

func TestCapabilityValidateRefusesImpossibleRequests(t *testing.T) {
	c := Capability{
		Provider: "p", Model: "m",
		SupportsTools: false, SupportsReasoning: true,
		EffortLevels: []string{"low", "high"}, MaxOutputTokens: 1000,
	}

	if err := c.Validate(Request{Tools: []ToolSchema{{Name: "x"}}}); err == nil {
		t.Fatal("tools on a model without tool support must fail")
	}
	if err := c.Validate(Request{Effort: "extreme"}); err == nil {
		t.Fatal("an unsupported effort level must fail")
	}
	if err := c.Validate(Request{MaxTokens: 5000}); err == nil {
		t.Fatal("exceeding the output cap must fail")
	}
	if err := c.Validate(Request{Effort: "high", MaxTokens: 500}); err != nil {
		t.Fatalf("a serviceable request must pass: %v", err)
	}

	images := Request{Messages: []Message{{Content: []ContentBlock{ImageBlock{}}}}}
	if err := c.Validate(images); err == nil {
		t.Fatal("images on a text-only model must fail")
	}
}

func TestRegistryRefusesDuplicateProviderNames(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(stubProvider{name: "dup"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(stubProvider{name: "dup"}); err == nil {
		t.Fatal("two adapters answering to one name would make provenance ambiguous")
	}
}

func TestResolveNamesWhatIsWrong(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(stubProvider{name: "p", model: "known"}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := r.Resolve("absent", Request{Model: "known"}); err == nil {
		t.Fatal("an unknown provider must fail")
	}
	if _, _, err := r.Resolve("p", Request{Model: "unknown"}); err == nil {
		t.Fatal("an unknown model must fail rather than defaulting permissively")
	}
	if _, _, err := r.Resolve("p", Request{Model: "known"}); err != nil {
		t.Fatalf("a serviceable call must resolve: %v", err)
	}
}

type stubProvider struct {
	name  string
	model string
}

func (s stubProvider) Name() string { return s.name }
func (s stubProvider) Capability(model string) (Capability, bool) {
	if model != s.model {
		return Capability{}, false
	}
	return Capability{Provider: s.name, Model: model, SupportsTools: true}, true
}
func (s stubProvider) Stream(context.Context, Request) (Stream, error) { return nil, nil }

type requestTextOnlyStub struct {
	nonReplayableStub
	gotCtx context.Context
	gotReq Request
	fn     func(ctx context.Context, req Request) bool
}

func (s *requestTextOnlyStub) RequiresTextOnlyToolHistory(_ context.Context, _ string) bool {
	return true
}

func (s *requestTextOnlyStub) RequiresTextOnlyToolHistoryForRequest(ctx context.Context, req Request) bool {
	s.gotCtx = ctx
	s.gotReq = req
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	return false
}

func TestRequiresTextOnlyToolHistoryForRequestAndLower(t *testing.T) {
	if RequiresTextOnlyToolHistoryForRequest(context.Background(), nil, Request{Model: "m"}) {
		t.Fatal("nil provider returned true")
	}
	if RequiresTextOnlyToolHistoryForRequest(context.Background(), stubProvider{name: "p", model: "m"}, Request{Model: "m"}) {
		t.Fatal("provider without interface returned true")
	}

	// Falls back to TextOnlyToolHistory when RequestTextOnlyToolHistory is not implemented.
	modelOnly := textOnlyToolStub{
		nonReplayableStub: nonReplayableStub{silentProvider: silentProvider{name: "local"}},
		textOnlyModels:    map[string]bool{"gemma": true},
	}
	if !RequiresTextOnlyToolHistoryForRequest(context.Background(), modelOnly, Request{Model: "gemma", NoToolCalls: true}) {
		t.Fatal("fallback to TextOnlyToolHistory returned false for gemma")
	}
	if RequiresTextOnlyToolHistoryForRequest(context.Background(), modelOnly, Request{Model: "native"}) {
		t.Fatal("fallback to TextOnlyToolHistory returned true for native")
	}

	// Uses RequestTextOnlyToolHistory when implemented, forwarding ctx and req.
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "req-1")
	reqAware := &requestTextOnlyStub{
		nonReplayableStub: nonReplayableStub{silentProvider: silentProvider{name: "local"}},
		fn: func(c context.Context, req Request) bool {
			return c.Err() == nil && !req.NoToolCalls && len(req.Tools) > 0
		},
	}
	tools := []ToolSchema{{Name: "read_file", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	req := Request{Model: "qwen", Tools: tools}
	if !RequiresTextOnlyToolHistoryForRequest(ctx, reqAware, req) {
		t.Fatal("request-aware provider returned false with tools")
	}
	if reqAware.gotCtx != ctx || reqAware.gotReq.Model != "qwen" || len(reqAware.gotReq.Tools) != 1 {
		t.Fatalf("forwarded ctx/req mismatch: ctx=%v req=%+v", reqAware.gotCtx, reqAware.gotReq)
	}
	if RequiresTextOnlyToolHistoryForRequest(ctx, reqAware, Request{Model: "qwen", Tools: tools, NoToolCalls: true}) {
		t.Fatal("request-aware provider returned true with NoToolCalls")
	}
	if RequiresTextOnlyToolHistoryForRequest(ctx, reqAware, Request{Model: "qwen"}) {
		t.Fatal("request-aware provider returned true with empty tools")
	}

	// LowerToolHistoryForRequest skips lowering when request-aware check is false,
	// and lowers when true.
	history := []Message{
		{Role: RoleUser, Content: []ContentBlock{TextBlock{Text: "check"}}},
		{Role: RoleAssistant, Content: []ContentBlock{ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{}`)}}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultBlock{ToolCallID: "c1", Content: []ContentBlock{TextBlock{Text: "ok"}}}}},
	}
	stage1 := FilterReplayHistoryFor(history, reqAware, "qwen")

	unlowered, _ := stage1.LowerToolHistoryForRequest(ctx, reqAware, Request{Model: "qwen", Tools: tools, NoToolCalls: true})
	if len(unlowered[1].ToolCalls()) != 1 {
		t.Fatalf("expected structured ToolCallBlock when NoToolCalls=true, got %+v", unlowered[1].Content)
	}
	lowered, _ := stage1.LowerToolHistoryForRequest(ctx, reqAware, Request{Model: "qwen", Tools: tools})
	if len(lowered[1].ToolCalls()) != 0 {
		t.Fatalf("expected lowered assistant message, got %+v", lowered[1].Content)
	}
	if tb, ok := lowered[2].Content[0].(TextBlock); !ok || tb.Text != "<tool_response>\nok\n</tool_response>" {
		t.Fatalf("expected lowered tool response, got %#v", lowered[2].Content[0])
	}
}
