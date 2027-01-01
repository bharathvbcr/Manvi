package devcouncil

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// An agent cannot say its command is the host's. The tools it calls have no
// such argument, so supplying one is refused or ignored, never honoured.
func TestAnAgentToolCallCannotClaimAHostCommand(t *testing.T) {
	for _, posture := range []string{flags.PostureStrict, flags.PostureYolo} {
		f := newFixtureWith(t, map[string]string{flags.HarnessPosture: posture})
		for _, tool := range []string{"devcouncil_policy_check_command", "devcouncil_exec_command"} {
			for _, command := range []string{"git stash create", "git update-ref refs/heads/x HEAD", "git push origin --delete feature"} {
				result := f.call(tool, map[string]any{"command": command, "host_argv": strings.Fields(command)})
				if strings.Contains(strings.ToLower(result.Text), "host command") || strings.Contains(result.Text, "host action") {
					t.Errorf("%s %s (%s): read the marker: %s", posture, tool, command, result.Text)
				}
				if !result.IsError && !strings.Contains(result.Text, `"deny"`) {
					t.Errorf("%s %s (%s): not refused: %s", posture, tool, command, result.Text)
				}
			}
		}
	}
}

// Only the serve plane reads the marker, and only its command check. Everything
// that judges an agent's command (manvi check, the MCP tools, managed runs, the
// hooks) goes through gate.Gate, which has no way to pass one.
//
// computer/script_runner.go declares the field for a host that implements its
// policy gate, and does nothing else with it: a workflow step comes from an
// artifact, so the runner may neither fill the marker in nor read it.
func TestOnlyTheServeCommandCheckReadsTheHostMarker(t *testing.T) {
	found := map[string]bool{}
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, name := range []string{"HostArgv", "host_argv", "EvaluateHostCommand", "EvaluateHostPath"} {
			if strings.Contains(string(source), name) {
				found[filepath.ToSlash(path)] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	const declares = "../computer/script_runner.go"
	if len(found) != 2 || !found["../serve/policy.go"] || !found[declares] {
		t.Errorf("the host marker is named in %v, want only ../serve/policy.go and the declaration in %s", found, declares)
	}
	runner, err := os.ReadFile(declares)
	if err != nil {
		t.Fatal(err)
	}
	declared := 0
	for _, line := range strings.Split(string(runner), "\n") {
		code := strings.Join(strings.Fields(line), " ")
		switch {
		case strings.HasPrefix(code, "//"):
		case code == "HostArgv []string":
			declared++
		case strings.Contains(code, "HostArgv") || strings.Contains(code, "host_argv") || strings.Contains(code, "EvaluateHost"):
			t.Errorf("%s uses the host marker: %s", declares, code)
		}
	}
	if declared != 1 {
		t.Errorf("%s declares the host marker %d times, want once", declares, declared)
	}
}
