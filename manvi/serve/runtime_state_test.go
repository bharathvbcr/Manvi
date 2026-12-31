package serve

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

func TestRuntimeStateFromCaches(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	statePath := filepath.Join(dir, "memguard", "state.json")
	cache := filepath.Join(dir, "status.json")
	t.Setenv("FORGE_ROUTE_CACHE_FILE", cache)
	t.Setenv("MANVI_FORGE_OFFLOAD", "")

	// Nothing published: every part says so, and nothing reads as calm.
	got, err := RuntimeStateFromCaches(t.Context(), statePath, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.HostResources.Active || got.HostResources.Tier != "" || len(got.HostResources.Reasons) == 0 {
		t.Errorf("host with no state file = %+v, want inactive with a reason", got.HostResources)
	}
	if got.Forge.Enabled || got.Forge.Reason != "disabled" {
		t.Errorf("forge with offload off = %+v, want disabled", got.Forge)
	}
	if got.Leases.Configured || got.Leases.Reason == "" {
		t.Errorf("leases = %+v, want unobserved with a reason", got.Leases)
	}

	if err := hosttelemetry.WriteSnapshotAtomic(statePath, hosttelemetry.HostSnapshot{
		SchemaVersion:   hosttelemetry.SnapshotSchemaVersion,
		Tier:            hosttelemetry.TierSevere,
		RawTier:         hosttelemetry.TierSevere,
		Reasons:         []string{"mem_avail_mib=256.0 (severe)"},
		MemAvailMiB:     hosttelemetry.Float64Ptr(256),
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(2 << 20),
		SampledAtUnixMS: now.UnixMilli(),
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"schema_version": 1, "kind": "forge_probe_cache", "fetched_at": now,
		"status": map[string]any{
			"schema_version": 1, "kind": "forge_status", "updated": now, "tier": "clear",
			"slots_in_force": map[string]int{"heavy": 1}, "paused": true, "pause_reason": "maintenance",
			"running": []any{map[string]any{"class": "heavy", "gha": true, "command": "SECRET=1 make"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	got, err = RuntimeStateFromCaches(t.Context(), statePath, now)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(got); err != nil || strings.Contains(string(b), "SECRET") {
		t.Errorf("snapshot leaks a running command (err=%v): %s", err, b)
	}

	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RuntimeStateFromCaches(gone, statePath, now); !errors.Is(err, context.Canceled) {
		t.Errorf("err after cancel = %v, want context.Canceled", err)
	}

	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		// Who wrote a file cannot be checked here, so what it says is not used.
		if host := got.HostResources; host.Active || host.Tier != "" || len(host.Reasons) == 0 {
			t.Errorf("host = %+v, want the unchecked file refused with a reason", host)
		}
		if forge := got.Forge; !forge.Enabled || forge.Available || forge.Reason != "forge status cache untrusted" || forge.SlotsInForce != nil {
			t.Errorf("forge = %+v, want the unchecked cache refused", forge)
		}
		return
	}
	host := got.HostResources
	if !host.Active || host.Tier != "severe" || host.Cause != "pressure" || host.RecommendedMaxParallel != 1 ||
		host.SwapUsedMiB == nil || *host.SwapUsedMiB != 2 || len(host.Directives) != 2 {
		t.Errorf("host = %+v, want the published severe tier", host)
	}
	// Occupancy is still reported while Forge refuses work.
	forge := got.Forge
	if !forge.Enabled || forge.Available || !strings.Contains(forge.Reason, "paused: maintenance") ||
		forge.SlotsInForce["heavy"] != 1 || forge.Running.CI != 1 || forge.UpdatedAt != "2026-12-30T12:00:00Z" {
		t.Errorf("forge = %+v, want paused with its occupancy", forge)
	}
}
