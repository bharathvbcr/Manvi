//go:build linux || darwin

package serve

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/hosttelemetry"
)

func captureServeSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestContractEnvelopeHostStateGoldenAndStrictRejection(t *testing.T) {
	// 1. Golden state_v1.json validates cleanly through DecodeEnvelopeStrict and readHostStateSnapshot.
	goldenPath := filepath.Join("..", "..", "hosttelemetry", "testdata", "contracts", "state_v1.json")
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden state_v1.json: %v", err)
	}
	var strictSnap hosttelemetry.HostSnapshot
	if err := hosttelemetry.DecodeEnvelopeStrict(raw, hosttelemetry.KindHostSnapshot, &strictSnap); err != nil {
		t.Fatalf("DecodeEnvelopeStrict(golden): %v", err)
	}
	p := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.UnixMilli(1797336000000).Add(2 * time.Second)
	snap, err := readHostStateSnapshot(p, now, hosttelemetry.DefaultMaxAge)
	if err != nil {
		t.Fatalf("readHostStateSnapshot(golden): %v", err)
	}
	if snap.SchemaVersion != hosttelemetry.SchemaVersion || snap.Kind != hosttelemetry.KindHostSnapshot {
		t.Fatalf("envelope = (%d, %q), want (1, host_snapshot)", snap.SchemaVersion, snap.Kind)
	}
	if snap.SwapTotalBytes == nil || *snap.SwapTotalBytes != 4294967296 {
		t.Fatalf("swap_total_bytes = %v, want 4294967296", snap.SwapTotalBytes)
	}

	// 2. Unknown additive field on v1 is accepted by runtime reader, while DecodeEnvelopeStrict rejects it.
	t.Run("unknown_additive_field_forward_compat", func(t *testing.T) {
		logs := captureServeSlog(t)
		body := []byte(`{"schema_version":1,"kind":"host_snapshot","sampled_at_unix_ms":1797336000000,"drift_field":true}`)
		var strict hosttelemetry.HostSnapshot
		if err := hosttelemetry.DecodeEnvelopeStrict(body, hosttelemetry.KindHostSnapshot, &strict); !errors.Is(err, hosttelemetry.ErrUnknownField) {
			t.Fatalf("DecodeEnvelopeStrict(unknown field) = %v, want ErrUnknownField", err)
		}
		fwd := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(fwd, body, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readHostStateSnapshot(fwd, now, hosttelemetry.DefaultMaxAge)
		if err != nil {
			t.Fatalf("readHostStateSnapshot(additive field) = %v, want nil", err)
		}
		if got.SchemaVersion != hosttelemetry.SchemaVersion || got.Kind != hosttelemetry.KindHostSnapshot {
			t.Fatalf("envelope = (%d, %q), want (1, host_snapshot)", got.SchemaVersion, got.Kind)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected zero warning logs on additive field, got: %q", logs.String())
		}
	})

	// 3. Unsupported or missing schema_version fails loudly with ErrUnsupportedVersion and log entry.
	t.Run("unsupported_version_rejected", func(t *testing.T) {
		for name, body := range map[string]string{
			"missing": `{"kind":"host_snapshot","sampled_at_unix_ms":1797336000000}`,
			"v2":      `{"schema_version":2,"kind":"host_snapshot","sampled_at_unix_ms":1797336000000}`,
		} {
			logs := captureServeSlog(t)
			bad := filepath.Join(t.TempDir(), name+".json")
			if err := os.WriteFile(bad, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := readHostStateSnapshot(bad, now, hosttelemetry.DefaultMaxAge)
			if !errors.Is(err, hosttelemetry.ErrUnsupportedVersion) {
				t.Fatalf("%s: readHostStateSnapshot = %v, want ErrUnsupportedVersion", name, err)
			}
			if !strings.Contains(logs.String(), "unsupported schema_version") {
				t.Fatalf("%s: expected loud warning log, got: %q", name, logs.String())
			}
		}
	})
}

func TestContractEnvelopeForgeStatusCacheGoldenAndStrictRejection(t *testing.T) {
	// 1. Golden cached_probe_v1.json validates cleanly through ReadCachedForgeStatus.
	goldenPath := filepath.Join("..", "..", "hosttelemetry", "testdata", "contracts", "cached_probe_v1.json")
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read golden cached_probe_v1.json: %v", err)
	}
	p := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 12, 0, 3, 0, time.UTC)
	st := ReadCachedForgeStatus(p, now, 30*time.Second)
	if !st.Available || st.Tier != "clear" {
		t.Fatalf("ReadCachedForgeStatus(golden) = %+v, want clear available", st)
	}

	// 2. Unknown additive field in cachedProbe is accepted by runtime reader, while DecodeEnvelopeStrict rejects it.
	t.Run("unknown_additive_field_forward_compat", func(t *testing.T) {
		logs := captureServeSlog(t)
		body := `{"schema_version":1,"kind":"forge_probe_cache","fetched_at":"2026-12-15T12:00:01Z","status":{"schema_version":1,"kind":"forge_status","updated":"2026-12-15T12:00:00Z","tier":"clear","slots_in_force":{"heavy":1}},"extra_field":1}`
		var strict forgeCachedProbe
		if err := hosttelemetry.DecodeEnvelopeStrict([]byte(body), hosttelemetry.KindForgeProbeCache, &strict); !errors.Is(err, hosttelemetry.ErrUnknownField) {
			t.Fatalf("DecodeEnvelopeStrict(unknown field) = %v, want ErrUnknownField", err)
		}
		fwd := filepath.Join(t.TempDir(), "status.json")
		if err := os.WriteFile(fwd, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := ReadCachedForgeStatus(fwd, now, 30*time.Second)
		if !got.Available || got.Tier != "clear" {
			t.Fatalf("ReadCachedForgeStatus(additive field) = %+v, want clear available", got)
		}
		if logs.Len() != 0 {
			t.Fatalf("expected zero warning logs on additive field, got: %q", logs.String())
		}
	})

	// 2b. Nested forge_status v2 is accepted cleanly without schema errors.
	t.Run("v2_nested_status_accepted", func(t *testing.T) {
		v2Path := filepath.Join(t.TempDir(), "status_v2.json")
		body := `{"schema_version":1,"kind":"forge_probe_cache","fetched_at":"2026-12-15T12:00:01Z","status":{"schema_version":2,"kind":"forge_status","updated":"2026-12-15T12:00:00Z","tier":"clear","rebalance_enabled":true,"slots_in_force":{"heavy":1},"class_priority_eta_sec":{"heavy":{"land":10,"adhoc":120}}}}`
		if err := os.WriteFile(v2Path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got := ReadCachedForgeStatus(v2Path, now, 30*time.Second)
		if !got.Available || got.Tier != "clear" || got.SchemaError {
			t.Fatalf("ReadCachedForgeStatus(v2 nested status) = %+v, want clear available", got)
		}
	})

	// 3. Unsupported schema_version in outer or nested status fails loudly.
	t.Run("unsupported_version_rejected", func(t *testing.T) {
		for name, body := range map[string]string{
			"outer_v2": `{"schema_version":2,"kind":"forge_probe_cache","fetched_at":"2026-12-15T12:00:01Z"}`,
			"inner_v3": `{"schema_version":1,"kind":"forge_probe_cache","fetched_at":"2026-12-15T12:00:01Z","status":{"schema_version":3,"kind":"forge_status","updated":"2026-12-15T12:00:00Z","tier":"clear","slots_in_force":{"heavy":1}}}`,
		} {
			logs := captureServeSlog(t)
			bad := filepath.Join(t.TempDir(), name+".json")
			if err := os.WriteFile(bad, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			got := ReadCachedForgeStatus(bad, now, 30*time.Second)
			if got.Available {
				t.Fatalf("%s: bad version accepted: %+v", name, got)
			}
			if !strings.Contains(logs.String(), "rejected forge status") {
				t.Fatalf("%s: expected loud warning log, got: %q", name, logs.String())
			}
		}
	})
}
