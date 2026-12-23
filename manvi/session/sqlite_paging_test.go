package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// TestResidentMemoryUnderCompactionAndChunks verifies that a store-backed Log
// with 10x 1 MB ToolResult events, ToolResultCompacted events, and 1,000
// AssistantChunk events keeps resident in-memory payload bytes below 1 MB while
// Events() still pages complete pre-compaction records from SQLite on demand.
func TestResidentMemoryUnderCompactionAndChunks(t *testing.T) {
	dir := t.TempDir()
	store := newTestStore(t, dir)
	store.maxBytes = 32 << 20 // keep all 10x 1 MB results in SQLite without retention trimming
	id := newID(t)

	log := NewLog()
	const numResults = 10
	const payloadSize = 1 << 20 // 1 MiB each

	callIDs := make([]llm.CallID, numResults)
	payloads := make([]string, numResults)
	if _, err := log.Append(TurnStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(UserMessage, MessageData{Message: user("inspect 10 large outputs")}); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < numResults; i++ {
		callID := llm.CallID(fmt.Sprintf("call-%02d", i))
		callIDs[i] = callID
		marker := fmt.Sprintf("PAYLOAD-%02d:", i)
		payload := marker + strings.Repeat("A", payloadSize-len(marker))
		payloads[i] = payload

		if _, err := log.Append(AssistantMessage, MessageData{Message: llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentBlock{llm.ToolCallBlock{ID: callID, Name: "read", Arguments: json.RawMessage(`{"path":"big.txt"}`)}},
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := log.Append(ToolResult, ToolResultData{
			ToolCallID: callID,
			Content:    []llm.ContentBlock{llm.TextBlock{Text: payload}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Compact all 10 tool results so the warm projection drops the 1 MB blobs.
	for _, callID := range callIDs {
		if _, err := log.Append(ToolResultCompacted, CompactionData{
			ToolCallID: callID,
			Text:       "[compacted]",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Append 1,000 ephemeral streaming chunks.
	for i := 0; i < 1000; i++ {
		if _, err := log.Append(AssistantChunk, map[string]any{"text": "tok"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := log.Append(AssistantMessage, MessageData{Message: llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "all 10 inspected"}},
	}}); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Resident memory in the saved Log must be well under 1 MiB.
	if resident := log.ResidentPayloadBytes(); resident >= 1<<20 {
		t.Fatalf("saved Log ResidentPayloadBytes() = %d bytes, want < %d (1 MiB)", resident, 1<<20)
	}

	// Events() must page all 10 complete pre-compaction 1 MiB ToolResult records from SQLite.
	verifyAllResults := func(label string, l *Log) {
		t.Helper()
		evs := l.Events()
		found := map[llm.CallID]string{}
		for _, ev := range evs {
			if ev.Type == AssistantChunk {
				t.Fatalf("%s: AssistantChunk should not be persisted or retained after Save/Load", label)
			}
			if ev.Type != ToolResult {
				continue
			}
			var td ToolResultData
			if err := json.Unmarshal(ev.Data, &td); err != nil {
				t.Fatalf("%s: unmarshal ToolResult seq %d: %v", label, ev.Seq, err)
			}
			if len(td.Content) != 1 {
				t.Fatalf("%s: ToolResult %s content len=%d, want 1", label, td.ToolCallID, len(td.Content))
			}
			tb, ok := td.Content[0].(llm.TextBlock)
			if !ok {
				t.Fatalf("%s: ToolResult %s content[0] is %T, want llm.TextBlock", label, td.ToolCallID, td.Content[0])
			}
			found[td.ToolCallID] = tb.Text
		}
		if len(found) != numResults {
			t.Fatalf("%s: Events() returned %d ToolResult records, want %d", label, len(found), numResults)
		}
		for i, callID := range callIDs {
			if got := found[callID]; got != payloads[i] {
				t.Fatalf("%s: ToolResult %s length=%d prefix=%q, want length=%d prefix=%q",
					label, callID, len(got), got[:min(16, len(got))], len(payloads[i]), payloads[i][:16])
			}
		}
		// Resident memory must stay under 1 MiB even after paging via Events().
		if resident := l.ResidentPayloadBytes(); resident >= 1<<20 {
			t.Fatalf("%s: ResidentPayloadBytes() after Events() = %d bytes, want < %d", label, resident, 1<<20)
		}
	}

	verifyAllResults("saved log", log)

	// Reload from SQLite in a fresh Store and verify the same bounds.
	reloaded, _, err := newTestStore(t, dir).Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if resident := reloaded.ResidentPayloadBytes(); resident >= 1<<20 {
		t.Fatalf("reloaded Log ResidentPayloadBytes() = %d bytes, want < %d (1 MiB)", resident, 1<<20)
	}
	verifyAllResults("reloaded log", reloaded)
}

// TestScrubbedToolResultAllocationsUnderBudget verifies that appending a 1 MB
// scrubbed ToolResult allocates less than 3.5 MB/op.
func TestScrubbedToolResultAllocationsUnderBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("runs benchmark allocation measurement")
	}
	const payloadSize = 1 << 20
	// Build a realistic 1 MiB output with embedded secrets to scrub.
	unit := "line: token=ghp_0123456789abcdefghijklmnopqrstuvwxyz <tag> & \"quoted\"\n"
	text := strings.Repeat(unit, payloadSize/len(unit)+1)[:payloadSize]
	scrubber := func(s string) string {
		return strings.ReplaceAll(s, "ghp_0123456789abcdefghijklmnopqrstuvwxyz", "[REDACTED]")
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			l := NewLog()
			l.SetScrubber(scrubber)
			if _, err := l.Append(ToolResult, ToolResultData{
				ToolCallID: "c1",
				Text:       text,
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
	const maxBytesPerOp = 3500 * 1024 // ~3.5 MB
	if got := res.AllocedBytesPerOp(); got >= maxBytesPerOp {
		t.Fatalf("1 MB scrubbed ToolResult allocated %d B/op (%.2f MB/op), want < %.2f MB/op",
			got, float64(got)/(1024*1024), float64(maxBytesPerOp)/(1024*1024))
	}
}

// TestSQLiteConflictAndTamperDetection verifies multi-process optimistic
// concurrency (*ConflictError) and per-event SHA-256 tamper detection
// (*CorruptError) both on Load and on on-demand paging.
func TestSQLiteConflictAndTamperDetection(t *testing.T) {
	t.Run("multi_store_conflict", func(t *testing.T) {
		dir := t.TempDir()
		id := newID(t)

		storeA := newTestStore(t, dir)
		logA := NewLog()
		conversation(t, logA, "turn 1", "ok", "done 1")
		if _, err := storeA.Save(id, logA); err != nil {
			t.Fatalf("initial Save: %v", err)
		}

		storeB := newTestStore(t, dir)
		logB, repB, err := storeB.Load(id)
		if err != nil {
			t.Fatalf("storeB Load: %v", err)
		}
		if repB.Generation != 1 {
			t.Fatalf("storeB generation = %d, want 1", repB.Generation)
		}

		// Process A advances to generation 2.
		conversation(t, logA, "turn 2A", "ok", "done 2A")
		repA2, err := storeA.Save(id, logA)
		if err != nil {
			t.Fatalf("storeA Save gen 2: %v", err)
		}
		if repA2.Generation != 2 {
			t.Fatalf("storeA generation = %d, want 2", repA2.Generation)
		}

		// Process B tries to save on stale generation 1 -> must fail with *ConflictError.
		conversation(t, logB, "turn 2B", "ok", "done 2B")
		_, err = storeB.Save(id, logB)
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("storeB Save error = %v, want *ConflictError", err)
		}

		// Generation 2 from Process A must be completely intact.
		_, finalRep, err := newTestStore(t, dir).Load(id)
		if err != nil {
			t.Fatalf("final Load: %v", err)
		}
		if finalRep.Generation != 2 || finalRep.Turns != 2 {
			t.Fatalf("final report = %+v, want generation 2 with 2 turns", finalRep)
		}
	})

	t.Run("tamper_detected_on_load_and_paging", func(t *testing.T) {
		dir := t.TempDir()
		id := newID(t)
		store := newTestStore(t, dir)
		log := NewLog()
		conversation(t, log, "secret check", "original payload", "done")
		if _, err := store.Save(id, log); err != nil {
			t.Fatalf("Save: %v", err)
		}

		// Load into a fresh Store so payloads are evicted and backed by SQLite paging.
		reader := newTestStore(t, dir)
		loaded, _, err := reader.Load(id)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}

		// Tamper with the ToolResult row in SQLite without updating its checksum.
		db, err := store.openDB(false)
		if err != nil {
			t.Fatal(err)
		}
		res, err := db.ExecContext(t.Context(), `
			UPDATE events
			SET data = CAST(REPLACE(CAST(data AS TEXT), 'original payload', 'tampered payload') AS BLOB)
			WHERE session_id = ? AND type = ?`, id, string(ToolResult))
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("expected 1 tampered row, got %d", n)
		}

		// Fresh Load must return *CorruptError.
		_, _, err = newTestStore(t, dir).Load(id)
		var corrupt *CorruptError
		if !errors.As(err, &corrupt) {
			t.Fatalf("Load after row tampering returned %v, want *CorruptError", err)
		}

		// On-demand paging on the already-loaded Log must also fail with *CorruptError.
		loaded.mu.RLock()
		toolSeq := 0
		for _, e := range loaded.entries {
			if e.typ == ToolResult {
				toolSeq = e.seq
				break
			}
		}
		loaded.mu.RUnlock()
		if toolSeq == 0 {
			t.Fatal("failed to find ToolResult seq")
		}
		_, err = reader.loadEventsData(id, []int{toolSeq})
		if !errors.As(err, &corrupt) {
			t.Fatalf("loadEventsData on tampered row returned %v, want *CorruptError", err)
		}
	})
}

// TestLegacyJSONDiscoveryAndImport verifies read-only FormatVersion = 1 JSON
// discovery in Store.List and checksum-verified import in Store.Load.
func TestLegacyJSONDiscoveryAndImport(t *testing.T) {
	dir := t.TempDir()
	id := newID(t)

	// Build a valid FormatVersion = 1 legacy JSON file.
	src := NewLog()
	conversation(t, src, "legacy hello", "legacy result", "legacy reply")
	rawEvents, err := json.Marshal(src.Events())
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := time.Date(2026, 1, 2, 4, 5, 6, 0, time.UTC)
	doc := header{
		Version:   FormatVersion,
		ID:        id,
		CreatedAt: created,
		UpdatedAt: updated,
		Turns:     1,
		Checksum:  digest(rawEvents),
		Events:    rawEvents,
	}
	rawDoc, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(dir, name(id, 3))
	if err := os.WriteFile(legacyPath, append(rawDoc, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	store := newTestStore(t, dir)
	// List must discover the legacy JSON session read-only without creating SQLite.
	summaries, err := store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(summaries) != 1 || summaries[0].ID != id || summaries[0].Generation != 3 {
		t.Fatalf("List = %+v, want 1 summary for %s gen 3", summaries, id)
	}
	if _, err := os.Stat(filepath.Join(dir, sqliteDBName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("List should not create SQLite DB; stat err = %v", err)
	}

	// Resolve by prefix must find the legacy session.
	resolved, err := store.Resolve(id[:6])
	if err != nil || resolved != id {
		t.Fatalf("Resolve(%q) = %q, %v; want %q", id[:6], resolved, err, id)
	}

	// Load must verify checksum, import into SQLite, and leave legacy JSON intact.
	loaded, report, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if report.Generation != 3 || report.Turns != 1 || !report.CreatedAt.Equal(created) {
		t.Fatalf("LoadReport = %+v, want gen 3 turns 1 created %v", report, created)
	}
	if loaded.Len() != src.Len() {
		t.Fatalf("loaded.Len() = %d, want %d", loaded.Len(), src.Len())
	}
	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("legacy JSON file should remain untouched after import: %v", err)
	}

	// Subsequent Save writes generation 4 to SQLite.
	conversation(t, loaded, "follow up", "ok", "done")
	saveRep, err := store.Save(id, loaded)
	if err != nil {
		t.Fatalf("Save after legacy import: %v", err)
	}
	if saveRep.Generation != 4 {
		t.Fatalf("Save generation = %d, want 4", saveRep.Generation)
	}

	// Corrupt legacy JSON file must be rejected with *CorruptError.
	badID := newID(t)
	badDoc := doc
	badDoc.ID = badID
	badDoc.Checksum = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	badRaw, _ := json.Marshal(badDoc)
	if err := os.WriteFile(filepath.Join(dir, name(badID, 1)), append(badRaw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Load(badID)
	var corrupt *CorruptError
	if !errors.As(err, &corrupt) {
		t.Fatalf("Load corrupt legacy JSON returned %v, want *CorruptError", err)
	}
}
