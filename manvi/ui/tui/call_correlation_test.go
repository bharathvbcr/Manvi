package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestParentSpawnSubagentsPairsAcrossInterleavedChildEvents(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	s.StackWork = true

	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	s.Append(ui.Event{Kind: ui.KindTurnStart, At: t0, Text: "refactor module"})
	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		At:        t0.Add(time.Second),
		CallID:    "parent-1",
		Tool:      "devcouncil_spawn_subagents",
		Arguments: []byte(`{"tasks":[{"label":"worker-1"}]}`),
	})
	s.Append(ui.Event{Kind: ui.KindReasoning, At: t0.Add(2 * time.Second), Agent: "worker-1", Text: "checking files"})
	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		At:        t0.Add(3 * time.Second),
		Agent:     "worker-1",
		CallID:    "child-1",
		Tool:      "devcouncil_read_file",
		Arguments: []byte(`{"path":"pkg/a.go"}`),
	})
	s.Append(ui.Event{
		Kind:   ui.KindToolResult,
		At:     t0.Add(4 * time.Second),
		Agent:  "worker-1",
		CallID: "child-1",
		Text:   "package pkg\n",
	})
	s.Append(ui.Event{
		Kind:   ui.KindToolResult,
		At:     t0.Add(6 * time.Second),
		CallID: "parent-1",
		Text:   "worker-1 completed",
	})

	parentStart := s.Entries()[1]
	parentResult := s.Entries()[len(s.Entries())-1]
	if parentStart.result != parentResult {
		t.Fatalf("parent spawn_subagents was not paired with its result")
	}
	if parentResult.call != parentStart {
		t.Fatalf("parent result did not retain link to parent start")
	}
	if parentStart.absorbed {
		t.Fatalf("non-adjacent parent start should remain visible")
	}

	capBefore := buildWorkCapsule(s.Entries(), 1, len(s.Entries())-1)
	cap := buildWorkCapsule(s.Entries(), 1, len(s.Entries()))
	if cap.running {
		t.Fatalf("work capsule stayed running (%q) after parent spawn_subagents completed", cap.runningLabel)
	}
	if cap.other != capBefore.other {
		t.Fatalf("cap.other = %d, before result = %d (paired parent result must not increment cap.other)", cap.other, capBefore.other)
	}
	if cap.duration != 5*time.Second {
		t.Fatalf("cap.duration = %v, want 5s", cap.duration)
	}
	header := cap.headerLine(th, 100, false, false, false, false).Text()
	if !strings.Contains(header, "Worked 5s") {
		t.Fatalf("capsule header = %q, want 'Worked 5s'", header)
	}
	// Parent call row must be in past tense (not running).
	startRow := strings.Join(rowsOf(parentStart, th, 80), "\n")
	if strings.Contains(startRow, "Spawning") {
		t.Fatalf("parent start row still in present tense: %q", startRow)
	}
}

func TestConcurrentSiblingSubagentEditsPairAndRenderInCapsuleAndInspector(t *testing.T) {
	th := unicodeDark()
	s := NewScrollback()
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		At:        t0,
		Agent:     "worker-a",
		CallID:    "edit-1",
		Tool:      "devcouncil_patch_file",
		Arguments: []byte(`{"path":"a.go","target_content":"old\n","replacement_content":"new1\nnew2\n"}`),
	})
	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		At:        t0.Add(time.Second),
		Agent:     "worker-b",
		CallID:    "edit-2",
		Tool:      "devcouncil_write_file",
		Arguments: []byte(`{"path":"b.go","content":"line1\nline2\nline3\n"}`),
	})
	s.Append(ui.Event{
		Kind:   ui.KindToolResult,
		At:     t0.Add(2 * time.Second),
		Agent:  "worker-a",
		CallID: "edit-1",
		Text:   "patched a.go (10 bytes)",
	})
	s.Append(ui.Event{
		Kind:   ui.KindToolResult,
		At:     t0.Add(3 * time.Second),
		Agent:  "worker-b",
		CallID: "edit-2",
		Text:   "wrote b.go (18 bytes)",
	})

	entries := s.Entries()
	if entries[0].result != entries[2] || entries[2].call != entries[0] {
		t.Fatalf("worker-a patch_file did not pair cleanly")
	}
	if entries[1].result != entries[3] || entries[3].call != entries[1] {
		t.Fatalf("worker-b write_file did not pair cleanly")
	}

	cap := buildWorkCapsule(entries, 0, len(entries))
	if cap.running {
		t.Fatalf("capsule still running after both sibling edits completed")
	}
	if cap.edits != 2 {
		t.Fatalf("cap.edits = %d, want 2", cap.edits)
	}
	if cap.added == 0 || cap.removed == 0 {
		t.Fatalf("expected non-zero diff totals, got +%d/-%d", cap.added, cap.removed)
	}
	if cap.other != 0 {
		t.Fatalf("cap.other = %d, want 0", cap.other)
	}

	// Both edits must appear in editsOf (used by CopyOverlay).
	eds := editsOf(entries)
	if len(eds) != 2 {
		t.Fatalf("editsOf returned %d edits, want 2", len(eds))
	}

	// Neither edit should be pending in Inspector Diffs tab.
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabDiffs
	v := &AgentView{Scroll: s}
	buf := render.NewBuffer(80, 20)
	ins.Draw(buf, buf.Bounds(), th, v, true)
	rendered := bufferString(buf)
	if strings.Contains(rendered, "(pending)") {
		t.Fatalf("Inspector Diffs tab still shows (pending):\n%s", rendered)
	}
	if !strings.Contains(rendered, "a.go") || !strings.Contains(rendered, "b.go") {
		t.Fatalf("Inspector Diffs tab missing edited files:\n%s", rendered)
	}

	// Unfolding the non-adjacent paired patch_file result must synthesize the edit diff
	// and display clear call context (not a bare tool name with empty args).
	patchResult := entries[2]
	if patchResult.absorbed {
		t.Fatalf("non-adjacent patch_file result separated by another agent must not be absorbed")
	}
	patchResult.Folded = false
	patchResult.Invalidate()
	unfolded := strings.Join(rowsOf(patchResult, th, 80), "\n")
	if !strings.Contains(unfolded, "a.go") {
		t.Fatalf("unfolded non-adjacent patch_file result missing path context:\n%s", unfolded)
	}
	if !strings.Contains(unfolded, "- old") || !strings.Contains(unfolded, "+ new1") {
		t.Fatalf("unfolded non-adjacent patch_file result missing synthesized diff:\n%s", unfolded)
	}
}

func TestIdenticalProviderCallIDsScopedByAgent(t *testing.T) {
	s := NewScrollback()
	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		Agent:     "worker-1",
		CallID:    "call_0",
		Tool:      "devcouncil_read_file",
		Arguments: []byte(`{"path":"one.go"}`),
	})
	s.Append(ui.Event{
		Kind:      ui.KindToolStart,
		Agent:     "worker-2",
		CallID:    "call_0",
		Tool:      "devcouncil_read_file",
		Arguments: []byte(`{"path":"two.go"}`),
	})
	s.Append(ui.Event{
		Kind:   ui.KindToolResult,
		Agent:  "worker-1",
		CallID: "call_0",
		Text:   "content of one",
	})
	s.Append(ui.Event{
		Kind:   ui.KindToolResult,
		Agent:  "worker-2",
		CallID: "call_0",
		Text:   "content of two",
	})

	e := s.Entries()
	if e[0].result != e[2] || e[2].call != e[0] {
		t.Fatalf("worker-1 call_0 paired with wrong result")
	}
	if e[1].result != e[3] || e[3].call != e[1] {
		t.Fatalf("worker-2 call_0 paired with wrong result")
	}
}

func TestRestatesScopedByAgentAndCallID(t *testing.T) {
	const reason = "manvi/.env is a protected path"

	// Another agent's policy decision with identical text must not suppress this agent's result.
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindToolStart, Agent: "worker-1", CallID: "c1", Tool: "devcouncil_write_file", Arguments: []byte(`{"path":"manvi/.env","content":"x\n"}`)})
	s.Append(ui.Event{Kind: ui.KindPolicy, Agent: "worker-2", CallID: "c2", Tool: "devcouncil_write_file", Rule: "path.protected", Severity: "hard", Text: reason})
	s.Append(ui.Event{Kind: ui.KindToolResult, Agent: "worker-1", CallID: "c1", IsError: true, Text: reason})
	if s.Entries()[2].absorbed {
		t.Fatalf("worker-2's policy decision suppressed worker-1's tool result")
	}

	// Same-agent policy decision for a different CallID must not suppress this call's result.
	s2 := NewScrollback()
	s2.Append(ui.Event{Kind: ui.KindToolStart, Agent: "worker-1", CallID: "c1", Tool: "devcouncil_write_file", Arguments: []byte(`{"path":"manvi/.env","content":"x\n"}`)})
	s2.Append(ui.Event{Kind: ui.KindPolicy, Agent: "worker-1", CallID: "other-call", Tool: "devcouncil_write_file", Rule: "path.protected", Severity: "hard", Text: reason})
	s2.Append(ui.Event{Kind: ui.KindToolResult, Agent: "worker-1", CallID: "c1", IsError: true, Text: reason})
	if s2.Entries()[2].absorbed {
		t.Fatalf("policy decision for a different CallID suppressed c1's tool result")
	}

	// Same-agent policy decision with matching CallID still suppresses the duplicate result text.
	s3 := NewScrollback()
	s3.Append(ui.Event{Kind: ui.KindToolStart, Agent: "worker-1", CallID: "c1", Tool: "devcouncil_write_file", Arguments: []byte(`{"path":"manvi/.env","content":"x\n"}`)})
	s3.Append(ui.Event{Kind: ui.KindPolicy, Agent: "worker-1", CallID: "c1", Tool: "devcouncil_write_file", Rule: "path.protected", Severity: "hard", Text: reason})
	s3.Append(ui.Event{Kind: ui.KindToolResult, Agent: "worker-1", CallID: "c1", IsError: true, Text: reason})
	if !s3.Entries()[2].absorbed {
		t.Fatalf("matching same-agent policy decision did not suppress duplicate result")
	}
}

func TestFallbackWithoutCallIDAcrossOtherAgentsAndAmbiguityGuard(t *testing.T) {
	// Single open parent call without CallID pairs across interleaved child events.
	s := NewScrollback()
	s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "devcouncil_spawn_subagents"})
	s.Append(ui.Event{Kind: ui.KindToolStart, Agent: "worker-1", Tool: "devcouncil_read_file"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Agent: "worker-1", Text: "ok"})
	s.Append(ui.Event{Kind: ui.KindToolResult, Text: "all done"})

	if s.Entries()[0].result != s.Entries()[3] {
		t.Fatalf("single open parent call without CallID failed to pair across child events")
	}
	if s.Entries()[1].result != s.Entries()[2] {
		t.Fatalf("child call without CallID failed to pair")
	}

	// Two open calls from the same agent without CallID must NOT pair even when
	// another agent's events sit between them.
	amb := NewScrollback()
	amb.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"a.go"}`)})
	amb.Append(ui.Event{Kind: ui.KindToolStart, Agent: "worker-1", Tool: "grep"})
	amb.Append(ui.Event{Kind: ui.KindToolStart, Tool: "read_file", Arguments: []byte(`{"path":"b.go"}`)})
	amb.Append(ui.Event{Kind: ui.KindToolResult, Text: "package a\n"})

	if amb.Entries()[0].result != nil || amb.Entries()[2].result != nil {
		t.Fatalf("ambiguous same-agent calls without CallID were paired despite another agent's interleaved event")
	}
}

func TestEnforceBoundsMaintainsOpenCallTables(t *testing.T) {
	s := NewScrollback()
	s.MaxEntries = 4

	// Append two open calls: call-retired will be evicted, call-kept will survive and shift index.
	s.Append(ui.Event{Kind: ui.KindToolStart, CallID: "call-retired", Tool: "devcouncil_read_file", Arguments: []byte(`{"path":"old.go"}`)})
	s.Append(ui.Event{Kind: ui.KindToolStart, CallID: "call-kept", Tool: "devcouncil_read_file", Arguments: []byte(`{"path":"kept.go"}`)})
	s.Append(ui.Event{Kind: ui.KindReasoning, Agent: "worker-1", Text: "step 1"})
	s.Append(ui.Event{Kind: ui.KindReasoning, Agent: "worker-2", Text: "step 2"})
	// This 5th entry triggers enforceBounds(drop=1), retiring call-retired (idx 0)
	// and shifting call-kept from idx 1 to idx 0.
	s.Append(ui.Event{Kind: ui.KindReasoning, Agent: "worker-3", Text: "step 3"})

	if s.Dropped() != 1 {
		t.Fatalf("Dropped() = %d, want 1", s.Dropped())
	}
	if _, exists := s.openByID[callKey{agent: "", id: "call-retired"}]; exists {
		t.Fatalf("retired call-retired leaked in openByID")
	}

	// Late result for the retired call must stay unpaired without panicking or mis-pairing.
	s.Append(ui.Event{Kind: ui.KindToolResult, CallID: "call-retired", Text: "late"})
	// Note: appending the late result triggered another drop (drop=1), retiring call-kept?
	// Let's check with MaxEntries = 6 so call-kept survives both drops.

	s2 := NewScrollback()
	s2.MaxEntries = 5
	s2.Append(ui.Event{Kind: ui.KindToolStart, CallID: "call-retired", Tool: "devcouncil_read_file", Arguments: []byte(`{"path":"old.go"}`)})
	s2.Append(ui.Event{Kind: ui.KindToolStart, CallID: "call-kept", Tool: "devcouncil_read_file", Arguments: []byte(`{"path":"kept.go"}`)})
	s2.Append(ui.Event{Kind: ui.KindReasoning, Agent: "worker-1", Text: "step 1"})
	s2.Append(ui.Event{Kind: ui.KindReasoning, Agent: "worker-2", Text: "step 2"})
	s2.Append(ui.Event{Kind: ui.KindReasoning, Agent: "worker-3", Text: "step 3"})
	// Now at 5 entries. Appending a 6th drops index 0 (call-retired) and shifts call-kept to index 0.
	s2.Append(ui.Event{Kind: ui.KindToolResult, CallID: "call-retired", Text: "late"})
	keptEntry := s2.Entries()[0]
	if keptEntry.Event.CallID != "call-kept" {
		t.Fatalf("expected call-kept at index 0 after drop, got %q", keptEntry.Event.CallID)
	}
	if keptEntry.result != nil {
		t.Fatalf("late result for call-retired mis-paired with call-kept")
	}

	// Now append the result for call-kept; it must pair cleanly with keptEntry!
	// (Note: appending this 6th entry shifts keptEntry out only if MaxEntries is exceeded,
	// so pair happens BEFORE enforceBounds retires index 0.)
	s2.Append(ui.Event{Kind: ui.KindToolResult, CallID: "call-kept", Text: "kept content"})
	last := s2.Entries()[len(s2.Entries())-1]
	if keptEntry.result != last || last.call != keptEntry {
		t.Fatalf("surviving call-kept failed to pair after enforceBounds index shift")
	}
}
