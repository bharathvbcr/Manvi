package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// `manvi check` judges what an agent or a person typed. It has no way to say
// the command is the host's, and the commands a host may run stay refused.
func TestCheckCannotClaimAHostCommand(t *testing.T) {
	defer setProjectRootForTest(t.TempDir())()
	reg, err := flags.NewHarnessRegistry(configPath())
	if err != nil {
		t.Fatal(err)
	}
	g, _, err := buildGate(reg)
	if err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--host-argv", "--host_argv", "--host"} {
		var out strings.Builder
		err := check(t.Context(), &out, g, []string{flag, "git", "--cmd", "git stash create"})
		if err == nil || errors.Is(err, errCheckBlocked) || errors.Is(err, errCheckHardBlocked) || !strings.Contains(err.Error(), flag) {
			t.Errorf("%s: err = %v, want a refusal to read the flag", flag, err)
		}
	}
	for _, command := range []string{
		"git stash create", "git update-ref refs/heads/main HEAD",
		"git push --force-with-lease --force-if-includes origin feature",
		"git stash clear", "git update-ref --no-deref -d refs/stash 0123456789abcdef0123456789abcdef01234567", "git worktree repair", "git worktree move /w/a /w/b",
		"git stash store -m x 0123456789abcdef0123456789abcdef01234567", "git stash push --staged -m x",
		"git worktree remove --force /w/a", "git rm -f -- ':(literal)src/a.go'",
	} {
		var out strings.Builder
		if err := check(t.Context(), &out, g, []string{"--cmd", command}); !errors.Is(err, errCheckBlocked) && !errors.Is(err, errCheckHardBlocked) {
			t.Errorf("%q: err = %v, want a refusal:\n%s", command, err, out.String())
		}
		if strings.Contains(strings.ToLower(out.String()), "host command (") {
			t.Errorf("%q was judged by the host table:\n%s", command, out.String())
		}
	}
}
