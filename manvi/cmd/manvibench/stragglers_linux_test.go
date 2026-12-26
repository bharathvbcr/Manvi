package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// A process an agent detached used to keep running into the next episodes and slow
// all of them.
func TestAProcessThePeerDetachedDoesNotOutliveItsEpisode(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	bin := writeScript(t, "opencode-detaches",
		"if [ \"$1\" = \"--version\" ]; then echo 'opencode 1.0'; exit 0; fi\n"+
			"if [ \"$2\" = \"--help\" ]; then echo '--model'; exit 0; fi\n"+
			"setsid sh -c 'echo $$ > "+pidFile+"; exec sleep 120' >/dev/null 2>&1 </dev/null &\n"+
			"while [ ! -s "+pidFile+" ]; do sleep 0.01; done\n")
	drv, err := ResolveDriver("opencode", DriverFactoryConfig{Binaries: map[string]string{"opencode": bin}})
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	notes := &bytes.Buffer{}
	if _, err := Run(context.Background(), RunnerConfig{
		BenchRoot: repoBenchRoot(t), ResultsDir: filepath.Join(tmp, "results"), WorkDir: filepath.Join(tmp, "work"),
		Tasks: []string{"classfix"}, Harnesses: []string{"opencode"}, Repeat: 1, Model: "m",
		DriverOverrides:       map[string]HarnessDriver{"opencode": drv},
		AllowUncontained:      true,
		AllowUncontainedPeers: true,
		Out:                   notes, Notes: notes,
	}); err != nil {
		t.Fatalf("%v\n%s", err, notes)
	}

	raw, err := os.ReadFile(pidFile) //nolint:gosec // G304: a path under t.TempDir()
	if err != nil {
		t.Fatalf("the peer never ran: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	// Killed, it may stay a zombie until init collects it.
	if cmdline, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline")); len(cmdline) > 0 {
		t.Errorf("process %d (%s) is still running after the episode", pid, strings.ReplaceAll(string(cmdline), "\x00", " "))
	}
}
