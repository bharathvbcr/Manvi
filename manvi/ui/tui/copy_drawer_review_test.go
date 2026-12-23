package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestOnlyCommandsThatRanAreTaggedExecuted(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	call := func(id, cmd string) { v.Scroll.Append(toolStartEvent("shell", id, map[string]any{"command": cmd})) }
	result := func(id string, isError bool, text string) {
		v.Scroll.Append(ui.Event{Kind: ui.KindToolResult, Tool: "shell", CallID: id, IsError: isError, Text: text})
	}
	call("ok", "echo ok")
	result("ok", false, "ok")
	call("failed", "false")
	result("failed", true, "exit code 1")
	call("refused", "rm -rf /")
	result("refused", true, "refused by policy")
	call("running", "sleep 100")

	var executed []string
	for _, item := range sessionCommandItems(v) {
		if item.Label == commandTagExecuted {
			executed = append(executed, item.Value)
		}
	}
	if want := []string{"false", "echo ok"}; !slices.Equal(executed, want) {
		t.Fatalf("executed = %q, want %q", executed, want)
	}
}

func TestTranscriptOutputIsNotOfferedAsACommand(t *testing.T) {
	for _, lang := range []string{"console", "shell-session"} {
		code := "$ ls\nmain.go\ngo.mod\n$ printf 'a\n' \\\n> | wc -l\n1\n$ cat <<EOF\nbody\nEOF\nbody\n"
		var got []string
		for _, item := range commandsFromBlocks(extractCodeBlocks("```" + lang + "\n" + code + "```")) {
			got = append(got, item.Value)
		}
		all := strings.Join(got, "\x00")
		for _, output := range []string{"main.go", "go.mod", "\x001\x00"} {
			if strings.Contains("\x00"+all+"\x00", output) {
				t.Errorf("%s: output %q offered as a command: %q", lang, output, got)
			}
		}
		if strings.Count(all, "body") != 1 || !strings.Contains(all, "wc -l") || !strings.Contains(all, "ls") {
			t.Errorf("%s: commands = %q", lang, got)
		}
	}
}

func TestDrawerAndViewerCopiesClaimNothingBeforeTheCopy(t *testing.T) {
	check := func(a *App, effects []Effect) {
		t.Helper()
		if len(effects) != 1 {
			t.Fatalf("effects = %#v", effects)
		}
		if copied, ok := effects[0].(EffectCopy); !ok || copied.Label == "" {
			t.Fatalf("effect = %#v, want a labelled copy", effects[0])
		}
		if notice, _ := a.Notice(); notice != "" {
			t.Fatalf("notice %q shown before the copy ran", notice)
		}
	}

	a, _ := newTestApp()
	a.Current().Scroll.Append(ui.Event{Kind: ui.KindText, Text: "```bash\nmake verify\n```"})
	a.openCommands(a.Current())
	check(a, a.acceptOverlay())

	for _, binding := range []string{"y", "Y"} {
		a, _ = newTestApp()
		a.overlay = FileViewOverlay(FileReadResult{Path: "a.txt", Content: "one\ntwo\n"}, 1, a.secrets)
		check(a, key(a, binding))
	}
}
