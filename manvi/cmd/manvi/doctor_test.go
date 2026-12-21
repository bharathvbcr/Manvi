package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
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
	oldProbe := probeHostContainment
	t.Cleanup(func() {
		containmentDoctorOS = oldOS
		probeHostContainment = oldProbe
	})

	// 1. Strict posture on Linux with /usr/bin/bwrap ready and an allow path.
	containmentDoctorOS = func() string { return "linux" }
	probeHostContainment = func(_ context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{
			Backend:      sandbox.ContainmentBackendBwrap,
			LauncherPath: sandbox.BwrapPath,
		}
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
	probeHostContainment = func(_ context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{
			Backend:    sandbox.ContainmentBackendUnavailable,
			PrimaryErr: errors.New("/usr/bin/sandbox-exec is missing"),
		}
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

// TestDoctorExecContainmentReportsLiveProbeFailure verifies that when the
// launcher binary exists and is executable but its live execution probe fails
// (e.g. unprivileged user namespaces blocked) and Landlock is also unavailable,
// reportExecContainment reports UNAVAILABLE with both bwrap and Landlock
// details and never prints launcher ready.
func TestDoctorExecContainmentReportsLiveProbeFailure(t *testing.T) {
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	oldOS := containmentDoctorOS
	oldProbe := probeHostContainment
	t.Cleanup(func() {
		containmentDoctorOS = oldOS
		probeHostContainment = oldProbe
	})

	containmentDoctorOS = func() string { return "linux" }
	probeHostContainment = func(_ context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{
			Backend:     sandbox.ContainmentBackendUnavailable,
			PrimaryErr:  fmt.Errorf("sandbox: %s live probe failed: exit status 1: bwrap: setting up uid map: Permission denied", sandbox.BwrapPath),
			FallbackErr: sandbox.ErrLandlockUnsupported,
		}
	}

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	reportExecContainment(t.Context(), &out, reg)
	text := out.String()
	for _, want := range []string{
		"UNAVAILABLE:",
		"setting up uid map: Permission denied",
		sandbox.ErrLandlockUnsupported.Error(),
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("reportExecContainment missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "launcher ready") {
		t.Fatalf("reportExecContainment falsely reported launcher ready on live probe failure:\n%s", text)
	}

	// Verify the default probeHostContainment delegates to sandbox.ProbeHostContainment.
	containmentDoctorOS = oldOS
	probeHostContainment = oldProbe
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		liveProbe := sandbox.ProbeHostContainment(t.Context())
		out.Reset()
		reportExecContainment(t.Context(), &out, reg)
		text = out.String()
		if !liveProbe.Available() {
			if !strings.Contains(text, "UNAVAILABLE:") || strings.Contains(text, "launcher ready") {
				t.Fatalf("default probeHostContainment disagreed with sandbox.ProbeHostContainment (%+v):\n%s", liveProbe, text)
			}
		} else {
			if !strings.Contains(text, "launcher ready:") {
				t.Fatalf("default probeHostContainment did not report launcher ready when sandbox.ProbeHostContainment succeeded (%+v):\n%s", liveProbe, text)
			}
		}
	}
}

// TestDoctorExecContainmentReportsLinuxLandlockFallback verifies that when
// bwrap fails on Linux but Landlock ABI >= 1 is available, reportExecContainment
// reports Landlock fallback readiness (with ABI version, bwrap error note, and
// allowlist egress note) rather than reporting the launcher as UNAVAILABLE.
func TestDoctorExecContainmentReportsLinuxLandlockFallback(t *testing.T) {
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	oldOS := containmentDoctorOS
	oldProbe := probeHostContainment
	t.Cleanup(func() {
		containmentDoctorOS = oldOS
		probeHostContainment = oldProbe
	})

	containmentDoctorOS = func() string { return "linux" }
	probeHostContainment = func(_ context.Context) sandbox.HostContainmentProbe {
		return sandbox.HostContainmentProbe{
			Backend:     sandbox.ContainmentBackendLandlock,
			LandlockABI: 3,
			PrimaryErr:  fmt.Errorf("sandbox: %s live probe failed: exit status 1: bwrap: setting up uid map: Permission denied", sandbox.BwrapPath),
		}
	}

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Set(flags.Human, flags.HarnessPosture, flags.PostureStrict); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	reportExecContainment(t.Context(), &out, reg)
	text := out.String()
	for _, want := range []string{
		"launcher ready: linux landlock+seccomp fallback (ABI v3)",
		"bwrap unavailable:",
		"setting up uid map: Permission denied",
		"requires bwrap and pasta",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("reportExecContainment missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "contained shell and verify commands will be refused") {
		t.Fatalf("reportExecContainment falsely reported containment refused when Landlock fallback is ready:\n%s", text)
	}
}

// TestDoctorStoreActiveLeasesErrorReportedAsDegraded verifies that when dcstore
// answers Available (health) successfully but ActiveLeases returns an error,
// doctor reports active leases as DEGRADED/UNAVAILABLE and never prints
// "0 active lease(s)".
func TestDoctorStoreActiveLeasesErrorReportedAsDegraded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell stub for dcstore requires unix")
	}
	root := t.TempDir()
	t.Chdir(root)
	defer setProjectRootForTest(root)()
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "dcstore")
	script := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "--version" ]; then
    printf '{"ok":true,"id":"dcstore","component":"dc-store","version":"0.2.5","schema_version":%d,"workbench_schema":%d}\n'
    exit 0
  fi
  if [ "$arg" = "serve" ]; then
    printf '{"ok":false,"error":"serve unsupported"}\n'
    exit 1
  fi
  if [ "$arg" = "health" ]; then
    printf '{"ok":true,"store":"dc-store","schema_version":%d,"exclusion_index":"verified"}\n'
    exit 0
  fi
done
printf '{"ok":false,"error":"database is locked"}\n'
exit 1
`, store.SchemaVersion, expectedDCStoreWorkbenchSchema, store.SchemaVersion)
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	compatStub := writeCompatScript(t, stubDir, "dc-compat", fmt.Sprintf(`
if [ "$1" = "--version" ]; then
  printf '{"ok":true,"id":"dc-compat","component":"dc-compat","version":"0.2.5","protocol_version":%d,"manifest_digest":"%s"}\n'
  exit 0
fi
printf '{"ok":true,"protocol_version":%d,"manifest_digest":"%s","verifier_version":"0.2.5","results":[{"name":"dcstore","path":"%s","ok":true,"status":"compatible","expected":{"schema_version":11,"workbench_schema":19},"reported":{"schema_version":11,"workbench_schema":19},"mismatches":[],"missing_fields":[],"detail":"dcstore compatibility verified against manifest"}]}\n'
`, compatProtocolVersion, compatManifestDigest, compatProtocolVersion, compatManifestDigest, stub))
	t.Setenv(envCompatBinary, compatStub)
	t.Setenv("MANVI_STORE_BINARY", stub)

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if strings.Contains(text, "0 active lease(s)") {
		t.Fatalf("doctor silently printed 0 active lease(s) when ActiveLeases failed:\n%s", text)
	}
	if !strings.Contains(text, "DEGRADED:") || !strings.Contains(text, "active leases UNAVAILABLE") {
		t.Fatalf("doctor did not report ActiveLeases failure as DEGRADED/UNAVAILABLE:\n%s", text)
	}
}

// TestDoctorHelperToolsEmitUntrustedNote verifies that all four companion
// binaries (dcverify, dcgrep, dcstore, devmap) route through reportHelperTool
// and emit the agent-writable untrustedNote when resolved via unresolvedTool.
func TestDoctorHelperToolsEmitUntrustedNote(t *testing.T) {
	cases := []struct {
		name   string
		label  string
		envKey string
	}{
		{name: "dcverify", label: "verifier", envKey: "MANVI_VERIFY_BINARY"},
		{name: "dcgrep", label: "searcher", envKey: "DEVCOUNCIL_GREP_BINARY"},
		{name: "dcstore", label: "store", envKey: "MANVI_STORE_BINARY"},
		{name: "devmap", label: "devmap", envKey: "MANVI_MAP_BINARY"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			inRepo := filepath.Join(root, "bin")
			marker := filepath.Join(root, "marker-"+tc.name)
			advWriteScript(t, filepath.Join(inRepo, exe(tc.name)), marker)
			t.Chdir(root)
			defer setProjectRootForTest(root)()
			isolatedUserConfig(t)
			t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")
			releaseStandIn(t, filepath.Join(t.TempDir(), "install"))
			t.Setenv("PATH", inRepo)
			t.Setenv(tc.envKey, "")

			reg, err := newRegistry("")
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := doctor(t.Context(), &out, reg); err != nil {
				t.Fatal(err)
			}
			text := out.String()

			// Find the section for this helper tool and verify the untrusted note appears right beneath it.
			wantHeader := fmt.Sprintf("  %-15s %s", tc.label, unresolvedTool(tc.name))
			idx := strings.Index(text, wantHeader)
			if idx < 0 {
				t.Fatalf("doctor output missing header %q:\n%s", wantHeader, text)
			}
			afterHeader := text[idx+len(wantHeader):]
			lines := strings.Split(afterHeader, "\n")
			if len(lines) < 2 || !strings.Contains(lines[1], "agent-writable") {
				t.Fatalf("doctor output for %s missing agent-writable untrustedNote directly after header:\n%s", tc.name, text[idx:])
			}
		})
	}
}
