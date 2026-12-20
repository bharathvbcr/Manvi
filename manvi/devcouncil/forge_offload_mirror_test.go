//go:build linux || darwin

package devcouncil

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

func TestTrustedFreshStateFileAcceptsAgentMirrorAndRejectsPreFixDaemonOnly(t *testing.T) {
	repoRoot := t.TempDir()
	cacheDir := t.TempDir()
	mirrorPath := filepath.Join(cacheDir, "memguard", "state.json")
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// Pre-fix: daemon running as root without user mirror leaves no readable
	// state.json at the user's cache path.
	if trustedFreshStateFile(mirrorPath, repoRoot, now) {
		t.Fatal("expected missing pre-fix mirror path to be rejected")
	}

	// Post-fix: memguard-agent mirrors the daemon's HostSnapshot atomically as
	// the logged-in user with 0700/0600 permissions.
	snap := hosttelemetry.HostSnapshot{
		PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureWarning),
		Load1:           hosttelemetry.Float64Ptr(4.0),
		Load1PerCPU:     hosttelemetry.Float64Ptr(1.0),
		CPUs:            4,
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(2 * 1024 * 1024 * 1024),
		PhysBytes:       hosttelemetry.Uint64Ptr(64 * 1024 * 1024 * 1024),
		MemAvailMiB:     hosttelemetry.Float64Ptr(4096),
		DiskFreeGiB:     hosttelemetry.Float64Ptr(100),
		SampledAtUnixMS: now.UnixMilli(),
	}
	if err := hosttelemetry.WriteSnapshotAtomic(mirrorPath, snap); err != nil {
		t.Fatalf("WriteSnapshotAtomic: %v", err)
	}

	if !trustedFreshStateFile(mirrorPath, repoRoot, now.Add(time.Second)) {
		t.Fatal("expected user-owned 0700/0600 agent mirror to pass trustedFreshStateFile")
	}

	// Strict trust guardrails remain intact: group-writable or symlinked files
	// are still rejected.
	if err := os.Chmod(mirrorPath, 0o660); err != nil {
		t.Fatalf("chmod 0660: %v", err)
	}
	if trustedFreshStateFile(mirrorPath, repoRoot, now.Add(time.Second)) {
		t.Fatal("expected group-writable state file to be rejected")
	}
	if err := os.Chmod(mirrorPath, 0o600); err != nil {
		t.Fatalf("chmod 0600: %v", err)
	}

	linkPath := filepath.Join(cacheDir, "state-link.json")
	if err := os.Symlink(mirrorPath, linkPath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if trustedFreshStateFile(linkPath, repoRoot, now.Add(time.Second)) {
		t.Fatal("expected symlinked state file to be rejected")
	}
}
