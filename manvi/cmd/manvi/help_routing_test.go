package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

func TestReviewAndLogsHelpPrintFullUsage(t *testing.T) {
	t.Run("review", func(t *testing.T) {
		root := gitWorkTree(t)
		t.Chdir(root)
		before := readGitignore(t, root)

		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{"review", flag}); st != 0 {
				t.Fatalf("manvi review %s exited %d (stdout=%q stderr=%q)", flag, st, out.String(), notes.String())
			}
			got := out.String()
			if got != reviewUsage {
				t.Errorf("manvi review %s did not print full reviewUsage:\ngot:\n%s\nwant:\n%s", flag, got, reviewUsage)
			}
			for _, want := range []string{"--base", "--affected-tests", "Exit codes:", "10  changes_required"} {
				if !strings.Contains(got, want) {
					t.Errorf("manvi review %s missing %q:\n%s", flag, want, got)
				}
			}
		}
		if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
			t.Errorf("manvi review --help created .devcouncil")
		}
		if after := readGitignore(t, root); !bytes.Equal(before, after) {
			t.Errorf("manvi review --help modified .gitignore")
		}
	})

	t.Run("logs", func(t *testing.T) {
		root := gitWorkTree(t)
		t.Chdir(root)
		before := readGitignore(t, root)

		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{"logs", flag}); st != 0 {
				t.Fatalf("manvi logs %s exited %d (stdout=%q stderr=%q)", flag, st, out.String(), notes.String())
			}
			got := out.String()
			if got != logsUsage {
				t.Errorf("manvi logs %s did not print full logsUsage:\ngot:\n%s\nwant:\n%s", flag, got, logsUsage)
			}
			for _, want := range []string{"MANVI_LOG_DIR", "7 days"} {
				if !strings.Contains(got, want) {
					t.Errorf("manvi logs %s missing %q:\n%s", flag, want, got)
				}
			}
		}
		if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
			t.Errorf("manvi logs --help created .devcouncil")
		}
		if after := readGitignore(t, root); !bytes.Equal(before, after) {
			t.Errorf("manvi logs --help modified .gitignore")
		}
	})
}

func TestTUIHelpAndLeadingFlagHelp(t *testing.T) {
	unsetEnvForTest(t, "MANVI_HARNESS_INIT_ENABLED")

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "tui --help", args: []string{"tui", "--help"}},
		{name: "tui -h", args: []string{"tui", "-h"}},
		{name: "leading --prompt --help", args: []string{"--prompt", "foo", "--help"}},
		{name: "leading -p -h", args: []string{"-p", "foo", "-h"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := gitWorkTree(t)
			t.Chdir(root)
			before := readGitignore(t, root)

			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, tc.args); st != 0 {
				t.Fatalf("manvi %s exited %d (stdout=%q stderr=%q)", strings.Join(tc.args, " "), st, out.String(), notes.String())
			}
			if notes.Len() != 0 {
				t.Errorf("manvi %s wrote unexpected stderr: %q", strings.Join(tc.args, " "), notes.String())
			}
			got := out.String()
			if got != tuiUsage {
				t.Errorf("manvi %s did not print full tuiUsage:\ngot:\n%s\nwant:\n%s", strings.Join(tc.args, " "), got, tuiUsage)
			}
			for _, want := range []string{"--prompt", "-p", "--resume", "--permission-mode", "--mode"} {
				if !strings.Contains(got, want) {
					t.Errorf("manvi %s missing %q:\n%s", strings.Join(tc.args, " "), want, got)
				}
			}
			if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
				t.Errorf("manvi %s created .devcouncil", strings.Join(tc.args, " "))
			}
			if after := readGitignore(t, root); !bytes.Equal(before, after) {
				t.Errorf("manvi %s modified .gitignore:\n%s", strings.Join(tc.args, " "), after)
			}
		})
	}
}

func TestSandboxChildHelpNotHijacked(t *testing.T) {
	t.Run("sandbox help flags print sandboxUsage", func(t *testing.T) {
		for _, args := range [][]string{
			{"sandbox", "--help"},
			{"sandbox", "-h"},
			{"sandbox", "--posture", "contained", "--help"},
		} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, args); st != 0 {
				t.Fatalf("manvi %s exited %d (stdout=%q stderr=%q)", strings.Join(args, " "), st, out.String(), notes.String())
			}
			if out.String() != sandboxUsage {
				t.Errorf("manvi %s did not print sandboxUsage:\ngot:\n%s\nwant:\n%s", strings.Join(args, " "), out.String(), sandboxUsage)
			}
		}
	})

	t.Run("sandbox child --help forwarded to child command", func(t *testing.T) {
		oldWrap := cliWrapSandboxExec
		oldOuter := cliDetectSandboxOuterContainer
		oldPosture := cliCurrentSandboxPosture
		t.Cleanup(func() {
			cliWrapSandboxExec = oldWrap
			cliDetectSandboxOuterContainer = oldOuter
			cliCurrentSandboxPosture = oldPosture
		})

		cliDetectSandboxOuterContainer = func() (sandbox.SandboxOwner, bool) { return sandbox.OwnerNone, false }
		cliCurrentSandboxPosture = func() sandbox.IsolationPosture { return sandbox.PostureNative }

		// Looked up rather than /bin/sh, so it is Git's sh on Windows.
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Fatal(err)
		}
		var capturedArgv []string
		cliWrapSandboxExec = func(_ context.Context, _ sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
			capturedArgv = append([]string(nil), argv...)
			// Substitute a harmless echo command so execution succeeds without
			// depending on platform ls --help flag support.
			return &sandbox.WrappedCommand{Argv: []string{sh, "-c", "printf 'child-help-ok\n'"}}, nil
		}

		var out, notes bytes.Buffer
		if st := exitStatus(&out, &notes, []string{"sandbox", "ls", "--help"}); st != 0 {
			t.Fatalf("manvi sandbox ls --help exited %d (stdout=%q stderr=%q)", st, out.String(), notes.String())
		}
		wantArgv := []string{"ls", "--help"}
		if !reflect.DeepEqual(capturedArgv, wantArgv) {
			t.Errorf("sandbox runner received argv %v, want %v (stdout=%q)", capturedArgv, wantArgv, out.String())
		}
		if strings.Contains(out.String(), "manvi sandbox [FLAGS]") {
			t.Errorf("manvi sandbox ls --help printed sandboxUsage instead of running child:\n%s", out.String())
		}
		if out.String() != "child-help-ok\n" {
			t.Errorf("stdout = %q, want %q", out.String(), "child-help-ok\n")
		}
	})
}

func TestSkippedSubcommandHelpUnderBadConfigAndStaleEnv(t *testing.T) {
	wantUsage := map[string]string{
		"run":     runUsage,
		"reflect": reflectUsage,
		"serve":   serveUsage,
		"use":     useUsage,
		"global":  useUsage,
	}

	scenarios := []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{
			name: "invalid-config-yaml",
			setup: func(t *testing.T, root string) {
				t.Helper()
				cfgDir := filepath.Join(root, ".devcouncil")
				if err := os.MkdirAll(cfgDir, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("harness.init.enabled: not_a_bool\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "nonexistent-manvi-config",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				t.Setenv("MANVI_CONFIG", "/nonexistent/manvi-config.yaml")
			},
		},
		{
			name: "stale-devharness-env",
			setup: func(t *testing.T, _ string) {
				t.Helper()
				t.Setenv("DEVHARNESS_MODEL", "foo")
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			root := gitWorkTree(t)
			t.Chdir(root)
			sc.setup(t, root)

			for cmd, want := range wantUsage {
				for _, flag := range []string{"--help", "-h"} {
					var out, notes bytes.Buffer
					if st := exitStatus(&out, &notes, []string{cmd, flag}); st != 0 {
						t.Errorf("[%s] manvi %s %s exited %d (stdout=%q stderr=%q)", sc.name, cmd, flag, st, out.String(), notes.String())
					}
					if !strings.Contains(out.String(), want) {
						t.Errorf("[%s] manvi %s %s did not print full usage:\ngot:\n%s\nwant substring:\n%s", sc.name, cmd, flag, out.String(), want)
					}
				}
			}

			// Strict flag-order validation for `manvi run` under broken config/env.
			{
				var out, notes bytes.Buffer
				if st := exitStatus(&out, &notes, []string{"run", "--quiet", "--help"}); st != 0 {
					t.Errorf("[%s] manvi run --quiet --help exited %d (stdout=%q stderr=%q)", sc.name, st, out.String(), notes.String())
				}
				if out.String() != runUsage {
					t.Errorf("[%s] manvi run --quiet --help did not print runUsage", sc.name)
				}
			}
			{
				var out, notes bytes.Buffer
				if st := exitStatus(&out, &notes, []string{"run", "--model", "x", "--help"}); st != 1 {
					t.Errorf("[%s] manvi run --model x --help exited %d, want 1 (stdout=%q stderr=%q)", sc.name, st, out.String(), notes.String())
				}
				if !strings.Contains(notes.String(), `unknown option "--model"`) {
					t.Errorf("[%s] manvi run --model x --help stderr = %q, want unknown option \"--model\"", sc.name, notes.String())
				}
			}
		})
	}
}

func TestTopLevelHelpSubcommandRouting(t *testing.T) {
	unsetEnvForTest(t, "MANVI_HARNESS_INIT_ENABLED")

	t.Run("top-level usage forms", func(t *testing.T) {
		for _, args := range [][]string{
			{"help"},
			{"help", "-h"},
			{"help", "--help"},
			{"help", "help"},
			{"-h"},
			{"--help"},
		} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, args); st != 0 {
				t.Fatalf("manvi %s exited %d (stdout=%q stderr=%q)", strings.Join(args, " "), st, out.String(), notes.String())
			}
			if notes.Len() != 0 {
				t.Errorf("manvi %s wrote unexpected stderr: %q", strings.Join(args, " "), notes.String())
			}
			if out.String() != usage() {
				t.Errorf("manvi %s did not print top-level usage", strings.Join(args, " "))
			}
		}
	})

	t.Run("routes subcommand help without scaffolding", func(t *testing.T) {
		root := gitWorkTree(t)
		t.Chdir(root)
		before := readGitignore(t, root)
		t.Setenv("DEVHARNESS_MODEL", "foo")
		t.Setenv("MANVI_CONFIG", "/nonexistent")

		cases := []struct {
			subcmd string
			want   string
		}{
			{subcmd: "serve", want: serveUsage},
			{subcmd: "review", want: reviewUsage},
			{subcmd: "logs", want: logsUsage},
			{subcmd: "version", want: "manvi version, --version"},
			{subcmd: "--version", want: "manvi version, --version"},
			{subcmd: "tools", want: "manvi tools [--json]"},
			{subcmd: "run", want: runUsage},
			{subcmd: "account", want: "manvi account exec"},
		}

		for _, tc := range cases {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{"help", tc.subcmd}); st != 0 {
				t.Fatalf("manvi help %s exited %d (stdout=%q stderr=%q)", tc.subcmd, st, out.String(), notes.String())
			}
			if notes.Len() != 0 {
				t.Errorf("manvi help %s wrote unexpected stderr: %q", tc.subcmd, notes.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Errorf("manvi help %s stdout did not contain %q:\n%s", tc.subcmd, tc.want, out.String())
			}
			if out.String() == usage() {
				t.Errorf("manvi help %s printed top-level usage instead of subcommand help", tc.subcmd)
			}
		}

		if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
			t.Errorf("manvi help <subcommand> created .devcouncil")
		}
		if after := readGitignore(t, root); !bytes.Equal(before, after) {
			t.Errorf("manvi help <subcommand> modified .gitignore")
		}
	})

	t.Run("rejects unknown and hidden internal commands", func(t *testing.T) {
		for _, target := range []string{
			"nonexistent",
			localWorkerCommand,
			sandbox.InternalSandboxExecSubcommand,
		} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{"help", target}); st == 0 {
				t.Fatalf("manvi help %s exited 0, want non-zero (stdout=%q stderr=%q)", target, out.String(), notes.String())
			}
			if out.Len() != 0 {
				t.Errorf("manvi help %s wrote unexpected stdout: %q", target, out.String())
			}
			if !strings.Contains(notes.String(), "unknown command") {
				t.Errorf("manvi help %s stderr = %q, want unknown command error", target, notes.String())
			}
		}
	})

	t.Run("tools --help remains refused while help tools succeeds", func(t *testing.T) {
		var out, notes bytes.Buffer
		if st := exitStatus(&out, &notes, []string{"tools", "--help"}); st == 0 {
			t.Fatalf("manvi tools --help exited 0, want non-zero refusal (stdout=%q stderr=%q)", out.String(), notes.String())
		}
		if out.Len() != 0 {
			t.Errorf("manvi tools --help wrote unexpected stdout: %q", out.String())
		}
	})
}
