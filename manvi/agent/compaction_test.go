package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func toolResultMsg(id llm.CallID, text string) llm.Message {
	return llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{llm.ToolResultBlock{
			ToolCallID: id,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: text}},
		}},
	}
}

func bigOutput(lines int, tag string) string {
	var b strings.Builder
	for i := 0; i < lines; i++ {
		fmt.Fprintf(&b, "%s line %03d: some reasonably long tool output content here\n", tag, i)
	}
	return b.String()
}

// history builds n tool-result messages plus a protected tail.
func history(n int, linesEach int) []llm.Message {
	var msgs []llm.Message
	msgs = append(msgs, llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "the original task"}},
	})
	for i := 0; i < n; i++ {
		msgs = append(msgs, toolResultMsg(llm.CallID(fmt.Sprintf("call_%d", i)), bigOutput(linesEach, fmt.Sprintf("t%d", i))))
	}
	return msgs
}

func testBudget(window int) Budget {
	return Budget{ContextWindow: window, ReservedOutput: window / 8, Overhead: 512}
}

func TestCompactionKeepsHeadAndTailAndSaysWhatItDropped(t *testing.T) {
	original := bigOutput(60, "x")
	short := CompactToolResultText(original, 400)

	if len(short) >= len(original) {
		t.Fatalf("compaction did not shorten: %d >= %d", len(short), len(original))
	}
	if !strings.Contains(short, "x line 000:") {
		t.Error("the head of the result was not preserved")
	}
	if !strings.Contains(short, "x line 059:") {
		t.Error("the tail of the result was not preserved")
	}
	if !strings.Contains(short, "omitted to fit the context window") {
		t.Error("the elision was silent; a shortened result must say it was shortened")
	}
}

func TestCompactionCutsOnRuneBoundaries(t *testing.T) {
	// Multi-byte content with too few lines for the head/tail path, forcing the
	// rune-wise branch. A byte slice here would produce invalid UTF-8.
	original := strings.Repeat("日本語のテキスト", 200)
	short := CompactToolResultText(original, 100)
	if !strings.HasPrefix(short, "日本語") {
		t.Fatalf("unexpected prefix: %q", short[:20])
	}
	for i, r := range short {
		if r == '�' {
			t.Fatalf("compaction produced an invalid rune at byte %d", i)
		}
	}
}

func TestCompactionIsStickyAcrossSteps(t *testing.T) {
	msgs := history(24, 40)
	budget := testBudget(8192)
	already := map[llm.CallID]struct{}{}

	first := PlanCompactionCalibrated(msgs, "sys", nil, budget, already, nil)
	if first.Empty() {
		t.Fatal("expected the first plan to compact something")
	}
	for _, step := range first.Steps {
		already[step.ToolCallID] = struct{}{}
	}

	// Apply the first plan to the history, as the log projection would.
	applied := applyPlan(msgs, first)

	second := PlanCompactionCalibrated(applied, "sys", nil, budget, already, nil)
	for _, step := range second.Steps {
		if _, seen := already[step.ToolCallID]; seen {
			t.Fatalf("tool result %s was compacted twice; the prompt prefix would move again", step.ToolCallID)
		}
	}
}

func TestCompactionLeavesTheRecentWorkingSetAlone(t *testing.T) {
	msgs := history(20, 40)
	plan := PlanCompactionCalibrated(msgs, "sys", nil, testBudget(8192), map[llm.CallID]struct{}{}, nil)

	protectedFrom := len(msgs) - ProtectedTail
	protected := map[llm.CallID]bool{}
	for i := protectedFrom; i < len(msgs); i++ {
		for _, b := range msgs[i].Content {
			if tr, ok := b.(llm.ToolResultBlock); ok {
				protected[tr.ToolCallID] = true
			}
		}
	}
	for _, step := range plan.Steps {
		if protected[step.ToolCallID] {
			t.Fatalf("%s is inside the protected tail and must not be compacted", step.ToolCallID)
		}
	}
}

func TestCompactionAimsPastTheThresholdSoItFiresRarely(t *testing.T) {
	msgs := history(30, 40)
	budget := testBudget(8192)
	plan := PlanCompactionCalibrated(msgs, "sys", nil, budget, map[llm.CallID]struct{}{}, nil)

	if plan.Empty() {
		t.Fatal("expected compaction")
	}
	if plan.After > budget.Threshold() {
		t.Fatalf("compaction landed over threshold: %d > %d", plan.After, budget.Threshold())
	}
	// Landing exactly on the threshold means the next result crosses it again
	// and the prefix moves again. Headroom is the whole point.
	if plan.After > budget.Target() {
		t.Errorf("compaction landed at %d, above the %d target: it will re-trigger almost immediately",
			plan.After, budget.Target())
	}
}

func TestCompactionReportsWhenItCannotFit(t *testing.T) {
	// Non-tool messages alone that dwarf the window: neither Pass 1 nor Pass 2
	// may compact non-tool messages, so the shortfall must be stated rather than
	// swallowed.
	var msgs []llm.Message
	for i := 0; i < ProtectedTail; i++ {
		msgs = append(msgs, llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: bigOutput(400, "k")}},
		})
	}
	msgs = append([]llm.Message{toolResultMsg("old", bigOutput(10, "o"))}, msgs...)

	plan := PlanCompactionCalibrated(msgs, "sys", nil, testBudget(8192), map[llm.CallID]struct{}{}, nil)
	if !plan.Insufficient {
		t.Fatalf("expected the plan to report it could not fit; after=%d threshold=%d",
			plan.After, testBudget(8192).Threshold())
	}
}

func TestToolSchemasAreCountedInTheBudget(t *testing.T) {
	schemas := []llm.ToolSchema{
		{Name: "devcouncil_read_file", Description: "Read a file from the repository.",
			InputSchema: []byte(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`)},
		{Name: "devcouncil_grep", Description: "Search for pattern matches across files.",
			InputSchema: []byte(`{"type":"object","properties":{"pattern":{"type":"string"}},"required":["pattern"]}`)},
	}
	msgs := history(2, 5)

	without := CountRequestTokens("sys", nil, msgs)
	with := CountRequestTokens("sys", schemas, msgs)
	if with <= without {
		t.Fatal("tool schemas contributed nothing to the budget; they are sent on every request")
	}
	if got := CountToolTokens(schemas); got <= 0 {
		t.Fatalf("CountToolTokens = %d", got)
	}
}

func TestBudgetNeverReservesTheWholeWindow(t *testing.T) {
	// A capability that caps output at or above its own context window would
	// otherwise leave zero room for history.
	l := &Loop{cfg: Config{
		Provider: fixedCapProvider{window: 4096, maxOut: 8192},
		Model:    "m",
	}}
	b := l.Budget()
	if b.ReservedOutput >= b.ContextWindow {
		t.Fatalf("reserved %d of a %d window", b.ReservedOutput, b.ContextWindow)
	}
	if b.Threshold() <= 0 {
		t.Fatalf("threshold %d", b.Threshold())
	}
}

func TestCompactionRoundTripsThroughTheLog(t *testing.T) {
	log := session.NewLog()
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
	}); err != nil {
		t.Fatal(err)
	}
	original := bigOutput(80, "z")
	if _, err := log.Append(session.ToolResult, session.ToolResultData{
		ToolCallID: "c1", Text: original,
	}); err != nil {
		t.Fatal(err)
	}

	plan := CompactionPlan{Steps: []CompactionStep{{
		ToolCallID: "c1", Text: CompactToolResultText(original, 300),
		FromBytes: len(original), ToBytes: len(CompactToolResultText(original, 300)),
	}}}
	if err := plan.Apply(log); err != nil {
		t.Fatal(err)
	}

	derived, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	got := findToolResultText(derived, "c1")
	if got == original {
		t.Fatal("the projection did not apply the logged compaction")
	}
	if !strings.Contains(got, "omitted to fit the context window") {
		t.Fatalf("unexpected projected text: %q", got)
	}

	// Two derivations of the same log must be byte-identical, or the prefix
	// cache has nothing stable to key on.
	again, err := log.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	if findToolResultText(again, "c1") != got {
		t.Fatal("two derivations of one log disagreed")
	}

	// And the original is still in the log for an evidence report.
	if !logContainsText(log, original) {
		t.Fatal("compaction destroyed the original tool result in the log")
	}
}

func applyPlan(messages []llm.Message, plan CompactionPlan) []llm.Message {
	replace := map[llm.CallID]string{}
	for _, s := range plan.Steps {
		replace[s.ToolCallID] = s.Text
	}
	out := make([]llm.Message, len(messages))
	for i, msg := range messages {
		blocks := make([]llm.ContentBlock, 0, len(msg.Content))
		for _, b := range msg.Content {
			if tr, ok := b.(llm.ToolResultBlock); ok {
				if text, hit := replace[tr.ToolCallID]; hit {
					blocks = append(blocks, llm.ToolResultBlock{
						ToolCallID: tr.ToolCallID,
						Content:    []llm.ContentBlock{llm.TextBlock{Text: text}},
						IsError:    tr.IsError,
					})
					continue
				}
			}
			blocks = append(blocks, b)
		}
		out[i] = llm.Message{Role: msg.Role, Content: blocks, Provenance: msg.Provenance}
	}
	return out
}

func findToolResultText(messages []llm.Message, id llm.CallID) string {
	for _, msg := range messages {
		for _, b := range msg.Content {
			tr, ok := b.(llm.ToolResultBlock)
			if !ok || tr.ToolCallID != id {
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

// logContainsText looks for the original tool-result text still present in the
// log. Event data is JSON, so the comparison decodes rather than substring
// matching escaped bytes against raw ones.
func logContainsText(log *session.Log, want string) bool {
	for _, e := range log.Events() {
		if e.Type != session.ToolResult {
			continue
		}
		var data session.ToolResultData
		if json.Unmarshal(e.Data, &data) != nil {
			continue
		}
		if data.Text == want {
			return true
		}
	}
	return false
}

type fixedCapProvider struct {
	window int
	maxOut int
}

func (f fixedCapProvider) Name() string { return "fixed" }
func (f fixedCapProvider) Capability(string) (llm.Capability, bool) {
	return llm.Capability{ContextWindow: f.window, MaxOutputTokens: f.maxOut}, true
}
func (f fixedCapProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, fmt.Errorf("not used")
}

// Compaction must survive the turn boundary, not merely the step boundary.
//
// The face builds a fresh agent.Loop for every user submission and `run
// --resume` builds one against a log restored from disk, while the session log
// outlives both. When the ledger of "already compacted" lived on the Loop it
// was empty at the start of every turn, so results compacted in turn one were
// handed to the planner as untouched text and compacted a second time. That
// changes their bytes, which moves the divergence point to the *first* tool
// result and throws away the whole KV prefix — the precise cost this design
// exists to avoid, paid again at every turn boundary.
//
// TestCompactionIsStickyAcrossSteps cannot catch this: it threads one `already`
// map by hand, which is the very thing that did not survive a new Loop.
func TestCompactionSurvivesTheTurnBoundary(t *testing.T) {
	log := session.NewLog()
	if _, err := log.Append(session.TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.UserMessage, session.MessageData{
		Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "go"}}},
	}); err != nil {
		t.Fatal(err)
	}
	// A turn's worth of work: the model calls a tool a few times and each call
	// comes back with output. Turns *accumulate* — that is what keeps the
	// history over threshold, and it is why a second turn plans at all.
	addWork := func(turnNo, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			id := llm.CallID(fmt.Sprintf("c%d_%02d", turnNo, i))
			if _, err := log.Append(session.AssistantMessage, session.MessageData{
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
					llm.ToolCallBlock{ID: id, Name: "read", Arguments: json.RawMessage(`{}`)},
				}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := log.Append(session.ToolResult, session.ToolResultData{
				ToolCallID: id, Text: bigOutput(200, fmt.Sprintf("t%d_%02d", turnNo, i)),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	addWork(1, 40)

	// Each turn gets its own Loop against the one log, exactly as the face does.
	turn := func() []llm.Message {
		t.Helper()
		loop, err := NewLoop(Config{
			Provider: fixedCapProvider{window: 32768, maxOut: 4096},
			Model:    "m",
			MaxSteps: 8,
		}, bus.New(), log, tools.NewRegistry(bus.New()))
		if err != nil {
			t.Fatal(err)
		}
		messages, err := log.DeriveMessages()
		if err != nil {
			t.Fatal(err)
		}
		out, err := loop.compact(messages)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	// compactionCounts reports how many times each result has been compacted so
	// far, read from the log because the log is the ledger.
	compactionCounts := func() map[llm.CallID]int {
		t.Helper()
		counts := map[llm.CallID]int{}
		for _, event := range log.Events() {
			if event.Type != session.ToolResultCompacted {
				continue
			}
			var data session.CompactionData
			if err := json.Unmarshal(event.Data, &data); err != nil {
				t.Fatal(err)
			}
			counts[data.ToolCallID]++
		}
		return counts
	}

	first := turn()
	afterFirst := compactionCounts()
	if len(afterFirst) == 0 {
		t.Fatal("the first turn compacted nothing; the fixture no longer exercises the boundary")
	}

	// The next turn brings enough work that the planner must pick a TIGHTER
	// floor than turn one did. That is the condition the bug needs, and it is
	// the ordinary one: a session accumulates. At the same floor the
	// "never grow" guard in planCompaction happens to skip an already-compacted
	// result, so a fixture that keeps the floor steady passes either way and
	// proves nothing.
	addWork(2, 60)
	second := turn()

	final := compactionCounts()
	// No tool result may carry two compaction events: the second pass would
	// re-elide already-elided text and produce different bytes.
	for id, n := range final {
		if n > 1 {
			t.Errorf("tool result %s was compacted %d times across two turns", id, n)
		}
	}

	// The consequence that actually costs money. Only results the FIRST turn
	// compacted are held to this: one compacted for the first time during turn
	// two is expected to differ from its uncompacted turn-one form.
	for id := range afterFirst {
		before, after := findToolResultText(first, id), findToolResultText(second, id)
		if before != after {
			t.Errorf("tool result %s changed across the turn boundary; the prefix cache is invalidated from here on\n before: %.80q\n  after: %.80q",
				id, before, after)
		}
	}
}

// Compaction must respect the floor it is given and must be idempotent.
//
// The elision notice used to be appended on top of a budget already split
// between head and tail, so the result came back over the floor the planner had
// budgeted against, and compacting an already-compacted result produced yet
// another distinct string. Both are prefix-cache faults: the planner's
// arithmetic assumes the floor holds, and any changed byte invalidates the
// server's cache from that point on.
func TestCompactionRespectsItsFloorAndIsIdempotent(t *testing.T) {
	for _, lines := range []int{8, 30, 200, 2000} {
		text := bigOutput(lines, "q")
		for _, floor := range compactFloors {
			out := CompactToolResultText(text, floor)
			if len(out) > floor {
				t.Errorf("%d lines at floor %d: produced %d bytes, over the floor",
					lines, floor, len(out))
			}
			if len(out) > len(text) {
				t.Errorf("%d lines at floor %d: compaction grew the text", lines, floor)
			}
			if again := CompactToolResultText(out, floor); again != out {
				t.Errorf("%d lines at floor %d: not idempotent (%d bytes -> %d bytes on a second pass)",
					lines, floor, len(out), len(again))
			}
		}
	}
}

// TestLoopCachesPrefixMessagesAndImagesAcrossSteps instruments message and
// image token counting across a multi-step Loop turn and asserts that
// unmodified prefix messages and images are counted once rather than rescanned
// twice per step (once in enterStep and again in streamResponse).
func TestLoopCachesPrefixMessagesAndImagesAcrossSteps(t *testing.T) {
	imgBytes := pngOf(t, 200, 200)

	var msgCounts int
	var imgDecodes int
	prevMsgHook := onCountMessageBlocks
	prevImgHook := onDecodeImageTokens
	onCountMessageBlocks = func(llm.Message) { msgCounts++ }
	onDecodeImageTokens = func(llm.ImageBlock) { imgDecodes++ }
	t.Cleanup(func() {
		onCountMessageBlocks = prevMsgHook
		onDecodeImageTokens = prevImgHook
	})

	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "echo_tool",
			Description: "echoes input",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"v":{"type":"string"}}}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "tool output line\n"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	prov := &scriptedProvider{
		window: 128000,
		maxOut: 4096,
		respond: func(call int, _ llm.Request) (llm.Response, error) {
			switch call {
			case 1:
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c1", Name: "echo_tool", Arguments: json.RawMessage(`{"v":"one"}`)},
						},
					},
					Usage: llm.Usage{InputTokens: 100, OutputTokens: 10},
				}, nil
			case 2:
				return llm.Response{
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentBlock{
							llm.ToolCallBlock{ID: "c2", Name: "echo_tool", Arguments: json.RawMessage(`{"v":"two"}`)},
						},
					},
					Usage: llm.Usage{InputTokens: 150, OutputTokens: 10},
				}, nil
			default:
				return llm.Response{
					Message: llm.Message{
						Role:    llm.RoleAssistant,
						Content: []llm.ContentBlock{llm.TextBlock{Text: "all done"}},
					},
					Usage: llm.Usage{InputTokens: 200, OutputTokens: 10},
				}, nil
			}
		},
	}

	log := session.NewLog()
	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        "test-model",
		SystemPrompt: "you are a helpful coding assistant",
		MaxSteps:     6,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	// Turn has 3 steps:
	//   step 1: [user(text+img)]                  -> 1 new message, 1 image
	//   step 2: [user, asst(c1), tool_res(c1)]    -> 2 new messages
	//   step 3: [..., asst(c2), tool_res(c2)]     -> 2 new messages
	// Total unique messages across the 3 steps = 5; total unique images = 1.
	// Without caching, enterStep + streamResponse count 2*(1+3+5) = 18 messages
	// and 2*3 = 6 image decodes.
	out, err := loop.Run(context.Background(), llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.TextBlock{Text: "inspect this screenshot"},
			llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Steps != 3 {
		t.Fatalf("Steps = %d, want 3", out.Steps)
	}
	if imgDecodes != 1 {
		t.Errorf("image decoded %d times across 3-step turn, want 1", imgDecodes)
	}
	if msgCounts != 5 {
		t.Errorf("message blocks counted %d times across 3-step turn, want 5 (once per unique message)", msgCounts)
	}
	// Verify final lastEstimate matches stateless CountRequestTokens.
	lastReq := prov.requests[len(prov.requests)-1]
	wantEst := CountRequestTokens(lastReq.System, lastReq.Tools, lastReq.Messages)
	if loop.lastEstimate != wantEst {
		t.Errorf("lastEstimate = %d, want %d", loop.lastEstimate, wantEst)
	}
}

func TestTokenCacheInvalidatesOnMutationAndReplayabilityChange(t *testing.T) {
	var cache TokenCache
	toolSchemas := []llm.ToolSchema{
		{Name: "grep", Description: "search", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "hello world"}}},
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: strings.Repeat("deep thought ", 50)},
				llm.TextBlock{Text: "answer"},
			},
			Provenance: &llm.AssistantProvenance{Provider: "other-provider", Model: "m1"},
		},
	}

	// Baseline with nil provider (reasoning is counted).
	got1 := cache.CountRequestTokensFor("sys-a", toolSchemas, msgs, CompactionTarget{})
	want1 := CountRequestTokensFor("sys-a", toolSchemas, msgs, CompactionTarget{})
	if got1 != want1 {
		t.Fatalf("initial cached count = %d, want %d", got1, want1)
	}

	// System prompt mutation.
	gotSys := cache.CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, CompactionTarget{})
	wantSys := CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, CompactionTarget{})
	if gotSys != wantSys {
		t.Fatalf("after system mutation: cached = %d, want %d", gotSys, wantSys)
	}

	// In-place tool schema mutation (mutating the byte slice backing array).
	toolSchemas[0].InputSchema = json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)
	gotTools := cache.CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, CompactionTarget{})
	wantTools := CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, CompactionTarget{})
	if gotTools != wantTools {
		t.Fatalf("after tool mutation: cached = %d, want %d", gotTools, wantTools)
	}

	// In-place message content mutation.
	msgs[0].Content[0] = llm.TextBlock{Text: strings.Repeat("mutated message content ", 40)}
	gotMsg := cache.CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, CompactionTarget{})
	wantMsg := CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, CompactionTarget{})
	if gotMsg != wantMsg {
		t.Fatalf("after message mutation: cached = %d, want %d", gotMsg, wantMsg)
	}

	// CompactionTarget replayability change (provider mismatch drops reasoning).
	target := CompactionTarget{Provider: fixedCapProvider{window: 32768, maxOut: 4096}, Model: "m2"}
	gotReplay := cache.CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, target)
	wantReplay := CountRequestTokensFor("sys-b with many extra tokens here", toolSchemas, msgs, target)
	if gotReplay != wantReplay {
		t.Fatalf("after replayability change: cached = %d, want %d", gotReplay, wantReplay)
	}
	if gotReplay >= gotMsg {
		t.Fatalf("expected non-replayable reasoning to reduce token count: %d >= %d", gotReplay, gotMsg)
	}
}

func TestCompactionPlanParityAndCachedEquivalence(t *testing.T) {
	img := llm.ImageBlock{MediaType: "image/png", Data: pngOf(t, 400, 400)}

	cases := []struct {
		name    string
		msgs    []llm.Message
		budget  Budget
		already map[llm.CallID]struct{}
	}{
		{
			name:   "multiline_tier1",
			msgs:   history(20, 40),
			budget: testBudget(8192),
		},
		{
			name: "short_line_and_multibyte_utf8",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "task"}}},
				toolResultMsg("c0", strings.Repeat("日本語テスト🔥", 800)),
				toolResultMsg("c1", "line1\nline2\n"+strings.Repeat("x", 4000)+"\nline4"),
				toolResultMsg("c2", bigOutput(30, "t2")),
				toolResultMsg("c3", bigOutput(30, "t3")),
				toolResultMsg("c4", bigOutput(30, "t4")),
				toolResultMsg("c5", bigOutput(30, "t5")),
				toolResultMsg("c6", bigOutput(30, "t6")),
				toolResultMsg("c7", bigOutput(30, "t7")),
			},
			budget: testBudget(5000),
		},
		{
			name: "image_only_and_mixed_image_text",
			msgs: []llm.Message{
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "screenshots"}}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{ToolCallID: "img0", Content: []llm.ContentBlock{img, img}}}},
				{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.ToolResultBlock{ToolCallID: "img1", Content: []llm.ContentBlock{llm.TextBlock{Text: bigOutput(40, "mix")}, img}}}},
				toolResultMsg("t2", bigOutput(40, "t2")),
				toolResultMsg("t3", bigOutput(40, "t3")),
				toolResultMsg("t4", bigOutput(40, "t4")),
				toolResultMsg("t5", bigOutput(40, "t5")),
				toolResultMsg("t6", bigOutput(40, "t6")),
				toolResultMsg("t7", bigOutput(40, "t7")),
			},
			budget: testBudget(5000),
		},
		{
			name: "pass2_recompaction_and_tail_breach",
			msgs: func() []llm.Message {
				wide := CompactToolResultText(bigOutput(80, "wide"), compactFloorWide)
				var m []llm.Message
				m = append(m, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "task"}}})
				for i := 0; i < 10; i++ {
					m = append(m, toolResultMsg(llm.CallID(fmt.Sprintf("w%d", i)), wide))
				}
				for i := 0; i < 6; i++ {
					m = append(m, toolResultMsg(llm.CallID(fmt.Sprintf("tail%d", i)), bigOutput(120, fmt.Sprintf("tail%d", i))))
				}
				return m
			}(),
			budget: testBudget(5200),
			already: map[llm.CallID]struct{}{
				"w0": {}, "w1": {}, "w2": {}, "w3": {}, "w4": {},
				"w5": {}, "w6": {}, "w7": {}, "w8": {}, "w9": {},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uncached := PlanCompactionCalibrated(tc.msgs, "sys prompt", nil, tc.budget, tc.already, nil)
			var cache TokenCache
			// Prime cache once, then plan again with warm cache.
			_ = cache.CountRequestTokens("sys prompt", nil, tc.msgs)
			cached := cache.PlanCompactionCalibrated(tc.msgs, "sys prompt", nil, tc.budget, tc.already, nil)

			if cached.Before != uncached.Before || cached.After != uncached.After || cached.Insufficient != uncached.Insufficient {
				t.Fatalf("plan header mismatch:\ncached:   %+v\nuncached: %+v", cached, uncached)
			}
			if len(cached.Steps) != len(uncached.Steps) {
				t.Fatalf("steps len = %d, want %d", len(cached.Steps), len(uncached.Steps))
			}
			for i := range uncached.Steps {
				if cached.Steps[i] != uncached.Steps[i] {
					t.Fatalf("step %d mismatch:\ncached:   %+v\nuncached: %+v", i, cached.Steps[i], uncached.Steps[i])
				}
			}
		})
	}
}

// TestTokenCacheStaysBoundedOverALongSession drives one TokenCache through a
// long session: history grows every step, results carry distinct images,
// compaction rewrites old results in place and eviction drops the oldest
// exchanges. The cache must keep exactly one entry per live message, hold no
// more images than maxCachedImages, let go of the text a rewrite replaced,
// and agree with the stateless count at every step.
func TestTokenCacheStaysBoundedOverALongSession(t *testing.T) {
	var cache TokenCache
	msgs := []llm.Message{userMsg("long session")}
	const steps = 1500
	for step := 0; step < steps; step++ {
		id := llm.CallID(fmt.Sprintf("long-%04d", step))
		img := llm.ImageBlock{MediaType: "image/png", Data: []byte(fmt.Sprintf("not-a-real-png-%06d", step))}
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: id, Name: "Read", Arguments: []byte(`{}`)}}},
			llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: id, Content: llm.Content{
					llm.TextBlock{Text: bigOutput(12, string(id))}, img}}}},
		)

		// Every 50 steps, compaction rewrites an older, not yet compacted
		// result in place (the one from the previous step).
		if step%50 == 49 {
			idx := len(msgs) - 3
			tr := msgs[idx].Content[0].(llm.ToolResultBlock)
			old := tr.Content[0].(llm.TextBlock).Text
			rewritten := CompactToolResultText(old, 64)
			if rewritten == old {
				t.Fatalf("step %d: fixture result did not shorten", step)
			}
			msgs[idx] = llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: tr.ToolCallID, Content: llm.Content{llm.TextBlock{Text: rewritten}}}}}
			if got, want := cache.CountRequestTokens("sys", nil, msgs), CountRequestTokens("sys", nil, msgs); got != want {
				t.Fatalf("step %d: after rewrite cached count = %d, stateless = %d", step, got, want)
			}
			entry := cache.msgs[idx]
			if entry.kind != cbToolResultText || entry.text1 != rewritten {
				t.Fatalf("step %d: cache entry for the rewritten result still describes the old content (kind %d, %d bytes)", step, entry.kind, len(entry.text1))
			}
			for _, b := range entry.blocks {
				if b.text1 == old {
					t.Fatalf("step %d: cache still retains the text compaction replaced", step)
				}
			}
		}
		// Every 200 steps, eviction drops the oldest half of the exchanges.
		if step%200 == 199 {
			keep := (len(msgs) - 1) / 2
			if keep%2 == 1 {
				keep--
			}
			msgs = append([]llm.Message{msgs[0]}, msgs[len(msgs)-keep:]...)
		}

		if got, want := cache.CountRequestTokens("sys", nil, msgs), CountRequestTokens("sys", nil, msgs); got != want {
			t.Fatalf("step %d: cached count = %d, stateless = %d", step, got, want)
		}
		if len(cache.msgs) != len(msgs) {
			t.Fatalf("step %d: cache holds %d message entries for %d live messages", step, len(cache.msgs), len(msgs))
		}
		if len(cache.images) > maxCachedImages {
			t.Fatalf("step %d: cache holds %d images, bound is %d", step, len(cache.images), maxCachedImages)
		}
		// Entries past the live history must not pin dropped messages.
		spare := cache.msgs[len(cache.msgs):cap(cache.msgs)]
		for i, e := range spare {
			if e.text1 != "" || e.text2 != "" || e.blocks != nil {
				t.Fatalf("step %d: spare cache slot %d still references a dropped message", step, i)
			}
		}
	}
	if steps <= maxCachedImages {
		t.Fatalf("fixture must push more than %d distinct images through the cache", maxCachedImages)
	}
}

type nonReplayableScriptedProvider struct {
	*scriptedProvider
}

func (p *nonReplayableScriptedProvider) ReplayableOn(_, _ string) bool { return false }

// TestLoopCachesPrefixForNonReplayableProviderWithProvenance verifies that a
// multi-step Loop turn on a native-tool provider whose reasoning is not
// replayable (and whose AssistantProvenance is preserved by FilterReplayHistoryFor)
// shares l.tokenCache between compactPrepared and streamResponse without
// invalidating cached assistant entries on replayable mismatch.
func TestLoopCachesPrefixForNonReplayableProviderWithProvenance(t *testing.T) {
	var msgCounts int
	prevMsgHook := onCountMessageBlocks
	onCountMessageBlocks = func(llm.Message) { msgCounts++ }
	t.Cleanup(func() { onCountMessageBlocks = prevMsgHook })

	b := bus.New()
	reg := tools.NewRegistry(b)
	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "echo_tool",
			Description: "echoes input",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"v":{"type":"string"}}}`),
		},
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "tool output line\n"}
		},
	}); err != nil {
		t.Fatal(err)
	}

	const modelName = "non-replayable-model"
	prov := &nonReplayableScriptedProvider{
		scriptedProvider: &scriptedProvider{
			window: 128000,
			maxOut: 4096,
			respond: func(call int, _ llm.Request) (llm.Response, error) {
				provMeta := &llm.AssistantProvenance{Provider: "scripted", Model: modelName}
				switch call {
				case 1:
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.ReasoningBlock{Text: "step 1 private reasoning"},
								llm.ToolCallBlock{ID: "c1", Name: "echo_tool", Arguments: json.RawMessage(`{"v":"one"}`)},
							},
							Provenance: provMeta,
						},
						Usage: llm.Usage{InputTokens: 100, OutputTokens: 10},
					}, nil
				case 2:
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.ReasoningBlock{Text: "step 2 private reasoning"},
								llm.ToolCallBlock{ID: "c2", Name: "echo_tool", Arguments: json.RawMessage(`{"v":"two"}`)},
							},
							Provenance: provMeta,
						},
						Usage: llm.Usage{InputTokens: 150, OutputTokens: 10},
					}, nil
				default:
					return llm.Response{
						Message: llm.Message{
							Role: llm.RoleAssistant,
							Content: []llm.ContentBlock{
								llm.ReasoningBlock{Text: "step 3 private reasoning"},
								llm.TextBlock{Text: "all done"},
							},
							Provenance: provMeta,
						},
						Usage: llm.Usage{InputTokens: 200, OutputTokens: 10},
					}, nil
				}
			},
		},
	}

	log := session.NewLog()
	loop, err := NewLoop(Config{
		Provider:     prov,
		Model:        modelName,
		SystemPrompt: "you are a helpful coding assistant",
		MaxSteps:     6,
	}, b, log, reg)
	if err != nil {
		t.Fatal(err)
	}

	out, err := loop.Run(context.Background(), userMsg("run two tools"))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if out.Steps != 3 {
		t.Fatalf("Steps = %d, want 3", out.Steps)
	}
	// 5 unique messages across the 3 steps: user, asst(c1), res(c1), asst(c2), res(c2).
	// Before aligning streamResponse's CompactionTarget, assistant messages with
	// preserved AssistantProvenance flipped replayable=false -> true -> false on
	// every step and were recounted repeatedly.
	if msgCounts != 5 {
		t.Errorf("message blocks counted %d times across 3-step turn, want 5 (once per unique message)", msgCounts)
	}

	lastReq := prov.requests[len(prov.requests)-1]
	target := CompactionTarget{Provider: prov, Model: modelName, TextOnlyToolHistory: false}
	plan := PlanCompactionFor(lastReq.Messages, lastReq.System, lastReq.Tools, Budget{ContextWindow: 128000, ReservedOutput: 4096}, nil, nil, target)
	if loop.lastEstimate != plan.Before {
		t.Errorf("lastEstimate = %d, PlanCompactionFor.Before = %d (want zero drift)", loop.lastEstimate, plan.Before)
	}
}

type textOnlyNonReplayableStub struct {
	name string
}

func (p textOnlyNonReplayableStub) Name() string { return p.name }
func (p textOnlyNonReplayableStub) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, nil
}
func (p textOnlyNonReplayableStub) Capability(string) (llm.Capability, bool) {
	return llm.Capability{}, false
}
func (p textOnlyNonReplayableStub) ReplayableOn(_, _ string) bool { return false }
func (p textOnlyNonReplayableStub) RequiresTextOnlyToolHistory(context.Context, string) bool {
	return true
}

// TestCountRequestTokensForMatchesLoweredWireHistory verifies that
// CountRequestTokensFor and TokenCache.CountRequestTokensFor with
// TextOnlyToolHistory == true match CountRequestTokens on the actual
// llm.PrepareHistoryFor wire output, including lowered tool blocks, IsError
// formatting, and adjacent RoleUser coalescing across emptied non-replayable
// assistant messages.
func TestCountRequestTokensForMatchesLoweredWireHistory(t *testing.T) {
	prov := textOnlyNonReplayableStub{name: "local"}
	const modelName = "qwen2.5-coder"
	provMeta := &llm.AssistantProvenance{Provider: "local", Model: modelName}
	imgBytes := pngOf(t, 64, 64)

	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: "inspect repo"}}},
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "Checking files."},
				llm.ReasoningBlock{Text: "private reasoning stripped on wire"},
				llm.ToolCallBlock{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{ "path" : "a.go" }`)},
			},
			Provenance: provMeta,
		},
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c1", Content: []llm.ContentBlock{llm.TextBlock{Text: "package main\n"}}},
			},
		},
		// Empty non-replayable assistant message dropped by filterReplayHistory:
		// must not block coalescing between the lowered tool result above and
		// the following text-only user message.
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ReasoningBlock{Text: "truncated inside think block"},
			},
			Provenance: provMeta,
		},
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "now check the error case"},
			},
		},
		{
			Role: llm.RoleAssistant,
			Content: []llm.ContentBlock{
				llm.ToolCallBlock{ID: "c2", Name: "run_cmd", Arguments: json.RawMessage(`{"cmd":"test"}`)},
			},
			Provenance: provMeta,
		},
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{
					ToolCallID: "c2",
					IsError:    true,
					Content:    []llm.ContentBlock{llm.TextBlock{Text: "exit status 1"}},
				},
			},
		},
		// Consecutive text-only tool result coalesces with the error result above.
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{ToolCallID: "c3", Content: nil},
			},
		},
		// Multimodal tool result carries an ImageBlock extra so it does not coalesce.
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.ToolResultBlock{
					ToolCallID: "c4",
					Content: []llm.ContentBlock{
						llm.TextBlock{Text: "screenshot"},
						llm.ImageBlock{MediaType: "image/png", Data: imgBytes},
					},
				},
			},
		},
		{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "thanks"},
			},
		},
	}

	toolSchemas := []llm.ToolSchema{
		{Name: "read_file", Description: "read a file", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	const sys = "you are a careful coding assistant"

	wireMsgs, _ := llm.PrepareHistoryFor(msgs, prov, modelName)
	wantWire := CountRequestTokens(sys, toolSchemas, wireMsgs)

	target := CompactionTarget{
		Provider:            prov,
		Model:               modelName,
		TextOnlyToolHistory: true,
	}
	gotStateless := CountRequestTokensFor(sys, toolSchemas, msgs, target)
	if gotStateless != wantWire {
		t.Fatalf("CountRequestTokensFor = %d, wire CountRequestTokens = %d (want exact match)", gotStateless, wantWire)
	}

	var cache TokenCache
	gotCachedFirst := cache.CountRequestTokensFor(sys, toolSchemas, msgs, target)
	gotCachedSecond := cache.CountRequestTokensFor(sys, toolSchemas, msgs, target)
	if gotCachedFirst != wantWire || gotCachedSecond != wantWire {
		t.Fatalf("TokenCache.CountRequestTokensFor = (%d, %d), want %d", gotCachedFirst, gotCachedSecond, wantWire)
	}

	// Flipping IsError on a cached ToolResultBlock must invalidate the cache entry.
	flipped := append([]llm.Message(nil), msgs...)
	flipped[6] = llm.Message{
		Role: llm.RoleUser,
		Content: []llm.ContentBlock{
			llm.ToolResultBlock{
				ToolCallID: "c2",
				IsError:    false,
				Content:    []llm.ContentBlock{llm.TextBlock{Text: "exit status 1"}},
			},
		},
	}
	wireFlipped, _ := llm.PrepareHistoryFor(flipped, prov, modelName)
	wantFlipped := CountRequestTokens(sys, toolSchemas, wireFlipped)
	if got := cache.CountRequestTokensFor(sys, toolSchemas, flipped, target); got != wantFlipped {
		t.Fatalf("after IsError flip: cached = %d, wire = %d", got, wantFlipped)
	}
}
