package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

func specAcceptsFlag(flags []clidocs.CLIFlagSpec, name string) bool {
	for _, f := range flags {
		if f.Name == name {
			return true
		}
		for _, a := range f.Aliases {
			if a == name {
				return true
			}
		}
	}
	return false
}

// TestCentralArgValidationRegistryContract iterates clidocs.Commands() and
// proves every centrally validated command (and sub-verb) strictly rejects
// unknown flags, unsupported --json, and out-of-range positional arguments at
// dispatch time — with exit status 1, empty stdout, uniform help hint, and
// without triggering LoadRegistry or PrepareRepo.
func TestCentralArgValidationRegistryContract(t *testing.T) {
	unsetEnvForTest(t, "MANVI_HARNESS_INIT_ENABLED")
	// Set a stale env var that LoadRegistry rejects; valid pre-dispatch arg
	// validation must reject bad flags BEFORE LoadRegistry runs.
	t.Setenv("DEVHARNESS_MODEL", "stale-should-not-be-reached")

	root := gitWorkTree(t)
	t.Chdir(root)

	assertRejected := func(t *testing.T, cmdName string, argv []string, wantErrSubstr string) {
		t.Helper()
		var out, notes bytes.Buffer
		st := exitStatus(&out, &notes, argv)
		if st != 1 {
			t.Errorf("manvi %s exited %d, want 1 (stdout=%q stderr=%q)",
				strings.Join(argv, " "), st, out.String(), notes.String())
		}
		if out.Len() != 0 {
			t.Errorf("manvi %s wrote unexpected stdout on arg error: %q",
				strings.Join(argv, " "), out.String())
		}
		stderr := notes.String()
		if !strings.Contains(stderr, wantErrSubstr) {
			t.Errorf("manvi %s stderr = %q, want substring %q",
				strings.Join(argv, " "), stderr, wantErrSubstr)
		}
		wantHint := "(see: manvi " + cmdName + " --help)"
		if !strings.Contains(stderr, wantHint) {
			t.Errorf("manvi %s stderr = %q, want usage hint %q",
				strings.Join(argv, " "), stderr, wantHint)
		}
		if strings.Contains(stderr, "old prefix") {
			t.Errorf("manvi %s reached LoadRegistry before rejecting bad args: %q",
				strings.Join(argv, " "), stderr)
		}
		if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
			t.Errorf("manvi %s created .devcouncil on invalid args", strings.Join(argv, " "))
		}
	}

	covered := 0
	for _, spec := range clidocs.Commands() {
		if spec.PreDispatch || spec.CustomArgParser {
			continue
		}
		covered++
		t.Run(spec.Name, func(t *testing.T) {
			assertRejected(t, spec.Name, []string{spec.Name, "--bogus-flag-xyz"}, `unknown option "--bogus-flag-xyz"`)

			if !specAcceptsFlag(spec.CLIFlags, "json") {
				assertRejected(t, spec.Name, []string{spec.Name, "--json"}, `unknown option "--json"`)
			}

			if len(spec.Subcommands) == 0 && spec.MaxPositional >= 0 {
				argv := []string{spec.Name}
				for i := 0; i <= spec.MaxPositional; i++ {
					argv = append(argv, "extra-arg")
				}
				assertRejected(t, spec.Name, argv, `unexpected argument "extra-arg"`)
			}

			for _, sub := range spec.Subcommands {
				t.Run(sub.Name, func(t *testing.T) {
					assertRejected(t, spec.Name, []string{spec.Name, sub.Name, "--bogus-flag-xyz"}, `unknown option "--bogus-flag-xyz"`)
					if !specAcceptsFlag(sub.CLIFlags, "json") {
						assertRejected(t, spec.Name, []string{spec.Name, sub.Name, "--json"}, `unknown option "--json"`)
					}
					if sub.MaxPositional >= 0 {
						argv := []string{spec.Name, sub.Name}
						for i := 0; i <= sub.MaxPositional; i++ {
							argv = append(argv, "extra-arg")
						}
						assertRejected(t, spec.Name, argv, `unexpected argument "extra-arg"`)
					}
				})
			}
		})
	}

	if covered < 10 {
		t.Fatalf("expected at least 10 centrally validated commands, got %d", covered)
	}
}

func TestProbeFlagValidationBeforeCredentialResolution(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "")

	t.Run("mistyped flag exits 1 before credential lookup", func(t *testing.T) {
		var out, notes bytes.Buffer
		st := exitStatus(&out, &notes, []string{"probe", "anthropic", "--modle", "foo"})
		if st != 1 {
			t.Fatalf("exit = %d, want 1 (stdout=%q stderr=%q)", st, out.String(), notes.String())
		}
		if out.Len() != 0 {
			t.Fatalf("unexpected stdout: %q", out.String())
		}
		stderr := notes.String()
		if !strings.Contains(stderr, `unknown option "--modle"`) || !strings.Contains(stderr, "(see: manvi probe --help)") {
			t.Fatalf("stderr = %q, want unknown option and probe help hint", stderr)
		}
		if strings.Contains(stderr, "cannot probe") || strings.Contains(stderr, "credential") {
			t.Fatalf("probe reached credential lookup despite mistyped flag: %q", stderr)
		}
	})

	t.Run("flags before provider parse cleanly and reach provider check", func(t *testing.T) {
		var out, notes bytes.Buffer
		st := exitStatus(&out, &notes, []string{"probe", "--model", "foo", "--effort", "low", "not-a-provider"})
		if st != 1 {
			t.Fatalf("exit = %d, want 1", st)
		}
		if !strings.Contains(notes.String(), `unknown provider "not-a-provider"`) {
			t.Fatalf("stderr = %q, want unknown provider error proving flags parsed cleanly", notes.String())
		}
	})

	t.Run("double dash allows dash-prefixed positional provider token", func(t *testing.T) {
		var out, notes bytes.Buffer
		st := exitStatus(&out, &notes, []string{"probe", "--", "-not-a-provider"})
		if st != 1 {
			t.Fatalf("exit = %d, want 1", st)
		}
		if !strings.Contains(notes.String(), `unknown provider "-not-a-provider"`) {
			t.Fatalf("stderr = %q, want unknown provider error after -- terminator", notes.String())
		}
	})
}
