package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func renderAllRows(s *Scrollback, th Theme, width int) []string {
	rows := s.rows(th, width)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.line.Text())
	}
	return out
}

func TestEditDiffWithImpactAndReuseNotes(t *testing.T) {
	th := unicodeDark()

	t.Run("patch_file with navigator impact note", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{
			Kind:      ui.KindToolStart,
			Tool:      "devcouncil_patch_file",
			Arguments: []byte(`{"path":"ui/reader.go","target_content":"oldVal := 1\n","replacement_content":"newVal := 2\n"}`),
		})
		s.Append(ui.Event{
			Kind: ui.KindToolResult,
			Text: "patched ui/reader.go (12 bytes)\nimpact: 2 callers in ui/tui/entry.go",
		})

		// Folded row still displays the line count indicator for the extra impact note.
		folded := renderAllRows(s, th, 100)
		if len(folded) != 1 {
			t.Fatalf("folded row count = %d, want 1: %q", len(folded), folded)
		}
		wantFolded := th.Glyphs().Bullet + "  Edited ui/reader.go  +1  -1  · 2 lines"
		if got := strings.TrimSpace(folded[0]); got != wantFolded {
			t.Fatalf("folded row = %q, want %q", got, wantFolded)
		}

		// Unfolding renders the synthesized diff above the raw confirmation and impact line.
		s.selected = 1
		if !s.ToggleFold() {
			t.Fatal("ToggleFold returned false for patch_file result")
		}
		unfolded := strings.Join(renderAllRows(s, th, 100), "\n")
		if strings.Contains(unfolded, "diff ui/reader.go") {
			t.Fatalf("unfolded transcript should not repeat diff header:\n%s", unfolded)
		}
		headIdx := strings.Index(unfolded, "Edited ui/reader.go  +1  -1")
		oldIdx := strings.Index(unfolded, "- oldVal := 1")
		newIdx := strings.Index(unfolded, "+ newVal := 2")
		confirmIdx := strings.Index(unfolded, "patched ui/reader.go (12 bytes)")
		impactIdx := strings.Index(unfolded, "impact: 2 callers in ui/tui/entry.go")
		if headIdx < 0 || oldIdx < 0 || newIdx < 0 || confirmIdx < 0 || impactIdx < 0 {
			t.Fatalf("missing expected diff or note content in unfolded output:\n%s", unfolded)
		}
		if !(headIdx < oldIdx && oldIdx < newIdx && newIdx < confirmIdx && confirmIdx < impactIdx) {
			t.Fatalf("diff must appear above raw confirmation and impact note:\n%s", unfolded)
		}
	})

	t.Run("write_file with impact and reuse notes", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{
			Kind:      ui.KindToolStart,
			Tool:      "devcouncil_write_file",
			Arguments: []byte(`{"path":"ui/helper.go","content":"package ui\n\nfunc Helper() {}\n"}`),
		})
		s.Append(ui.Event{
			Kind: ui.KindToolResult,
			Text: "wrote ui/helper.go (29 bytes)\nimpact: new file\nreuse: similar helper exists in ui/util.go",
		})

		folded := renderAllRows(s, th, 100)
		wantFolded := th.Glyphs().Bullet + "  Wrote ui/helper.go  +3  · 3 lines"
		if got := strings.TrimSpace(folded[0]); got != wantFolded {
			t.Fatalf("folded row = %q, want %q", got, wantFolded)
		}

		s.selected = 1
		if !s.ToggleFold() {
			t.Fatal("ToggleFold returned false for write_file result")
		}
		unfolded := strings.Join(renderAllRows(s, th, 100), "\n")
		if strings.Contains(unfolded, "diff ui/helper.go") {
			t.Fatalf("unfolded transcript should not repeat diff header:\n%s", unfolded)
		}
		headIdx := strings.Index(unfolded, "Wrote ui/helper.go  +3")
		addIdx := strings.Index(unfolded, "+ func Helper() {}")
		wroteIdx := strings.Index(unfolded, "wrote ui/helper.go (29 bytes)")
		reuseIdx := strings.Index(unfolded, "reuse: similar helper exists in ui/util.go")
		if headIdx < 0 || addIdx < 0 || wroteIdx < 0 || reuseIdx < 0 {
			t.Fatalf("missing expected diff or reuse note in unfolded output:\n%s", unfolded)
		}
		if !(headIdx < addIdx && addIdx < wroteIdx && wroteIdx < reuseIdx) {
			t.Fatalf("diff must appear above raw tool text and reuse note:\n%s", unfolded)
		}
	})
}

func TestEditDiffUnderInterveningDecisionsVisibleResult(t *testing.T) {
	th := unicodeDark()

	decisions := []struct {
		name    string
		between []ui.Event
	}{
		{
			name: "KindPolicy",
			between: []ui.Event{
				{Kind: ui.KindPolicy, Rule: "scope.unplanned", Severity: "soft", Text: "outside the plan"},
			},
		},
		{
			name: "KindApproval",
			between: []ui.Event{
				{Kind: ui.KindApproval, Rule: "path.protected", Path: "a.go", Text: "approve edit"},
			},
		},
		{
			name: "KindApprovalDone",
			between: []ui.Event{
				{Kind: ui.KindApproval, Rule: "path.protected", Path: "a.go", Text: "approve edit"},
				{Kind: ui.KindApprovalDone, Text: "approved once"},
			},
		},
	}

	for _, tc := range decisions {
		t.Run("qualified result after "+tc.name, func(t *testing.T) {
			s := NewScrollback()
			s.Append(ui.Event{
				Kind:      ui.KindToolStart,
				Tool:      "devcouncil_patch_file",
				Arguments: []byte(`{"path":"a.go","target_content":"before\n","replacement_content":"after\n"}`),
			})
			for _, ev := range tc.between {
				s.Append(ev)
			}
			s.Append(ui.Event{
				Kind:      ui.KindToolResult,
				Text:      "patched a.go (6 bytes)",
				GrantID:   "G-7",
				GrantedBy: "human",
				Rule:      "path.protected",
			})

			callEntry := s.entries[0]
			resIdx := len(s.entries) - 1
			resEntry := s.entries[resIdx]

			if callEntry.Foldable {
				t.Fatal("KindToolStart should stay non-foldable when result is not absorbed")
			}
			if resEntry.absorbed {
				t.Fatal("qualified KindToolResult must not be absorbed")
			}
			if resEntry.call != callEntry || !resEntry.under {
				t.Fatalf("expected resEntry.call == callEntry and resEntry.under == true, got call=%v under=%v", resEntry.call != nil, resEntry.under)
			}

			s.selected = resIdx
			if !s.ToggleFold() {
				t.Fatal("ToggleFold returned false for visible qualified result")
			}
			all := strings.Join(renderAllRows(s, th, 100), "\n")
			if strings.Count(all, "Edited a.go") != 1 {
				t.Fatalf("call header was duplicated in transcript:\n%s", all)
			}
			if strings.Contains(all, "diff a.go") {
				t.Fatalf("unfolded transcript should not repeat diff header:\n%s", all)
			}
			for _, want := range []string{"- before", "+ after", "patched a.go (6 bytes)", "G-7"} {
				if !strings.Contains(all, want) {
					t.Fatalf("missing %q in unfolded transcript:\n%s", want, all)
				}
			}
		})

		t.Run("multiline impact result after "+tc.name, func(t *testing.T) {
			s := NewScrollback()
			s.Append(ui.Event{
				Kind:      ui.KindToolStart,
				Tool:      "devcouncil_write_file",
				Arguments: []byte(`{"path":"b.go","content":"package b\n"}`),
			})
			for _, ev := range tc.between {
				s.Append(ev)
			}
			s.Append(ui.Event{
				Kind: ui.KindToolResult,
				Text: "wrote b.go (10 bytes)\nimpact: 1 caller in main.go",
			})

			callEntry := s.entries[0]
			resIdx := len(s.entries) - 1
			resEntry := s.entries[resIdx]

			if callEntry.Foldable {
				t.Fatal("KindToolStart should stay non-foldable when multiline result is visible")
			}
			if resEntry.absorbed {
				t.Fatal("multiline KindToolResult with impact note must not be absorbed")
			}
			if resEntry.call != callEntry || !resEntry.under {
				t.Fatalf("expected call link and under flag on multiline result")
			}

			s.selected = resIdx
			if !s.ToggleFold() {
				t.Fatal("ToggleFold returned false for multiline result")
			}
			all := strings.Join(renderAllRows(s, th, 100), "\n")
			if strings.Count(all, "Wrote b.go") != 1 {
				t.Fatalf("call header was duplicated in transcript:\n%s", all)
			}
			if strings.Contains(all, "diff b.go") {
				t.Fatalf("unfolded transcript should not repeat diff header:\n%s", all)
			}
			for _, want := range []string{"+ package b", "wrote b.go (10 bytes)", "impact: 1 caller in main.go"} {
				if !strings.Contains(all, want) {
					t.Fatalf("missing %q in unfolded transcript:\n%s", want, all)
				}
			}
		})
	}
}

func TestEditDiffUnderInterveningDecisionsAbsorbedResult(t *testing.T) {
	th := unicodeDark()

	cases := []struct {
		name    string
		between []ui.Event
		tool    string
		args    string
		result  string
		header  string
		diffHit string
	}{
		{
			name:    "patch_file after KindPolicy",
			between: []ui.Event{{Kind: ui.KindPolicy, Rule: "scope.unplanned", Severity: "soft", Text: "outside the plan"}},
			tool:    "devcouncil_patch_file",
			args:    `{"path":"a.go","target_content":"old\n","replacement_content":"new\n"}`,
			result:  "patched a.go (4 bytes)",
			header:  "Edited a.go  +1  -1",
			diffHit: "+ new",
		},
		{
			name: "write_file after KindApproval and KindApprovalDone",
			between: []ui.Event{
				{Kind: ui.KindApproval, Rule: "path.protected", Path: "b.go", Text: "approve write"},
				{Kind: ui.KindApprovalDone, Text: "approved once"},
			},
			tool:    "devcouncil_write_file",
			args:    `{"path":"b.go","content":"package b\nvar k = 1\n"}`,
			result:  "wrote b.go (20 bytes)",
			header:  "Wrote b.go  +2",
			diffHit: "+ var k = 1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewScrollback()
			s.Append(ui.Event{Kind: ui.KindToolStart, Tool: tc.tool, Arguments: []byte(tc.args)})
			for _, ev := range tc.between {
				s.Append(ev)
			}
			s.Append(ui.Event{Kind: ui.KindToolResult, Text: tc.result})

			callEntry := s.entries[0]
			resEntry := s.entries[len(s.entries)-1]
			if !resEntry.absorbed {
				t.Fatal("confirming result under decision should be absorbed")
			}
			if !callEntry.Foldable || !callEntry.Folded {
				t.Fatalf("paired KindToolStart should be Foldable=true Folded=true, got Foldable=%v Folded=%v", callEntry.Foldable, callEntry.Folded)
			}

			// Folded transcript retains compact single-row call header.
			folded := renderAllRows(s, th, 100)
			if got := strings.TrimSpace(folded[0]); got != th.Glyphs().Bullet+"  "+tc.header {
				t.Fatalf("folded call row = %q, want %q", got, th.Glyphs().Bullet+"  "+tc.header)
			}
			if strings.Contains(strings.Join(folded, "\n"), "─ diff ") {
				t.Fatalf("folded KindToolStart should not show diff:\n%s", strings.Join(folded, "\n"))
			}

			// Unfolding KindToolStart displays the inline diff.
			s.selected = 0
			if !s.ToggleFold() {
				t.Fatal("ToggleFold returned false on foldable KindToolStart")
			}
			unfolded := strings.Join(renderAllRows(s, th, 100), "\n")
			if strings.Contains(unfolded, "─ diff ") {
				t.Fatalf("unfolded KindToolStart should not repeat diff header:\n%s", unfolded)
			}
			for _, want := range []string{tc.header, th.Glyphs().VBar + " ", tc.diffHit} {
				if !strings.Contains(unfolded, want) {
					t.Fatalf("unfolded KindToolStart missing %q:\n%s", want, unfolded)
				}
			}
		})
	}
}

func TestToolStartRemainsNonFoldableWhenExpected(t *testing.T) {
	t.Run("failed edit with absorbed refusal", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{
			Kind:      ui.KindToolStart,
			Tool:      "devcouncil_write_file",
			Arguments: []byte(`{"path":"manvi/.env","content":"SECRET=1\n"}`),
		})
		s.Append(ui.Event{
			Kind:     ui.KindPolicy,
			Rule:     "path.protected",
			Severity: "hard",
			Text:     "manvi/.env is protected",
		})
		s.Append(ui.Event{
			Kind:    ui.KindToolResult,
			IsError: true,
			Text:    "manvi/.env is protected",
		})
		if s.entries[0].Foldable {
			t.Fatal("failed file edit KindToolStart must remain non-foldable")
		}
	})

	t.Run("non-edit tool with absorbed policy restatement", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{
			Kind:      ui.KindToolStart,
			Tool:      "devcouncil_exec_command",
			Arguments: []byte(`{"path":"old.go","command":"rm old.go"}`),
		})
		s.Append(ui.Event{
			Kind:     ui.KindPolicy,
			Rule:     "scope.unplanned",
			Severity: "soft",
			Text:     "outside the plan",
		})
		s.Append(ui.Event{
			Kind: ui.KindToolResult,
			Text: "deleted old.go",
		})
		// delete_file is itself a diffable edit since the unified diff contract
		// (it folds and shows a D-badged diff), so the non-edit example is a
		// command, which has no diff to reveal.
		if s.entries[0].Foldable {
			t.Fatal("exec_command KindToolStart (non-diffable) must remain non-foldable")
		}
	})

	t.Run("direct edit without intervening decision", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{
			Kind:      ui.KindToolStart,
			Tool:      "devcouncil_patch_file",
			Arguments: []byte(`{"path":"a.go","target_content":"x\n","replacement_content":"y\n"}`),
		})
		s.Append(ui.Event{Kind: ui.KindToolResult, Text: "patched a.go (2 bytes)"})
		if !s.entries[0].absorbed || s.entries[0].Foldable {
			t.Fatalf("direct edit KindToolStart should be absorbed and non-foldable, got absorbed=%v foldable=%v", s.entries[0].absorbed, s.entries[0].Foldable)
		}
	})
}

func TestWorkCapsuleAndSlashCommandWithUnderAndCall(t *testing.T) {
	t.Run("work capsule does not double-count result under decision", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{
			Kind:      ui.KindToolStart,
			Tool:      "devcouncil_patch_file",
			Arguments: []byte(`{"path":"a.go","target_content":"x\n","replacement_content":"y\n"}`),
		})
		s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "scope.unplanned", Severity: "soft", Text: "outside plan"})
		s.Append(ui.Event{
			Kind:      ui.KindToolResult,
			Text:      "patched a.go (2 bytes)",
			GrantID:   "G-1",
			GrantedBy: "human",
		})

		cap := buildWorkCapsule(s.entries, 0, len(s.entries))
		if cap.edits != 1 || cap.other != 0 {
			t.Fatalf("capsule counts = edits:%d other:%d, want edits:1 other:0", cap.edits, cap.other)
		}
	})

	t.Run("slash command result under decision stays recognized as slash command", func(t *testing.T) {
		s := NewScrollback()
		s.Append(ui.Event{Kind: ui.KindToolStart, Tool: "/doctor"})
		s.Append(ui.Event{Kind: ui.KindPolicy, Rule: "audit.note", Severity: "soft", Text: "logged"})
		s.Append(ui.Event{Kind: ui.KindToolResult, Text: "all checks passed\nline 2"})

		res := s.entries[2]
		if res.call != s.entries[0] || !res.under {
			t.Fatalf("expected slash result linked to call with under=true")
		}
		if !isSlashCommand(res) {
			t.Fatal("isSlashCommand(res) = false, want true")
		}
		if res.Folded {
			t.Fatal("slash command result should open unfolded")
		}
		if workEntry(res) {
			t.Fatal("slash command result must not be grouped into a work capsule")
		}
	})
}

func TestResumedSessionReplayRendersEditDiffs(t *testing.T) {
	th := unicodeDark()

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return b
	}

	logEvents := []session.Event{
		{
			Type: session.ToolCall,
			Data: mustJSON(session.ToolCallData{
				Name:      "devcouncil_patch_file",
				Arguments: json.RawMessage(`{"path":"a.go","target_content":"old1\n","replacement_content":"new1\n"}`),
			}),
		},
		{
			Type: session.PolicyQualified,
			Data: mustJSON(session.QualificationData{
				Rule:     "scope.unplanned",
				Severity: "soft",
				Reason:   "outside plan",
				Tool:     "devcouncil_patch_file",
				Demoted:  "posture=dev",
			}),
		},
		{
			Type: session.ToolResult,
			Data: mustJSON(session.ToolResultData{
				Text: "patched a.go (5 bytes)",
			}),
		},
		{
			Type: session.ToolCall,
			Data: mustJSON(session.ToolCallData{
				Name:      "devcouncil_write_file",
				Arguments: json.RawMessage(`{"path":"b.go","content":"package b\n"}`),
			}),
		},
		{
			Type: session.ToolResult,
			Data: mustJSON(session.ToolResultData{
				Text: "wrote b.go (10 bytes)\nimpact: 0 callers",
			}),
		},
	}

	s := NewScrollback()
	for _, se := range logEvents {
		for _, ev := range ui.Project(se) {
			s.Append(ev)
		}
	}

	// First edit: confirming result absorbed behind PolicyQualified -> KindToolStart (index 0) is foldable.
	if !s.entries[0].Foldable || !s.entries[0].Folded {
		t.Fatalf("replayed KindToolStart should be foldable & folded, got foldable=%v folded=%v", s.entries[0].Foldable, s.entries[0].Folded)
	}
	s.selected = 0
	s.ToggleFold()

	// Second edit: multi-line result with impact note -> KindToolResult (index 4) unfolds with diff.
	s.selected = 4
	s.ToggleFold()

	all := strings.Join(renderAllRows(s, th, 100), "\n")
	if strings.Contains(all, "diff a.go") || strings.Contains(all, "diff b.go") {
		t.Fatalf("replayed transcript should not repeat diff headers:\n%s", all)
	}
	for _, want := range []string{
		"Edited a.go", "- old1", "+ new1",
		"Wrote b.go", "+ package b", "impact: 0 callers",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("replayed transcript missing %q:\n%s", want, all)
		}
	}
}
