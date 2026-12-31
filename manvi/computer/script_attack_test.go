package computer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func plantScript(t *testing.T, dir, name, text string) string {
	t.Helper()
	tool := plantTool(t, dir, name)
	if err := os.WriteFile(tool, []byte(text), 0o700); err != nil { //nolint:gosec // a planted program has to be executable
		t.Fatal(err)
	}
	return tool
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func readStep(root string, argv ...string) workflow.Step {
	return workflow.Step{ID: "s", Kind: "run_command", Effect: "read", Root: root, Argv: argv}
}

// A link that a step can point elsewhere is as good as a program it can write,
// whatever the link leads to today.
func TestALinkInsideARootIsNoWayToAProgramOutside(t *testing.T) {
	needUnixTools(t, "cat")
	root, bin, outside := t.TempDir(), t.TempDir(), t.TempDir()
	plantTool(t, outside, "cat")
	symlink(t, filepath.Join(outside, "cat"), filepath.Join(root, "file"))
	symlink(t, outside, filepath.Join(root, "folder"))
	symlink(t, filepath.Join(root, "file"), filepath.Join(bin, "cat"))
	folder := filepath.Join(t.TempDir(), "folder")
	symlink(t, filepath.Join(root, "folder"), folder)
	loose := filepath.Join(t.TempDir(), "loose")
	symlink(t, outside, loose)
	for path, want := range map[string]SafetyDecision{bin: SafetyDeny, folder: SafetyDeny, loose: SafetyAllow} {
		t.Setenv("PATH", path)
		sr := NewScriptRunner(ScriptPolicyConfig{AllowedBinaries: []string{"cat"}, AllowedRoots: []string{root}}, stubCommandGate{})
		if d, rec := sr.Check(context.Background(), readStep(root, "cat", "x"), PrivacyPolicy{}); d != want {
			t.Errorf("PATH %s: %s %s, want %s", path, d, rec.PolicyRule, want)
		}
	}
}
