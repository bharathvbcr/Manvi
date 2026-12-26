package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGlobalSubcommandAliasesUse(t *testing.T) {
	h := newUseHarness(t)
	var out, notes bytes.Buffer
	if err := run(&out, &notes, []string{"global", "--json"}); err != nil {
		t.Fatalf("manvi global --json: %v", err)
	}
	if !strings.Contains(out.String(), `"mode":"cloud"`) {
		t.Errorf("manvi global --json = %q, want cloud mode JSON", out.String())
	}
	out.Reset()
	if err := run(&out, &notes, []string{"global", "local", "--model", "qwen3:8b"}); err != nil {
		t.Fatalf("manvi global local: %v", err)
	}
	if !strings.Contains(h.read(t), "llm.provider.default: local") || !strings.Contains(h.read(t), "llm.local.model: qwen3:8b") {
		t.Errorf("manvi global local did not persist to user config:\n%s", h.read(t))
	}
}

func TestSubcommandHelpExitsZeroAndLeavesTreeUntouched(t *testing.T) {
	h := newUseHarness(t)
	cmds := []string{
		"doctor", "gusset-check", "flags", "lease", "check", "allow",
		"tool", "providers", "agents", "tiers", "budget", "local",
		"use", "global", "pull", "push", "issues", "watch", "tui",
		"acp", "map", "probe", "logo", "version", "--version", "run", "serve", "reflect", "demo",
	}
	for _, cmd := range cmds {
		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{cmd, flag}); st != 0 {
				t.Errorf("manvi %s %s exited %d (stdout=%q stderr=%q)", cmd, flag, st, out.String(), notes.String())
			}
			if strings.TrimSpace(out.String()) == "" {
				t.Errorf("manvi %s %s printed nothing", cmd, flag)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(h.root, ".devcouncil")); !os.IsNotExist(err) {
		t.Errorf("subcommand --help created .devcouncil in %s", h.root)
	}
}

func TestLocalGuidanceRecommendsManviUseLocal(t *testing.T) {
	srv := fakeOllama(t, map[string][]string{
		"a:7b": {"completion", "tools"},
		"b:7b": {"completion", "tools"},
	})
	var out bytes.Buffer
	if err := showLocal(context.Background(), &out, pinnedTo(t, srv.URL+"/v1"), nil); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "manvi use local --model a:7b") {
		t.Errorf("guidance does not suggest 'manvi use local --model':\n%s", got)
	}
	if !strings.Contains(got, "manvi-local") {
		t.Errorf("guidance does not mention 'manvi-local':\n%s", got)
	}
	if strings.Contains(got, "export MANVI_LLM_PROVIDER_DEFAULT=local") {
		t.Errorf("guidance still suggests stale export:\n%s", got)
	}
}

func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	if prev, ok := os.LookupEnv(key); ok {
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() { _ = os.Setenv(key, prev) })
	}
}

func withClosedStdin(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	if err := w.Close(); err != nil {
		_ = r.Close()
		t.Fatalf("close pipe writer: %v", err)
	}
	prev := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = prev
		_ = r.Close()
	})
}

func TestPreparesRepositorySkipsServeAndHelpFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, true},
		{[]string{"tui"}, true},
		{[]string{"run", "-p", "hello"}, true},
		{[]string{"run", "--", "--help"}, true},
		{[]string{"allow", "--", "--help"}, true},
		{[]string{"run", "--model", "x", "--help"}, false},
		{[]string{"run", "--model", "x", "-h"}, false},
		{[]string{"reflect", "--session", "s1", "--help"}, false},
		{[]string{"serve"}, false},
		{[]string{"serve", "help"}, false},
		{[]string{"serve", "--posture", "host", "--help"}, false},
	} {
		if got := preparesRepository(tc.args); got != tc.want {
			t.Errorf("preparesRepository(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestServeAndNonLeadingHelpLeaveTreeUntouched(t *testing.T) {
	unsetEnvForTest(t, "MANVI_HARNESS_INIT_ENABLED")

	cases := []struct {
		args       []string
		wantExit   int
		wantStderr string
	}{
		{args: []string{"serve"}, wantExit: 0},
		{args: []string{"serve", "help"}, wantExit: 0},
		{args: []string{"serve", "--posture", "host", "--help"}, wantExit: 0},
		{args: []string{"run", "--quiet", "--help"}, wantExit: 0},
		{args: []string{"run", "--model", "x", "--help"}, wantExit: 1, wantStderr: `unknown option "--model"`},
	}

	for _, tc := range cases {
		t.Run("git-tree/"+strings.Join(tc.args, "_"), func(t *testing.T) {
			withClosedStdin(t)
			root := gitWorkTree(t)
			t.Chdir(root)
			before := readGitignore(t, root)

			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, tc.args); st != tc.wantExit {
				t.Fatalf("manvi %s exited %d, want %d (stdout=%q stderr=%q)", strings.Join(tc.args, " "), st, tc.wantExit, out.String(), notes.String())
			}
			if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
				t.Errorf("manvi %s created .devcouncil (stat err: %v)", strings.Join(tc.args, " "), err)
			}
			if after := readGitignore(t, root); !bytes.Equal(before, after) {
				t.Errorf("manvi %s modified .gitignore:\n%s", strings.Join(tc.args, " "), after)
			}
			if tc.wantStderr == "" {
				if notes.Len() != 0 {
					t.Errorf("manvi %s wrote unexpected stderr: %q", strings.Join(tc.args, " "), notes.String())
				}
			} else if !strings.Contains(notes.String(), tc.wantStderr) {
				t.Errorf("manvi %s stderr = %q, want substring %q", strings.Join(tc.args, " "), notes.String(), tc.wantStderr)
			}
			if strings.Contains(notes.String(), ".gitignore") || strings.Contains(notes.String(), ".devcouncil") {
				t.Errorf("manvi %s reported scaffolding on stderr: %q", strings.Join(tc.args, " "), notes.String())
			}
		})
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		for _, tc := range cases {
			t.Run("read-only/"+strings.Join(tc.args, "_"), func(t *testing.T) {
				withClosedStdin(t)
				roDir := filepath.Join(t.TempDir(), "ro")
				if err := os.Mkdir(roDir, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(roDir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
				t.Chdir(roDir)

				var out, notes bytes.Buffer
				if st := exitStatus(&out, &notes, tc.args); st != tc.wantExit {
					t.Fatalf("manvi %s in read-only dir exited %d, want %d (stdout=%q stderr=%q)", strings.Join(tc.args, " "), st, tc.wantExit, out.String(), notes.String())
				}
				if _, err := os.Stat(filepath.Join(roDir, ".devcouncil")); !os.IsNotExist(err) {
					t.Errorf("manvi %s created .devcouncil in read-only dir (stat err: %v)", strings.Join(tc.args, " "), err)
				}
				if tc.wantStderr == "" {
					if notes.Len() != 0 {
						t.Errorf("manvi %s in read-only dir wrote unexpected stderr: %q", strings.Join(tc.args, " "), notes.String())
					}
				} else if !strings.Contains(notes.String(), tc.wantStderr) {
					t.Errorf("manvi %s in read-only dir stderr = %q, want substring %q", strings.Join(tc.args, " "), notes.String(), tc.wantStderr)
				}
				if strings.Contains(notes.String(), ".gitignore") || strings.Contains(notes.String(), ".devcouncil") {
					t.Errorf("manvi %s in read-only dir reported scaffolding on stderr: %q", strings.Join(tc.args, " "), notes.String())
				}
			})
		}

		t.Run("read-only/serve-durable-log", func(t *testing.T) {
			withClosedStdin(t)
			logDir := t.TempDir()
			t.Setenv(logDisableEnv, "1")
			t.Setenv(logDirEnv, logDir)

			roDir := filepath.Join(t.TempDir(), "ro")
			if err := os.Mkdir(roDir, 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(roDir, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(roDir, 0o755) })
			t.Chdir(roDir)

			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{"serve"}); st != 0 {
				t.Fatalf("manvi serve in read-only dir exited %d (stdout=%q stderr=%q)", st, out.String(), notes.String())
			}
			if notes.Len() != 0 {
				t.Errorf("manvi serve in read-only dir wrote unexpected stderr: %q", notes.String())
			}
			if _, err := os.Stat(filepath.Join(roDir, ".devcouncil")); !os.IsNotExist(err) {
				t.Errorf("manvi serve created .devcouncil in read-only dir (stat err: %v)", err)
			}
			gotLog := readLog(t, logDir)
			if !strings.Contains(gotLog, "--- manvi serve start pid ") {
				t.Errorf("durable log missing start marker:\n%s", gotLog)
			}
		})
	}
}

func TestACPHelpOutputsFullUsageIncludingPermissionMode(t *testing.T) {
	h := newUseHarness(t)
	for _, flag := range []string{"--help", "-h"} {
		var out, notes bytes.Buffer
		if st := exitStatus(&out, &notes, []string{"acp", flag}); st != 0 {
			t.Fatalf("manvi acp %s exited %d (stdout=%q stderr=%q)", flag, st, out.String(), notes.String())
		}
		got := out.String()
		if got != acpUsage {
			t.Errorf("manvi acp %s did not print full acpUsage:\ngot:\n%s\nwant:\n%s", flag, got, acpUsage)
		}
		for _, want := range []string{"--stdio", "--mode", "--permission-mode", "--model"} {
			if !strings.Contains(got, want) {
				t.Errorf("manvi acp %s missing %q:\n%s", flag, want, got)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(h.root, ".devcouncil")); !os.IsNotExist(err) {
		t.Errorf("manvi acp --help created .devcouncil in %s", h.root)
	}
}

// A command whose parser owns its help text must still answer -h/--help before
// configuration loading: a retired env var that fails config boot is exactly
// when an operator reaches for help.
func TestParserOwnedHelpWorksWithoutConfigLoading(t *testing.T) {
	t.Setenv("MANVI_LLM_PROVIDER_LOCAL_ENABLED", "1") // retired env var that fails config boot
	want := map[string]string{
		"flags":   "manvi flags set KEY VALUE",
		"acp":     acpUsage,
		"sandbox": sandboxUsage,
	}
	for cmd, marker := range want {
		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{cmd, flag}); st != 0 {
				t.Fatalf("manvi %s %s exited %d (stdout=%q stderr=%q)", cmd, flag, st, out.String(), notes.String())
			}
			if !strings.Contains(out.String(), marker) {
				t.Errorf("manvi %s %s = %q, want it to contain %q", cmd, flag, out.String(), marker)
			}
		}
	}
}

func TestVersionHelpWorksWithoutConfigLoading(t *testing.T) {
	t.Setenv("MANVI_LLM_PROVIDER_LOCAL_ENABLED", "1") // retired env var that fails config boot
	for _, cmd := range []string{"version", "--version"} {
		for _, flag := range []string{"--help", "-h"} {
			var out, notes bytes.Buffer
			if st := exitStatus(&out, &notes, []string{cmd, flag}); st != 0 {
				t.Fatalf("manvi %s %s exited %d (stdout=%q stderr=%q)", cmd, flag, st, out.String(), notes.String())
			}
			if !strings.Contains(out.String(), "manvi version, --version") {
				t.Errorf("manvi %s %s = %q, want version usage", cmd, flag, out.String())
			}
		}
	}
}

func TestReviewLogsAndTUIHelpUnderBadConfigAndStaleEnv(t *testing.T) {
	unsetEnvForTest(t, "MANVI_HARNESS_INIT_ENABLED")
	t.Setenv("DEVHARNESS_MODEL", "foo")
	t.Setenv("MANVI_CONFIG", "/nonexistent")

	root := gitWorkTree(t)
	t.Chdir(root)
	before := readGitignore(t, root)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"review", "--help"}, want: reviewUsage},
		{args: []string{"review", "-h"}, want: reviewUsage},
		{args: []string{"logs", "--help"}, want: logsUsage},
		{args: []string{"logs", "-h"}, want: logsUsage},
		{args: []string{"tui", "--help"}, want: tuiUsage},
		{args: []string{"tui", "-h"}, want: tuiUsage},
		{args: []string{"--prompt", "foo", "--help"}, want: tuiUsage},
	} {
		var out, notes bytes.Buffer
		if st := exitStatus(&out, &notes, tc.args); st != 0 {
			t.Fatalf("manvi %s exited %d (stdout=%q stderr=%q)", strings.Join(tc.args, " "), st, out.String(), notes.String())
		}
		if out.String() != tc.want {
			t.Errorf("manvi %s printed wrong usage:\ngot:\n%s\nwant:\n%s", strings.Join(tc.args, " "), out.String(), tc.want)
		}
		if notes.Len() != 0 {
			t.Errorf("manvi %s wrote unexpected stderr: %q", strings.Join(tc.args, " "), notes.String())
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".devcouncil")); !os.IsNotExist(err) {
		t.Errorf("help under bad config/stale env created .devcouncil (stat err: %v)", err)
	}
	if after := readGitignore(t, root); !bytes.Equal(before, after) {
		t.Errorf("help under bad config/stale env modified .gitignore:\n%s", after)
	}
}
