package cmdclassify

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestSplitPhasesMatchARealShell runs random chains whole and as phases, each
// phase in its own shell, and compares what ran and the exit code. A forge phase
// gets its own directory, a copy without the git-ignored files, as a snapshot
// has; nothing comes back from it. The commands are stubs that log their name and
// exit with $FAIL_<name>.
func TestSplitPhasesMatchARealShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub commands are shell scripts")
	}
	bin := t.TempDir()
	for _, name := range []string{"cargo", "go", "codesign", "open", "deploy"} {
		stub := "#!/bin/sh\necho " + name + " \"$@\" >> \"$LOG\"\neval \"exit \\${FAIL_" + name + ":-0}\"\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// npm writes an ignored file that go needs; cargo writes target/out.
	stubs := map[string]string{
		"npm": "mkdir -p node_modules && : > node_modules/x\n",
		"go":  "[ -e node_modules/x ] && echo found >> \"$LOG\" || echo missing >> \"$LOG\"\n",
	}
	stubs["cargo"] = "mkdir -p target && : > target/out\n"
	for name, body := range stubs {
		stub := "#!/bin/sh\necho " + name + " \"$@\" >> \"$LOG\"\n" + body + "eval \"exit \\${FAIL_" + name + ":-0}\"\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	steps := []string{
		"npm ci", "npm ci", "cat target/out",
		"cargo test", "go test ./...", "cargo clippy", "codesign x", "open y", "deploy z",
		"set -e", "exit $?", "echo rc=$? >/dev/null", "true", "false", "A=1", "cargo test 2>&1 | tail -1",
	}
	r := rand.New(rand.NewPCG(1, 2))
	log := filepath.Join(t.TempDir(), "log")
	var env []string
	sh := func(dir, script string) int {
		cmd := exec.Command("sh", "-c", script)
		cmd.Dir = dir
		cmd.Env = env
		err := cmd.Run()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0
	}
	result := func(run func() int) string {
		if err := os.WriteFile(log, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		code := run()
		b, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("exit %d after: %s", code, strings.ReplaceAll(string(b), "\n", "; "))
	}

	splits := 0
	for range 1500 {
		chain := steps[r.IntN(len(steps))]
		sep := []string{" && ", "; "}[r.IntN(2)]
		for range 1 + r.IntN(3) {
			if r.IntN(5) == 0 {
				sep = []string{" && ", "; "}[r.IntN(2)]
			}
			chain += sep + steps[r.IntN(len(steps))]
		}
		plan := Split(chain, nil)
		if plan.Route != RouteSplit {
			continue
		}
		splits++
		env = []string{"PATH=" + bin + ":/usr/bin:/bin", "LOG=" + log}
		for _, name := range []string{"cargo", "go", "codesign", "open", "deploy", "npm"} {
			env = append(env, fmt.Sprintf("FAIL_%s=%d", name, r.IntN(2)*(1+r.IntN(5))))
		}
		whole := result(func() int { return sh(t.TempDir(), chain) })
		phased := result(func() int {
			code, mac := 0, t.TempDir()
			for i, p := range plan.Phases {
				if i > 0 && p.Operator == "&&" && code != 0 {
					break
				}
				dir := mac
				if p.Route == RouteForge {
					dir = t.TempDir() // nothing here is tracked, so the snapshot is empty
				}
				code = sh(dir, p.Command)
			}
			return code
		})
		if whole != phased {
			t.Errorf("%s\n    whole:  %s\n    phases: %s", chain, whole, phased)
		}
	}
	if splits < 100 {
		t.Errorf("only %d chains were split: the test proves too little", splits)
	}
	t.Logf("%d split chains compared", splits)
}
