package devcouncil

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/execfile/execfiletest"
)

func TestOffloadAndMacLeaseAlignment(t *testing.T) {
	cases := []struct {
		cmd            string
		wantOffload    bool
		wantLeaseClass string
	}{
		{cmd: "cargo build --release", wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: "go build ./...", wantOffload: true, wantLeaseClass: "heavy"},
		{cmd: "go build ./cmd/manvi", wantOffload: true, wantLeaseClass: "light"},
		{cmd: "pytest", wantOffload: true, wantLeaseClass: "heavy"},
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
