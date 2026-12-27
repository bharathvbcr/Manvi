package devcouncil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
	"github.com/bharathvbcr/Manvi/manvi/internal/waylodepr"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestDevcouncilGitSelection(t *testing.T) {
	hp.Taken(t, "git", func(root string) error {
		_, err := runGit(context.Background(), root, "rev-parse", "HEAD")
		return err
	})
}

// The PR engine and the DevCouncil CLI are picked the way git is, and are
// given the same PATH.
func TestDevcouncilCompanionSelection(t *testing.T) {
	for _, c := range []struct {
		program, says string
		ask           func(*Registry) tools.Result
	}{
		{"waylode-worktree", `{"ok":true,"path":"'"$PATH"'"}`, func(r *Registry) tools.Result {
			return r.prCluster(context.Background(), tools.Call{Arguments: []byte(`{}`)})
		}},
		{"devcouncil", `{"ok":true,"component":"devcouncil","path":"'"$PATH"'"}`, func(r *Registry) tools.Result {
			return r.devInspect(context.Background(), tools.Call{Arguments: []byte(`{}`)})
		}},
	} {
		t.Run(c.program, func(t *testing.T) {
			root := hp.Repo(t)
			t.Setenv(waylodepr.EnvBinary, "")
			t.Setenv(waylodepr.EnvActive, "")
			t.Setenv(devInspectEnvBinary, "")
			git := hp.Installed(t, "git")
			inside := hp.NewStandIn(t, filepath.Join(root, ".venv", "bin"), c.program)
			outside := t.TempDir()
			script := "#!/bin/sh\necho '" + c.says + "'\n"
			if err := os.WriteFile(filepath.Join(outside, c.program), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program.
				t.Fatal(err)
			}
			hp.SetPath(t, inside.Dir, outside, git)

			res := c.ask(&Registry{deps: Deps{Root: root}})
			if res.IsError {
				t.Fatalf("%s: %s", c.program, res.Text)
			}
			if !strings.Contains(res.Text, outside) || strings.Contains(res.Text, inside.Dir) {
				t.Errorf("%s: %s", c.program, res.Text)
			}
			inside.Untouched(t)
		})
	}
}
