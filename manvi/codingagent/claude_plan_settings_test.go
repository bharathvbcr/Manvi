package codingagent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// claudeSettingsFlags starts a managed Claude stand-in in mode, with extra added
// to the launch line, and returns the value of every --settings it was given.
func claudeSettingsFlags(t *testing.T, mode string, extra ...string) []map[string]any {
	t.Helper()
	argsOut := filepath.Join(t.TempDir(), "claude-args.json")
	t.Setenv("CLAUDE_ARGS_CAPTURE_OUT", argsOut)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	s, err := startClaude(t.Context(), Options{Program: bin, Cwd: checkoutRoot(t), Mode: mode}, func(mode, session string) []string {
		args := append([]string{"-test.run=^TestClaudeMcpArgsChild$", "--", "claude-args-fixture"}, claudeArgs(mode, session)...)
		return append(args, extra...)
	})
	if err != nil {
		t.Fatalf("startClaude: %v", err)
	}
	defer func() { _, _ = s.Close() }()
	<-s.Done()
	raw, err := os.ReadFile(argsOut) //nolint:gosec // G304: reads path created by this test
	if err != nil {
		t.Fatalf("read captured args: %v", err)
	}
	var argv []string
	if err := json.Unmarshal(raw, &argv); err != nil {
		t.Fatalf("decode captured argv (%q): %v", raw, err)
	}
	var out []map[string]any
	for i, arg := range argv {
		value, ok := strings.CutPrefix(arg, "--settings=")
		if arg == "--settings" && i+1 < len(argv) {
			value, ok = argv[i+1], true
		}
		if !ok {
			continue
		}
		var settings map[string]any
		if err := json.Unmarshal([]byte(value), &settings); err != nil {
			t.Fatalf("--settings %q: %v", value, err)
		}
		out = append(out, settings)
	}
	return out
}

// A plan-mode run is started so that Claude's classifier does not approve shell
// commands for it, and what --settings already said is kept.
func TestClaudePlanModeTurnsOffAutoReview(t *testing.T) {
	off := func(t *testing.T, flags []map[string]any) map[string]any {
		t.Helper()
		if len(flags) != 1 {
			t.Fatalf("%d --settings flags, want 1: %v", len(flags), flags)
		}
		if v, ok := flags[0]["useAutoModeDuringPlan"]; !ok || v != false {
			t.Fatalf("useAutoModeDuringPlan is not false in %v", flags[0])
		}
		return flags[0]
	}
	t.Run("uncontained", func(t *testing.T) {
		off(t, claudeSettingsFlags(t, "inspect"))
	})
	t.Run("beside the sandbox settings", func(t *testing.T) {
		t.Setenv("MANVI_CLAUDE_SANDBOX", "1")
		settings := off(t, claudeSettingsFlags(t, "inspect"))
		sandbox, ok := settings["sandbox"].(map[string]any)
		if !ok || sandbox["enabled"] != true {
			t.Fatalf("the sandbox entry was lost: %v", settings)
		}
	})
	file := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(file, []byte(`{"kept":"yes","useAutoModeDuringPlan":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, extra := range map[string][]string{
		"into an inline value": {"--settings", `{"kept":"yes"}`},
		"into a joined value":  {`--settings={"kept":"yes"}`},
		"into a value's file":  {"--settings", file},
	} {
		t.Run(name, func(t *testing.T) {
			if got := off(t, claudeSettingsFlags(t, "inspect", extra...)); got["kept"] != "yes" {
				t.Fatalf("the given setting was lost: %v", got)
			}
		})
	}
	t.Run("not outside plan mode", func(t *testing.T) {
		if flags := claudeSettingsFlags(t, "ask"); slices.ContainsFunc(flags, func(s map[string]any) bool {
			_, ok := s["useAutoModeDuringPlan"]
			return ok
		}) {
			t.Fatalf("ask mode was given the key: %v", flags)
		}
	})
}

// A --settings value that cannot be merged stops the start: a second flag might
// replace it.
func TestClaudePlanModeRefusesUnreadableSettings(t *testing.T) {
	for _, value := range []string{"missing.json", "{not json", "null"} {
		if got, err := claudePromptInPlan([]string{"--settings", value}, t.TempDir()); err == nil {
			t.Errorf("--settings %q was accepted as %v", value, got)
		}
	}
}
