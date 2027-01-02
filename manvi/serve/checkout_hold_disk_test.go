package serve

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestRecoverPendingHarnessRefusesWhileRecordedProviderPIDIsAlive(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "project rules\n"})
	m, err := materialiseHarness(root, "claude", specNamed("team", "Prefer small diffs.\n"))
	if err != nil {
		t.Fatalf("materialiseHarness: %v", err)
	}
	before := readFile(t, root, "CLAUDE.md")
	if !strings.Contains(before, harnessBeginMarker) {
		t.Fatalf("expected harness block in CLAUDE.md, got:\n%s", before)
	}

	// Spawn a real live process to simulate a provider still running after a daemon restart.
	cmd := exec.Command("/bin/sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start live process: %v", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	startTick, err := codingagent.ProcessStart(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("ProcessStart(%d): %v", cmd.Process.Pid, err)
	}

	if err := writeCheckoutHold(root, persistedCheckoutHold{
		RunID:        "run-live-hold",
		OwnerID:      "manvi-old",
		ProcessID:    cmd.Process.Pid,
		ProcessStart: strconv.FormatInt(startTick, 10),
		HarnessFile:  m.File,
		HarnessNonce: m.pending.Nonce,
		Since:        time.Now().Unix(),
	}); err != nil {
		t.Fatalf("writeCheckoutHold: %v", err)
	}

	// Simulate restart: recoverPendingHarness must refuse to overwrite CLAUDE.md while PID is alive.
	note, err := recoverPendingHarness(root)
	if err == nil {
		t.Fatalf("recoverPendingHarness succeeded while provider PID %d was still alive (note=%q)", cmd.Process.Pid, note)
	}
	if busyCode(err) != ErrHarnessBusy {
		t.Fatalf("recoverPendingHarness err = %v, want %s", err, ErrHarnessBusy)
	}
	if got := readFile(t, root, "CLAUDE.md"); got != before {
		t.Fatalf("CLAUDE.md was overwritten while provider PID was alive:\ngot:  %q\nwant: %q", got, before)
	}
	if _, statErr := os.Stat(filepath.Join(root, harnessPendingFile)); statErr != nil {
		t.Fatalf("harness pending record was removed while provider PID was alive: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, checkoutHoldFile)); statErr != nil {
		t.Fatalf("checkout hold record was removed while provider PID was alive: %v", statErr)
	}

	// Terminate and reap the process; recoverPendingHarness must now succeed and restore CLAUDE.md.
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	note, err = recoverPendingHarness(root)
	if err != nil {
		t.Fatalf("recoverPendingHarness after process exit: %v", err)
	}
	if note == "" {
		t.Fatal("expected recovery note after restoring harness block")
	}
	if got := readFile(t, root, "CLAUDE.md"); got != "project rules\n" {
		t.Fatalf("CLAUDE.md not restored after process exit: %q", got)
	}
	if _, statErr := os.Stat(filepath.Join(root, checkoutHoldFile)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("checkout hold record should be removed after recovery, stat err=%v", statErr)
	}
}

func TestRecoverPendingHarnessFailsClosedWhenProcessStartUnsupported(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "project rules\n"})
	m, err := materialiseHarness(root, "claude", specNamed("team", "Prefer small diffs.\n"))
	if err != nil {
		t.Fatalf("materialiseHarness: %v", err)
	}
	before := readFile(t, root, "CLAUDE.md")

	if err := writeCheckoutHold(root, persistedCheckoutHold{
		RunID:        "run-unsupported",
		ProcessID:    os.Getpid(),
		ProcessStart: "12345",
		HarnessFile:  m.File,
		HarnessNonce: m.pending.Nonce,
		Since:        time.Now().Unix(),
	}); err != nil {
		t.Fatalf("writeCheckoutHold: %v", err)
	}

	prev := processLivenessCheck
	processLivenessCheck = func(int, string) (bool, error) {
		return true, codingagent.ErrProcessStartUnsupported
	}
	t.Cleanup(func() { processLivenessCheck = prev })

	_, err = recoverPendingHarness(root)
	if err == nil || busyCode(err) != ErrHarnessBusy {
		t.Fatalf("expected E_HARNESS_BUSY on unsupported process_start, got %v", err)
	}
	if !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected explicit unsupported error detail, got: %v", err)
	}
	if got := readFile(t, root, "CLAUDE.md"); got != before {
		t.Fatalf("CLAUDE.md was overwritten when process_start was unsupported")
	}
}

func TestRecoverPendingHarnessTreatsReusedPIDAsExited(t *testing.T) {
	root := scanRepo(t, map[string]string{"CLAUDE.md": "project rules\n"})
	m, err := materialiseHarness(root, "claude", specNamed("team", "Prefer small diffs.\n"))
	if err != nil {
		t.Fatalf("materialiseHarness: %v", err)
	}

	// Use our own live PID, but with a bogus process_start representing an earlier process.
	if err := writeCheckoutHold(root, persistedCheckoutHold{
		RunID:        "run-reused-pid",
		ProcessID:    os.Getpid(),
		ProcessStart: "999999999999999",
		HarnessFile:  m.File,
		HarnessNonce: m.pending.Nonce,
		Since:        time.Now().Unix(),
	}); err != nil {
		t.Fatalf("writeCheckoutHold: %v", err)
	}

	if _, err := recoverPendingHarness(root); err != nil {
		t.Fatalf("recoverPendingHarness with reused PID failed: %v", err)
	}
	if got := readFile(t, root, "CLAUDE.md"); got != "project rules\n" {
		t.Fatalf("CLAUDE.md not restored for reused PID: %q", got)
	}
}
