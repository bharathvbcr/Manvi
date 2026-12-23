package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestSuggestedCommands(t *testing.T) {
	a, _ := newTestApp()
	const second = "ssh host 'cd project && echo héllo' | sort"
	const third = "ssh host \\\n  'tail -f log'"
	a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindText, Text: "```bash\n# check\nssh host date\n" + second + "\n" + third + "\n```"}})
	a.Dispatch(ActionTurnEnded{SessionID: "S1"})
	b := render.NewBuffer(86, 24)
	a.Draw(b)
	if !strings.Contains(rectString(b, b.Bounds()), "alt+r") {
		t.Error("missing suggestion hint")
	}
	key(a, "alt+r")
	if a.overlay == nil || len(a.overlay.filtered) != 3 {
		t.Fatal("want three selectable commands")
	}
	key(a, "down")
	if fx := key(a, "enter"); len(fx) != 0 || currentView(t, a).Prompt.Value() != "Run this command:\n"+second {
		t.Fatalf("draft = %q, effects %v", a.Current().Prompt.Value(), fx)
	}
	key(a, "ctrl+_")
	if !currentView(t, a).Prompt.Empty() {
		t.Fatal("undo left draft")
	}
	typeText(a, "/suggestions")
	key(a, "enter")
	if a.overlay == nil {
		t.Fatal("slash command did not open picker")
	}
	typeText(a, "tail")
	fx := key(a, "tab")
	if len(fx) != 1 || fx[0] != (EffectCopy{Text: third, Label: "command"}) {
		t.Fatalf("copy = %#v", fx)
	}
}

func TestSuggestedCommandsKeepDraft(t *testing.T) {
	a, _ := newTestApp()
	currentView(t, a).Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```sh\necho hello\n```"})
	typeText(a, "keep me")
	key(a, "alt+r")
	if a.overlay == nil {
		t.Fatal("no picker")
	}
	if fx := key(a, "enter"); len(fx) != 0 || currentView(t, a).Prompt.Value() != "keep me" {
		t.Fatal("draft overwritten or submitted")
	}
}

func TestSuggestedCommandsNarrowMouseReview(t *testing.T) {
	a, _ := newTestApp()
	const prefix = "ssh training-host 'cd project && python3 scripts/"
	const first = prefix + "mine.py --input data'"
	const second = prefix + "train.py --input data'"
	currentView(t, a).Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\n" + first + "\n" + second + "\n```"})
	key(a, "alt+r")
	b := drawAt(a, 46, 14)
	if a.overlay == nil {
		t.Fatal("picker closed")
	}
	r := a.overlay.list.Rect()
	rows := rectString(b, r)
	if !strings.Contains(rows, "mine.py") || !strings.Contains(rows, "train.py") {
		t.Errorf("rows indistinguishable\n%s", rectString(b, a.overlayRect))
	}
	click := ActionClick{X: r.X + 2, Y: r.Y + 1, Button: 1}
	a.Dispatch(click)
	if a.overlay == nil || !currentView(t, a).Prompt.Empty() {
		t.Fatal("first click should only highlight")
	}
	b = drawAt(a, 46, 14)
	if !strings.Contains(rectString(b, a.overlayRect), "ssh training-host") {
		t.Error("missing original command preview")
	}
	if fx := a.Dispatch(click); len(fx) != 0 || currentView(t, a).Prompt.Value() != "Run this command:\n"+second {
		t.Fatalf("mouse selection %q, effects %v", a.Current().Prompt.Value(), fx)
	}
}

func TestSuggestionBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"pipeline", "echo one |\n sort && echo two", []string{"echo one |\n sort && echo two"}},
		{"same line", "cd /tmp; pwd", []string{"cd /tmp; pwd"}},
		{"heredoc", "cat <<EOF\nhello\nEOF", []string{"cat <<EOF\nhello\nEOF"}},
		{"loop", "for i in a b; do\n echo $i\ndone", []string{"for i in a b; do\n echo $i\ndone"}},
		{"malformed", "echo ok\necho 'unfinished", nil},
		{"control", "echo \x1b[31m", nil},
		{"bidi", "echo \u202E", nil},
		{"comment", "# hello", nil},
		{"oversized", strings.Repeat("x", 33000), nil},
		{"too many", strings.Repeat("echo x\n", 257), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			a.Current().Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\n" + tc.body + "\n```"})
			key(a, "alt+r")
			var got []string
			if a.overlay != nil {
				for _, it := range a.overlay.items {
					got = append(got, it.Value)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d rows, want %d", len(got), len(tc.want))
			}
			for i, w := range tc.want {
				if got[i] != w {
					t.Errorf("got %q, want %q", got[i], w)
				}
			}
		})
	}
}

func TestSuggestedCommandsStayInSession(t *testing.T) {
	a, _ := newTestApp()
	currentView(t, a).Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\nmake test\n```"})
	key(a, "alt+r")
	if a.overlay == nil {
		t.Fatal("picker missing")
	}
	a.AddSession("S2", "other project")
	if a.overlay != nil {
		t.Fatal("first project's command still selected in second session")
	}
}

func TestSuggestedCommandsRevisitAndEdit(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```sh\nmake test\n```"})
	v.Scroll.Append(ui.Event{Kind: ui.KindTurnStart, Text: "new question"})
	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```python\nprint(1)\n```\n```sh\nunfinished"})
	key(a, "alt+r")
	if a.overlay != nil {
		t.Fatal("offered stale or incomplete command")
	}
	key(a, "tab")
	for i := 0; i < 3; i++ {
		key(a, "up")
	}
	key(a, "alt+r")
	if a.overlay == nil {
		t.Fatal("cannot revisit earlier reply")
	}
	key(a, "esc")
	if !v.Prompt.Empty() || a.overlay != nil {
		t.Fatal("dismissal changed draft or left picker open")
	}
	key(a, "alt+r")
	key(a, "enter")
	typeText(a, "-short")
	fx := key(a, "enter")
	if len(fx) != 1 || fx[0] != (EffectSubmit{SessionID: "S1", Text: "Run this command:\nmake test-short"}) {
		t.Fatalf("edited submission %#v", fx)
	}
}

func TestSuggestionFilterMatchesLiteralCommandText(t *testing.T) {
	a, _ := newTestApp()
	currentView(t, a).Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\nssh host 'echo training_data/pool'\nssh host 'train_dpo --input data'\n```"})
	key(a, "alt+r")
	typeText(a, "train_dpo")
	if a.overlay == nil || len(a.overlay.filtered) != 1 || a.overlay.filtered[0].Value != "ssh host 'train_dpo --input data'" {
		t.Fatal("unrelated command matched characters spread across multiple words")
	}
}

func TestStandaloneMonitoringCommand(t *testing.T) {
	const want = "ssh -o IdentitiesOnly=yes -i ~/.ssh/example.pem user@host 'cd ~/data && tail -f run.log'"
	const raw = "ssh -o IdentitiesOnly=yes \\\n  -i ~/.ssh/example.pem \\\n  user@host \\\n  'cd ~/data && tail -f run.log'"
	escaped := strings.NewReplacer("\\\n  ", strings.Repeat("\\", 3)+"\n&#x20; ", "~", "\\~").Replace(raw)
	for _, tc := range []struct{ name, body string }{
		{"plain", raw}, {"escaped Markdown", escaped}, {"CRLF", strings.ReplaceAll(raw, "\n", "\r\n")}, {"one line", want},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newTestApp()
			v := a.Current()
			v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "Existing automated monitoring:\n\n" + tc.body + "\n\nNext steps"})
			a.Dispatch(ActionTurnEnded{SessionID: v.ID})
			if !strings.Contains(bufferText(drawAt(a, 86, 24)), "alt+c") {
				t.Error("no direct copy hint")
			}
			typeText(a, "draft")
			fx := key(a, "alt+c")
			if len(fx) != 1 || fx[0] != (EffectCopy{Text: want, Label: "command"}) || v.Prompt.Value() != "draft" {
				t.Fatalf("expected exact shell command and intact draft, effects %v", fx)
			}
			v.Prompt.Clear()
			key(a, "alt+r")
			if a.overlay == nil || len(a.overlay.items) != 1 {
				t.Fatal("missing monitoring suggestion")
			}
			if fx := key(a, "enter"); len(fx) != 0 || v.Prompt.Value() != "Run this command:\n"+want {
				t.Fatalf("selection submitted or changed command: %v", fx)
			}
			ov := CopyOverlay(v)
			ov.SetFilter("run.log")
			for _, item := range ov.filtered {
				if item.Value == want {
					return
				}
			}
			t.Error("smart copy missing clean command")
		})
	}
}

func TestStandaloneCommandsDoNotGuess(t *testing.T) {
	for _, body := range []string{"ssh is a useful tool", "ssh -i key \\", "ssh user@host 'unterminated", "ssh user@host; echo extra", "ssh user@host \\\n\nNext paragraph", "ssh user@host \\\n  'cd ~/work'\nmore prose", "```text\nssh user@host\n```", "ssh user@host\x1b[31m", "ssh user@host \\\n  'multi\nline'"} {
		a, _ := newTestApp()
		currentView(t, a).Scroll.Append(ui.Event{Kind: ui.KindText, Text: body})
		if fx := key(a, "alt+c"); len(fx) != 0 || a.overlay != nil {
			t.Errorf("suggested ambiguous input %q", body)
		}
	}
}

func TestStandaloneCopyRequiresChoice(t *testing.T) {
	a, _ := newTestApp()
	currentView(t, a).Scroll.Append(ui.Event{Kind: ui.KindText, Text: "ssh admin@host 'pwd'\n\n```sh\nmake test\n```"})
	if fx := key(a, "alt+c"); len(fx) != 0 || a.overlay == nil || len(a.overlay.items) != 2 {
		t.Fatal("expected picker, no automatic copy")
	}
	key(a, "down")
	if fx := key(a, "tab"); len(fx) != 1 || fx[0] != (EffectCopy{Text: "make test", Label: "command"}) {
		t.Fatal("wrong copy order")
	}
}

func TestStandaloneSSHLabelsAndCopyMenu(t *testing.T) {
	a, _ := newTestApp()
	v := currentView(t, a)
	v.Scroll.Append(ui.Event{Kind: ui.KindText, Text: "ssh -i key user@host 'tail -f one.log'\nssh -i key user@host 'tail -f two.log'\n\n```bash\npwd\n```"})
	key(a, "alt+r")
	if a.overlay == nil || len(a.overlay.items) != 3 {
		t.Fatal("adjacent SSH commands lost")
	}
	for _, it := range a.overlay.items[:2] {
		if !strings.HasPrefix(it.Label, "ssh user@host") || !strings.Contains(it.Label, "tail -f") || !strings.Contains(it.Value, "-i key") {
			t.Fatalf("expected destination and action with complete source, got %+v", it)
		}
	}
	count := 0
	for _, it := range CopyOverlay(v).items {
		if it.Value == "pwd" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("single fenced command appears %d times", count)
	}
}
