package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/hosttelemetry/cmdclassify"
)

func TestExecPlacementCleanForgeAndJobID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	t.Run("captures sanitized forge job ID and renders header", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route")
		script := "#!/bin/sh\n" +
			"echo 'forge-route: offloaded to forge job 20261230-101500-abc123 (Manvi@deadbeef1234, heavy)' >&2\n" +
			"echo 'ok github.com/example/pkg 0.1s'\n" +
			"exit 0\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)

		res := runExecTool(t, reg, "go test ./...")
		if res.IsError {
			t.Fatalf("expected success, got error: %s", res.Text)
		}
		if res.ExecPlacement == nil {
			t.Fatal("expected non-nil ExecPlacement")
		}
		if res.ExecPlacement.Placement != "forge" {
			t.Errorf("Placement = %q, want %q", res.ExecPlacement.Placement, "forge")
		}
		if res.ExecPlacement.ForgeJobID != "20261230-101500-abc123" {
			t.Errorf("ForgeJobID = %q, want %q", res.ExecPlacement.ForgeJobID, "20261230-101500-abc123")
		}
		if res.ExecPlacement.RouteReason == "" {
			t.Error("expected non-empty RouteReason")
		}
		for _, want := range []string{
			"[exec-placement: placement=forge",
			"job_id=20261230-101500-abc123",
			"reason=",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
	})

	t.Run("sanitizes secret-looking forge job ID", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-secret")
		script := "#!/bin/sh\n" +
			"echo 'forge-route: job_id=sk-leaked-secret-value' >&2\n" +
			"echo 'ok'\n" +
			"exit 0\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)

		res := runExecTool(t, reg, "go test ./...")
		if res.ExecPlacement == nil {
			t.Fatal("expected non-nil ExecPlacement")
		}
		if strings.Contains(res.ExecPlacement.ForgeJobID, "sk-leaked-secret-value") {
			t.Fatalf("ForgeJobID leaked secret: %q", res.ExecPlacement.ForgeJobID)
		}
		if res.ExecPlacement.ForgeJobID != "[redacted]" {
			t.Errorf("ForgeJobID = %q, want [redacted]", res.ExecPlacement.ForgeJobID)
		}
		headerLine, _, _ := strings.Cut(res.Text, "\n")
		if strings.Contains(headerLine, "sk-leaked-secret-value") || !strings.Contains(headerLine, "job_id=[redacted]") {
			t.Fatalf("placement header did not redact secret: %q", headerLine)
		}
	})
}

func TestExecPlacementCleanMac(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	t.Run("non-allowlisted command runs on mac with classifier reason", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "off")
		reg := newAdvisoryExecRegistry(t, "", nil)
		res := runExecTool(t, reg, "echo hello-mac")
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		if res.ExecPlacement == nil {
			t.Fatal("expected non-nil ExecPlacement")
		}
		if res.ExecPlacement.Placement != "mac" {
			t.Errorf("Placement = %q, want %q", res.ExecPlacement.Placement, "mac")
		}
		if !strings.Contains(res.ExecPlacement.RouteReason, "allowlist") {
			t.Errorf("RouteReason = %q, want classifier allowlist reason", res.ExecPlacement.RouteReason)
		}
		if !strings.Contains(res.Text, "[exec-placement: placement=mac reason=") {
			t.Errorf("res.Text missing mac placement header:\n%s", res.Text)
		}
	})

	t.Run("offload-eligible command with offload disabled explains why it ran on mac", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_OFFLOAD", "off")
		reg := newAdvisoryExecRegistry(t, "", nil)
		if err := os.WriteFile(filepath.Join(reg.deps.Root, "verify.sh"), []byte("#!/bin/sh\necho ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := runExecTool(t, reg, "sh verify.sh")
		if res.IsError {
			t.Fatalf("unexpected error: %s", res.Text)
		}
		if res.ExecPlacement == nil || res.ExecPlacement.Placement != "mac" {
			t.Fatalf("expected mac ExecPlacement, got %+v", res.ExecPlacement)
		}
		if res.ExecPlacement.RouteReason != "forge offload disabled" {
			t.Errorf("RouteReason = %q, want %q", res.ExecPlacement.RouteReason, "forge offload disabled")
		}
	})
}

func TestExecPlacementCleanSplit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	script := "#!/bin/sh\n" +
		"echo 'forge-route: offloaded to forge job 20261230-112233-split1 (Manvi@abc123, heavy)' >&2\n" +
		"echo 'forge-phase-output'\n" +
		"exit 0\n"
	if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	reg := newAdvisoryExecRegistry(t, fakeBin, nil)

	res := runExecTool(t, reg, "cargo test --workspace && echo local-phase-output")
	if res.IsError {
		t.Fatalf("unexpected error: %s", res.Text)
	}
	if res.ExecPlacement == nil {
		t.Fatal("expected non-nil ExecPlacement")
	}
	if res.ExecPlacement.Placement != "split" {
		t.Errorf("Placement = %q, want %q", res.ExecPlacement.Placement, "split")
	}
	if res.ExecPlacement.ForgeJobID != "20261230-112233-split1" {
		t.Errorf("ForgeJobID = %q, want %q", res.ExecPlacement.ForgeJobID, "20261230-112233-split1")
	}
	if len(res.ExecPlacement.Phases) != 2 {
		t.Fatalf("len(Phases) = %d, want 2: %+v", len(res.ExecPlacement.Phases), res.ExecPlacement.Phases)
	}
	p1, p2 := res.ExecPlacement.Phases[0], res.ExecPlacement.Phases[1]
	if p1.Index != 1 || p1.PlannedRoute != "forge" || p1.ActualHost != "forge" || p1.ForgeJobID != "20261230-112233-split1" {
		t.Errorf("unexpected phase 1: %+v", p1)
	}
	if p2.Index != 2 || p2.PlannedRoute != "local" || p2.ActualHost != "mac" || p2.Operator != "&&" {
		t.Errorf("unexpected phase 2: %+v", p2)
	}
	for _, want := range []string{
		"[exec-placement: placement=split job_id=20261230-112233-split1",
		"--- phase 1 (forge, job_id=20261230-112233-split1) ---",
		"forge-phase-output",
		"--- phase 2 (mac) ---",
		"local-phase-output",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("res.Text missing %q:\n%s", want, res.Text)
		}
	}
}

func TestExecPlacementSplitAllForgeFallbacks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	t.Run("end-to-end split where forge phase falls back reports placement=mac", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-fb")
		script := "#!/bin/sh\n" +
			"echo 'forge-route: local (forge tier is severe)' >&2\n" +
			"exit 78\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)
		if err := os.WriteFile(filepath.Join(reg.deps.Root, "verify.sh"), []byte("#!/bin/sh\necho local-verify-ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		res := runExecTool(t, reg, "sh verify.sh && echo after-verify")
		if res.IsError {
			t.Fatalf("expected fallback success, got error: %s", res.Text)
		}
		if res.ExecPlacement == nil {
			t.Fatal("expected non-nil ExecPlacement")
		}
		if res.ExecPlacement.Placement != "mac" {
			t.Errorf("Placement = %q, want %q when all forge phases fell back", res.ExecPlacement.Placement, "mac")
		}
		if len(res.ExecPlacement.Phases) != 2 {
			t.Fatalf("len(Phases) = %d, want 2", len(res.ExecPlacement.Phases))
		}
		if res.ExecPlacement.Phases[0].ActualHost != "mac" || !strings.Contains(res.ExecPlacement.Phases[0].FallbackReason, "forge tier is severe") {
			t.Errorf("unexpected phase 1 fallback metadata: %+v", res.ExecPlacement.Phases[0])
		}
		for _, want := range []string{
			"[exec-placement: placement=mac",
			"--- phase 1 (mac, fallback from forge) ---",
			"local-verify-ok",
			"--- phase 2 (mac) ---",
			"after-verify",
			"forge_fallback_phase_1=",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "forge_offload_fallback (phase 1):") && strings.Contains(s, "forge tier is severe")
		}) {
			t.Errorf("res.Degraded missing phase 1 fallback: %v", res.Degraded)
		}
	})

	t.Run("multiple forge phase fallbacks are all preserved with phase indices and secret redaction", func(t *testing.T) {
		countFile := filepath.Join(t.TempDir(), "count")
		fakeBin := filepath.Join(t.TempDir(), "forge-route-multi-fb")
		script := "#!/bin/sh\n" +
			"if [ ! -f " + countFile + " ]; then\n" +
			"  echo 1 > " + countFile + "\n" +
			"  echo 'forge-route: local (first fallback reason token=secret1)' >&2\n" +
			"  exit 78\n" +
			"else\n" +
			"  echo 'forge-route: local (second fallback reason token=secret2)' >&2\n" +
			"  exit 78\n" +
			"fi\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)
		if err := os.WriteFile(filepath.Join(reg.deps.Root, "verify.sh"), []byte("#!/bin/sh\necho verify-ran\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		phases := []cmdclassify.Phase{
			{Command: "sh verify.sh", Route: cmdclassify.RouteForge, Reason: "first forge phase"},
			{Command: "sh verify.sh", Route: cmdclassify.RouteForge, Operator: "&&", Reason: "second forge phase"},
		}
		var advisory execAdvisory
		var leaseNotes []string
		offloadCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		split := reg.execSplitCommand(context.Background(), offloadCtx, phases, unifiedExecOpts{localTimeout: time.Minute, offloadTimeout: time.Minute, advisory: &advisory}, &leaseNotes)
		placement := buildSplitExecPlacement("multi-phase split", split.phases)
		res := reg.commandResult("sh verify.sh && sh verify.sh", policy.Decision{Action: policy.Allow}, split.out, split.exitCode, split.timedOut, split.runErr, 10*time.Millisecond, split.timeout, placement)
		if banner := advisory.banner(); banner != "" {
			res.Text = strings.TrimRight(res.Text, "\n") + "\n" + banner
		}
		res.Degraded = append(res.Degraded, advisory.degradedEntries()...)

		if res.ExecPlacement.Placement != "mac" {
			t.Errorf("Placement = %q, want %q", res.ExecPlacement.Placement, "mac")
		}
		if len(res.ExecPlacement.Phases) != 2 {
			t.Fatalf("len(Phases) = %d, want 2", len(res.ExecPlacement.Phases))
		}
		if !strings.Contains(res.ExecPlacement.Phases[0].FallbackReason, "first fallback reason") {
			t.Errorf("phase 1 fallback missing: %+v", res.ExecPlacement.Phases[0])
		}
		if !strings.Contains(res.ExecPlacement.Phases[1].FallbackReason, "second fallback reason") {
			t.Errorf("phase 2 fallback dropped: %+v", res.ExecPlacement.Phases[1])
		}
		for _, want := range []string{
			"forge_fallback_phase_1=",
			"first fallback reason",
			"forge_fallback_phase_2=",
			"second fallback reason",
			"token=[redacted]",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
		for _, forbidden := range []string{"secret1", "secret2"} {
			if strings.Contains(res.Text, forbidden) {
				t.Errorf("res.Text leaked %q:\n%s", forbidden, res.Text)
			}
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "forge_offload_fallback (phase 1):") && strings.Contains(s, "first fallback reason")
		}) {
			t.Errorf("Degraded missing phase 1 fallback: %v", res.Degraded)
		}
		if !slices.ContainsFunc(res.Degraded, func(s string) bool {
			return strings.Contains(s, "forge_offload_fallback (phase 2):") && strings.Contains(s, "second fallback reason")
		}) {
			t.Errorf("Degraded missing phase 2 fallback: %v", res.Degraded)
		}
	})
}

func TestExecPlacementSplitTimeoutAndFailureAttribution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	t.Run("timed-out local phase names phase index and host while preserving completed forge output", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route")
		if err := writeForegroundForgeRoute(fakeBin, []byte("#!/bin/sh\necho forge-phase-ok\n")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)

		plan := cmdclassify.Split("cargo test --workspace; sleep 5", nil)
		if plan.Route != cmdclassify.RouteSplit || len(plan.Phases) != 2 {
			t.Fatalf("unexpected split plan: %+v", plan)
		}
		var advisory execAdvisory
		var leaseNotes []string
		offloadCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		split := reg.execSplitCommand(context.Background(), offloadCtx, plan.Phases, unifiedExecOpts{localTimeout: 200 * time.Millisecond, offloadTimeout: time.Minute, advisory: &advisory}, &leaseNotes)
		placement := buildSplitExecPlacement(plan.Reason, split.phases)
		res := reg.commandResult("cargo test --workspace; sleep 5", policy.Decision{Action: policy.Allow}, split.out, split.exitCode, split.timedOut, split.runErr, 200*time.Millisecond, split.timeout, placement)

		if !res.IsError {
			t.Fatalf("expected timeout error, got success: %s", res.Text)
		}
		if res.ExecPlacement == nil || res.ExecPlacement.Placement != "split" {
			t.Fatalf("expected split ExecPlacement, got %+v", res.ExecPlacement)
		}
		if len(res.ExecPlacement.Phases) != 2 {
			t.Fatalf("len(Phases) = %d, want 2", len(res.ExecPlacement.Phases))
		}
		if !res.ExecPlacement.Phases[1].TimedOut || res.ExecPlacement.Phases[1].ActualHost != "mac" || res.ExecPlacement.Phases[1].Index != 2 {
			t.Errorf("unexpected phase 2 timeout metadata: %+v", res.ExecPlacement.Phases[1])
		}
		for _, want := range []string{
			"[exec-placement: placement=split",
			"command timed out after 200ms (phase 2 on mac):",
			"--- phase 1 (forge) ---",
			"forge-phase-ok",
			"--- phase 2 (mac) ---",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
	})

	t.Run("end-to-end timed-out forge phase in split command names phase 1 on forge", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-slow")
		script := "#!/bin/sh\n" +
			"echo 'forge-route: offloaded to forge job 20261230-timeout-1 (Manvi@abc, heavy)' >&2\n" +
			"echo 'partial-forge-out'\n" +
			"sleep 10\n"
		if err := writeForegroundForgeRoute(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)
		reg.deps.ForgeOffloadTimeout = 200 * time.Millisecond

		res := runExecTool(t, reg, "cargo test --workspace && echo should-not-run")
		if !res.IsError {
			t.Fatalf("expected timeout error, got success: %s", res.Text)
		}
		if res.ExecPlacement == nil {
			t.Fatal("expected non-nil ExecPlacement")
		}
		if res.ExecPlacement.Placement != "forge" {
			t.Errorf("Placement = %q, want %q when only forge phase ran", res.ExecPlacement.Placement, "forge")
		}
		if res.ExecPlacement.ForgeJobID != "20261230-timeout-1" {
			t.Errorf("ForgeJobID = %q, want %q", res.ExecPlacement.ForgeJobID, "20261230-timeout-1")
		}
		if len(res.ExecPlacement.Phases) != 1 || !res.ExecPlacement.Phases[0].TimedOut || res.ExecPlacement.Phases[0].ActualHost != "forge" {
			t.Fatalf("unexpected phases: %+v", res.ExecPlacement.Phases)
		}
		if !strings.Contains(res.Text, "command timed out after 200ms (phase 1 on forge):") {
			t.Errorf("res.Text missing phase 1 forge timeout attribution:\n%s", res.Text)
		}
	})

	t.Run("failing local phase names phase index and host while preserving forge phase output", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route")
		if err := writeForegroundForgeRoute(fakeBin, []byte("#!/bin/sh\necho forge-ok-before-fail\nexit 0\n")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)

		res := runExecTool(t, reg, "cargo test --workspace && sh -c 'echo local-boom; exit 9'")
		if !res.IsError {
			t.Fatalf("expected failure, got success: %s", res.Text)
		}
		if res.ExecPlacement == nil || res.ExecPlacement.Placement != "split" {
			t.Fatalf("expected split ExecPlacement, got %+v", res.ExecPlacement)
		}
		if len(res.ExecPlacement.Phases) != 2 || res.ExecPlacement.Phases[1].ExitCode != 9 || res.ExecPlacement.Phases[1].ActualHost != "mac" {
			t.Fatalf("unexpected phases: %+v", res.ExecPlacement.Phases)
		}
		for _, want := range []string{
			"exit code 9 (phase 2 on mac,",
			"--- phase 1 (forge) ---",
			"forge-ok-before-fail",
			"--- phase 2 (mac) ---",
			"local-boom",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("res.Text missing %q:\n%s", want, res.Text)
			}
		}
	})
}
