package main

import (
	"bytes"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/computer"
)

// enableLog turns the durable log on in a directory this test owns. Both
// variables are set explicitly because TestMain turns the log off for the
// package (a built binary is not covered by the package's own test guard).
func enableLog(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(logDisableEnv, "1")
	t.Setenv(logDirEnv, dir)
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	return dir
}

func readLog(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "manvi.log"))
	if err != nil {
		t.Fatalf("no manvi.log: %v", err)
	}
	return string(b)
}

func TestBackgroundModeIsServeOnly(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"serve"}, logModeServe},
		{[]string{"serve", "--listen", "/tmp/x/serve.sock"}, logModeServe},
		{[]string{"--yolo", "serve"}, logModeServe},
		{[]string{"--allow-unlocked-credentials", "serve"}, logModeServe},
		{[]string{"serve", "--yolo"}, logModeServe},
		{[]string{"serve", "--", "--help"}, logModeServe},
		{[]string{"--", "--yolo", "serve"}, ""},
		{[]string{"serve", "--help"}, ""},
		{[]string{"serve", "-h"}, ""},
		{[]string{"--yolo", "serve", "help"}, ""},
		{nil, ""},
		{[]string{"tui"}, ""},
		{[]string{"run", "-p", "x"}, ""},
		{[]string{"watch"}, ""},
		{[]string{"doctor"}, ""},
		{[]string{"logs"}, ""},
		{[]string{"flags", "serve"}, ""},
	} {
		if got := backgroundMode(tc.args); got != tc.want {
			t.Errorf("backgroundMode(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// A serve that fails before it reads a byte is the case the log is for: the
// host that spawned it dropped stderr, so the reason exists nowhere else.
func TestServeFailureIsLoggedWithMarkersAndItsStderr(t *testing.T) {
	dir := enableLog(t)
	var stdout, notes bytes.Buffer
	code := exitStatus(&stdout, &notes, []string{"serve", "--posture", "nonsense"})
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(notes.String(), `unknown posture "nonsense"`) {
		t.Fatalf("stderr lost its message: %q", notes.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("a failed serve wrote %q to stdout, the protocol channel", stdout.String())
	}
	got := readLog(t, dir)
	for _, want := range []string{
		"--- manvi serve start pid ",
		`INFO [serve] starting args="serve --posture nonsense"`,
		`WARN [stderr] manvi: unknown posture "nonsense"`,
		"--- manvi serve end pid ",
		"(outcome exit 1)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q:\n%s", want, got)
		}
	}
}

// A failure before dispatch (here a stale environment variable) goes through
// statusFor, which writes to notes; the log must have it too.
func TestFailureBeforeDispatchIsLogged(t *testing.T) {
	dir := enableLog(t)
	t.Setenv("DEVHARNESS_OLD_SETTING", "1")
	var notes bytes.Buffer
	if code := exitStatus(io.Discard, &notes, []string{"serve"}); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if got := readLog(t, dir); !strings.Contains(got, "no longer read") {
		t.Errorf("the pre-dispatch refusal is not in the log:\n%s", got)
	}
}

func TestInteractiveCommandsWriteNoLog(t *testing.T) {
	dir := enableLog(t)
	for _, args := range [][]string{
		{"version"}, {"providers"}, {"no-such-command"}, {"serve", "--help"}, {"logs", "--path"}, {"help"},
	} {
		exitStatus(io.Discard, io.Discard, args)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("non-background commands left %v (err %v) in the log directory", entries, err)
	}
}

// Under `go test` with no directory named, the shared package refuses to
// resolve the user's real log directory. The wiring must not undo that, so a
// test that runs serve in-process can never write under HOME, XDG_STATE_HOME or
// LOCALAPPDATA.
func TestInProcessServeNeverTouchesTheUserDirectories(t *testing.T) {
	home, state, local := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv(logDisableEnv, "1") // on, but with no directory named
	t.Setenv(logDirEnv, "")
	t.Setenv("MANVI_HARNESS_INIT_ENABLED", "false")
	t.Setenv("MANVI_USER_CONFIG", filepath.Join(t.TempDir(), "config.yaml"))
	exitStatus(io.Discard, io.Discard, []string{"serve", "--posture", "nonsense"})
	for _, d := range []string{home, state, local} {
		if entries, _ := os.ReadDir(d); len(entries) != 0 {
			t.Errorf("%s was written to: %v", d, entries)
		}
	}
}

func TestOnlyServePrunesAndOnlyManvisOwnFilesAreOwned(t *testing.T) {
	if !durableLogOptions(logModeServe).Prune {
		t.Error("serve is the long-lived owner and must prune")
	}
	if durableLogOptions("other").Prune {
		t.Error("a non-owner mode must never prune")
	}
	if got := durableLogOptions(logModeServe).OwnedStems; len(got) != 1 || got[0] != logStem {
		t.Errorf("OwnedStems = %v, want only %q", got, logStem)
	}

	dir := enableLog(t)
	old := time.Now().AddDate(0, 0, -30)
	mk := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ours := mk("manvi.2026-10-01T000000Z.log")
	theirs := mk("devcouncil.2026-10-01T000000Z.log")

	// A non-owner mode opens and closes: nothing is removed.
	lg := openDurableLog("other", io.Discard)
	closeDurableLog(lg, 0)
	if _, err := os.Stat(ours); err != nil {
		t.Fatalf("a non-owner mode pruned: %v", err)
	}

	// The owner prunes its own archive, in a goroutine, and never a neighbour's.
	lg = openDurableLog(logModeServe, io.Discard)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(ours); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("serve did not prune its own 30-day-old archive")
		}
		time.Sleep(20 * time.Millisecond)
	}
	closeDurableLog(lg, 0)
	if _, err := os.Stat(theirs); err != nil {
		t.Errorf("serve pruned another product's file: %v", err)
	}
}

// `log.Printf` in serve/ and a recovered panic's stack must reach the log, and
// the standard logger must be handed back afterwards.
func TestStandardLoggerIsMirroredAndRestored(t *testing.T) {
	dir := enableLog(t)
	var notes bytes.Buffer
	before := log.Writer()
	loggedExitStatus(logModeServe, io.Discard, &notes, []string{"serve"}, func(_, _ io.Writer, _ []string) int {
		log.Printf("settlement unresolved: boom")
		return 0
	})
	if log.Writer() != before {
		t.Error("the standard logger was not restored")
	}
	if !strings.Contains(notes.String(), "settlement unresolved: boom") {
		t.Errorf("the line did not reach the real stream: %q", notes.String())
	}
	if got := readLog(t, dir); !strings.Contains(got, "WARN [stderr]") || !strings.Contains(got, "settlement unresolved: boom") {
		t.Errorf("the standard logger's line is not in the log:\n%s", got)
	}
}

// A closed stderr must not cost the log its lines: the mirror is written first.
func TestMirrorSurvivesABrokenBaseStream(t *testing.T) {
	dir := enableLog(t)
	loggedExitStatus(logModeServe, io.Discard, closedStderr{}, []string{"serve"}, func(_, notes io.Writer, _ []string) int {
		_, _ = notes.Write([]byte("kept although stderr is closed\n"))
		return 0
	})
	if got := readLog(t, dir); !strings.Contains(got, "kept although stderr is closed") {
		t.Errorf("the line was lost with the base stream:\n%s", got)
	}
}

type closedStderr struct{}

func (closedStderr) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// The native broker's stderr, redacted and bounded, lands in the log through
// the sink serve registers, and the sink is gone when serve returns.
func TestBrokerStderrReachesTheLogRedacted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in broker is a shell script")
	}
	dir := enableLog(t)
	bin := filepath.Join(t.TempDir(), "manvi-desktop")
	script := "#!/bin/sh\nprintf 'broker: AX permission missing\\nbroker: key sk-abcdefghijklmnopqrstuvwx\\n' >&2\nread line\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 -- a stand-in executable under t.TempDir must be executable
		t.Fatal(err)
	}
	loggedExitStatus(logModeServe, io.Discard, io.Discard, []string{"serve"}, func(_, _ io.Writer, _ []string) int {
		c, err := computer.Start(t.Context(), bin)
		if err != nil {
			t.Error(err)
			return 1
		}
		time.Sleep(300 * time.Millisecond) // the child's stderr is copied by a goroutine
		_ = c.Close()
		return 0
	})
	got := readLog(t, dir)
	if !strings.Contains(got, "WARN [desktop] broker: AX permission missing") {
		t.Errorf("broker stderr is not in the log:\n%s", got)
	}
	if strings.Contains(got, "sk-abcdefghijklmnopqrstuvwx") {
		t.Errorf("a credential reached the log:\n%s", got)
	}
}

// What a host reads on stdout is byte-for-byte the same with the log on and
// off, and the log on writes its file: the log is a side channel and nothing
// else. This runs the built binary because the contract is about the process.
func TestServeStdoutIsIdenticalWithAndWithoutTheLog(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	bin := e2eBinary(t)
	run := func(env ...string) []byte {
		cmd := exec.CommandContext(t.Context(), bin, "serve") // #nosec G204 -- the package's own test binary, literal arguments
		cmd.Dir = e2eRepo(t)
		cmd.Env = append(os.Environ(), append([]string{"MANVI_HARNESS_INIT_ENABLED=false", "MANVI_USER_CONFIG=" + filepath.Join(t.TempDir(), "config.yaml")}, env...)...)
		cmd.Stdin = strings.NewReader(`{"id":"1","op":"hello","params":{}}` + "\n")
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil {
			t.Fatalf("serve: %v", err)
		}
		return stdout.Bytes()
	}
	dir := t.TempDir()
	on := run(logDisableEnv+"=1", logDirEnv+"="+dir)
	off := run(logDisableEnv + "=0")
	if len(on) == 0 || !bytes.Equal(on, off) {
		t.Fatalf("stdout differs with the log on and off:\non:  %q\noff: %q", on, off)
	}
	got := readLog(t, dir)
	if !strings.Contains(got, "manvi serve start") || !strings.Contains(got, "(outcome ok)") {
		t.Errorf("the live run left no start/end markers:\n%s", got)
	}
}
