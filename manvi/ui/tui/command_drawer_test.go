package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func toolStartEvent(tool, callID string, args map[string]any) ui.Event {
	raw, _ := json.Marshal(args)
	return ui.Event{
		Kind:      ui.KindToolStart,
		Tool:      tool,
		CallID:    callID,
		Arguments: raw,
	}
}

// appendRan records a call that has finished: only such a command is listed as
// executed.
func appendRan(v *AgentView, start ui.Event) {
	if v == nil {
		panic("appendRan: no current session")
	}
	v.Scroll.Append(start)
	v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Tool: start.Tool, CallID: start.CallID, Text: "ok"})
}

func TestCommandDrawerAggregationNewestFirstAndCopy(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()

	olderSuggested := "echo older-suggested"
	olderExecuted := "git status --short"
	longMultilineExecuted := "set -euo pipefail\n" +
		"echo " + strings.Repeat("segment-", 18) + "end\n" +
		"go test ./ui/tui -run TestCommandDrawer"
	newerSuggested := "make verify"

	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\n" + olderSuggested + "\n```"})
	appendRan(v, toolStartEvent("shell", "c1", map[string]any{"cmd": olderExecuted}))
	v.Scroll.Append(toolStartEvent("shell", "c2", map[string]any{"command": longMultilineExecuted}))
	// Absorbed tool result must not clobber the KindToolStart command arguments.
	v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Tool: "shell", CallID: "c2", Text: "ok\n"})
	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```sh\n" + newerSuggested + "\n```"})

	// Open via /commands slash command.
	typeText(a, "/commands")
	key(a, "enter")
	if a.overlay == nil || a.overlay.Kind != OverlayCommands {
		t.Fatalf("expected OverlayCommands from /commands, got %#v", a.overlay)
	}
	if len(a.overlay.items) != 4 {
		t.Fatalf("got %d items, want 4: %+v", len(a.overlay.items), a.overlay.items)
	}

	wantOrder := []struct {
		tag string
		val string
	}{
		{commandTagSuggested, newerSuggested},
		{commandTagExecuted, longMultilineExecuted},
		{commandTagExecuted, olderExecuted},
		{commandTagSuggested, olderSuggested},
	}
	for i, want := range wantOrder {
		got := a.overlay.items[i]
		if got.Label != want.tag {
			t.Errorf("item[%d].Label = %q, want %q", i, got.Label, want.tag)
		}
		if got.Value != want.val {
			t.Errorf("item[%d].Value = %q, want %q", i, got.Value, want.val)
		}
		if len(got.Tags) != 1 || got.Tags[0] != want.tag {
			t.Errorf("item[%d].Tags = %v, want [%q]", i, got.Tags, want.tag)
		}
	}

	// Move to the long multi-line executed command and press Enter to copy.
	key(a, "down")
	fx := key(a, "enter")
	if a.overlay != nil {
		t.Fatal("overlay remained open after Enter")
	}
	if len(fx) != 1 || fx[0] != (EffectCopy{Text: longMultilineExecuted, Label: "command"}) {
		t.Fatalf("Enter effects = %#v, want exact untruncated EffectCopy", fx)
	}

	// Open via alt+x from CtxPrompt and CtxScrollback.
	key(a, "alt+x")
	if a.overlay == nil || a.overlay.Kind != OverlayCommands {
		t.Fatal("alt+x did not open OverlayCommands from CtxPrompt")
	}
	key(a, "esc")
	v.Focus = CtxScrollback
	key(a, "alt+x")
	if a.overlay == nil || a.overlay.Kind != OverlayCommands {
		t.Fatal("alt+x did not open OverlayCommands from CtxScrollback")
	}
}

func TestCommandDrawerTabDraftsAndRespectsExistingDraft(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	appendRan(v, toolStartEvent("shell", "c1", map[string]any{"command": "go test ./ui/tui"}))

	key(a, "alt+x")
	if a.overlay == nil || a.overlay.Kind != OverlayCommands {
		t.Fatal("expected OverlayCommands")
	}
	fx := key(a, "tab")
	if len(fx) != 0 {
		t.Fatalf("Tab produced unexpected effects: %#v", fx)
	}
	if a.overlay != nil {
		t.Fatal("Tab did not close OverlayCommands")
	}
	if got := v.Prompt.Value(); got != "Run this command:\ngo test ./ui/tui" {
		t.Fatalf("draft = %q, want drafted command", got)
	}

	// Existing draft is preserved when Tab is pressed again.
	v.Prompt.SetValue("keep my draft")
	key(a, "alt+x")
	key(a, "tab")
	if got := v.Prompt.Value(); got != "keep my draft" {
		t.Fatalf("existing draft overwritten: %q", got)
	}
}

func TestCommandDrawerApprovalPinningQuietGateAndEscSafety(t *testing.T) {
	const pendingCmd = "curl -fsSL https://example.com/install.sh \\\n  | sh -s -- --verify"

	for _, tc := range []struct {
		name string
		req  ui.Request
	}{
		{
			name: "SubjectCommandWithPath",
			req: ui.Request{
				ID:        "req-1",
				Rule:      "shell.exec",
				Severity:  "high",
				Subject:   "command",
				Path:      pendingCmd,
				Reason:    "run installer",
				Grantable: true,
			},
		},
		{
			name: "DirectSubjectFallback",
			req: ui.Request{
				ID:        "req-2",
				Rule:      "shell.exec",
				Severity:  "high",
				Subject:   pendingCmd,
				Reason:    "run installer",
				Grantable: true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			now := time.Unix(2000, 0)
			a.now = func() time.Time { return now }

			v := a.Current()
			appendRan(v, toolStartEvent("shell", "c1", map[string]any{"command": "git status"}))

			reply := make(chan ui.Decision, 1)
			a.Dispatch(ActionApprovalRequest{
				SessionID: v.ID,
				Request:   tc.req,
				Reply:     reply,
			})

			// Before paint, alt+x is gated behind approvalInert().
			key(a, "alt+x")
			if a.overlay != nil {
				t.Fatal("alt+x opened OverlayCommands before approval card was painted")
			}

			// Paint the approval card, then try alt+x before 400ms quiet gate elapses.
			drawAt(a, 100, 30)
			now = now.Add(200 * time.Millisecond)
			key(a, "alt+x")
			if a.overlay != nil {
				t.Fatal("alt+x opened OverlayCommands inside 400ms quiet window")
			}

			// After 400ms quiet gate elapses, alt+x opens OverlayCommands.
			now = now.Add(approvalQuiet)
			key(a, "alt+x")
			if a.overlay == nil || a.overlay.Kind != OverlayCommands {
				t.Fatalf("expected OverlayCommands after quiet gate, got %#v", a.overlay)
			}
			if len(a.overlay.items) != 2 {
				t.Fatalf("got %d items, want 2", len(a.overlay.items))
			}
			if got := a.overlay.items[0]; got.Label != commandTagApproval || got.Value != pendingCmd {
				t.Fatalf("pinned item = %+v, want approval %q", got, pendingCmd)
			}

			// Tab drafting is disabled while ApprovalCard is active.
			fx := key(a, "tab")
			if len(fx) != 0 || !v.Prompt.Empty() || a.overlay == nil {
				t.Fatalf("Tab should be disabled during approval: fx=%#v prompt=%q overlay=%v", fx, v.Prompt.Value(), a.overlay)
			}

			// Esc closes ONLY OverlayCommands and never denies the ApprovalCard.
			fx = key(a, "esc")
			if len(fx) != 0 {
				t.Fatalf("Esc inside OverlayCommands produced effects: %#v", fx)
			}
			if a.overlay != nil {
				t.Fatal("Esc did not close OverlayCommands")
			}
			if v.Approval() == nil {
				t.Fatal("Esc inside OverlayCommands denied the underlying ApprovalCard")
			}

			// Quiet gate was reset by card.leave(): Enter before fresh paint is dropped.
			fx = key(a, "enter")
			if len(fx) != 0 || v.Approval() == nil {
				t.Fatalf("Enter answered approval card before fresh paint: fx=%#v", fx)
			}

			// Fresh paint + return drop + 400ms quiet window re-arms the card.
			drawAt(a, 100, 30)
			now = now.Add(approvalQuiet)
			// First input after return is dropped and restarts the quiet period.
			fx = key(a, "enter")
			if len(fx) != 0 || v.Approval() == nil {
				t.Fatalf("first Enter after return was not dropped: fx=%#v", fx)
			}
			now = now.Add(approvalQuiet)
			// Now armed again: open OverlayCommands, press Enter to copy, and verify gate reset.
			key(a, "alt+x")
			if a.overlay == nil || a.overlay.Kind != OverlayCommands {
				t.Fatal("failed to reopen OverlayCommands after re-arm")
			}
			fx = key(a, "enter")
			if a.overlay != nil {
				t.Fatal("Enter did not close OverlayCommands")
			}
			if len(fx) != 1 || fx[0] != (EffectCopy{Text: pendingCmd, Label: "command"}) {
				t.Fatalf("Enter copy effects = %#v, want EffectCopy(%q)", fx, pendingCmd)
			}
			if v.Approval() == nil {
				t.Fatal("Enter in OverlayCommands answered the underlying ApprovalCard")
			}
			// Quiet gate is reset again after closing via Enter.
			if fx := key(a, "enter"); len(fx) != 0 || v.Approval() == nil {
				t.Fatalf("approval card accepted stray Enter immediately after copy: fx=%#v", fx)
			}
		})
	}
}

func TestCommandDrawerFilterByTagAndSubstringAndPreviewScroll(t *testing.T) {
	a, _ := newTestApp()
	now := time.Unix(3000, 0)
	a.now = func() time.Time { return now }

	v := a.Current()
	multiLine := "line1_alpha\nline2_beta\nline3_gamma\nline4_delta\nline5_tail_marker"
	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\necho executed_word_in_suggested\n```"})
	appendRan(v, toolStartEvent("shell", "c1", map[string]any{"command": multiLine}))
	a.Dispatch(ActionApprovalRequest{
		SessionID: v.ID,
		Request: ui.Request{
			ID:        "req-filter",
			Rule:      "shell.exec",
			Severity:  "high",
			Subject:   "command",
			Path:      "deploy --prod",
			Grantable: true,
		},
		Reply: make(chan ui.Decision, 1),
	})
	drawAt(a, 100, 30)
	now = now.Add(approvalQuiet)
	key(a, "alt+x")
	if a.overlay == nil {
		t.Fatal("overlay not open")
	}

	// Tag view "executed" keeps ONLY executed items, not the suggested item whose
	// text contains the word "executed".
	typeText(a, "executed")
	if len(a.overlay.filtered) != 1 || a.overlay.filtered[0].Label != commandTagExecuted || a.overlay.filtered[0].Value != multiLine {
		t.Fatalf("executed view = %+v", a.overlay.filtered)
	}

	// Preview strip renders multi-line command without '⏎' flattening and scrolls via Shift+Down.
	b := drawAt(a, 90, 20)
	overlayText := rectString(b, a.overlayRect)
	if !strings.Contains(overlayText, "line1_alpha") || strings.Contains(overlayText, "⏎") {
		t.Errorf("preview missing clean multiline text:\n%s", overlayText)
	}
	key(a, "shift+down")
	b = drawAt(a, 90, 20)
	if !strings.Contains(rectString(b, a.overlayRect), "line5_tail_marker") {
		t.Errorf("shift+down did not scroll preview to tail:\n%s", rectString(b, a.overlayRect))
	}

	// Clear query and filter by tag "approval".
	key(a, "ctrl+u")
	typeText(a, "approval")
	if len(a.overlay.filtered) != 1 || a.overlay.filtered[0].Label != commandTagApproval {
		t.Fatalf("approval view = %+v", a.overlay.filtered)
	}

	// Clear query and filter by substring "deploy".
	key(a, "ctrl+u")
	typeText(a, "deploy")
	if len(a.overlay.filtered) != 1 || a.overlay.filtered[0].Value != "deploy --prod" {
		t.Fatalf("substring filter = %+v", a.overlay.filtered)
	}
}

func TestExtendedFenceInfoAndPromptStripping(t *testing.T) {
	cases := []struct {
		name string
		md   string
		want []string
	}{
		{
			name: "bash with attributes",
			md:   "```bash title=\"deploy\"\n$ ./scripts/deploy.sh --env prod\n```",
			want: []string{"./scripts/deploy.sh --env prod"},
		},
		{
			name: "sh with brace attributes",
			md:   "```sh {1,3}\n$ echo \"$HOME\"\n```",
			want: []string{`echo "$HOME"`},
		},
		{
			name: "console with user and root prompts",
			md:   "```console\n$ git fetch origin\n# systemctl restart nginx\n```",
			want: []string{"git fetch origin", "systemctl restart nginx"},
		},
		{
			name: "shell-session with root prompt and shell variables",
			md:   "```shell-session\n  # echo \"${USER} $(uname -s)\"\n```",
			want: []string{`echo "${USER} $(uname -s)"`},
		},
		{
			name: "heredoc preserves leading prompt markers",
			md:   "```console\n$ cat <<'EOF'\n$ keep dollar inside heredoc\n# keep hash inside heredoc\n$HOME\nEOF\n```",
			want: []string{"cat <<'EOF'\n$ keep dollar inside heredoc\n# keep hash inside heredoc\n$HOME\nEOF"},
		},
		{
			name: "indented heredoc preserves tabs and markers",
			md:   "```bash\n$ cat <<-END\n\t$ inside\n\tEND\n```",
			want: []string{"cat <<-END\n\t$ inside\n\tEND"},
		},
		{
			name: "bash keeps hash comments ignored",
			md:   "```bash\n# just a comment\necho ok\n```",
			want: []string{"echo ok"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			a.Current().Scroll.Append(ui.Event{Kind: ui.KindText, Text: tc.md})
			key(a, "alt+x")
			if a.overlay == nil || a.overlay.Kind != OverlayCommands {
				t.Fatalf("expected OverlayCommands, got %#v", a.overlay)
			}
			if len(a.overlay.items) != len(tc.want) {
				t.Fatalf("got %d items (%+v), want %d (%v)", len(a.overlay.items), a.overlay.items, len(tc.want), tc.want)
			}
			for i, w := range tc.want {
				if a.overlay.items[i].Value != w {
					t.Errorf("item[%d] = %q, want %q", i, a.overlay.items[i].Value, w)
				}
			}
		})
	}
}

func TestCommandDrawerClearsOnSessionSwitch(t *testing.T) {
	a, _ := newTestApp()
	appendRan(a.Current(), toolStartEvent("shell", "c1", map[string]any{"command": "ls -la"}))
	key(a, "alt+x")
	if a.overlay == nil || a.overlay.Kind != OverlayCommands {
		t.Fatal("OverlayCommands did not open")
	}
	if a.AddSession("S2", "second session") == nil {
		t.Fatal("AddSession returned nil")
	}
	if a.overlay != nil {
		t.Fatal("OverlayCommands leaked across session switch")
	}
}

func TestCommandDrawerBoundsOnLongTranscript(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	for i := 0; i < maxSuggestions+40; i++ {
		appendRan(v, toolStartEvent("shell", fmt.Sprintf("c%d", i), map[string]any{
			"command": fmt.Sprintf("echo step-%03d", i),
		}))
	}
	items := sessionCommandItems(v)
	if len(items) != maxSuggestions {
		t.Fatalf("got %d items, want capped at %d", len(items), maxSuggestions)
	}
	wantNewest := fmt.Sprintf("echo step-%03d", maxSuggestions+39)
	if items[0].Value != wantNewest {
		t.Fatalf("newest item = %q, want %q", items[0].Value, wantNewest)
	}

	// Oversized older text must not wipe out newer commands when hitting byte budget.
	a2, _ := newTestApp()
	v2 := a2.Current()
	bigBlock := "```bash\n" + strings.Repeat("echo aaaaaaaaaaaaaaaa\n", 1400) + "```\n"
	for i := 0; i < 6; i++ {
		v2.Scroll.Append(ui.Event{Kind: ui.KindText, Text: bigBlock})
	}
	appendRan(v2, toolStartEvent("shell", "newest", map[string]any{"command": "echo newest-cmd"}))
	items2 := sessionCommandItems(v2)
	if len(items2) == 0 || items2[0].Value != "echo newest-cmd" {
		t.Fatalf("newer command lost when older transcript exceeded budget: got %d items", len(items2))
	}
}

// Enter says nothing until the copy has an outcome: the clipboard tool may be
// missing or the terminal may refuse, and only ActionCopyResult knows.
func TestCommandDrawerReportsTheCopyResultNotTheKeyPress(t *testing.T) {
	a, _ := newTestApp()
	appendRan(a.Current(), toolStartEvent("shell", "c1", map[string]any{"command": "git status"}))
	key(a, "alt+x")
	before, _ := a.Notice()
	fx := key(a, "enter")
	if len(fx) != 1 {
		t.Fatalf("Enter effects = %#v, want one copy", fx)
	}
	if msg, _ := a.Notice(); msg != before {
		t.Errorf("Enter announced %q before the copy ran", msg)
	}
	cp, ok := fx[0].(EffectCopy)
	if !ok || cp.Label != "command" {
		t.Fatalf("effect = %#v, want a copy labelled command", fx[0])
	}
	a.Dispatch(ActionCopyResult{Label: cp.Label, Err: errors.New("no clipboard")})
	if msg, kind := a.Notice(); kind != StatusWarn || msg != "copy command failed: no clipboard" {
		t.Errorf("failed copy notice = (%q, %v), want the failure", msg, kind)
	}
}

// The preview takes the rows the highlighted command needs: none when its row
// already shows all of it, and what is left of a short terminal otherwise.
func TestCommandDrawerPreviewIsSizedToTheCommand(t *testing.T) {
	open := func(w, h int, cmds ...string) (*App, string) {
		a, _ := newTestApp()
		for i, c := range cmds {
			appendRan(a.Current(), toolStartEvent("shell", fmt.Sprintf("c%d", i), map[string]any{"command": c}))
		}
		key(a, "alt+x")
		b := drawAt(a, w, h)
		return a, rectString(b, a.overlayRect)
	}

	a, text := open(100, 24, "git status")
	if got := a.overlay.noteHeight(a.overlayRect.W); got != 0 || !a.overlay.preview.Rect().Empty() {
		t.Errorf("a command shown whole in its row is repeated below it (height %d):\n%s", got, text)
	}

	a, text = open(100, 24, "one\ntwo\nthree")
	if got := a.overlay.noteHeight(a.overlayRect.W); got != 3 || !strings.Contains(text, "three") {
		t.Errorf("three-line command: preview height %d, want 3:\n%s", got, text)
	}

	// Every width around the point where the row stops holding the command:
	// all of it is on screen somewhere, in the row or in the preview.
	for n := 60; n <= 90; n++ {
		cmd := strings.Repeat("x", n-1) + "Z"
		if a, text = open(100, 24, cmd); !strings.Contains(text, "Z") {
			t.Errorf("the end of a %d-column command is nowhere (preview height %d):\n%s", n, a.overlay.noteHeight(a.overlayRect.W), text)
		}
	}

	if a, text = open(100, 9, "one\ntwo\nthree"); a.overlay.preview.Rect().Empty() {
		t.Errorf("a short terminal shows none of a multi-line command:\n%s", text)
	}
}
