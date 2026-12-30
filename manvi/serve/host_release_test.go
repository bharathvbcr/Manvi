package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

// A release build that found no dcverify at all leaves the gate DevCouncil's
// search; one that found and rejected a dcverify does not.
func TestGateSearchStaysOpenOnlyWithoutACandidate(t *testing.T) {
	// What a release build pins when it takes none.
	unresolved := string(filepath.Separator) + filepath.Join("manvi-no-trusted-dcverify", "dcverify")
	for _, rejected := range []bool{false, true} {
		root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
		home := t.TempDir()
		installed := filepath.Join(home, ".local", "bin", programName("dcverify"))
		if err := os.MkdirAll(filepath.Dir(installed), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(installed, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: a stand-in program under t.TempDir
			t.Fatal(err)
		}
		inProject := hp.NewStandIn(t, filepath.Join(root, "bin"), "dcverify")
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home) // the home folder on Windows
		t.Setenv("MANVI_VERIFY_BINARY", "")
		// The project's folder is not on PATH, so DevCouncil's search would find
		// the installed one: only what the module was told decides.
		hp.SetPath(t, hp.Installed(t, "git"))

		mod, _ := reviewModuleWith(t, nil)
		mod.noGateRigor = false
		mod.Deps.VerifierBinary, mod.Deps.VerifierRejected = unresolved, rejected
		had := ""
		mod.gateRigorSeen = func(bin string, _ time.Duration) { had = bin }
		report, _ := mod.runPRGate(context.Background(), root, base, base, head, "", nil, errors.New("no blast"), nil)
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if rejected {
			if had != "" || !strings.Contains(string(raw), "dcverify_missing") {
				t.Errorf("rejected: had %q: %s", had, raw)
			}
		} else {
			want, err := filepath.EvalSymlinks(installed)
			if err != nil {
				t.Fatal(err)
			}
			if had != want {
				t.Errorf("no candidate: had %q, want %q", had, want)
			}
		}
		inProject.Untouched(t)
	}
}
