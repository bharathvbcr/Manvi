package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// TestDoctorSplitsRepoAndUserConfig verifies that user-config keys
// (llm.provider.default, llm.tier.main) are reported under user config and
// NEVER attributed to a missing or unrelated repository .devcouncil/config.yaml.
func TestDoctorSplitsRepoAndUserConfig(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	defer setProjectRootForTest(root)()

	outside := t.TempDir()
	userCfg := filepath.Join(outside, "config.yaml")
	if err := os.WriteFile(userCfg, []byte("llm.provider.default: anthropic\nllm.tier.main: claude-sonnet-5-5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envUserConfig, userCfg)
	t.Setenv("MANVI_MODEL", "")
	// Point local URL at a closed port so doctor never hits a real local server.
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	reg, err := newRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()

	// Repo config does not exist in root, so it must say absent — not "read, 2 setting(s)".
	if !strings.Contains(text, "config          "+configPath()+"\n                  absent") {
		t.Errorf("missing repo config was not reported as absent:\n%s", text)
	}
	if !strings.Contains(text, "user config     "+userCfg+"\n                  read, 2 setting(s): llm.provider.default, llm.tier.main") {
		t.Errorf("user config settings were not attributed to user config:\n%s", text)
	}
}

// TestDoctorReportsActiveProviderModelAndCloudReasoning verifies that on
// Anthropic (cloud), doctor displays the active provider + model and evaluates
// reasoning from the cloud model capability rather than llm.local.supports_reasoning.
func TestDoctorReportsActiveProviderModelAndCloudReasoning(t *testing.T) {
	isolatedUserConfig(t)
	t.Setenv("MANVI_MODEL", "")
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.LLMDefaultProvider, "anthropic"); err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.LLMLocalSupportsReasoning, "false"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"provider        anthropic",
		"model           claude-opus-5-5",
		"reasoning       adaptive (model default on claude-opus-5-5",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor output missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "llm.local.supports_reasoning=false") {
		t.Errorf("cloud provider doctor misreported local-only reasoning flag:\n%s", text)
	}

	// Setting llm.effort on Anthropic should report the requested effort.
	if err := reg.Set(flags.Human, flags.LLMEffort, "high"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `reasoning       requested at effort "high"`) {
		t.Errorf("doctor did not report configured cloud effort:\n%s", out.String())
	}

	// Model without reasoning capability (claude-haiku-4-5) should report unsupported.
	t.Setenv("MANVI_MODEL", "claude-haiku-4-5")
	out.Reset()
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "reasoning       unsupported by claude-haiku-4-5") {
		t.Errorf("doctor did not report unsupported reasoning for claude-haiku-4-5:\n%s", out.String())
	}
}

// TestDoctorAnthropicAccountsHint verifies that when ANTHROPIC_API_KEY is
// absent but ~/.anthropic-accounts exists, doctor prints the wrapper hint.
func TestDoctorAnthropicAccountsHint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// os.UserHomeDir reads USERPROFILE on Windows, not HOME.
	t.Setenv("USERPROFILE", home)
	if err := os.WriteFile(filepath.Join(home, ".anthropic-accounts"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	providersEnv(t, "", "")
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "anthropic-account exec") {
		t.Errorf("doctor missing anthropic-account hint when ~/.anthropic-accounts exists:\n%s", out.String())
	}
}

func TestDoctorReportsContainmentModeOriginAndLauncherReadiness(t *testing.T) {
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	oldOS := containmentDoctorOS
	oldProbe := probeContainmentLauncher
	t.Cleanup(func() {
		containmentDoctorOS = oldOS
		probeContainmentLauncher = oldProbe
	})

	// 1. Strict posture on Linux with /usr/bin/bwrap ready and an allow path.
	containmentDoctorOS = func() string { return "linux" }
	probeContainmentLauncher = func(path string) error {
		if path != sandbox.BwrapPath {
			t.Errorf("probed %q on linux, want %q", path, sandbox.BwrapPath)
		}
		return nil
	}
	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, execContainmentAllowPathsKey, "testdata/.env"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"containment     workspace (harness.posture=strict/override)",
		"allow paths: testdata/.env",
		"launcher ready: " + sandbox.BwrapPath,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor output missing %q:\n%s", want, text)
		}
	}

	// 2. Strict posture on darwin with /usr/bin/sandbox-exec unavailable.
	containmentDoctorOS = func() string { return "darwin" }
	probeContainmentLauncher = func(path string) error {
		if path != sandbox.SandboxExecPath {
			t.Errorf("probed %q on darwin, want %q", path, sandbox.SandboxExecPath)
		}
		return errors.New("/usr/bin/sandbox-exec is missing")
	}
	out.Reset()
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text = out.String()
	for _, want := range []string{
		"containment     secrets (harness.posture=strict/override)",
		"UNAVAILABLE: /usr/bin/sandbox-exec is missing",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor output missing %q:\n%s", want, text)
		}
	}
}
