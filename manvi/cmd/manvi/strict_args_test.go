package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

// TestStrictSubcommandArgValidationRejectsUnknownFlagsAndExtraArgs verifies
// that all ten affected subcommands fail fast with exit status 1, emit nothing
// to stdout, name the offending token and help hint on stderr, and do not
// scaffold .devcouncil or mutate .gitignore.
func TestStrictSubcommandArgValidationRejectsUnknownFlagsAndExtraArgs(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantToken string
		wantHelp  string
	}{
		// Five no-arg commands in commands.go
		{name: "doctor --json", args: []string{"doctor", "--json"}, wantToken: "--json", wantHelp: "manvi doctor --help"},
		{name: "doctor --bogus", args: []string{"doctor", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi doctor --help"},
		{name: "doctor extra", args: []string{"doctor", "extra"}, wantToken: "extra", wantHelp: "manvi doctor --help"},
		{name: "doctor -- --json", args: []string{"doctor", "--", "--json"}, wantToken: "--json", wantHelp: "manvi doctor --help"},

		{name: "gusset-check --json", args: []string{"gusset-check", "--json"}, wantToken: "--json", wantHelp: "manvi gusset-check --help"},
		{name: "gusset-check --bogus", args: []string{"gusset-check", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi gusset-check --help"},
		{name: "gusset-check extra", args: []string{"gusset-check", "extra"}, wantToken: "extra", wantHelp: "manvi gusset-check --help"},

		{name: "providers --json", args: []string{"providers", "--json"}, wantToken: "--json", wantHelp: "manvi providers --help"},
		{name: "providers --bogus", args: []string{"providers", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi providers --help"},
		{name: "providers extra", args: []string{"providers", "extra"}, wantToken: "extra", wantHelp: "manvi providers --help"},

		{name: "agents --json", args: []string{"agents", "--json"}, wantToken: "--json", wantHelp: "manvi agents --help"},
		{name: "agents --bogus", args: []string{"agents", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi agents --help"},
		{name: "agents extra", args: []string{"agents", "extra"}, wantToken: "extra", wantHelp: "manvi agents --help"},

		{name: "tiers --json", args: []string{"tiers", "--json"}, wantToken: "--json", wantHelp: "manvi tiers --help"},
		{name: "tiers --bogus", args: []string{"tiers", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi tiers --help"},
		{name: "tiers extra", args: []string{"tiers", "extra"}, wantToken: "extra", wantHelp: "manvi tiers --help"},

		// watch accepts only --json
		{name: "watch --bogus", args: []string{"watch", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi watch --help"},
		{name: "watch --json --verbose", args: []string{"watch", "--json", "--verbose"}, wantToken: "--verbose", wantHelp: "manvi watch --help"},
		{name: "watch extra", args: []string{"watch", "extra"}, wantToken: "extra", wantHelp: "manvi watch --help"},
		{name: "watch -- --json", args: []string{"watch", "--", "--json"}, wantToken: "--json", wantHelp: "manvi watch --help"},

		// flags listing accepts only --all
		{name: "flags --json", args: []string{"flags", "--json"}, wantToken: "--json", wantHelp: "manvi flags --help"},
		{name: "flags --bogus", args: []string{"flags", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi flags --help"},
		{name: "flags --all --json", args: []string{"flags", "--all", "--json"}, wantToken: "--json", wantHelp: "manvi flags --help"},
		{name: "flags extra", args: []string{"flags", "extra"}, wantToken: "extra", wantHelp: "manvi flags --help"},

		// map rejects extra flags or positional tokens after build/rebuild/status
		{name: "map --json", args: []string{"map", "--json"}, wantToken: "--json", wantHelp: "manvi map --help"},
		{name: "map --bogus", args: []string{"map", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi map --help"},
		{name: "map status --json", args: []string{"map", "status", "--json"}, wantToken: "--json", wantHelp: "manvi map --help"},
		{name: "map build --json", args: []string{"map", "build", "--json"}, wantToken: "--json", wantHelp: "manvi map --help"},
		{name: "map rebuild --bogus", args: []string{"map", "rebuild", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi map --help"},
		{name: "map status extra", args: []string{"map", "status", "extra"}, wantToken: "extra", wantHelp: "manvi map --help"},
		{name: "map build extra", args: []string{"map", "build", "extra"}, wantToken: "extra", wantHelp: "manvi map --help"},

		// lease
		{name: "lease --json", args: []string{"lease", "--json"}, wantToken: "--json", wantHelp: "manvi lease --help"},
		{name: "lease --bogus", args: []string{"lease", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi lease --help"},
		{name: "lease list --json", args: []string{"lease", "list", "--json"}, wantToken: "--json", wantHelp: "manvi lease --help"},
		{name: "lease list extra", args: []string{"lease", "list", "extra"}, wantToken: "extra", wantHelp: "manvi lease --help"},
		{name: "lease release --json", args: []string{"lease", "release", "T-1", "tok", "--json"}, wantToken: "--json", wantHelp: "manvi lease --help"},
		{name: "lease release --bogus", args: []string{"lease", "release", "--bogus", "T-1", "tok"}, wantToken: "--bogus", wantHelp: "manvi lease --help"},
		{name: "lease release extra", args: []string{"lease", "release", "T-1", "tok", "extra"}, wantToken: "extra", wantHelp: "manvi lease --help"},
		{name: "lease acquire --json", args: []string{"lease", "acquire", "T-1", "agent", "--json"}, wantToken: "--json", wantHelp: "manvi lease --help"},
		{name: "lease acquire --bogus", args: []string{"lease", "acquire", "--bogus", "T-1", "agent"}, wantToken: "--bogus", wantHelp: "manvi lease --help"},
		{name: "lease acquire extra", args: []string{"lease", "acquire", "T-1", "agent", "extra"}, wantToken: "extra", wantHelp: "manvi lease --help"},
		{name: "lease acquire missing ttl value", args: []string{"lease", "acquire", "T-1", "agent", "--ttl"}, wantToken: "--ttl", wantHelp: "manvi lease --help"},

		// probe
		{name: "probe --json", args: []string{"probe", "--json"}, wantToken: "--json", wantHelp: "manvi probe --help"},
		{name: "probe --bogus", args: []string{"probe", "--bogus"}, wantToken: "--bogus", wantHelp: "manvi probe --help"},
		{name: "probe anthropic --json", args: []string{"probe", "anthropic", "--json"}, wantToken: "--json", wantHelp: "manvi probe --help"},
		{name: "probe anthropic --modle foo", args: []string{"probe", "anthropic", "--modle", "claude-3-5-sonnet"}, wantToken: "--modle", wantHelp: "manvi probe --help"},
		{name: "probe anthropic --model missing val", args: []string{"probe", "anthropic", "--model"}, wantToken: "--model", wantHelp: "manvi probe --help"},
		{name: "probe anthropic --effort missing val", args: []string{"probe", "anthropic", "--effort"}, wantToken: "--effort", wantHelp: "manvi probe --help"},
		{name: "probe anthropic --model= empty", args: []string{"probe", "anthropic", "--model="}, wantToken: "--model", wantHelp: "manvi probe --help"},
		{name: "probe anthropic extra", args: []string{"probe", "anthropic", "extra"}, wantToken: "extra", wantHelp: "manvi probe --help"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := gitWorkTree(t)
			t.Chdir(root)
			before := readGitignore(t, root)

			var out, notes bytes.Buffer
			code := exitStatus(&out, &notes, tc.args)
			if code != 1 {
				t.Fatalf("manvi %s exited %d, want 1\nstdout:\n%s\nstderr:\n%s",
					strings.Join(tc.args, " "), code, out.String(), notes.String())
			}
			if out.Len() != 0 {
				t.Errorf("manvi %s wrote unexpected stdout:\n%s", strings.Join(tc.args, " "), out.String())
			}
			stderr := notes.String()
			if !strings.Contains(stderr, tc.wantToken) {
				t.Errorf("manvi %s stderr = %q, want offending token %q", strings.Join(tc.args, " "), stderr, tc.wantToken)
			}
			if !strings.Contains(stderr, tc.wantHelp) {
				t.Errorf("manvi %s stderr = %q, want help hint %q", strings.Join(tc.args, " "), stderr, tc.wantHelp)
			}
			if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
				t.Errorf("manvi %s created .devcouncil on invalid arguments", strings.Join(tc.args, " "))
			}
			if after := readGitignore(t, root); !bytes.Equal(before, after) {
				t.Errorf("manvi %s modified .gitignore on invalid arguments", strings.Join(tc.args, " "))
			}
		})
	}
}

func TestParseStrictArgs(t *testing.T) {
	t.Run("bool and value flags in both forms plus option terminator", func(t *testing.T) {
		got, err := parseStrictArgs("demo",
			[]string{"--flag", "--opt", "v1", "--opt2=v2", "pos1", "--", "--unknown", "-pos2"},
			[]string{"--flag"},
			[]string{"--opt", "--opt2"},
		)
		if err != nil {
			t.Fatalf("parseStrictArgs returned error: %v", err)
		}
		if !got.bools["--flag"] {
			t.Errorf("expected --flag=true")
		}
		if got.values["--opt"] != "v1" || got.values["--opt2"] != "v2" {
			t.Errorf("values = %v, want --opt=v1 --opt2=v2", got.values)
		}
		wantPos := []string{"pos1", "--unknown", "-pos2"}
		if !reflect.DeepEqual(got.positional, wantPos) {
			t.Errorf("positional = %q, want %q", got.positional, wantPos)
		}
	})

	t.Run("missing value before end or terminator is rejected", func(t *testing.T) {
		for _, args := range [][]string{
			{"--opt"},
			{"--opt", "--"},
			{"--opt="},
			{"--opt", ""},
		} {
			_, err := parseStrictArgs("demo", args, nil, []string{"--opt"})
			if err == nil || !strings.Contains(err.Error(), "--opt") || !strings.Contains(err.Error(), "manvi demo --help") {
				t.Errorf("parseStrictArgs(%q): err = %v, want missing value error naming --opt and help", args, err)
			}
		}
	})

	t.Run("unknown option including equals form on bool flag is rejected", func(t *testing.T) {
		for _, args := range [][]string{
			{"--bogus"},
			{"-x"},
			{"--flag=true"},
		} {
			_, err := parseStrictArgs("demo", args, []string{"--flag"}, nil)
			if err == nil || !strings.Contains(err.Error(), "manvi demo --help") {
				t.Errorf("parseStrictArgs(%q): err = %v, want unknown option error", args, err)
			}
		}
	})

	t.Run("requireNoArgs allows empty and bare terminator only", func(t *testing.T) {
		if err := requireNoArgs("doctor", nil); err != nil {
			t.Errorf("requireNoArgs(nil): %v", err)
		}
		if err := requireNoArgs("doctor", []string{"--"}); err != nil {
			t.Errorf("requireNoArgs(--): %v", err)
		}
		if err := requireNoArgs("doctor", []string{"--", "x"}); err == nil {
			t.Errorf("requireNoArgs(-- x): expected error")
		}
	})

	t.Run("takeGlobalBoolFlag stops at double dash and does not mutate input", func(t *testing.T) {
		orig := []string{"--yolo", "check", "--", "--yolo", "--allow-unlocked-credentials"}
		snapshot := append([]string(nil), orig...)
		got, found := takeGlobalBoolFlag(orig, "--yolo")
		if !found {
			t.Fatalf("expected found=true")
		}
		want := []string{"check", "--", "--yolo", "--allow-unlocked-credentials"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got = %q, want %q", got, want)
		}
		if !reflect.DeepEqual(orig, snapshot) {
			t.Errorf("input slice mutated: got %q, want %q", orig, snapshot)
		}

		gotAfter, foundAfter := takeGlobalBoolFlag([]string{"check", "--", "--allow-unlocked-credentials"}, "--allow-unlocked-credentials")
		if foundAfter {
			t.Errorf("expected foundAfter=false for flag after --")
		}
		wantAfter := []string{"check", "--", "--allow-unlocked-credentials"}
		if !reflect.DeepEqual(gotAfter, wantAfter) {
			t.Errorf("gotAfter = %q, want %q", gotAfter, wantAfter)
		}
	})

	t.Run("parseStrictSpecArgs supports aliases, repeatable flags, inline equals, and double dash", func(t *testing.T) {
		specs := []strictFlagSpec{
			{name: "--continue", aliases: []string{"-c"}},
			{name: "--prompt", aliases: []string{"-p"}, takesValue: true},
			{name: "--image", takesValue: true, repeatable: true},
		}
		got, err := parseStrictSpecArgs("demo",
			[]string{"-c", "-p=hello", "--image", "a.png", "--image=b.png", "--", "-c", "--unknown"},
			specs,
		)
		if err != nil {
			t.Fatalf("parseStrictSpecArgs returned error: %v", err)
		}
		if !got.bools["--continue"] {
			t.Errorf("expected --continue=true via -c alias")
		}
		if got.values["--prompt"] != "hello" {
			t.Errorf("--prompt = %q, want hello", got.values["--prompt"])
		}
		wantImages := []string{"a.png", "b.png"}
		if !reflect.DeepEqual(got.multiValues["--image"], wantImages) {
			t.Errorf("--image = %q, want %q", got.multiValues["--image"], wantImages)
		}
		wantPos := []string{"-c", "--unknown"}
		if !reflect.DeepEqual(got.positional, wantPos) {
			t.Errorf("positional = %q, want %q", got.positional, wantPos)
		}

		// Equals form on boolean alias is rejected.
		if _, err := parseStrictSpecArgs("demo", []string{"-c=true"}, specs); err == nil {
			t.Errorf("expected error for -c=true")
		}
		// Empty value on alias inline form is rejected.
		if _, err := parseStrictSpecArgs("demo", []string{"-p="}, specs); err == nil {
			t.Errorf("expected error for -p=")
		}
	})

	t.Run("scanStrictFlagValues respects inline equals and double dash while tolerating unknown flags", func(t *testing.T) {
		specs := []strictFlagSpec{
			{name: "--prompt", aliases: []string{"-p"}, takesValue: true},
			{name: "--approve-fd", takesValue: true},
		}
		got := scanStrictFlagValues(
			[]string{"--bogus", "-p=hello", "--approve-fd=3", "-p", "--approve-fd", "--approve-fd", "5", "--", "--approve-fd=9"},
			specs,
			"--approve-fd",
		)
		want := []string{"3", "5"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("scanStrictFlagValues = %q, want %q", got, want)
		}
	})
}

func TestParseProbeArgsAndPreCredentialValidation(t *testing.T) {
	t.Run("valid flag positions and forms", func(t *testing.T) {
		cases := []struct {
			args []string
			want probeOptions
		}{
			{
				args: []string{"anthropic"},
				want: probeOptions{provider: "anthropic"},
			},
			{
				args: []string{"anthropic", "--model", "foo", "--effort", "low"},
				want: probeOptions{provider: "anthropic", model: "foo", effort: "low"},
			},
			{
				args: []string{"--model", "foo", "anthropic"},
				want: probeOptions{provider: "anthropic", model: "foo"},
			},
			{
				args: []string{"--model=foo", "--effort=low", "anthropic"},
				want: probeOptions{provider: "anthropic", model: "foo", effort: "low"},
			},
			{
				args: []string{"--model", "foo", "--", "anthropic"},
				want: probeOptions{provider: "anthropic", model: "foo"},
			},
		}
		for _, tc := range cases {
			got, err := parseProbeArgs(tc.args)
			if err != nil {
				t.Fatalf("parseProbeArgs(%q) failed: %v", tc.args, err)
			}
			if got != tc.want {
				t.Errorf("parseProbeArgs(%q) = %+v, want %+v", tc.args, got, tc.want)
			}
		}
	})

	t.Run("flag before missing provider returns usage error without credential lookup", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-never-used")
		var out, notes bytes.Buffer
		code := exitStatus(&out, &notes, []string{"probe", "--model", "anthropic"})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if out.Len() != 0 {
			t.Errorf("unexpected stdout: %q", out.String())
		}
		if !strings.Contains(notes.String(), "usage: manvi probe PROVIDER") {
			t.Errorf("stderr = %q, want usage error", notes.String())
		}
	})

	t.Run("typo --modle fails before credential lookup or network call even with key set", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test-never-used")
		var out, notes bytes.Buffer
		code := exitStatus(&out, &notes, []string{"probe", "anthropic", "--modle", "claude-3-5-sonnet"})
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
		if out.Len() != 0 {
			t.Errorf("unexpected stdout: %q", out.String())
		}
		if !strings.Contains(notes.String(), "--modle") || !strings.Contains(notes.String(), "manvi probe --help") {
			t.Errorf("stderr = %q, want unknown option --modle with help hint", notes.String())
		}
	})
}

func TestStrictParsersAcceptValidInvocations(t *testing.T) {
	if asJSON, err := parseWatchArgs([]string{"--json"}); err != nil || !asJSON {
		t.Errorf("parseWatchArgs(--json) = (%v, %v), want (true, nil)", asJSON, err)
	}
	if all, err := parseShowFlagsArgs([]string{"--all"}); err != nil || !all {
		t.Errorf("parseShowFlagsArgs(--all) = (%v, %v), want (true, nil)", all, err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "status"},
		{[]string{"status"}, "status"},
		{[]string{"build"}, "build"},
		{[]string{"rebuild"}, "rebuild"},
		{[]string{"--", "status"}, "status"},
	} {
		got, err := parseMapArgs(tc.args)
		if err != nil || got != tc.want {
			t.Errorf("parseMapArgs(%q) = (%q, %v), want (%q, nil)", tc.args, got, err, tc.want)
		}
	}
	if got, err := parseLeaseArgs([]string{"list"}); err != nil || got.sub != "list" {
		t.Errorf("parseLeaseArgs(list) = (%+v, %v)", got, err)
	}
	if got, err := parseLeaseArgs([]string{"acquire", "T-1", "agent", "--ttl", "15m"}); err != nil ||
		got.sub != "acquire" || got.taskID != "T-1" || got.owner != "agent" || got.ttl != 15*time.Minute {
		t.Errorf("parseLeaseArgs(acquire) = (%+v, %v)", got, err)
	}
	if got, err := parseLeaseArgs([]string{"acquire", "--ttl=5m", "--", "-T1", "-owner"}); err != nil ||
		got.taskID != "-T1" || got.owner != "-owner" || got.ttl != 5*time.Minute {
		t.Errorf("parseLeaseArgs(acquire --) = (%+v, %v)", got, err)
	}
	if got, err := parseLeaseArgs([]string{"release", "T-1", "tok-1"}); err != nil ||
		got.sub != "release" || got.taskID != "T-1" || got.token != "tok-1" {
		t.Errorf("parseLeaseArgs(release) = (%+v, %v)", got, err)
	}
	if got, err := parseLeaseArgs([]string{"release", "--", "-T1", "-tok"}); err != nil ||
		got.taskID != "-T1" || got.token != "-tok" {
		t.Errorf("parseLeaseArgs(release --) = (%+v, %v)", got, err)
	}
}

func TestStrictValidationPreservesHelpAndGlobalFlags(t *testing.T) {
	t.Run("help works on all ten subcommands", func(t *testing.T) {
		for _, cmd := range []string{
			"doctor", "gusset-check", "providers", "agents", "tiers",
			"watch", "flags", "map", "lease", "probe",
		} {
			for _, h := range []string{"-h", "--help"} {
				var out, notes bytes.Buffer
				if code := exitStatus(&out, &notes, []string{cmd, h}); code != 0 {
					t.Errorf("manvi %s %s exited %d (stderr=%q)", cmd, h, code, notes.String())
				}
				if !strings.Contains(out.String(), "manvi "+cmd) {
					t.Errorf("manvi %s %s missing usage:\n%s", cmd, h, out.String())
				}
			}
		}
	})

	t.Run("global flags are stripped before subcommand validation", func(t *testing.T) {
		t.Chdir(t.TempDir())
		var out, notes bytes.Buffer
		if code := exitStatus(&out, &notes, []string{"flags", "--yolo", "--allow-unlocked-credentials", "--all"}); code != 0 {
			t.Fatalf("manvi flags --yolo --allow-unlocked-credentials --all exited %d (stderr=%q)", code, notes.String())
		}
		if out.Len() == 0 {
			t.Errorf("expected flag table output")
		}

		// Unknown flag alongside --yolo is still rejected.
		out.Reset()
		notes.Reset()
		if code := exitStatus(&out, &notes, []string{"doctor", "--yolo", "--json"}); code != 1 {
			t.Fatalf("manvi doctor --yolo --json exited %d, want 1", code)
		}
		if !strings.Contains(notes.String(), "--json") {
			t.Errorf("stderr = %q, want --json", notes.String())
		}
	})
}

// TestStateKeepingCommandsLeaveCleanTreeOnInvalidArgs iterates over every
// state-keeping command declared in clidocs.Commands() (Prepare != PrepareNever)
// and verifies that invalid invocations exit 1, write nothing to stdout, emit
// an error on stderr, and never create .devcouncil/ or modify .gitignore.
func TestStateKeepingCommandsLeaveCleanTreeOnInvalidArgs(t *testing.T) {
	unsetEnvForTest(t, "MANVI_HARNESS_INIT_ENABLED")

	invalidInvocations := map[string][][]string{
		"tui": {
			{"tui", "--bad"},
			{"--prompt", "hi", "--bad"},
		},
		"lease": {
			{"lease"},
			{"lease", "--bad"},
			{"lease", "list", "--bad"},
		},
		"allow": {
			{"allow"},
			{"allow", "--bad"},
			{"allow", "path"},
			{"allow", "--cmd", "git status"},
		},
		"tool": {
			{"tool"},
			{"tool", "nonexistent"},
			{"tool", "read_file", "--bad"},
			{"tool", "read_file", "--json", "not-json"},
		},
		"reflect": {
			{"reflect"},
			{"reflect", "--session=abc"},
			{"reflect", "--bad"},
		},
		"watch": {
			{"watch", "--bad"},
			{"watch", "extra"},
		},
		"run": {
			{"run", "--bad"},
			{"run", "--model", "x"},
		},
		"map": {
			{"map", "--bad"},
			{"map", "build", "--bad"},
		},
		"acp": {
			{"acp", "--bad"},
			{"acp", "extra"},
			{"acp", "--stdio=false"},
		},
	}

	stateKeeping := make(map[string]clidocs.CommandSpec)
	for _, spec := range clidocs.Commands() {
		if spec.Prepare == clidocs.PrepareNever {
			continue
		}
		stateKeeping[spec.Name] = spec

		cases := invalidInvocations[spec.Name]
		if len(cases) == 0 {
			t.Errorf("state-keeping command %q has no invalid-argument cases in invalidInvocations", spec.Name)
			cases = [][]string{{spec.Name, "--definitely-not-a-valid-flag"}}
		}
		for _, args := range cases {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				root := gitWorkTree(t)
				t.Chdir(root)
				before := readGitignore(t, root)

				var out, notes bytes.Buffer
				code := exitStatus(&out, &notes, args)
				if code != 1 {
					t.Fatalf("manvi %s exited %d, want 1\nstdout:\n%s\nstderr:\n%s",
						strings.Join(args, " "), code, out.String(), notes.String())
				}
				if out.Len() != 0 {
					t.Errorf("manvi %s wrote unexpected stdout:\n%s", strings.Join(args, " "), out.String())
				}
				if notes.Len() == 0 {
					t.Errorf("manvi %s wrote empty stderr on exit 1", strings.Join(args, " "))
				}
				if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
					t.Errorf("manvi %s created .devcouncil on invalid arguments", strings.Join(args, " "))
				}
				if after := readGitignore(t, root); !bytes.Equal(before, after) {
					t.Errorf("manvi %s modified .gitignore on invalid arguments:\n%s", strings.Join(args, " "), after)
				}
			})
		}
	}

	for name := range invalidInvocations {
		if _, ok := stateKeeping[name]; !ok {
			t.Errorf("invalidInvocations lists %q, which is not a state-keeping command in clidocs.Commands()", name)
		}
	}
}
