//go:build linux || darwin

package serve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var coherenceReferenceNow = time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

func copyTrustedFixture(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("testdata", "coherence", name)
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fixture %s: %v", src, err)
	}
	dst := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(dst, b, 0o600); err != nil {
		t.Fatalf("write trusted fixture %s: %v", dst, err)
	}
	return dst
}

func TestCoherenceReplayStateFixtures(t *testing.T) {
	for _, tc := range []struct {
		file          string
		wantTier      ResourceTier
		wantRefuse    bool
		wantSchemaErr bool
		wantStaleErr  bool
	}{
		{file: "state_v1_clear.json", wantTier: ResourceTierClear, wantRefuse: false},
		{file: "state_v1_elevated.json", wantTier: ResourceTierElevated, wantRefuse: false},
		{file: "state_v1_severe.json", wantTier: ResourceTierSevere, wantRefuse: true},
		{file: "state_v1_stale.json", wantStaleErr: true},
		{file: "state_v99_unknown.json", wantSchemaErr: true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			path := copyTrustedFixture(t, tc.file)
			snap, err := readHostStateSnapshot(path, coherenceReferenceNow, 10*time.Second)
			if tc.wantSchemaErr {
				if !errors.Is(err, ErrUnsupportedSchemaVersion) {
					t.Fatalf("got err=%v, want wrapped ErrUnsupportedSchemaVersion", err)
				}
				return
			}
			if tc.wantStaleErr {
				if !errors.Is(err, errHostStateUntrusted) {
					t.Fatalf("got err=%v, want wrapped errHostStateUntrusted for stale snapshot", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("readHostStateSnapshot(%s): %v", tc.file, err)
			}

			// Feed snapshot into HostResourceSteward (3 consecutive samples to enter tier).
			clock := &stateStewardClock{now: coherenceReferenceNow}
			steward := NewHostResourceSteward(HostResourceConfig{
				DiskPath:          t.TempDir(),
				Now:               clock.Now,
				SkipInitialSample: true,
				Sampler: func(context.Context) HostResourceSample {
					return SampleFromSnapshot(snap)
				},
			})
			for i := 0; i < MinHostResourceEnterSamples; i++ {
				steward.Tick(context.Background())
			}
			st := steward.Status()
			if st.Tier != tc.wantTier {
				t.Fatalf("steward tier = %q, want %q", st.Tier, tc.wantTier)
			}
			admitErr := steward.CheckAdmission()
			if tc.wantRefuse && (admitErr == nil || admitErr.Code != ErrBusy) {
				t.Fatalf("steward CheckAdmission() = %v, want E_BUSY refusal", admitErr)
			}
			if !tc.wantRefuse && admitErr != nil {
				t.Fatalf("steward CheckAdmission() = %v, want nil", admitErr)
			}
		})
	}
}

func TestCoherenceReplayStatusFixtures(t *testing.T) {
	t.Run("v1_clear_available", func(t *testing.T) {
		path := copyTrustedFixture(t, "status_v1_clear.json")
		st := ReadCachedForgeStatus(path, coherenceReferenceNow, 30*time.Second)
		if !st.Available || st.Tier != "clear" || st.SchemaError {
			t.Fatalf("got %+v, want Available=true Tier=clear SchemaError=false", st)
		}
	})

	t.Run("v1_severe_unavailable", func(t *testing.T) {
		path := copyTrustedFixture(t, "status_v1_severe.json")
		st := ReadCachedForgeStatus(path, coherenceReferenceNow, 30*time.Second)
		if st.Available || st.Tier != "severe" || st.SchemaError {
			t.Fatalf("got %+v, want Available=false Tier=severe SchemaError=false", st)
		}
	})

	t.Run("v1_stale_marked_stale", func(t *testing.T) {
		path := copyTrustedFixture(t, "status_v1_stale.json")
		st := ReadCachedForgeStatus(path, coherenceReferenceNow, 30*time.Second)
		if st.Available || !st.StaleOrMissing || st.SchemaError {
			t.Fatalf("got %+v, want Available=false StaleOrMissing=true SchemaError=false", st)
		}
	})

	t.Run("v99_unknown_fails_loudly", func(t *testing.T) {
		path := copyTrustedFixture(t, "status_v99_unknown.json")
		st := ReadCachedForgeStatus(path, coherenceReferenceNow, 30*time.Second)
		if st.Available || !st.SchemaError || st.StaleOrMissing {
			t.Fatalf("got %+v, want Available=false SchemaError=true StaleOrMissing=false", st)
		}
		if !strings.Contains(strings.ToLower(st.Reason), "unsupported telemetry schema version") {
			t.Fatalf("reason = %q, want unsupported telemetry schema version", st.Reason)
		}
	})
}
