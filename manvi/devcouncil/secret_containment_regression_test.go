package devcouncil

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

const (
	regressionEnvCanary = "MANVI_CANARY_ENV_a1b2c3d4e5f60708"
	regressionGitCanary = "MANVI_CANARY_GIT_0807060504030201"
)

// TestGitConfigReadsRefusedInDevAndStrictPostures verifies Layer 1:
// devcouncil_read_file and readRefusalAt refuse .git/config,
// .git/config.worktree, .git/worktrees/*/config, and .git/modules/*/config
// with policy.RuleSecretRead in both dev and strict postures.
func TestGitConfigReadsRefusedInDevAndStrictPostures(t *testing.T) {
	gitConfigPaths := []string{
		".git/config",
		".git/config.worktree",
		".git/worktrees/wt1/config",
		".git/modules/sub/config",
	}

	for _, posture := range []string{flags.PostureDev, flags.PostureStrict} {
		t.Run("posture_"+posture, func(t *testing.T) {
			root := t.TempDir()
			writeTree(t, root, map[string]string{
				"app.py":                    "print('ok')\n",
				".git/HEAD":                 "ref: refs/heads/main\n",
				".git/config":               "[http \"https://example.invalid/\"]\n\textraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n",
				".git/config.worktree":      "[http \"https://example.invalid/\"]\n\textraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n",
				".git/worktrees/wt1/config": "[http \"https://example.invalid/\"]\n\textraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n",
				".git/modules/sub/config":   "[http \"https://example.invalid/\"]\n\textraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n",
			})

			reg, err := flags.NewHarnessRegistry("")
			if err != nil {
				t.Fatal(err)
			}
			if err := reg.Set(flags.Human, flags.HarnessPosture, posture); err != nil {
				t.Fatal(err)
			}
			g, err := gate.New(reg, root, nil)
			if err != nil {
				t.Fatal(err)
			}
			native, err := New(Deps{
				Store: storeguard.NewClient(t, "", filepath.Join(t.TempDir(), "s.sqlite")),
				Gate:  g,
				Root:  root,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer native.Close()

			for _, rel := range gitConfigPaths {
				if got := readRefusalAt(root, rel); got != string(policy.RuleSecretRead) {
					t.Errorf("readRefusalAt(%q) = %q, want %q", rel, got, policy.RuleSecretRead)
				}

				args, _ := json.Marshal(map[string]string{"path": rel})
				res := native.readFile(context.Background(), tools.Call{
					ID:        llm.CallID("read-" + rel),
					Name:      "devcouncil_read_file",
					Arguments: args,
				})
				if !res.Blocked || !res.IsError {
					t.Errorf("devcouncil_read_file(%q) blocked=%v isError=%v, want blocked refusal", rel, res.Blocked, res.IsError)
				}
				if res.Rule != string(policy.RuleSecretRead) {
					t.Errorf("devcouncil_read_file(%q) rule=%q, want %q", rel, res.Rule, policy.RuleSecretRead)
				}
				if strings.Contains(res.Text, regressionGitCanary) {
					t.Fatalf("devcouncil_read_file(%q) leaked git canary in result: %s", rel, res.Text)
				}
			}

			// Candidate refusals must match readRefusal on git config paths.
			candidates := append(append([]string(nil), gitConfigPaths...), "app.py", ".git/HEAD")
			gotCand := native.candidateRefusals(candidates)
			for _, name := range candidates {
				want := native.readRefusal(name)
				if gotCand[name] != want {
					t.Errorf("candidateRefusals[%q] = %q, want readRefusal %q", name, gotCand[name], want)
				}
			}

			// withholdDiff and withholdHistoryDiff must withhold .git/config diffs.
			diff := "diff --git a/.git/config b/.git/config\n" +
				"--- a/.git/config\n" +
				"+++ b/.git/config\n" +
				"@@ -1 +1 @@\n" +
				"+extraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n" +
				"diff --git a/app.py b/app.py\n" +
				"--- a/app.py\n" +
				"+++ b/app.py\n" +
				"@@ -1 +1 @@\n" +
				"+print('hello')\n"
			kept, withheld := native.withholdDiff(diff)
			if strings.Contains(kept, regressionGitCanary) {
				t.Fatalf("withholdDiff leaked git config canary:\n%s", kept)
			}
			if len(withheld) == 0 || withheld[0].Rule != string(policy.RuleSecretRead) {
				t.Fatalf("withholdDiff withheld = %+v, want RuleSecretRead for .git/config", withheld)
			}
			histKept, histWithheld := withholdHistoryDiff(diff)
			if strings.Contains(histKept, regressionGitCanary) {
				t.Fatalf("withholdHistoryDiff leaked git config canary:\n%s", histKept)
			}
			if len(histWithheld) == 0 || histWithheld[0].Rule != string(policy.RuleSecretRead) {
				t.Fatalf("withholdHistoryDiff withheld = %+v, want RuleSecretRead for .git/config", histWithheld)
			}

			// Ordinary files remain readable.
			if got := readRefusalAt(root, "app.py"); got != "" {
				t.Errorf("readRefusalAt(app.py) = %q, want empty", got)
			}
		})
	}
}

// TestDiscoverSecretsIncludesGitConfigAndCommonDir verifies Layer 2:
// discoverSecrets includes .git/config and resolved git common-dir config
// files alongside sandbox.FindSecretPaths results, and workspace/seatbelt
// containment receives both .env and .git/config in its denial set.
func TestDiscoverSecretsIncludesGitConfigAndCommonDir(t *testing.T) {
	// 1. Standard repository with .env and .git/config.
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeTree(t, repoRoot, map[string]string{
		"app.py":      "print('ok')\n",
		".env":        "API_SECRET=" + regressionEnvCanary + "\n",
		".git/config": "[http \"https://example.invalid/\"]\n\textraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n",
	})

	files, _, _, err := discoverSecrets(context.Background(), repoRoot, nil, nil, nil)
	if err != nil {
		t.Fatalf("discoverSecrets(repo): %v", err)
	}
	wantEnv := filepath.Join(repoRoot, ".env")
	wantGitCfg := filepath.Join(repoRoot, ".git", "config")
	if !slices.Contains(files, wantEnv) {
		t.Errorf("discoverSecrets missing .env (%s) in %v", wantEnv, files)
	}
	if !slices.Contains(files, wantGitCfg) {
		t.Errorf("discoverSecrets missing .git/config (%s) in %v", wantGitCfg, files)
	}

	// 2. Linked worktree whose .git file points to a gitdir with commondir.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	commonDir := filepath.Join(base, "main-repo", ".git")
	wtGitDir := filepath.Join(commonDir, "worktrees", "wt1")
	wtRoot := filepath.Join(base, "wt1")
	writeTree(t, base, map[string]string{
		"main-repo/.git/config":               "[http \"https://example.invalid/\"]\n\textraheader = AUTHORIZATION: bearer " + regressionGitCanary + "\n",
		"main-repo/.git/worktrees/wt1/config": "[core]\n\tbare = false\n",
		"wt1/.env":                            "API_SECRET=" + regressionEnvCanary + "\n",
	})
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRoot, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wtFiles, _, _, err := discoverSecrets(context.Background(), wtRoot, nil, nil, nil)
	if err != nil {
		t.Fatalf("discoverSecrets(worktree): %v", err)
	}
	if !slices.Contains(wtFiles, filepath.Join(commonDir, "config")) {
		t.Errorf("worktree discoverSecrets missing common-dir config %s in %v", filepath.Join(commonDir, "config"), wtFiles)
	}
	if !slices.Contains(wtFiles, filepath.Join(wtGitDir, "config")) {
		t.Errorf("worktree discoverSecrets missing worktree gitdir config %s in %v", filepath.Join(wtGitDir, "config"), wtFiles)
	}

	// 3. Verify workspace containment passes both .env and .git/config into
	// WorkspaceSpec.RepoSecretFiles when wrapping grep -r API_SECRET .
	var capturedSpec sandbox.WorkspaceSpec
	oldWrap := workspaceWrapCommand
	t.Cleanup(func() { workspaceWrapCommand = oldWrap })
	workspaceWrapCommand = func(_ context.Context, spec sandbox.WorkspaceSpec, argv []string) (*sandbox.WrappedCommand, error) {
		capturedSpec = spec
		return &sandbox.WrappedCommand{Argv: append([]string{"/usr/bin/bwrap", "--"}, argv...)}, nil
	}

	reg, err := flags.NewHarnessRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	g, err := gate.New(reg, repoRoot, nil)
	if err != nil {
		t.Fatal(err)
	}
	native, err := New(Deps{
		Store:           storeguard.NewClient(t, "", filepath.Join(t.TempDir(), "s.sqlite")),
		Gate:            g,
		Root:            repoRoot,
		ExecContainment: ContainmentWorkspace,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer native.Close()

	if _, err := native.containedShellArgv(context.Background(), "grep -r API_SECRET ."); err != nil {
		t.Fatalf("containedShellArgv(workspace): %v", err)
	}
	if !slices.Contains(capturedSpec.RepoSecretFiles, wantEnv) {
		t.Errorf("workspace containment missing .env in RepoSecretFiles: %v", capturedSpec.RepoSecretFiles)
	}
	if !slices.Contains(capturedSpec.RepoSecretFiles, wantGitCfg) {
		t.Errorf("workspace containment missing .git/config in RepoSecretFiles: %v", capturedSpec.RepoSecretFiles)
	}
}
