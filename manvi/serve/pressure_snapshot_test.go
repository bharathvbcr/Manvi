//go:build unix

package serve

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

func writeHostState(t *testing.T, snap hosttelemetry.HostSnapshot) string {
	t.Helper()
	b, err := hosttelemetry.MarshalEnvelope(&snap, hosttelemetry.KindHostSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A CLI process's pressure view comes from memguard's published state file,
// classified by the canonical tier policy, with no steward or socket client.
func TestPressureSnapshotFromHostStateClassifiesThePublishedSnapshot(t *testing.T) {
	now := time.Now()
	level, load, frac := 4, 3.5, 0.4
	p := writeHostState(t, hosttelemetry.HostSnapshot{
		PressureLevel:   &level,
		Load1:           &load,
		SwapUsedFrac:    &frac,
		SampledAtUnixMS: now.Add(-time.Second).UnixMilli(),
	})
	snap, ok := PressureSnapshotFromHostState(p, now)
	if !ok {
		t.Fatal("fresh owned state file gave no snapshot")
	}
	want := string(hosttelemetry.DefaultTierPolicy().Classify(hosttelemetry.HostSnapshot{PressureLevel: &level, Load1: &load, SwapUsedFrac: &frac}).Tier)
	if snap.Tier != want || snap.PressureLevel != 4 || snap.Load1 != 3.5 || snap.SwapUsedFrac != 0.4 || snap.Version != 1 || snap.Source != "manvi+hoststate" {
		t.Fatalf("snapshot = %+v, want tier %q from the published state", snap, want)
	}
	if (snap.Tier == "elevated" || snap.Tier == "severe") && snap.RecommendedMaxParallel != 1 {
		t.Fatalf("pressured snapshot recommends %d, want 1", snap.RecommendedMaxParallel)
	}
}

func TestPressureSnapshotFromHostStateRefusesStaleMissingAndFuture(t *testing.T) {
	now := time.Now()
	level := 2
	stale := writeHostState(t, hosttelemetry.HostSnapshot{PressureLevel: &level, SampledAtUnixMS: now.Add(-time.Minute).UnixMilli()})
	future := writeHostState(t, hosttelemetry.HostSnapshot{PressureLevel: &level, SampledAtUnixMS: now.Add(time.Minute).UnixMilli()})
	for name, p := range map[string]string{
		"stale":   stale,
		"future":  future,
		"missing": filepath.Join(t.TempDir(), "absent.json"),
	} {
		if snap, ok := PressureSnapshotFromHostState(p, now); ok {
			t.Fatalf("%s state file gave a snapshot: %+v", name, snap)
		}
	}
}
