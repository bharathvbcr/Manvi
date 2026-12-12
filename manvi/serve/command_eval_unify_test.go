package serve

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

func setupServeWorktreeEnv(t *testing.T) (mainRoot, siblingRoot string) {
	t.Helper()
	base := t.TempDir()
	mainRoot = filepath.Join(base, "main")
	siblingRoot = filepath.Join(base, "wt-sibling")

	if err := os.MkdirAll(mainRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v failed: %v\n%s", dir, args, err, out)
		}
	}

	runGit(mainRoot, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainRoot, "README.md"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(mainRoot, "add", "README.md")
	runGit(mainRoot, "commit", "-m", "init")
	runGit(mainRoot, "worktree", "add", "-b", "sibling", siblingRoot)

	return mainRoot, siblingRoot
}

func TestServeCheckCommandRejectsSiblingWorktreeMutationsInHostPosture(t *testing.T) {
	mainRoot, siblingRoot := setupServeWorktreeEnv(t)
	sibArg := filepath.ToSlash(siblingRoot)

	// Host posture must reject unjudged destructive git mutations against a
	// registered sibling worktree as a hard command.substitution denial.
	for _, cmd := range []string{
		"git -C ../wt-sibling reset --hard HEAD~1",
		"git -C " + sibArg + " reset --hard HEAD~1",
	} {
		d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
			Command: cmd,
			Root:    mainRoot,
		}))[0])
		if !d.Blocked() || d.Severity != policy.Hard || d.Rule != policy.RuleCommandSubstitution {
			t.Errorf("%q = %s/%s/%s (%s); want hard %s",
				cmd, d.Action, d.Rule, d.Severity, d.Reason, policy.RuleCommandSubstitution)
		}
	}

	// Hard rules on sibling worktree targets (e.g. .env) must also fire in host posture.
	d := decodeDecision(t, roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: "git -C ../wt-sibling checkout -- .env",
		Root:    mainRoot,
	}))[0])
	if !d.Blocked() || d.Severity != policy.Hard || d.Rule != policy.RuleSecretPath {
		t.Errorf("sibling .env checkout = %s/%s/%s (%s); want hard %s",
			d.Action, d.Rule, d.Severity, d.Reason, policy.RuleSecretPath)
	}
}

func TestServeCheckCommandEmptyRootStillFailsClosedOnWrites(t *testing.T) {
	res := roundTrip(t, hostOpts(), commandCheckWith(t, CommandCheckParams{
		Command: "echo hi > out.txt",
		Root:    "",
	}))[0]
	if res.Error == nil {
		t.Fatalf("expected E_BAD_REQUEST for empty root on redirecting command, got result: %s", string(res.Result))
	}
	if !strings.Contains(res.Error.Message, "requires a root") {
		t.Errorf("error message = %q; want errCommandRootMissing", res.Error.Message)
	}
}
