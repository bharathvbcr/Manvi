package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestParseInterleavedFlags(t *testing.T) {
	specs := []clidocs.CLIFlagSpec{
		clidocs.CheckFlagCmd,
		clidocs.CheckFlagTask,
		{Name: "mode", Aliases: []string{"permission-mode"}, Value: "MODE"},
		{Name: "verbose"},
	}
	for _, tc := range []struct {
		name     string
		args     []string
		wantVals map[string]string
		wantPos  []string
		wantErr  string
	}{
		{
			name:     "leading and trailing value flags",
			args:     []string{"--task", "T-1", ".env", "--mode=strict"},
			wantVals: map[string]string{"task": "T-1", "mode": "strict"},
			wantPos:  []string{".env"},
		},
		{
			name:     "alias maps to canonical flag name",
			args:     []string{"--permission-mode", "plan", "file.go"},
			wantVals: map[string]string{"mode": "plan"},
			wantPos:  []string{"file.go"},
		},
		{
			name:     "boolean flag",
			args:     []string{"--verbose", "file.go"},
			wantVals: map[string]string{"verbose": "true"},
			wantPos:  []string{"file.go"},
		},
		{
			name:     "double dash stops flag parsing",
			args:     []string{"--task", "T-1", "--", "--unknown", "-dash.env"},
			wantVals: map[string]string{"task": "T-1"},
			wantPos:  []string{"--unknown", "-dash.env"},
		},
		{
			name:     "repeated flag uses last value",
			args:     []string{"--task", "T-1", "--task=T-2", ".env"},
			wantVals: map[string]string{"task": "T-2"},
			wantPos:  []string{".env"},
		},
		{
			name:    "unknown long flag",
			args:    []string{"--json", ".env"},
			wantErr: `unknown flag "--json"`,
		},
		{
			name:    "unknown flag with equals",
			args:    []string{"--json=true", ".env"},
			wantErr: `unknown flag "--json"`,
		},
		{
			name:    "single dash rejected before terminator",
			args:    []string{"-", ".env"},
			wantErr: `unknown flag "-"`,
		},
		{
			name:    "missing value at end of args",
			args:    []string{"foo.go", "--task"},
			wantErr: "flag --task requires a value",
		},
		{
			name:    "missing value immediately before double dash",
			args:    []string{"--task", "--", "foo.go"},
			wantErr: "flag --task requires a value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := append([]string(nil), tc.args...)
			vals, pos, err := parseInterleavedFlags(tc.args, specs)
			if !reflect.DeepEqual(tc.args, orig) {
				t.Fatalf("input args mutated: got %q, want %q", tc.args, orig)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseInterleavedFlags(%v) err = %v, want substring %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseInterleavedFlags(%v) unexpected err = %v", tc.args, err)
			}
			if !reflect.DeepEqual(vals, tc.wantVals) {
				t.Fatalf("vals = %#v, want %#v", vals, tc.wantVals)
			}
			if !reflect.DeepEqual(pos, tc.wantPos) {
				t.Fatalf("pos = %q, want %q", pos, tc.wantPos)
			}
		})
	}
}

func TestTakeFlagValue(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		flag     string
		wantVal  string
		wantRest []string
	}{
		{
			name:     "leading space form",
			args:     []string{"--task", "T-1", ".env"},
			flag:     "--task",
			wantVal:  "T-1",
			wantRest: []string{".env"},
		},
		{
			name:     "trailing space form",
			args:     []string{".env", "--task", "T-1"},
			flag:     "--task",
			wantVal:  "T-1",
			wantRest: []string{".env"},
		},
		{
			name:     "equals form",
			args:     []string{"--task=T-1", ".env"},
			flag:     "--task",
			wantVal:  "T-1",
			wantRest: []string{".env"},
		},
		{
			name:     "stops scanning after double dash",
			args:     []string{"--task", "T-1", "--", "--task", "T-2"},
			flag:     "--task",
			wantVal:  "T-1",
			wantRest: []string{"--", "--task", "T-2"},
		},
		{
			name:     "double dash preserves flag-like positional arg",
			args:     []string{"--", "--task", "T-1"},
			flag:     "--task",
			wantVal:  "",
			wantRest: []string{"--", "--task", "T-1"},
		},
		{
			name:     "repeated flag strips all occurrences before double dash",
			args:     []string{"--task", "T-1", "--task=T-2", ".env"},
			flag:     "--task",
			wantVal:  "T-2",
			wantRest: []string{".env"},
		},
		{
			name:     "dangling flag with no value is stripped",
			args:     []string{"--task"},
			flag:     "--task",
			wantVal:  "",
			wantRest: []string{},
		},
		{
			name:     "does not match prefix of another flag",
			args:     []string{"--tasking", "x", ".env"},
			flag:     "--task",
			wantVal:  "",
			wantRest: []string{"--tasking", "x", ".env"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := append([]string(nil), tc.args...)
			val, rest := takeFlagValue(tc.args, tc.flag)
			if val != tc.wantVal {
				t.Fatalf("val = %q, want %q", val, tc.wantVal)
			}
			if !reflect.DeepEqual(rest, tc.wantRest) {
				t.Fatalf("rest = %q, want %q", rest, tc.wantRest)
			}
			if !reflect.DeepEqual(tc.args, orig) {
				t.Fatalf("input args mutated: got %q, want %q", tc.args, orig)
			}
		})
	}
}

func TestStripFlagTerminator(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"none", []string{"a", "b"}, []string{"a", "b"}},
		{"leading double dash", []string{"--", "-file"}, []string{"-file"}},
		{"double dash literal after terminator", []string{"--", "--"}, []string{"--"}},
		{"only double dash", []string{"--"}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := stripFlagTerminator(tc.args)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("stripFlagTerminator(%q) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

func writeStubDCStore(t *testing.T, argsLog string, conflict bool) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub for dcstore requires unix")
	}
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "dcstore")
	acquireResp := `printf '{"ok":true,"lease":{"id":"L-1","task_id":"T-1","owner":"agent","token":"tok-1","expires_at":"2026-12-19T12:00:00Z"}}\n'`
	if conflict {
		acquireResp = `printf '{"ok":false,"code":"lease_held_by_other","holder":"other-agent","error":"held"}\n'`
	}
	script := `#!/bin/sh
if [ -n "$STUB_ARGS_LOG" ]; then
  printf '%s\n' "$*" >> "$STUB_ARGS_LOG"
fi
for arg in "$@"; do
  if [ "$arg" = "serve" ]; then
    printf '{"ok":false,"error":"serve unsupported"}\n'
    exit 1
  fi
  if [ "$arg" = "task" ]; then
    printf '{"ok":true,"task":{"id":"T-1","title":"test task"}}\n'
    exit 0
  fi
  if [ "$arg" = "acquire" ]; then
    ` + acquireResp + `
    exit 0
  fi
done
printf '{"ok":false,"error":"unexpected command"}\n'
exit 1
`
	if err := execfiletest.WriteFile(stub, []byte(script)); err != nil {
		t.Fatal(err)
	}
	if argsLog != "" {
		t.Setenv("STUB_ARGS_LOG", argsLog)
	}
	t.Setenv("MANVI_STORE_BINARY", stub)
	t.Setenv("MANVI_STORE_DB", filepath.Join(t.TempDir(), "state.sqlite"))
	return stub
}

func TestCheckStripsLeadingFlagsBeforePath(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()
	writeStubDCStore(t, "", false)

	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"space form", []string{"--task", "T-1", ".env"}},
		{"equals form", []string{"--task=T-1", ".env"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := check(t.Context(), &out, g, tc.args)
			if !errors.Is(err, errCheckBlocked) && !errors.Is(err, errCheckHardBlocked) {
				t.Fatalf("check(%v): err = %v, want block error; out:\n%s", tc.args, err, out.String())
			}
			if !strings.Contains(out.String(), ".env") {
				t.Fatalf("check(%v): expected decision target .env, got:\n%s", tc.args, out.String())
			}
			if strings.Contains(out.String(), "--task") {
				t.Fatalf("check(%v): flag leaked into target path:\n%s", tc.args, out.String())
			}
		})
	}

	t.Run("double dash allows path starting with dash", func(t *testing.T) {
		var out strings.Builder
		_ = check(t.Context(), &out, g, []string{"--task", "T-1", "--", "-dash.env"})
		if !strings.Contains(out.String(), "-dash.env") {
			t.Fatalf("expected decision target -dash.env, got:\n%s", out.String())
		}
	})

	t.Run("missing path after flags returns usage error", func(t *testing.T) {
		var out strings.Builder
		err := check(t.Context(), &out, g, []string{"--task", "T-1"})
		if err == nil || !strings.Contains(err.Error(), "usage: manvi check") {
			t.Fatalf("check(--task T-1): err = %v, want usage error", err)
		}
	})
}

func TestAllowStripsLeadingFlagsBeforePath(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()

	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"space form", []string{"--reason", "urgent", "src/secret.go"}, "src/secret.go"},
		{"equals form", []string{"--reason=urgent", "src/other.go"}, "src/other.go"},
		{"double dash path starting with dash", []string{"--reason", "urgent", "--", "-dashed.go"}, "-dashed.go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			if err := allow(t.Context(), &out, g, tc.args); err != nil {
				t.Fatalf("allow(%v): err = %v\nout:\n%s", tc.args, err, out.String())
			}
			if !strings.Contains(out.String(), "granted ") {
				t.Fatalf("allow(%v): expected grant output, got:\n%s", tc.args, out.String())
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("allow(%v): expected target %q in output, got:\n%s", tc.args, tc.want, out.String())
			}
			if strings.Contains(out.String(), "--reason") {
				t.Fatalf("allow(%v): flag leaked into grant target:\n%s", tc.args, out.String())
			}
		})
	}

	t.Run("hard-blocked .env with leading --reason is refused rather than granting --reason", func(t *testing.T) {
		var out strings.Builder
		err := allow(t.Context(), &out, g, []string{"--reason", "urgent", ".env"})
		if err == nil || !strings.Contains(err.Error(), "refused:") {
			t.Fatalf("allow(--reason urgent .env): err = %v, want hard-rule refusal; out:\n%s", err, out.String())
		}
		if strings.Contains(out.String(), "--reason") {
			t.Fatalf("allow(--reason urgent .env): flag leaked into output:\n%s", out.String())
		}
	})

	t.Run("missing path after flags returns usage error", func(t *testing.T) {
		var out strings.Builder
		err := allow(t.Context(), &out, g, []string{"--reason", "urgent"})
		if err == nil || !strings.Contains(err.Error(), "usage: manvi allow") {
			t.Fatalf("allow(--reason urgent): err = %v, want usage error", err)
		}
	})
}

func TestLeaseAcquireStripsTTLAndReturnsConflictStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"space form", []string{"acquire", "--ttl", "5m", "T-1", "agent"}},
		{"equals form", []string{"acquire", "--ttl=5m", "T-1", "agent"}},
	} {
		t.Run("leading --ttl stripped ("+tc.name+")", func(t *testing.T) {
			argsLog := filepath.Join(t.TempDir(), "args.log")
			writeStubDCStore(t, argsLog, false)

			var out strings.Builder
			if err := lease(t.Context(), &out, tc.args); err != nil {
				t.Fatalf("lease(%v): err = %v\nout:\n%s", tc.args, err, out.String())
			}
			if !strings.Contains(out.String(), "acquired T-1") {
				t.Fatalf("expected acquired output, got:\n%s", out.String())
			}
			logged, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatal(err)
			}
			text := string(logged)
			if !strings.Contains(text, "--task T-1 --owner agent --ttl-seconds 300") {
				t.Fatalf("dcstore received wrong args:\n%s", text)
			}
		})
	}

	t.Run("missing owner after stripping --ttl returns usage error", func(t *testing.T) {
		writeStubDCStore(t, "", false)
		var out strings.Builder
		err := lease(t.Context(), &out, []string{"acquire", "--ttl", "5m", "T-1"})
		if err == nil || !strings.Contains(err.Error(), "usage: manvi lease acquire") {
			t.Fatalf("lease acquire missing owner: err = %v, want usage error", err)
		}
	})

	t.Run("conflict prints holder and maps to non-zero exit status without duplicate notes", func(t *testing.T) {
		writeStubDCStore(t, "", true)
		var out strings.Builder
		err := lease(t.Context(), &out, []string{"acquire", "T-1", "agent"})
		if !strings.Contains(out.String(), "held by other-agent") {
			t.Fatalf("expected holder line on stdout, got:\n%s", out.String())
		}
		if !errors.Is(err, errLeaseConflict) {
			t.Fatalf("lease acquire conflict: err = %v, want errLeaseConflict", err)
		}
		var notes bytes.Buffer
		code := statusFor(err, &notes)
		if code != 1 {
			t.Fatalf("statusFor(errLeaseConflict) = %d, want 1", code)
		}
		if notes.Len() != 0 {
			t.Fatalf("statusFor(errLeaseConflict) wrote duplicate notes %q, want empty", notes.String())
		}
	})
}

func TestCheckRejectsInvalidFlagsAndArguments(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()
	writeStubDCStore(t, "", false)

	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unknown flag before blocked file",
			args:    []string{"--json", ".env"},
			wantErr: `unknown flag "--json"`,
		},
		{
			name:    "unknown short flag before file",
			args:    []string{"-j", ".env"},
			wantErr: `unknown flag "-j"`,
		},
		{
			name:    "extra positional path",
			args:    []string{".env", "extra.go"},
			wantErr: "extra.go",
		},
		{
			name:    "combined positional path and --cmd",
			args:    []string{".env", "--cmd", "echo ok"},
			wantErr: "--cmd",
		},
		{
			name:    "missing value for trailing --task",
			args:    []string{"foo.go", "--task"},
			wantErr: "--task",
		},
		{
			name:    "missing value for --task before double dash",
			args:    []string{"--task", "--", ".env"},
			wantErr: "--task",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := check(t.Context(), &out, g, tc.args)
			if err == nil {
				t.Fatalf("check(%v) = nil, want error containing %q; out:\n%s", tc.args, tc.wantErr, out.String())
			}
			if errors.Is(err, errCheckBlocked) || errors.Is(err, errCheckHardBlocked) {
				t.Fatalf("check(%v) returned policy block %v instead of CLI parse error", tc.args, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("check(%v) err = %q, want substring %q", tc.args, err.Error(), tc.wantErr)
			}
			var notes bytes.Buffer
			if code := statusFor(err, &notes); code != 1 {
				t.Fatalf("statusFor(check(%v)) = %d, want 1", tc.args, code)
			}
		})
	}

	t.Run("trailing --task flag remains valid", func(t *testing.T) {
		var out strings.Builder
		err := check(t.Context(), &out, g, []string{".env", "--task", "T-1"})
		if !errors.Is(err, errCheckBlocked) && !errors.Is(err, errCheckHardBlocked) {
			t.Fatalf("check(.env --task T-1): err = %v, want block error; out:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), ".env") {
			t.Fatalf("expected decision target .env, got:\n%s", out.String())
		}
	})
}

func TestAllowRejectsInvalidFlagsAndArguments(t *testing.T) {
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	defer setProjectRootForTest(root)()

	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unknown --command flag",
			args:    []string{"--command", "git push --force", "--reason", "needed"},
			wantErr: `unknown flag "--command"`,
		},
		{
			name:    "extra positional path",
			args:    []string{".env", "extra.go", "--reason", "needed"},
			wantErr: "extra.go",
		},
		{
			name:    "combined positional path and --cmd",
			args:    []string{".env", "--cmd", "echo ok", "--reason", "needed"},
			wantErr: "--cmd",
		},
		{
			name:    "missing value for trailing --reason",
			args:    []string{".env", "--reason"},
			wantErr: "flag --reason requires a value",
		},
		{
			name:    "missing value for --reason before double dash",
			args:    []string{"--reason", "--", ".env"},
			wantErr: "flag --reason requires a value",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			err := allow(t.Context(), &out, g, tc.args)
			if err == nil {
				t.Fatalf("allow(%v) = nil, want error containing %q; out:\n%s", tc.args, tc.wantErr, out.String())
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("allow(%v) err = %q, want substring %q", tc.args, err.Error(), tc.wantErr)
			}
			if strings.Contains(out.String(), "not blocked") {
				t.Fatalf("allow(%v) should fail before evaluating target; out:\n%s", tc.args, out.String())
			}
			var notes bytes.Buffer
			if code := statusFor(err, &notes); code != 1 {
				t.Fatalf("statusFor(allow(%v)) = %d, want 1", tc.args, code)
			}
		})
	}
}

func TestLeaseAcquireRejectsInvalidFlagsAndArguments(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "unknown flag before positional args",
			args:    []string{"acquire", "--unknown", "T-1", "agent"},
			wantErr: `unknown flag "--unknown"`,
		},
		{
			name:    "missing value for trailing --ttl",
			args:    []string{"acquire", "T-1", "agent", "--ttl"},
			wantErr: "flag --ttl requires a value",
		},
		{
			name:    "missing value for --ttl before double dash",
			args:    []string{"acquire", "--ttl", "--", "T-1", "agent"},
			wantErr: "flag --ttl requires a value",
		},
		{
			name:    "extra positional argument",
			args:    []string{"acquire", "T-1", "agent", "extra"},
			wantErr: "usage: manvi lease acquire",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeStubDCStore(t, "", false)
			var out strings.Builder
			err := lease(t.Context(), &out, tc.args)
			if err == nil {
				t.Fatalf("lease(%v) = nil, want error containing %q; out:\n%s", tc.args, tc.wantErr, out.String())
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("lease(%v) err = %q, want substring %q", tc.args, err.Error(), tc.wantErr)
			}
			var notes bytes.Buffer
			if code := statusFor(err, &notes); code != 1 {
				t.Fatalf("statusFor(lease(%v)) = %d, want 1", tc.args, code)
			}
		})
	}

	t.Run("trailing --ttl remains valid", func(t *testing.T) {
		argsLog := filepath.Join(t.TempDir(), "args.log")
		writeStubDCStore(t, argsLog, false)

		var out strings.Builder
		if err := lease(t.Context(), &out, []string{"acquire", "T-1", "agent", "--ttl", "5m"}); err != nil {
			t.Fatalf("lease(acquire T-1 agent --ttl 5m): err = %v\nout:\n%s", err, out.String())
		}
		logged, err := os.ReadFile(argsLog)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logged), "--task T-1 --owner agent --ttl-seconds 300") {
			t.Fatalf("dcstore received wrong args:\n%s", string(logged))
		}
	})
}
