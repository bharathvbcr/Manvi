package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hp "github.com/bharathvbcr/Manvi/manvi/internal/hostprogram/hostprogramtest"
)

func TestQuickActionProgramSelection(t *testing.T) {
	for _, program := range []struct{ name, arg string }{{"git", "status"}, {"gh", "version"}} {
		t.Run(program.name, func(t *testing.T) {
			hp.Taken(t, program.name, func(root string) error {
				_, err := osQuickCommandRunner{}.Run(context.Background(), 20*time.Second, root, program.name, program.arg)
				return err
			})
		})
	}
}

// Pull and push run the repository's hooks, which find their tools on the
// person's PATH. The stand-in git looks a tool up as a hook it starts would;
// a real hook is not written here.
func TestQuickActionSearchPathForHooks(t *testing.T) {
	root := hp.Repo(t)
	bin := filepath.Join(root, "node_modules", ".bin")
	hp.NewStandIn(t, bin, "projecttool")
	ownGit := hp.NewStandIn(t, bin, "git")
	outside := t.TempDir()
	script := "#!/bin/sh\necho outside\ncommand -v projecttool || echo none\n"
	if err := os.WriteFile(filepath.Join(outside, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	hp.SetPath(t, bin, outside, "/usr/bin", "/bin")

	for command, tool := range map[string]string{
		"pull":   filepath.Join(bin, "projecttool"),
		"push":   filepath.Join(bin, "projecttool"),
		"status": "none",
	} {
		result, err := osQuickCommandRunner{}.Run(context.Background(), 20*time.Second, root, "git", command)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		if got, want := strings.TrimSpace(result.Output), "outside\n"+tool; got != want {
			t.Errorf("%s: got %q, want %q", command, got, want)
		}
	}
	ownGit.Untouched(t)
}

// A hook runs at the top of the work tree; a PWD naming another folder would
// send it elsewhere.
func TestQuickActionHooksGetNoOtherPWD(t *testing.T) {
	root := hp.Repo(t)
	outside := t.TempDir()
	script := "#!/usr/bin/perl\nprint defined $ENV{PWD} ? $ENV{PWD} : \"unset\";\n"
	if err := os.WriteFile(filepath.Join(outside, "git"), []byte(script), 0o700); err != nil { // #nosec G306 -- a test program.
		t.Fatal(err)
	}
	hp.SetPath(t, outside, "/usr/bin", "/bin")
	for _, command := range []string{"pull", "push"} {
		result, err := osQuickCommandRunner{}.Run(context.Background(), 20*time.Second, root, "git", command)
		if err != nil {
			t.Fatalf("%s: %v", command, err)
		}
		if result.Output != "unset" {
			t.Errorf("%s: PWD = %q", command, result.Output)
		}
	}
}
