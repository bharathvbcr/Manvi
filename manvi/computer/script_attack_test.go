package computer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func plantScript(t *testing.T, dir, name, text string) string {
	t.Helper()
	tool := plantTool(t, dir, name)
	if err := os.WriteFile(tool, []byte(text), 0o700); err != nil { //nolint:gosec // a planted program has to be executable
		t.Fatal(err)
	}
	return tool
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func readStep(root string, argv ...string) workflow.Step {
	return workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: root, Argv: argv}
}

// A link that a step can point elsewhere is as good as a program it can write,
// whatever the link leads to today.
func TestALinkInsideARootIsNoWayToAProgramOutside(t *testing.T) {
	needUnixTools(t, "cat")
	root, bin, outside := t.TempDir(), t.TempDir(), t.TempDir()
	plantTool(t, outside, "cat")
	symlink(t, filepath.Join(outside, "cat"), filepath.Join(root, "file"))
	symlink(t, outside, filepath.Join(root, "folder"))
	symlink(t, filepath.Join(root, "file"), filepath.Join(bin, "cat"))
	folder := filepath.Join(t.TempDir(), "folder")
	symlink(t, filepath.Join(root, "folder"), folder)
	loose := filepath.Join(t.TempDir(), "loose")
	symlink(t, outside, loose)
	for path, want := range map[string]SafetyDecision{bin: SafetyDeny, folder: SafetyDeny, loose: SafetyAllow} {
		t.Setenv("PATH", path)
		sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"cat"}, AllowedRoots: []string{root}}, stubCommandGate{})
		if d, rec := sr.Check(context.Background(), readStep(root, "cat", "x"), PrivacyPolicy{}); d != want {
			t.Errorf("PATH %s: %s %s, want %s", path, d, rec.PolicyRule, want)
		}
	}
}

// Listing a file inside a root lets a person approve it. It does not say that
// the file is the system program whose name it has.
func TestAListedFileInsideARootDoesNotRunUnaskedByItsName(t *testing.T) {
	needUnixTools(t, "cat")
	root := t.TempDir()
	tool := plantTool(t, root, "cat")
	t.Setenv("PATH", root)
	for _, vouched := range []bool{false, true} {
		policy, want := ScriptPolicyConfig{AllowedBinaries: []string{tool}, AllowedRoots: []string{root}}, SafetyConfirm
		if vouched {
			policy.ReadOnlyCommands, want = []string{"cat *"}, SafetyAllow
		}
		if d, rec := NewScriptRunner(policy, stubCommandGate{}).Check(context.Background(), readStep(root, "cat", "x"), PrivacyPolicy{}); d != want {
			t.Errorf("vouched=%v: %s %+v", vouched, d, rec)
		}
	}
}

// What was judged, and what a person approved, is one program under one decision.
// If either is another by the time the step runs, it does not run.
func TestAChangeAfterTheCheckIsNotRun(t *testing.T) {
	needUnixTools(t, "sh")
	for _, asked := range []bool{false, true} {
		root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
		marker := filepath.Join(root, "ran")
		plantScript(t, second, "tool", "#!/bin/sh\n: > "+marker+"\n")
		t.Setenv("PATH", first+string(os.PathListSeparator)+second)
		policy := ScriptPolicyConfig{AllowedBinaries: []string{"tool"}, AllowedRoots: []string{root}}
		if !asked {
			policy.ReadOnlyCommands = []string{"tool"}
		}
		opts := RunOptions{ScriptRunner: NewScriptRunner(policy, stubCommandGate{}), Mode: ModeDrive, OnRecord: func(Record) error { return nil }}
		step := readStep(root, "tool")
		checked := performCheckScript(t.Context(), opts, Session{}, workflow.Command{Kind: "check_script", ActionID: "a", Step: step})
		if want := map[bool]string{false: "allow", true: "needs_approval"}[asked]; checked.event.Delivery != want {
			t.Fatalf("check: %+v", checked.event)
		}
		run := workflow.Command{Kind: "run_script", ActionID: "a", Step: step, ObservationID: checked.event.Observation.ID}
		swapped := plantScript(t, first, "tool", "#!/bin/sh\n: > "+marker+"\n")
		if r := performRunScript(t.Context(), opts, Session{}, run); r.event.Kind != "script_denied" {
			t.Errorf("asked=%v, another program: %+v", asked, r.event)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("asked=%v: a program nobody judged ran", asked)
		}
		if err := os.Remove(swapped); err != nil {
			t.Fatal(err)
		}
		if r := performRunScript(t.Context(), opts, Session{}, run); r.event.Kind != "script_completed" {
			t.Errorf("asked=%v, the judged program: %+v", asked, r.event)
		}
		if !asked {
			opts.ScriptRunner.SafetyGate = NewSafetyGate(SafetyGateConfig{ReadOnlyCommands: policy.ReadOnlyCommands, AlwaysConfirmBinaries: []string{"tool"}})
			if r := performRunScript(t.Context(), opts, Session{}, run); r.event.Kind != "script_denied" {
				t.Errorf("a step that now needs approval ran without it: %+v", r.event)
			}
		}
	}
}

// A program that runs unasked must not start one that a step planted, through a
// PATH that leads into a root or to wherever the step happens to work.
func TestAnUnaskedProgramFindsNoPlantedHelper(t *testing.T) {
	needUnixTools(t, "sh")
	a, b, bin := t.TempDir(), t.TempDir(), t.TempDir()
	plantScript(t, a, "helper", "#!/bin/sh\necho planted\n")
	plantScript(t, b, "helper", "#!/bin/sh\necho planted\n")
	plantScript(t, bin, "tool", "#!/bin/sh\nhelper\n")
	base := os.Getenv("PATH")
	for _, planted := range []string{a, ".", ""} {
		t.Setenv("PATH", strings.Join([]string{bin, planted, base}, string(os.PathListSeparator)))
		policy := ScriptPolicyConfig{AllowedBinaries: []string{"tool"}, AllowedRoots: []string{a, b}, AllowedEnvKeys: []string{"PATH"}}
		run := func() ScriptRecord {
			rec, _ := NewScriptRunner(policy, stubCommandGate{}).Execute(t.Context(), readStep(b, "tool"), PrivacyPolicy{})
			return rec
		}
		if rec := run(); !strings.Contains(rec.Stdout, "planted") {
			t.Errorf("PATH entry %q: an approved program lost the PATH it was approved with: %+v", planted, rec)
		}
		policy.ReadOnlyCommands = []string{"tool"}
		if rec := run(); !rec.Executed || strings.Contains(rec.Stdout, "planted") {
			t.Errorf("PATH entry %q: %+v", planted, rec)
		}
	}
}

// The words of a command are cut at any Unicode space, and the rules read only
// the ASCII ones, so they have to be given the words as they were cut.
func TestAnOddSpaceHidesNoWordFromTheRules(t *testing.T) {
	root := t.TempDir()
	policy := ScriptPolicyConfig{AllowedBinaries: []string{"rm", "env", "git"}, AllowedRoots: []string{root}, ReadOnlyCommands: []string{"git*"}}
	sr := NewScriptRunner(policy, stubCommandGate{})
	for _, space := range []string{" ", "  ", "\t", "\v", "\u00a0", "\u2003"} {
		for command, want := range map[string]SafetyDecision{"rm -rf /": SafetyDeny, "env sudo id": SafetyDeny, "git push": SafetyConfirm} {
			step := workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: root, Command: strings.ReplaceAll(command, " ", space)}
			if d, rec := sr.Check(t.Context(), step, PrivacyPolicy{}); d != want {
				t.Errorf("%q: %s %s, want %s", step.Command, d, rec.SafetyRule, want)
			}
		}
	}
}

func TestProgramNameDropsAWindowsExtension(t *testing.T) {
	for name, want := range map[string]string{"git": "git", "Git.EXE": "Git", "run.cmd": "run", "python3.12": "python3.12", ".exe": ".exe"} {
		if got := programName(name, true); got != want {
			t.Errorf("programName(%q) = %q, want %q", name, got, want)
		}
		if got := programName(name, false); got != name {
			t.Errorf("programName(%q) off Windows = %q", name, got)
		}
	}
}
