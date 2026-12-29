package devcouncil

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry/cmdclassify"
	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestOffloadAndMacLeaseAlignment(t *testing.T) {
	// Builds stay on the Mac, which needs the file they produce, and so does
	// pytest: forge has no Python environment.
	cases := []struct {
		cmd            string
		wantOffload    bool
		wantLeaseClass string
	}{
		{cmd: "cargo build --release", wantOffload: false, wantLeaseClass: "heavy"},
		{cmd: "go build ./...", wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: "go build ./cmd/manvi", wantOffload: false, wantLeaseClass: "light"},
		{cmd: "pytest", wantOffload: false, wantLeaseClass: "heavy"},
		{cmd: "go test ./internal/security/...", wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: "cargo test open_socket", wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: `go test -run "TestA>B" ./...`, wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: "cargo test --workspace && codesign --verify app", wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: "VERTEX_API_KEY=secret cargo test", wantOffload: false, wantLeaseClass: "heavy"},
		{cmd: "cd sub && cargo test && codesign --verify app", wantOffload: false, wantLeaseClass: "heavy"},
	}
	for _, tc := range cases {
		if got := looksOffloadableCommand(tc.cmd); got != tc.wantOffload {
			t.Errorf("looksOffloadableCommand(%q) = %v, want %v", tc.cmd, got, tc.wantOffload)
		}
		if got := macLeaseClass(tc.cmd); got != tc.wantLeaseClass {
			t.Errorf("macLeaseClass(%q) = %q, want %q", tc.cmd, got, tc.wantLeaseClass)
		}
	}
}

func TestExecCommandMixedChainSplitsForgeAndLocalContainedPhases(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}

	t.Run("forge phase succeeds then local phase runs contained", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "forge-invocations.log")
		fakeBin := filepath.Join(t.TempDir(), "forge-route")
		script := "#!/bin/sh\n" +
			"printf '%s\\n' \"$*\" >> " + logFile + "\n" +
			"echo 'forge-phase-ok'\n" +
			"exit 0\n"
		if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)

		res := runExecTool(t, reg, "cargo test --workspace && echo local-phase-ok")
		if res.IsError {
			t.Fatalf("expected split command success, got error: %s", res.Text)
		}
		if !strings.Contains(res.Text, "forge-phase-ok") || !strings.Contains(res.Text, "local-phase-ok") {
			t.Fatalf("expected both forge and local outputs, got:\n%s", res.Text)
		}
		invBytes, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatalf("read forge log: %v", err)
		}
		inv := string(invBytes)
		if !strings.Contains(inv, "cargo test --workspace") {
			t.Fatalf("forge-route was not invoked with forge phase: %q", inv)
		}
		if strings.Contains(inv, "local-phase-ok") {
			t.Fatalf("local phase leaked to forge-route: %q", inv)
		}
	})

	t.Run("&& short-circuits local phase when forge phase fails", func(t *testing.T) {
		fakeBin := filepath.Join(t.TempDir(), "forge-route-fail")
		script := "#!/bin/sh\necho 'forge-phase-failed'\nexit 7\n"
		if err := execfiletest.WriteFile(fakeBin, []byte(script)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MANVI_FORGE_OFFLOAD", "1")
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)

		res := runExecTool(t, reg, "cargo test --workspace && echo should-not-run")
		if !res.IsError {
			t.Fatalf("expected error on failed forge phase, got: %s", res.Text)
		}
		if !strings.Contains(res.Text, "exit code 7") || !strings.Contains(res.Text, "forge-phase-failed") {
			t.Fatalf("unexpected output: %s", res.Text)
		}
		if strings.Contains(res.Text, "should-not-run") {
			t.Fatalf("local phase executed despite && failure:\n%s", res.Text)
		}
	})
}

func TestSplitCommandReportsTheStepThatFailed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fakes require unix")
	}
	fakeBin := filepath.Join(t.TempDir(), "forge-route")
	if err := execfiletest.WriteFile(fakeBin, []byte("#!/bin/sh\necho forge-phase-ok\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	phases := cmdclassify.Split("cargo test --workspace; sleep 5", nil).Phases
	if len(phases) != 2 {
		t.Fatalf("got %d phases, want 2", len(phases))
	}
	run := func(ctx context.Context, local time.Duration) splitOutcome {
		reg := newAdvisoryExecRegistry(t, fakeBin, nil)
		var (
			advisory execAdvisory
			notes    []string
		)
		offloadCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		got := reg.execSplitCommand(ctx, offloadCtx, time.Minute, local, phases, &advisory, &notes)
		if advisory.ForgeFallback != "" {
			t.Errorf("the forge phase fell back: %s", advisory.ForgeFallback)
		}
		return got
	}

	t.Run("a local timeout names the local limit", func(t *testing.T) {
		got := run(t.Context(), 200*time.Millisecond)
		if !got.timedOut || got.timeout != 200*time.Millisecond {
			t.Errorf("timedOut=%v timeout=%v, want the local 200ms limit", got.timedOut, got.timeout)
		}
		if !strings.Contains(got.out, "forge-phase-ok") {
			t.Errorf("the forge output is lost: %q", got.out)
		}
	})
	t.Run("nothing starts after a cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		got := run(ctx, time.Minute)
		if !errors.Is(got.runErr, context.Canceled) || got.out != "" {
			t.Errorf("err=%v out=%q, want a cancel and no output", got.runErr, got.out)
		}
	})
}
