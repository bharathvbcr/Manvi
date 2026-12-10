package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// Save reuses the per-event encodings it measured with. That is only sound if
// joining them is exactly what marshalling the kept slice produces — escaping,
// empty payloads and all — at every trim point.
func TestJoinedEncodingsMatchMarshallingTheSlice(t *testing.T) {
	log := NewLog()
	for turn := 0; turn < 4; turn++ {
		if _, err := log.Append(TurnStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(UserMessage, MessageData{Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: "<html> &   " + strings.Repeat("x", 200)}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	events := log.snapshot()
	for _, budget := range []int{1 << 20, 1200, 600, 10} {
		from, _, _, perEvent, err := trimToBudget(events, budget)
		if err != nil {
			t.Fatal(err)
		}
		want, err := json.Marshal(events[from:])
		if err != nil {
			t.Fatal(err)
		}
		if got := joinArray(perEvent[from:]); !bytes.Equal(got, want) {
			t.Fatalf("budget %d: joined encoding differs\n got %s\nwant %s", budget, got, want)
		}
	}
	if got := joinArray(nil); string(got) != "[]" {
		t.Fatalf("empty join = %s", got)
	}
}

// encodedLen is the size of the events array exactly as the file holds it:
// what the budget is a bound on.
func encodedLen(t *testing.T, events []Event) int {
	t.Helper()
	b, err := json.Marshal(events)
	if err != nil {
		t.Fatal(err)
	}
	return len(b)
}

func threeTurns(t *testing.T) *Log {
	t.Helper()
	log := NewLog()
	for i := 0; i < 3; i++ {
		conversation(t, log, fmt.Sprintf("p%d", i), strings.Repeat("r", 300), "done")
	}
	return log
}

// A history whose real encoding is exactly the budget fits. The budget used to
// charge a comma after every element, one more than joinArray writes, so the
// oldest turn was dropped (or, with one turn, the save was flagged Oversize)
// although every byte of it fit.
func TestHistoryThatFitsTheBudgetExactlyIsKept(t *testing.T) {
	events := threeTurns(t).Events()
	exact := encodedLen(t, events)

	from, dropped, oversize, _, err := trimToBudget(events, exact)
	if err != nil {
		t.Fatal(err)
	}
	if from != 0 || dropped != 0 || oversize {
		t.Fatalf("budget %d equals the encoding: from=%d dropped=%d oversize=%v, want 0 0 false",
			exact, from, dropped, oversize)
	}

	// One byte under really does not fit, and still trims.
	from, dropped, oversize, _, err = trimToBudget(events, exact-1)
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 1 || from == 0 || oversize {
		t.Fatalf("budget %d is one byte short: from=%d dropped=%d oversize=%v, want a one-turn trim",
			exact-1, from, dropped, oversize)
	}
}

func TestSaveKeepsAHistoryThatFitsTheBudgetExactly(t *testing.T) {
	log := threeTurns(t)
	store := NewStore(t.TempDir())
	store.setLimits(encodedLen(t, log.Events()), 0)

	report, err := store.Save(newID(t), log)
	if err != nil {
		t.Fatal(err)
	}
	if report.TrimmedTurns != 0 || report.Oversize || report.Events != log.Len() {
		t.Fatalf("an exactly-fitting history was cut: %+v (log has %d events)", report, log.Len())
	}
}

// One turn that exactly fits is not oversize; one byte less is.
func TestASingleTurnThatFitsExactlyIsNotOversize(t *testing.T) {
	log := NewLog()
	conversation(t, log, "only", strings.Repeat("z", 200), "done")
	events := log.Events()
	exact := encodedLen(t, events)

	for budget, want := range map[int]bool{exact: false, exact - 1: true} {
		from, dropped, oversize, _, err := trimToBudget(events, budget)
		if err != nil {
			t.Fatal(err)
		}
		if from != 0 || dropped != 0 || oversize != want {
			t.Errorf("budget %d: from=%d dropped=%d oversize=%v, want 0 0 %v", budget, from, dropped, oversize, want)
		}
	}
}

func TestArrayLenIsWhatJoinArrayWrites(t *testing.T) {
	for n := 0; n < 5; n++ {
		els := make([]json.RawMessage, n)
		for i := range els {
			els[i] = json.RawMessage(strings.Repeat("1", i+1))
		}
		if got, want := arrayLen(els), len(joinArray(els)); got != want {
			t.Errorf("%d elements: arrayLen=%d, joinArray wrote %d", n, got, want)
		}
	}
}

// lcg is a fixed-seed linear congruential generator: the histories are reproducible and the
// test needs no source of real randomness.
type lcg int

func (x *lcg) Intn(n int) int {
	*x = (*x*1103515245 + 12345) & 0x7fffffff
	return int(*x>>8) % n
}

// randomLog builds a history of random shape: leading events before any turn,
// prompt-assembly records ahead of turns, multibyte and escaped text of random
// length.
func randomLog(t *testing.T, rng *lcg, assembly bool) *Log {
	t.Helper()
	pieces := []string{"x", "é", "日本", "<&>", "\"q\"", "😀", "\n"}
	text := func() string {
		var b strings.Builder
		for i, n := 0, rng.Intn(60); i < n; i++ {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		return b.String()
	}
	log := NewLog()
	for i, n := 0, rng.Intn(3); i < n; i++ {
		mustAppend(t, log, SystemPrompt, SystemPromptData{Text: text()})
	}
	for turns := rng.Intn(6); turns > 0; turns-- {
		if assembly && rng.Intn(2) == 0 {
			mustAppend(t, log, PromptAssembled, PromptAssembledData{Tokens: rng.Intn(1000), Budget: 100})
		}
		mustAppend(t, log, TurnStart, nil)
		for i, n := 0, rng.Intn(4); i < n; i++ {
			mustAppend(t, log, UserMessage, MessageData{Message: llm.Message{
				Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: text()}},
			}})
		}
		mustAppend(t, log, TurnEnd, nil)
	}
	if log.Len() == 0 {
		mustAppend(t, log, SystemPrompt, SystemPromptData{Text: "s"})
	}
	return log
}

// The budget arithmetic must equal the length of the array that is actually
// persisted, at every budget, for random histories — and the kept suffix must
// be the longest one at a turn boundary that fits.
func TestBudgetEqualsTheLengthOfThePersistedArray(t *testing.T) {
	rng := lcg(20261021)
	for iter := 0; iter < 400; iter++ {
		assembly := iter%2 == 0
		events := randomLog(t, &rng, assembly).Events()
		perEvent, err := encodeEvents(events)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := arrayLen(perEvent), encodedLen(t, events); got != want {
			t.Fatalf("iter %d: computed %d, marshalled %d", iter, got, want)
		}
		full := encodedLen(t, events)
		budgets := []int{full, full - 1, full + 1, 2, 0, rng.Intn(full + 1)}
		for _, budget := range budgets {
			from, dropped, oversize, _, err := trimToBudget(events, budget)
			if err != nil {
				t.Fatal(err)
			}
			kept := encodedLen(t, events[from:])
			if oversize != (kept > budget) {
				t.Fatalf("iter %d budget %d: oversize=%v but the kept array is %d bytes", iter, budget, oversize, kept)
			}
			if full <= budget && (from != 0 || dropped != 0) {
				t.Fatalf("iter %d: history of %d bytes fits budget %d yet from=%d dropped=%d", iter, full, budget, from, dropped)
			}
			if dropped > countTurns(events) || countTurns(events[from:]) != countTurns(events)-dropped {
				t.Fatalf("iter %d budget %d: dropped=%d but turns went %d -> %d",
					iter, budget, dropped, countTurns(events), countTurns(events[from:]))
			}
			if assembly {
				continue
			}
			// Without assembly records the boundaries are the turn starts
			// (plus the leading group at 0). The result must be the longest
			// suffix among them that fits, or the last turn alone.
			wantFrom := lastBoundary(events)
			for i := 0; i < len(events); i++ {
				if (i == 0 || events[i].Type == TurnStart) && encodedLen(t, events[i:]) <= budget {
					wantFrom = i
					break
				}
			}
			if from != wantFrom {
				t.Fatalf("iter %d budget %d: kept from %d, the longest fitting turn boundary is %d", iter, budget, from, wantFrom)
			}
		}
	}
}

// lastBoundary is where the final turn starts: the floor a budget cannot cut
// below. With no turns at all nothing is ever dropped.
func lastBoundary(events []Event) int {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == TurnStart {
			return i
		}
	}
	return 0
}

// Attack: a final turn larger than the whole budget is kept whole and flagged;
// earlier turns still go.
func TestOutsizedFinalTurnIsKeptAfterEarlierTurnsGo(t *testing.T) {
	log := NewLog()
	conversation(t, log, "small", "s", "done")
	conversation(t, log, "huge", strings.Repeat("h", 5000), "done")
	events := log.Events()

	from, dropped, oversize, _, err := trimToBudget(events, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 1 || !oversize || from != lastBoundary(events) {
		t.Fatalf("from=%d dropped=%d oversize=%v, want the huge turn alone, flagged", from, dropped, oversize)
	}
	if !strings.Contains(string(events[from+2].Data), "huge") {
		t.Errorf("the kept turn is not the final one")
	}
}

// Attack: events with no turn at all are never counted as dropped turns, and
// an empty log encodes to the two brackets.
func TestBudgetEdgeShapes(t *testing.T) {
	if from, dropped, oversize, _, err := trimToBudget(nil, 2); err != nil || from != 0 || dropped != 0 || oversize {
		t.Errorf("zero events at budget 2: %d %d %v %v", from, dropped, oversize, err)
	}
	log := NewLog()
	mustAppend(t, log, SystemPrompt, SystemPromptData{Text: strings.Repeat("é", 100)})
	events := log.Events()
	exact := encodedLen(t, events)
	if from, dropped, oversize, _, _ := trimToBudget(events, exact); from != 0 || dropped != 0 || oversize {
		t.Errorf("turnless history that fits exactly: %d %d %v", from, dropped, oversize)
	}
	if _, dropped, oversize, _, _ := trimToBudget(events, exact-1); dropped != 0 || !oversize {
		t.Errorf("turnless history one byte over: dropped=%d oversize=%v, want flagged and untouched", dropped, oversize)
	}
}

// Attack: the assembly record directly before a turn travels with it at the
// exact-fit boundary, and is not left behind on the dropped side.
func TestExactFitKeepsTheAssemblyRecordWithItsTurn(t *testing.T) {
	log := NewLog()
	for i := 0; i < 3; i++ {
		preTurn(t, log, i)
		conversation(t, log, fmt.Sprintf("p%d", i), strings.Repeat("r", 200), "done")
	}
	events := log.Events()
	perTurn := len(events) / 3
	lastTurn := events[2*perTurn:]
	exact := encodedLen(t, lastTurn)

	from, dropped, oversize, _, err := trimToBudget(events, exact)
	if err != nil {
		t.Fatal(err)
	}
	if from != 2*perTurn || dropped != 2 || oversize {
		t.Fatalf("budget %d = last turn with its record: from=%d (want %d) dropped=%d oversize=%v",
			exact, from, 2*perTurn, dropped, oversize)
	}
	if events[from].Type != PromptAssembled {
		t.Fatalf("kept history starts with %s, want the turn's own %s", events[from].Type, PromptAssembled)
	}
	if _, dropped, _, _, _ := trimToBudget(events, exact-1); dropped != 2 {
		t.Errorf("one byte short of the last turn: dropped %d, want 2 (never below the last turn)", dropped)
	}
}

// Attack: streamed chunks are not charged to the budget, so a history that
// fits without them is not trimmed because of them, at the exact edge.
func TestChunksDoNotMoveTheExactFitEdge(t *testing.T) {
	streamed := NewLog()
	for i := 0; i < 3; i++ {
		streamedTurn(t, streamed, fmt.Sprintf("p%d", i), 40)
	}
	store := NewStore(t.TempDir())
	_, perEvent, err := streamed.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}
	store.setLimits(arrayLen(perEvent), 0)
	report, err := store.Save(newID(t), streamed)
	if err != nil {
		t.Fatal(err)
	}
	if report.TrimmedTurns != 0 || report.Oversize {
		t.Fatalf("history that fits without its chunks was trimmed: %+v", report)
	}
}

// Attack: concurrent saves of different sessions through one store stay
// within budget and agree with the arithmetic.
func TestConcurrentSavesRespectTheBudget(t *testing.T) {
	store := NewStore(t.TempDir())
	log := threeTurns(t)
	store.setLimits(encodedLen(t, log.Events()), 0)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report, err := store.Save(newID(t), log)
			if err == nil && (report.TrimmedTurns != 0 || report.Oversize) {
				err = fmt.Errorf("exact-fit save was cut: %+v", report)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func sameTargetDrops(provider, model string, count int) DropData {
	drops := make([]llm.Drop, count)
	for i := 0; i < count; i++ {
		drops[i] = llm.Drop{
			MessageIndex: i*2 + 1,
			FromProvider: provider,
			FromModel:    model,
			ToProvider:   provider,
			ToModel:      model,
			Blocks:       []string{string(llm.KindReasoning)},
		}
	}
	return DropData{Drops: drops}
}

func TestPersistableEncodedCoalescesRepeatedSameTargetDrops(t *testing.T) {
	log := NewLog()
	mustAppend(t, log, TurnStart, nil)
	mustAppend(t, log, UserMessage, MessageData{Message: llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "start"}},
	}})

	var lastSeq int
	for step := 1; step <= 10; step++ {
		ev, err := log.Append(ProvenanceDropped, sameTargetDrops("local", "qwen3", step))
		if err != nil {
			t.Fatal(err)
		}
		lastSeq = ev.Seq
	}
	mustAppend(t, log, TurnEnd, nil)

	kept, perEvent, err := log.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != len(perEvent) {
		t.Fatalf("kept (%d) and perEvent (%d) length mismatch", len(kept), len(perEvent))
	}

	var dropEvents []Event
	for _, e := range kept {
		if e.Type == ProvenanceDropped {
			dropEvents = append(dropEvents, e)
		}
	}
	if len(dropEvents) != 1 {
		t.Fatalf("got %d ProvenanceDropped events, want 1", len(dropEvents))
	}
	if dropEvents[0].Seq != lastSeq {
		t.Fatalf("kept ProvenanceDropped seq = %d, want newest %d", dropEvents[0].Seq, lastSeq)
	}
	var data DropData
	if err := json.Unmarshal(dropEvents[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Drops) != 10 {
		t.Fatalf("kept ProvenanceDropped has %d drops, want 10", len(data.Drops))
	}

	// Appending another same-target drop and re-calling persistableEncoded must
	// reuse encMeta and supersede the previous newest event.
	newest, err := log.Append(ProvenanceDropped, sameTargetDrops("local", "qwen3", 11))
	if err != nil {
		t.Fatal(err)
	}
	kept2, perEvent2, err := log.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}
	if len(kept2) != len(perEvent2) {
		t.Fatalf("kept2 (%d) and perEvent2 (%d) length mismatch", len(kept2), len(perEvent2))
	}
	dropEvents = nil
	for _, e := range kept2 {
		if e.Type == ProvenanceDropped {
			dropEvents = append(dropEvents, e)
		}
	}
	if len(dropEvents) != 1 || dropEvents[0].Seq != newest.Seq {
		t.Fatalf("second persistableEncoded kept %d drop events (seqs), want only seq %d", len(dropEvents), newest.Seq)
	}
	if got, want := joinArray(perEvent2), func() json.RawMessage {
		b, err := json.Marshal(kept2)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}(); !bytes.Equal(got, want) {
		t.Fatalf("joined encoding does not match marshalling kept2")
	}
}

func TestPersistableEncodedPreservesCrossTargetAndReasonDrops(t *testing.T) {
	log := NewLog()
	appendEvent := func(typ Type, payload any) Event {
		t.Helper()
		ev, err := log.Append(typ, payload)
		if err != nil {
			t.Fatal(err)
		}
		return ev
	}
	appendEvent(TurnStart, nil)

	// 1. Same-target drops on local/qwen3 (two events -> coalesce to second).
	appendEvent(ProvenanceDropped, sameTargetDrops("local", "qwen3", 1))
	sameTargetKept := appendEvent(ProvenanceDropped, sameTargetDrops("local", "qwen3", 2))

	// 2. Cross-target handoff to local/qwen3 (must NOT coalesce with same-target).
	handoffLocal := appendEvent(ProvenanceDropped, DropData{
		Drops: []llm.Drop{
			{
				MessageIndex: 1,
				FromProvider: "anthropic", FromModel: "claude-sonnet",
				ToProvider: "local", ToModel: "qwen3",
				Blocks: []string{string(llm.KindReasoning)},
			},
			{
				MessageIndex: 3,
				FromProvider: "local", FromModel: "qwen3",
				ToProvider: "local", ToModel: "qwen3",
				Blocks: []string{string(llm.KindReasoning)},
			},
		},
	})

	// 3. Cross-target handoff to a different target (openai/gpt-4o) must also be preserved.
	handoffOpenAI := appendEvent(ProvenanceDropped, DropData{
		Drops: []llm.Drop{
			{
				MessageIndex: 1,
				FromProvider: "anthropic", FromModel: "claude-sonnet",
				ToProvider: "openai", ToModel: "gpt-4o",
				Blocks: []string{string(llm.KindReasoning)},
			},
		},
	})

	// 4. RecordStale events with non-empty Reason must NEVER be coalesced even
	// if repeated for the same target.
	staleTrim1 := appendEvent(ProvenanceDropped, DropData{
		Reason: DropReasonRetentionTrim,
		Drops:  sameTargetDrops("anthropic", "claude-sonnet", 1).Drops,
	})
	staleTrim2 := appendEvent(ProvenanceDropped, DropData{
		Reason: DropReasonRetentionTrim,
		Drops:  sameTargetDrops("anthropic", "claude-sonnet", 2).Drops,
	})
	staleEdit := appendEvent(ProvenanceDropped, DropData{
		Reason: DropReasonHistoryEdit,
		Drops:  sameTargetDrops("anthropic", "claude-sonnet", 2).Drops,
	})

	appendEvent(TurnEnd, nil)

	kept, _, err := log.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}

	var gotSeqs []int
	for _, e := range kept {
		if e.Type == ProvenanceDropped {
			gotSeqs = append(gotSeqs, e.Seq)
		}
	}
	wantSeqs := []int{
		sameTargetKept.Seq,
		handoffLocal.Seq,
		handoffOpenAI.Seq,
		staleTrim1.Seq,
		staleTrim2.Seq,
		staleEdit.Seq,
	}
	if len(gotSeqs) != len(wantSeqs) {
		t.Fatalf("kept ProvenanceDropped seqs = %v, want %v", gotSeqs, wantSeqs)
	}
	for i := range wantSeqs {
		if gotSeqs[i] != wantSeqs[i] {
			t.Fatalf("kept ProvenanceDropped seqs = %v, want %v", gotSeqs, wantSeqs)
		}
	}
}

func TestPersistableEncodedPreservesMalformedProvenanceDropped(t *testing.T) {
	// Construct a restored log containing a malformed ProvenanceDropped payload
	// alongside normal same-target drops.
	valid1, err := json.Marshal(sameTargetDrops("local", "qwen3", 1))
	if err != nil {
		t.Fatal(err)
	}
	valid2, err := json.Marshal(sameTargetDrops("local", "qwen3", 2))
	if err != nil {
		t.Fatal(err)
	}
	rawEvents := []Event{
		{Seq: 1, Type: TurnStart, Turn: 1},
		{Seq: 2, Type: ProvenanceDropped, Turn: 1, Data: valid1},
		{Seq: 3, Type: ProvenanceDropped, Turn: 1, Data: json.RawMessage(`{"drops":"not-an-array"}`)},
		{Seq: 4, Type: ProvenanceDropped, Turn: 1, Data: valid2},
		{Seq: 5, Type: TurnEnd, Turn: 1},
	}
	log, err := RestoreLog(rawEvents)
	if err != nil {
		t.Fatal(err)
	}

	kept, _, err := log.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}

	var gotSeqs []int
	for _, e := range kept {
		if e.Type == ProvenanceDropped {
			gotSeqs = append(gotSeqs, e.Seq)
		}
	}
	// Seq 2 is superseded by Seq 4; Seq 3 (malformed) MUST be preserved.
	wantSeqs := []int{3, 4}
	if len(gotSeqs) != len(wantSeqs) || gotSeqs[0] != wantSeqs[0] || gotSeqs[1] != wantSeqs[1] {
		t.Fatalf("kept ProvenanceDropped seqs = %v, want %v", gotSeqs, wantSeqs)
	}
}

func TestSaveLoadCompactsBloatedRestoredSessionAndAvoidsTrim(t *testing.T) {
	// Simulate a bloated session file from an older build: 30 turns with
	// quadratic same-target ProvenanceDropped events (1+2+...+30 = 465 Drop entries).
	var bloated []Event
	seq := 0
	next := func(typ Type, turn int, payload any) {
		seq++
		var raw json.RawMessage
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			raw = b
		}
		bloated = append(bloated, Event{Seq: seq, Type: typ, Turn: turn, Data: raw})
	}
	for turn := 1; turn <= 30; turn++ {
		next(TurnStart, turn, nil)
		next(UserMessage, turn, MessageData{Message: llm.Message{
			Role:    llm.RoleUser,
			Content: []llm.ContentBlock{llm.TextBlock{Text: fmt.Sprintf("turn %d", turn)}},
		}})
		next(ProvenanceDropped, turn, sameTargetDrops("local", "qwen3", turn))
		next(AssistantMessage, turn, MessageData{Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.TextBlock{Text: fmt.Sprintf("reply %d", turn)}},
		}})
		next(TurnEnd, turn, nil)
	}

	bloatedBytes := encodedLen(t, bloated)

	restored, err := RestoreLog(bloated)
	if err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}

	// Measure compacted size and set the store budget strictly smaller than the
	// bloated size, so only compaction prevents trimming early turns.
	keptEvents, perEvent, err := restored.persistableEncoded()
	if err != nil {
		t.Fatal(err)
	}
	compactedBytes := arrayLen(perEvent)
	if compactedBytes >= bloatedBytes/2 {
		t.Fatalf("expected significant compaction: bloated=%d bytes, compacted=%d bytes", bloatedBytes, compactedBytes)
	}
	if len(keptEvents) != len(bloated)-29 {
		t.Fatalf("kept %d events, want %d (29 superseded drops omitted)", len(keptEvents), len(bloated)-29)
	}

	store := NewStore(t.TempDir())
	store.setLimits(compactedBytes, 0)
	id := newID(t)
	report, err := store.Save(id, restored)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if report.TrimmedTurns != 0 || report.Oversize {
		t.Fatalf("compacted session should fit without trimming: %+v", report)
	}

	reloaded, loadReport, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load after compacted Save failed: %v", err)
	}
	if loadReport.Turns != 30 {
		t.Fatalf("reloaded turns = %d, want 30", loadReport.Turns)
	}
	var dropEvents []Event
	for _, e := range reloaded.Events() {
		if e.Type == ProvenanceDropped {
			dropEvents = append(dropEvents, e)
		}
	}
	if len(dropEvents) != 1 {
		t.Fatalf("reloaded ProvenanceDropped count = %d, want 1", len(dropEvents))
	}
	var data DropData
	if err := json.Unmarshal(dropEvents[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Drops) != 30 {
		t.Fatalf("reloaded coalesced ProvenanceDropped has %d drops, want 30", len(data.Drops))
	}
}
