package devcouncil

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The FORGE_ROUTE_PRESSURE_STATE document is pinned byte for byte. forge-route
// has not published its reader yet (forge-sched #29 is open), so this golden is
// the shape Manvi sends; a change to it is a contract change for forge-route.
func TestPressureSnapshotMatchesTheGoldenForgeRouteDocument(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("testdata", "forge_route_pressure_state.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(golden))
	snap := PressureSnapshot{
		Tier:                   "elevated",
		PressureLevel:          2,
		Load1:                  5.5,
		SwapUsedFrac:           0.4,
		SwapHot:                true,
		RecommendedMaxParallel: 1,
		Source:                 "manvi+hoststate",
		SampledAt:              time.Date(2026, 12, 15, 11, 0, 0, 0, time.FixedZone("CET", 3600)),
	}
	got, ok := snap.envValue(time.Time{})
	if !ok || got != want {
		t.Fatalf("FORGE_ROUTE_PRESSURE_STATE =\n%s\nwant (testdata golden)\n%s", got, want)
	}
	var back PressureSnapshot
	if err := json.Unmarshal(golden, &back); err != nil {
		t.Fatalf("golden does not decode: %v", err)
	}
	if back.Version != PressureSnapshotSchemaVersion || back.RecommendedMaxParallel != 1 || !back.SampledAt.Equal(snap.SampledAt) {
		t.Fatalf("golden decoded to %+v", back)
	}
}

// Zero readings are readings: they stay in the document. An unknown tier, a
// missing recommendation and an unknown source are left out.
func TestPressureSnapshotKeepsZeroReadingsAndOmitsUnknowns(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	got, ok := PressureSnapshot{}.envValue(now)
	want := `{"version":1,"pressure_level":0,"load1":0,"swap_used_frac":0,"swap_hot":false,"sampled_at":"2026-12-15T10:00:00Z"}`
	if !ok || got != want {
		t.Fatalf("empty snapshot = %s, want %s", got, want)
	}
}

// FORGE_ROUTE_PRESSURE_STATE is deprecated and never forwarded to forge-route;
// instead Manvi publishes a canonical hosttelemetry.HostSnapshot to
// FORGE_ROUTE_STATE_FILE when no trusted memguard state.json is present.
func TestForgeRouteNeverPassesThroughAnInheritedPressureState(t *testing.T) {
	t.Setenv("FORGE_ROUTE_PRESSURE_STATE", `{"version":1,"tier":"clear","pressure_level":1}`)
	t.Setenv("FORGE_ROUTE_STATE_FILE", "")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	count := func(env []string, key string) (int, string) {
		n, last := 0, ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, key+"="); ok {
				n++
				last = v
			}
		}
		return n, last
	}
	if n, v := count(forgeRouteEnvWithPressure(dir, nil), "FORGE_ROUTE_PRESSURE_STATE"); n != 0 {
		t.Fatalf("no snapshot, but FORGE_ROUTE_PRESSURE_STATE was passed through: %q", v)
	}
	snap := PressureSnapshot{Tier: "severe", PressureLevel: 4, SampledAt: time.Now()}
	env := forgeRouteEnvWithPressure(dir, &snap)
	if n, v := count(env, "FORGE_ROUTE_PRESSURE_STATE"); n != 0 {
		t.Fatalf("deprecated FORGE_ROUTE_PRESSURE_STATE must not be injected: occurrences=%d value=%q", n, v)
	}
	if runtime.GOOS == "windows" {
		// A state file is trusted by its Unix owner and mode, so none is offered.
		if _, v := count(env, "FORGE_ROUTE_STATE_FILE"); v != "" {
			t.Fatalf("a state file nothing here can validate was offered: %q", v)
		}
		return
	}
	n, statePath := count(env, "FORGE_ROUTE_STATE_FILE")
	if n != 1 || statePath == "" {
		t.Fatalf("with a snapshot, FORGE_ROUTE_STATE_FILE occurrences=%d path=%q, want 1 non-empty path", n, statePath)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("published FORGE_ROUTE_STATE_FILE %q missing: %v", statePath, err)
	}
}
