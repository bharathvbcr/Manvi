package workflow

import (
	"encoding/json"
	"strings"
	"testing"
)

func baseScriptCapability(steps []Step) []byte {
	c := Capability{
		SchemaVersion: SchemaVersionV2,
		ID:            "script.demo",
		Revision:      "1",
		Application:   "jarvis-bank",
		Description:   "Script capability test",
		Parameters:    []Parameter{},
		Targets:       map[string]Selector{},
		Outputs:       []OutputDecl{},
		Outcomes: []OutcomeDef{
			{ID: "done", Kind: "success", Description: "Done", Outputs: []string{}},
		},
		Steps:  steps,
		Limits: DefaultLimits(),
	}
	raw, _ := json.Marshal(c)
	return raw
}

func TestCompileScriptStepsValidation(t *testing.T) {
	t.Run("valid_command_applescript_browser_and_output_flow", func(t *testing.T) {
		raw := baseScriptCapability([]Step{
			{
				ID:      "cmd",
				Kind:    "run_command",
				Effect:  "read",
				Root:    "/tmp/work",
				Command: "git status --short",
				Argv:    []string{"git", "status", "--short"},
				Output:  "git_out",
				Next:    "as",
			},
			{
				ID:         "as",
				Kind:       "run_applescript",
				Effect:     "change",
				Root:       "/tmp/work",
				Language:   "jxa",
				ScriptText: `Application("System Events").name()`,
				Next:       "br",
			},
			{
				ID:         "br",
				Kind:       "run_browser_script",
				Effect:     "read",
				Root:       "/tmp/work",
				Origin:     "https://bank.example.com",
				ScriptText: "document.title",
				Output:     "page_title",
				Next:       "ok",
			},
			{ID: "ok", Kind: "conclude", Outcome: "done"},
		})
		if _, err := Compile(raw); err != nil {
			t.Fatalf("Compile valid script capability failed: %v", err)
		}
	})

	for _, root := range []string{`C:\work`, "d:/work/repo", `C:\`, `C:\Users\RUNNER~1\Temp`, "//server/share/work", `/tmp/a\..b`, "/tmp/work "} {
		raw := baseScriptCapability([]Step{
			{ID: "s1", Kind: "run_command", Effect: "read", Root: root, Command: "echo hi", Next: "ok"},
			{ID: "ok", Kind: "conclude", Outcome: "done"},
		})
		if _, err := Compile(raw); err != nil {
			t.Errorf("absolute root %q: %v", root, err)
		}
	}

	cases := []struct {
		name    string
		step    Step
		wantErr string
	}{
		{
			name:    "missing_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Command: "echo hi", Next: "ok"},
			wantErr: "explicit root working directory is required",
		},
		{
			name:    "relative_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: "relative/dir", Command: "echo hi", Next: "ok"},
			wantErr: "root must be an absolute path",
		},
		{
			name:    "traversal_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: "/tmp/../etc", Command: "echo hi", Next: "ok"},
			wantErr: "parent directory traversal",
		},
		{
			name:    "windows_traversal_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: `C:\work\..\Windows`, Command: "echo hi", Next: "ok"},
			wantErr: "parent directory traversal",
		},
		{
			name:    "windows_parent_with_trailing_space_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: `C:\work\.. `, Command: "echo hi", Next: "ok"},
			wantErr: "names another directory",
		},
		{
			name:    "windows_share_parent_with_trailing_space_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: `//server/share/work\.. `, Command: "echo hi", Next: "ok"},
			wantErr: "names another directory",
		},
		{
			name:    "windows_share_traversal_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: `//server/share/work\..\other`, Command: "echo hi", Next: "ok"},
			wantErr: "parent directory traversal",
		},
		{
			name:    "windows_stream_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: `C:\work:stream`, Command: "echo hi", Next: "ok"},
			wantErr: "names another directory",
		},
		{
			name:    "drive_relative_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: "C:work", Command: "echo hi", Next: "ok"},
			wantErr: "root must be an absolute path",
		},
		{
			name:    "rootless_windows_root_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Effect: "read", Root: `\work`, Command: "echo hi", Next: "ok"},
			wantErr: "root must be an absolute path",
		},
		{
			name:    "missing_effect_fails_closed",
			step:    Step{ID: "s1", Kind: "run_command", Root: "/tmp/work", Command: "echo hi", Next: "ok"},
			wantErr: "explicit read or change effect",
		},
		{
			name:    "invalid_effect_fails_closed",
			step:    Step{ID: "s1", Kind: "run_applescript", Effect: "admin", Root: "/tmp/work", ScriptText: "return 1", Next: "ok"},
			wantErr: "explicit read or change effect",
		},
		{
			name:    "browser_missing_origin_fails_closed",
			step:    Step{ID: "s1", Kind: "run_browser_script", Effect: "read", Root: "/tmp/work", ScriptText: "document.title", Next: "ok"},
			wantErr: "explicit browser origin is required",
		},
		{
			name:    "browser_wildcard_origin_fails_closed",
			step:    Step{ID: "s1", Kind: "run_browser_script", Effect: "read", Root: "/tmp/work", Origin: "https://*.example.com", ScriptText: "document.title", Next: "ok"},
			wantErr: "without wildcards",
		},
		{
			name:    "applescript_invalid_language",
			step:    Step{ID: "s1", Kind: "run_applescript", Effect: "read", Root: "/tmp/work", Language: "python", ScriptText: "print(1)", Next: "ok"},
			wantErr: "unsupported language",
		},
	}

	cases = append(cases, struct {
		name    string
		step    Step
		wantErr string
	}{
		"command_and_argv_differ",
		Step{ID: "s1", Kind: "run_command", Effect: "read", Root: "/tmp/work", Command: "git status", Argv: []string{"rm", "x"}, Next: "ok"},
		"different commands",
	})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := baseScriptCapability([]Step{tc.step, {ID: "ok", Kind: "conclude", Outcome: "done"}})
			_, err := Compile(raw)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestReduceScriptApprovalAndReplay(t *testing.T) {
	raw := baseScriptCapability([]Step{
		{
			ID:      "cmd",
			Kind:    "run_command",
			Effect:  "change",
			Root:    "/tmp/work",
			Command: "git status",
			Output:  "status",
			Next:    "ok",
		},
		{ID: "ok", Kind: "conclude", Outcome: "done"},
	})
	p, err := Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	initial, err := NewState(p, "run-1", "sess-1", 1)
	if err != nil {
		t.Fatal(err)
	}

	events := []Event{}
	apply := func(s State, e Event) (State, []Command) {
		e.Sequence = s.Sequence + 1
		e.RunID = s.RunID
		e.SessionID = s.SessionID
		e.Epoch = s.Epoch
		next, cmds, err := Reduce(p, s, e, map[string]Value{})
		if err != nil {
			t.Fatalf("Reduce(%s): %v", e.Kind, err)
		}
		events = append(events, e)
		return next, cmds
	}

	s, cmds := apply(initial, Event{Kind: "start"})
	if len(cmds) != 1 || cmds[0].Kind != "check_script" {
		t.Fatalf("start commands = %+v, want check_script", cmds)
	}

	s, cmds = apply(s, Event{
		Kind:        "script_checked",
		ActionID:    cmds[0].ActionID,
		Delivery:    "needs_approval",
		Observation: Observation{ID: "decision-1", Complete: true, Actionable: true},
		Reason:      "change-effect requires approval",
	})
	if s.Phase != AwaitingApproval || len(cmds) != 1 || cmds[0].Kind != "request_approval" {
		t.Fatalf("after needs_approval: phase=%s cmds=%+v", s.Phase, cmds)
	}

	s, cmds = apply(s, Event{
		Kind:        "approve",
		ActionID:    cmds[0].ActionID,
		Observation: Observation{ID: "decision-1"},
	})
	if s.Phase != Acting || len(cmds) != 1 || cmds[0].Kind != "run_script" {
		t.Fatalf("after approve: phase=%s cmds=%+v", s.Phase, cmds)
	}

	failed, _, err := Reduce(p, s, Event{Kind: "script_failed", Delivery: "unknown", ActionID: cmds[0].ActionID, Sequence: s.Sequence + 1, RunID: s.RunID, SessionID: s.SessionID, Epoch: s.Epoch}, nil)
	if err != nil || failed.Phase != Unknown {
		t.Fatalf("a change that failed after it started: phase=%s err=%v", failed.Phase, err)
	}

	s, cmds = apply(s, Event{
		Kind:        "script_completed",
		ActionID:    cmds[0].ActionID,
		Delivery:    "sent",
		Observation: Observation{ID: "res-1", Complete: true, Value: Value{Type: "string", Text: "clean"}},
	})
	if s.Phase != Completed || s.Outputs["status"].Text != "clean" || len(cmds) != 0 {
		t.Fatalf("after script_completed: phase=%s outputs=%+v cmds=%+v", s.Phase, s.Outputs, cmds)
	}

	replayed, err := Replay(p, initial, events, map[string]Value{})
	if err != nil {
		t.Fatalf("Replay failed: %v", err)
	}
	if replayed.Phase != Completed || replayed.Outputs["status"].Text != "clean" {
		t.Fatalf("replayed state mismatch: %+v", replayed)
	}
}

func TestScriptRootMustBeAFullPathOnEitherPlatform(t *testing.T) {
	for _, root := range []string{"/tmp/work", `C:\Users\me\work`, "c:/work", `D:\`} {
		if err := validateScriptRoot(root); err != nil {
			t.Errorf("root %q was refused: %v", root, err)
		}
	}
	for _, root := range []string{
		"", "work", `C:`, `C:work`, `\work`, `1:\work`, `\\server\share`, `\\?\C:\work`,
		`C:\work\..\Windows`, `C:\work/../Windows`, "/tmp/../etc", `/tmp\..\etc`, "C:\\work\x00",
	} {
		if err := validateScriptRoot(root); err == nil {
			t.Errorf("root %q was accepted", root)
		}
	}
}
