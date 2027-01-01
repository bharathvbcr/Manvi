package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
)

func assertNoCLISlashLeak(t *testing.T, label, text string) {
	t.Helper()
	forbidden := []string{
		"(see: manvi ",
		"usage: manvi ",
		"manvi doctor",
		"manvi flags",
		"manvi local",
		"manvi use",
		"manvi global",
		"manvi tiers",
		"manvi pull",
		"manvi push",
		"manvi issues",
		"manvi lease",
		"manvi check",
		"manvi allow",
		"manvi probe",
		"manvi map build",
	}
	for _, bad := range forbidden {
		if strings.Contains(text, bad) {
			t.Errorf("%s leaked CLI text %q:\n%s", label, bad, text)
		}
	}
}

func TestTUISlashSurfaceHelpAllTwelveCommands(t *testing.T) {
	h, _, _ := slashHost(t)
	t.Chdir(t.TempDir())

	cases := []struct {
		name     string
		args     []string
		wantSub  string
		maxLines int
	}{
		{name: "doctor", args: []string{"--help"}, wantSub: "/doctor", maxLines: 4},
		{name: "flags", args: []string{"--help"}, wantSub: "/flags", maxLines: 5},
		{name: "local", args: []string{"--help"}, wantSub: "/local", maxLines: 4},
		{name: "use", args: []string{"--help"}, wantSub: "/use", maxLines: 10},
		{name: "global", args: []string{"--help"}, wantSub: "/use", maxLines: 10},
		{name: "tiers", args: []string{"--help"}, wantSub: "/tiers", maxLines: 4},
		{name: "pull", args: []string{"--help"}, wantSub: "/pull", maxLines: 4},
		{name: "push", args: []string{"--help"}, wantSub: "/push", maxLines: 4},
		{name: "issues", args: []string{"--help"}, wantSub: "/issues", maxLines: 4},
		{name: "lease", args: []string{"--help"}, wantSub: "/lease", maxLines: 4},
		{name: "leases", args: []string{"--help"}, wantSub: "/lease", maxLines: 4},
		{name: "check", args: []string{"--help"}, wantSub: "/check", maxLines: 4},
		{name: "allow", args: []string{"--help"}, wantSub: "/allow", maxLines: 4},
		{name: "probe", args: []string{"--help"}, wantSub: "/probe", maxLines: 4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			_, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", tc.name, tc.args, &out)
			if err != nil {
				t.Fatalf("/%s %v failed: %v", tc.name, tc.args, err)
			}
			got := out.String()
			if !strings.Contains(got, tc.wantSub) {
				t.Errorf("/%s --help output missing %q:\n%s", tc.name, tc.wantSub, got)
			}
			assertNoCLISlashLeak(t, "/"+tc.name+" --help", got)
			lines := strings.Split(strings.TrimSpace(got), "\n")
			if len(lines) > tc.maxLines {
				t.Errorf("/%s --help emitted %d lines (want <= %d):\n%s", tc.name, len(lines), tc.maxLines, got)
			}
		})
	}
}

func TestTUISlashSurfaceInvalidArgsAllTwelveCommands(t *testing.T) {
	h, _, _ := slashHost(t)
	root := t.TempDir()
	t.Chdir(root)
	g, _, err := buildGateFor(h.reg, root)
	if err != nil {
		t.Fatal(err)
	}
	h.sessions["S1"].gate = g

	cases := []struct {
		label      string
		name       string
		args       []string
		wantSub    string
		singleLine bool
	}{
		{label: "doctor flag", name: "doctor", args: []string{"--bogus"}, wantSub: "(see: /doctor --help)"},
		{label: "doctor arg", name: "doctor", args: []string{"extra"}, wantSub: "(see: /doctor --help)"},
		{label: "tiers arg", name: "tiers", args: []string{"extra"}, wantSub: "(see: /tiers --help)"},
		{label: "flags unknown opt", name: "flags", args: []string{"--bogus"}, wantSub: "(see: /flags --help)"},
		{label: "flags set missing val", name: "flags", args: []string{"set", "onlykey"}, wantSub: "/flags set KEY VALUE"},
		{label: "flags set unknown key", name: "flags", args: []string{"set", "no.such.key", "1"}, wantSub: "/flags --all"},
		{label: "local unknown opt", name: "local", args: []string{"--bogus"}, wantSub: "usage: /local"},
		{label: "use bad mode", name: "use", args: []string{"bogus"}, wantSub: "/use", singleLine: true},
		{label: "use bad flag", name: "use", args: []string{"--bogus"}, wantSub: "/use", singleLine: true},
		{label: "use base-url cloud", name: "use", args: []string{"cloud", "--base-url", "http://127.0.0.1:1/v1"}, wantSub: "/use local", singleLine: true},
		{label: "use region local", name: "use", args: []string{"local", "--region", "us-east-1"}, wantSub: "/use bedrock", singleLine: true},
		{label: "pull extra", name: "pull", args: []string{"extra"}, wantSub: "usage: /pull"},
		{label: "push extra", name: "push", args: []string{"extra"}, wantSub: "usage: /push"},
		{label: "issues extra", name: "issues", args: []string{"extra"}, wantSub: "usage: /issues"},
		{label: "lease bad opt", name: "lease", args: []string{"--bogus"}, wantSub: "(see: /lease --help)"},
		{label: "lease list extra", name: "lease", args: []string{"list", "extra"}, wantSub: "(see: /lease --help)"},
		{label: "lease acquire missing", name: "lease", args: []string{"acquire", "only-task"}, wantSub: "usage: /lease acquire"},
		{label: "lease acquire bad flag", name: "lease", args: []string{"acquire", "--bogus"}, wantSub: "(see: /lease --help)"},
		{label: "lease release missing", name: "lease", args: []string{"release", "only-task"}, wantSub: "usage: /lease release"},
		{label: "check no args", name: "check", args: nil, wantSub: "usage: /check"},
		{label: "allow no args", name: "allow", args: nil, wantSub: "usage: /allow"},
		{label: "probe no args", name: "probe", args: nil, wantSub: "usage: /probe"},
		{label: "probe bad flag", name: "probe", args: []string{"local", "--bogus"}, wantSub: "(see: /probe --help)"},
	}

	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			var out bytes.Buffer
			_, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", tc.name, tc.args, &out)
			if err == nil {
				t.Fatalf("/%s %v succeeded (output=%q), want error", tc.name, tc.args, out.String())
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantSub) {
				t.Errorf("/%s %v err = %q, want substring %q", tc.name, tc.args, msg, tc.wantSub)
			}
			assertNoCLISlashLeak(t, tc.label, msg)
			if tc.singleLine && strings.Contains(msg, "\n") {
				t.Errorf("/%s %v err should be single-line in TUI, got:\n%s", tc.name, tc.args, msg)
			}
		})
	}
}

func TestTUISlashSurfaceInlineHints(t *testing.T) {
	t.Run("tiers footer uses /flags set", func(t *testing.T) {
		h, _, _ := slashHost(t)
		var out bytes.Buffer
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", "tiers", nil, &out); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if !strings.Contains(got, "'/flags set'") {
			t.Errorf("/tiers output missing '/flags set':\n%s", got)
		}
		assertNoCLISlashLeak(t, "/tiers", got)
	})

	t.Run("doctor header and unset model hint use slash syntax", func(t *testing.T) {
		h, _, _ := slashHost(t)
		t.Setenv("MANVI_MODEL", "")
		if err := h.reg.Set(flags.Human, flags.LLMDefaultProvider, "custom-unknown"); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", "doctor", nil, &out); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if !strings.HasPrefix(got, "/doctor\n") {
			t.Errorf("/doctor output should start with '/doctor', got:\n%s", got)
		}
		if !strings.Contains(got, "run '/use'") {
			t.Errorf("/doctor unset model hint missing \"run '/use'\":\n%s", got)
		}
		assertNoCLISlashLeak(t, "/doctor", got)
	})

	t.Run("check soft block prints overridable /allow hint", func(t *testing.T) {
		h, _, _ := slashHost(t)
		root := t.TempDir()
		t.Chdir(root)
		if err := h.reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
			t.Fatal(err)
		}
		g, _, err := buildGateFor(h.reg, root)
		if err != nil {
			t.Fatal(err)
		}
		h.sessions["S1"].gate = g

		var out bytes.Buffer
		// Soft-blockable command or path: test via /check on a soft-blocked decision via printDecisionForSurface
		// and also ensure /check on a hard-blocked path still works without leaking CLI syntax.
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", "check", []string{".env"}, &out); err != nil {
			t.Fatalf("/check .env failed: %v", err)
		}
		assertNoCLISlashLeak(t, "/check .env", out.String())

		// Verify overridable soft block via /check --cmd on an unallowed command.
		var softOut bytes.Buffer
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", "check", []string{"--cmd", "curl https://example.com"}, &softOut); err != nil {
			t.Fatalf("/check --cmd failed: %v", err)
		}
		if !strings.Contains(softOut.String(), "overridable: /allow --cmd 'curl https://example.com' --reason \"...\"") {
			t.Errorf("/check --cmd soft block missing /allow hint:\n%s", softOut.String())
		}
		assertNoCLISlashLeak(t, "/check --cmd", softOut.String())
	})

	t.Run("local next-step hints use /use local and /probe local", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/models":
				_, _ = w.Write([]byte(`{"data":[{"id":"qwen-coder"}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		h, _, _ := slashHost(t)
		t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), srv.URL+"/v1")
		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		h.reg = reg

		var out bytes.Buffer
		if _, err := h.runCommand(t.Context(), h.sessions["S1"], "S1", "local", nil, &out); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		if !strings.Contains(got, "/use local") || !strings.Contains(got, "/probe local") {
			t.Errorf("/local output missing /use local or /probe local hints:\n%s", got)
		}
		if strings.Contains(got, "manvi-local") {
			t.Errorf("/local output in TUI should not recommend shell wrapper manvi-local:\n%s", got)
		}
		assertNoCLISlashLeak(t, "/local", got)
	})
}

func TestSurfaceShellOutputPreserved(t *testing.T) {
	t.Run("args helpers preserve (see: manvi <cmd> --help)", func(t *testing.T) {
		if err := requireNoArgs("doctor", []string{"--bogus"}); err == nil || err.Error() != `unknown option "--bogus" (see: manvi doctor --help)` {
			t.Errorf("requireNoArgs flag err = %v", err)
		}
		if err := requireNoArgs("tiers", []string{"extra"}); err == nil || err.Error() != `unexpected argument "extra" (see: manvi tiers --help)` {
			t.Errorf("requireNoArgs pos err = %v", err)
		}
		if _, err := parseStrictArgs("probe", []string{"--model"}, nil, []string{"--model"}); err == nil || err.Error() != `option "--model" requires a value (see: manvi probe --help)` {
			t.Errorf("parseStrictArgs missing value err = %v", err)
		}
	})

	t.Run("CLI use error preserves full useUsage wall", func(t *testing.T) {
		uh := newUseHarness(t)
		_, err := uh.run(t, "bogus")
		if err == nil {
			t.Fatal("manvi use bogus succeeded, want error")
		}
		if !strings.Contains(err.Error(), "manvi use: \"bogus\" is not a mode") || !strings.Contains(err.Error(), useUsage) {
			t.Errorf("CLI use error changed:\n%s", err.Error())
		}
	})

	t.Run("CLI flags preserves manvi flags errors and usage", func(t *testing.T) {
		reg := newTestRegistry(t)
		var out bytes.Buffer
		if _, err := flagsCommand(&out, reg, []string{"--help"}, surfaceShell); err != nil {
			t.Fatal(err)
		}
		if out.String() != flagsUsage+"\n" {
			t.Errorf("CLI flags --help = %q, want %q", out.String(), flagsUsage+"\n")
		}
		if _, err := flagsCommand(&out, reg, []string{"set", "only"}, surfaceShell); err == nil || err.Error() != "usage: manvi flags set KEY VALUE   (manvi flags --all lists every key)" {
			t.Errorf("CLI flags set err = %v", err)
		}
	})

	t.Run("CLI check and allow preserve manvi usage and checkStatus sentinels", func(t *testing.T) {
		root := t.TempDir()
		t.Chdir(root)
		reg := newTestRegistry(t)
		g, _, err := buildGateFor(reg, root)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := check(context.Background(), &out, g, nil); err == nil || !strings.HasPrefix(err.Error(), "usage: manvi check ") {
			t.Errorf("CLI check no-args err = %v", err)
		}
		if err := check(context.Background(), &out, g, []string{".env"}); !errors.Is(err, errCheckHardBlocked) {
			t.Errorf("CLI check .env err = %v, want errCheckHardBlocked", err)
		}
		if _, err := parseAllowArgs(nil); err == nil || !strings.HasPrefix(err.Error(), "usage: manvi allow ") {
			t.Errorf("CLI allow no-args err = %v", err)
		}
		var softOut bytes.Buffer
		printDecision(&softOut, policy.Decision{
			Action:   policy.Deny,
			Rule:     policy.RuleUnplannedScope,
			Severity: policy.Soft,
			Target:   "go.mod",
			Reason:   "unplanned file",
		})
		if !strings.Contains(softOut.String(), "overridable: manvi allow go.mod --reason \"...\"") {
			t.Errorf("CLI printDecision missing manvi allow hint:\n%s", softOut.String())
		}
	})

	t.Run("CLI lease probe quick_actions tiers local doctor preserve manvi strings", func(t *testing.T) {
		if _, err := parseLeaseArgs([]string{"acquire", "only"}); err == nil || err.Error() != leaseAcquireUsage {
			t.Errorf("CLI lease acquire err = %v", err)
		}
		if _, err := parseProbeArgs(nil); err == nil || !strings.HasPrefix(err.Error(), "usage: manvi probe ") {
			t.Errorf("CLI probe err = %v", err)
		}
		if err := runQuickAction(context.Background(), &bytes.Buffer{}, t.TempDir(), "pull", []string{"extra"}, osQuickCommandRunner{}); err == nil || err.Error() != "usage: manvi pull" {
			t.Errorf("CLI pull err = %v", err)
		}
		reg, err := newRegistry("")
		if err != nil {
			t.Fatal(err)
		}
		var tiersOut bytes.Buffer
		if err := showTiers(&tiersOut, reg); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(tiersOut.String(), "'manvi flags set'") {
			t.Errorf("CLI tiers missing 'manvi flags set':\n%s", tiersOut.String())
		}
		var docOut bytes.Buffer
		if err := doctor(context.Background(), &docOut, reg); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(docOut.String(), "manvi doctor\n") {
			t.Errorf("CLI doctor missing 'manvi doctor' header:\n%s", docOut.String())
		}
		if err := showLocal(context.Background(), &bytes.Buffer{}, reg, []string{"--bogus"}); err == nil || !strings.Contains(err.Error(), "usage: manvi local ") {
			t.Errorf("CLI local err = %v", err)
		}
		var howToOut bytes.Buffer
		reportHowToUse(context.Background(), &howToOut, reg, []local.Server{{
			BaseURL: "http://127.0.0.1:11434/v1",
			Models:  []local.ServedModel{{ID: "qwen-coder", CapabilitiesKnown: true, SupportsCompletion: true, SupportsTools: true}},
		}}, true)
		if !strings.Contains(howToOut.String(), "manvi use local") || !strings.Contains(howToOut.String(), "manvi probe local") {
			t.Errorf("CLI local reportHowToUse missing manvi hints:\n%s", howToOut.String())
		}
	})
}
