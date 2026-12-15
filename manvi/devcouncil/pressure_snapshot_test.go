package devcouncil

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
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

// FORGE_ROUTE_PRESSURE_STATE is Manvi's own reading. A value in the operator's
// environment is never handed to forge-route, with or without a snapshot.
func TestForgeRouteNeverPassesThroughAnInheritedPressureState(t *testing.T) {
	t.Setenv("FORGE_ROUTE_PRESSURE_STATE", `{"version":1,"tier":"clear","pressure_level":1}`)
	dir := t.TempDir()
	count := func(env []string) (int, string) {
		n, last := 0, ""
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "FORGE_ROUTE_PRESSURE_STATE="); ok {
				n++
				last = v
			}
		}
		return n, last
	}
	if n, v := count(forgeRouteEnvWithPressure(dir, nil)); n != 0 {
		t.Fatalf("no snapshot, but FORGE_ROUTE_PRESSURE_STATE was passed through: %q", v)
	}
	snap := PressureSnapshot{Tier: "severe", PressureLevel: 4, SampledAt: time.Now()}
	n, v := count(forgeRouteEnvWithPressure(dir, &snap))
	if n != 1 || !strings.Contains(v, `"tier":"severe"`) {
		t.Fatalf("with a snapshot, FORGE_ROUTE_PRESSURE_STATE occurrences=%d value=%q, want exactly Manvi's reading", n, v)
	}
}
