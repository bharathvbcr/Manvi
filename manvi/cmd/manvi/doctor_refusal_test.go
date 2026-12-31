package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// TestDoctorReportsHostprogramRefusalsWithoutSyntheticPaths verifies that
// refused helper binaries (bare-name override, off override, and repo-local
// binary on PATH) print the hostprogram refusal reason directly without
// leaking synthetic /manvi-... paths or companion_missing rebuild hints.
func TestDoctorReportsHostprogramRefusalsWithoutSyntheticPaths(t *testing.T) {
	root := hp.Repo(t)
	t.Chdir(root)
	defer setProjectRootForTest(root)()
	isolatedUserConfig(t)
	t.Setenv(flags.EnvKey(flags.LLMLocalBaseURL), "http://127.0.0.1:1/v1")

	// Place a repo-local devmap on PATH so developer-build resolution finds it
	// inside the repository and Component.For refuses it as repo-local.
	inRepo := filepath.Join(root, "target", "debug")
	standIn := hp.NewStandIn(t, inRepo, "devmap")
	hp.SetPath(t, inRepo, hp.Installed(t, "git"))

	t.Setenv("MANVI_VERIFY_BINARY", "dcverify")
	t.Setenv("MANVI_GREP_BINARY", "off")
	t.Setenv("MANVI_STORE_BINARY", "none")
	t.Setenv("MANVI_MAP_BINARY", "")

	reg, err := newRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := doctor(t.Context(), &out, reg); err != nil {
		t.Fatal(err)
	}
	text := out.String()

	for _, want := range []string{
		"dcverify: MANVI_VERIFY_BINARY is not a path, which needs a separator; it was not run",
		"dcgrep: turned off by MANVI_GREP_BINARY",
		"dcstore: turned off by MANVI_STORE_BINARY",
		"devmap: no program to run for this repository",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("doctor output missing refusal reason %q:\n%s", want, text)
		}
	}

	for _, forbidden := range []string{
		"/manvi-not-a-path-",
		"/manvi-off-by-",
		"/manvi-no-program-",
		"companion_missing",
		"cargo build",
	} {
		if strings.Contains(text, forbidden) {
			t.Errorf("doctor output leaked %q:\n%s", forbidden, text)
		}
	}

	standIn.Untouched(t)
}
