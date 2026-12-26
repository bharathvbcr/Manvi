package serve

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

// An auto-fix is tested in a git worktree under the temporary directory, in the
// real sandbox. That sandbox has a private /tmp, which used to hide the
// worktree, so the tests ran without the project's files and a good fix was
// rejected. The verdict must follow the code in the worktree.
func TestAutoFixTestsRunAgainstTheFixInTheSandbox(t *testing.T) {
	if probe := sandbox.ProbeHostContainment(t.Context()); probe.Backend != sandbox.ContainmentBackendBwrap {
		t.Skipf("bubblewrap cannot run here (backend %s): %v", probe.Backend, probe.PrimaryErr)
	}
	if err := exec.CommandContext(t.Context(), "python3", "-m", "pytest", "--version").Run(); err != nil {
		t.Skipf("pytest is not installed: %v", err)
	}
	repoDir, _, _, _ := makeTestGitRepo(t)
	for name, body := range map[string]string{
		"pytest.ini":   "[pytest]\n",
		"calc.py":      "def answer():\n    return 10\n",
		"test_calc.py": "import calc\n\n\ndef test_answer():\n    assert calc.answer() == 42\n",
	} {
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, repoDir, "add", ".")
	gitIn(t, repoDir, "commit", "-m", "add python")

	parent, err := os.MkdirTemp("/tmp", "manvi-autofix-wt-*") //nolint:usetesting // the case under test is a worktree under /tmp whatever TMPDIR says
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(parent) })
	wt := filepath.Join(parent, "wt")
	gitIn(t, repoDir, "worktree", "add", "--detach", wt, "HEAD")

	mod := &PRReviewModule{Deps: PRReviewDeps{
		AllowVerificationExec: true,
		NewVerifier: func(_, _, _ string) (devcouncil.PathChecker, error) {
			return &fakeAutoFixChecker{verdict: devcouncil.VerdictPassed}, nil
		},
	}}
	verify := func() (string, error) {
		return mod.verifyAutoFixWorktreeWithDevmap(t.Context(), repoDir, wt, []string{"calc.py"}, []string{"test_calc.py"}, nil)
	}

	// pytest exits 1 when a test fails and 4 when it cannot find the test file.
	if summary, err := verify(); err == nil || !strings.Contains(err.Error(), "exited with status 1") {
		t.Errorf("before the fix: summary %q, error %v; want the test to run and fail", summary, err)
	}
	if err := os.WriteFile(filepath.Join(wt, "calc.py"), []byte("def answer():\n    return 42\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if summary, err := verify(); err != nil {
		t.Errorf("after the fix: summary %q, error %v; want the test to pass", summary, err)
	}
}
