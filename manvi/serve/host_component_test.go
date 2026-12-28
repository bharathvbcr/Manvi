package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// Which devmap the client for a root is given.
func TestPooledDevmapIsJudgedByItsRoot(t *testing.T) {
	root, other := hp.Repo(t), hp.Repo(t)
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "devmap").Dir, "devmap")
	pool := NewWarmDevmapPool(binary)
	defer func() { _ = pool.Close() }()
	if got := pool.ForRoot(context.Background(), root).client.Binary; !strings.Contains(got, "manvi-no-program-devmap") {
		t.Errorf("its own root runs %q", got)
	}
	if got := pool.ForRoot(context.Background(), other).client.Binary; strings.Contains(got, "manvi-") {
		t.Errorf("another root runs %q", got)
	}
}

func TestAutoFixVerifierIsJudgedByTheTree(t *testing.T) {
	root := hp.Repo(t)
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "dcverify").Dir, "dcverify")
	var asked []string
	m := &PRReviewModule{Deps: PRReviewDeps{VerifierBinary: binary,
		NewVerifier: func(_, bin, _ string) (devcouncil.PathChecker, error) {
			asked = append(asked, bin)
			return nil, nil
		}}}
	_, err := m.verifyAutoFixWorktreeWithDevmap(context.Background(), root, root, []string{"a"}, nil, nil)
	if err == nil || len(asked) != 0 {
		t.Errorf("err = %v, asked %q", err, asked)
	}
}

func TestRequestForTheRepositoryHoldingTheStoreIsRefused(t *testing.T) {
	root, other := hp.Repo(t), hp.Repo(t)
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "dcstore").Dir, "dcstore")
	ctx := hostprogram.WithHost(context.Background(), hostprogram.Component{Path: binary})
	physical := func(dir string) string {
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	if _, err := CanonicalWorktree(ctx, physical(root)); err == nil {
		t.Error("served")
	}
	if _, err := CanonicalWorktree(ctx, physical(other)); err != nil {
		t.Errorf("another repository: %v", err)
	}
}

// What the gate hands an agent about a component it did not run names no local
// path.
func TestGateReasonsNameNoPath(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	standIn := hp.NewStandIn(t, filepath.Join(root, "target"), "dcverify")
	hp.SetPath(t, standIn.Dir, hp.Installed(t, "git"))
	t.Setenv("MANVI_VERIFY_BINARY", "")
	mod, _ := reviewModuleWith(t, nil)
	mod.noGateRigor = false
	report, cov := mod.runPRGate(context.Background(), root, base, base, head, "", nil, errors.New("no blast"), nil)
	raw, err := json.Marshal(struct {
		Report prgate.Report
		Cov    PRReviewCoverage
	}{report, cov})
	if err != nil {
		t.Fatal(err)
	}
	// The report carries a reason code, not DevCouncil's sentence about why.
	if !strings.Contains(string(raw), "dcverify_missing") {
		t.Errorf("the check is not reported as missing: %s", raw)
	}
	if strings.Contains(string(raw), standIn.Dir) || strings.Contains(string(raw), "found and not run") {
		t.Errorf("a path is named: %s", raw)
	}
	standIn.Untouched(t)
}

// The verification run asks for the verifier its worktree allows.
func TestVerifyRunnerVerifierIsJudgedByTheWorktree(t *testing.T) {
	root := hp.Repo(t)
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "dcverify").Dir, "dcverify")
	asked := "unasked"
	r := &VerifyRunner{deps: VerifyDeps{VerifierBinary: binary,
		NewVerifier: func(_, bin, _ string) (devcouncil.PathChecker, error) {
			asked = bin
			return nil, errors.New("stop here")
		}}}
	var said []string
	r.runRigor(context.Background(), &VerifyRecord{Worktree: root}, nil, verifyScope{},
		func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) })
	if asked != "" || !strings.Contains(strings.Join(said, "\n"), "no program to run") {
		t.Errorf("asked %q, said %q", asked, said)
	}
}

// The search client is judged by the other worktrees of the root too.
func TestGrepClientIsJudgedByEveryWorktree(t *testing.T) {
	root := hp.Repo(t)
	tree := filepath.Join(t.TempDir(), "tree")
	hp.Git(t, root, "worktree", "add", "-q", "--detach", tree)
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(tree, "target"), "dcgrep").Dir, "dcgrep")
	m := &PRReviewModule{Deps: PRReviewDeps{GrepBinary: binary}}
	client, status, _ := m.resolvePRReviewGrepClient(context.Background(), root)
	if client != nil || status != PRCheckNotRun {
		t.Errorf("client %v, status %s", client, status)
	}
}

// A request that names the repository holding the one store is refused by the
// server that was given it.
func TestServerRefusesTheRepositoryHoldingTheStore(t *testing.T) {
	root, err := filepath.EvalSymlinks(hp.Repo(t))
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(hp.NewStandIn(t, filepath.Join(root, "target"), "dcstore").Dir, "dcstore")
	ran := false
	var out strings.Builder
	srv := New(&out, Options{Modules: []Module{PRModule{Run: func(context.Context, string, []string) (json.RawMessage, error) {
		ran = true
		return json.RawMessage(`{}`), nil
	}}}})
	params, err := json.Marshal(map[string]any{"root": root})
	if err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(Request{ID: "1", Op: OpPRSync, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	ctx := hostprogram.WithHost(context.Background(), hostprogram.Component{Path: binary})
	if err := srv.Serve(ctx, strings.NewReader(string(line)+"\n")); err != nil {
		t.Fatal(err)
	}
	if ran || !strings.Contains(out.String(), ErrDependency) {
		t.Errorf("ran %v: %s", ran, out.String())
	}
}

// DevCouncil's resolver reads the verifier's setting itself; a value that is off
// or no path runs nothing, though a file of that name is where Manvi started.
func TestGateRunsNoVerifierForASettingThatIsNoPath(t *testing.T) {
	for _, value := range []string{"off", "dcverify-here"} {
		t.Run(value, func(t *testing.T) {
			root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
			standIn := hp.NewStandIn(t, root, value)
			t.Chdir(root)
			t.Setenv("MANVI_VERIFY_BINARY", value)
			set := hostprogram.Setting("MANVI_VERIFY_BINARY", "dcverify", value)
			// As serve wires it, and with nothing pinned at all.
			for _, pinned := range []string{set.Path, ""} {
				mod, _ := reviewModuleWith(t, nil)
				mod.noGateRigor = false
				mod.Deps.VerifierBinary, mod.Deps.VerifierChosen = pinned, true
				mod.gateRigorSeen = func(bin string, _ time.Duration) { t.Errorf("a verifier was had: %q", bin) }
				report, _ := mod.runPRGate(context.Background(), root, base, base, head, "", nil, errors.New("no blast"), nil)
				raw, err := json.Marshal(report)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(raw), "dcverify_missing") {
					t.Errorf("not reported as missing: %s", raw)
				}
			}
			standIn.Untouched(t)
		})
	}
}
