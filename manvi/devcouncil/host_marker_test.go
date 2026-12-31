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
// computer/script_runner.go is the one place that can fill it in, on its way to
// that check: a host that embeds the workflow runner may vouch for the
// run_command steps it wrote (ScriptPolicyConfig.AcceptHostBuilt, off unless the
// host sets it). TestRunCommandIsJudgedByWhatRuns in computer holds that an
// artifact's own claim goes nowhere without it.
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
	if len(found) != 2 || !found["../serve/policy.go"] || !found["../computer/script_runner.go"] {
		t.Errorf("the host marker is named in %v, want only ../serve/policy.go and ../computer/script_runner.go", found)
	}
	runner, err := os.ReadFile(filepath.Join("..", "computer", "script_runner.go"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(runner), "req.HostArgv"); n != 1 || !strings.Contains(string(runner), "if step.HostBuilt && sr.Policy.AcceptHostBuilt {\n\t\t\treq.HostArgv = ") {
		t.Errorf("computer/script_runner.go sets the marker outside the host's AcceptHostBuilt switch (%d uses)", n)
	}
}
