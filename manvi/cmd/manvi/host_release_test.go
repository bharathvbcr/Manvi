package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/hostprogram"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// What a release build says about a verifier it did not take: whether there was
// one at all.
func TestReleaseBuildSaysWhetherAVerifierWasRejected(t *testing.T) {
	stamped := stampedVersion
	t.Cleanup(func() { stampedVersion = stamped })
	stampedVersion = "v1"
	root := hp.Repo(t)
	defer setProjectRootForTest(root)()
	t.Setenv("MANVI_VERIFY_BINARY", "")
	t.Setenv("HOME", t.TempDir())
	git := hp.Installed(t, "git")
	inProject := hp.NewStandIn(t, filepath.Join(root, "bin"), "dcverify")

	for _, c := range []struct {
		name     string
		path     []string
		rejected bool
	}{
		{"none", []string{git}, false},
		{"only in the project", []string{inProject.Dir, git}, true},
	} {
		hp.SetPath(t, c.path...)
		found := component("MANVI_VERIFY_BINARY", "dcverify")
		if found.Path != unresolvedTool("dcverify") || found.Rejected != c.rejected || hostprogram.IsNoProgram(found.Path) {
			t.Errorf("%s: %+v", c.name, found)
		}
		reg, err := newRegistry(configPath())
		if err != nil {
			t.Fatal(err)
		}
		mod, cleanup, err := buildCLIReviewModule(context.Background(), reg, "", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if mod.Deps.VerifierRejected != c.rejected {
			t.Errorf("%s: the review module was told %v", c.name, mod.Deps.VerifierRejected)
		}
		cleanup()
	}
	inProject.Untouched(t)
}
