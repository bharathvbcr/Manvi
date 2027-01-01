package hosttelemetry

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestEnvelopeGoldenStateFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "contracts", "state_v1.json"))
	if err != nil {
		t.Fatalf("read golden state_v1.json: %v", err)
	}
	var snap HostSnapshot
	if err := DecodeEnvelopeStrict(raw, KindHostSnapshot, &snap); err != nil {
		t.Fatalf("DecodeEnvelopeStrict(state_v1.json): %v", err)
	}
	if snap.SchemaVersion != SchemaVersion || snap.Kind != KindHostSnapshot {
		t.Fatalf("envelope = (%d, %q), want (%d, %q)", snap.SchemaVersion, snap.Kind, SchemaVersion, KindHostSnapshot)
	}
	if snap.SwapTotalBytes == nil || *snap.SwapTotalBytes != 4294967296 {
		t.Fatalf("swap_total_bytes = %v, want 4294967296", snap.SwapTotalBytes)
	}

	// Round-trip through MarshalEnvelope must preserve envelope and decode strictly.
	out, err := MarshalEnvelope(&snap, KindHostSnapshot)
	if err != nil {
		t.Fatalf("MarshalEnvelope: %v", err)
	}
	var roundTrip HostSnapshot
	if err := DecodeEnvelopeStrict(out, KindHostSnapshot, &roundTrip); err != nil {
		t.Fatalf("round-trip DecodeEnvelopeStrict: %v", err)
	}
	if roundTrip.SchemaVersion != SchemaVersion || roundTrip.Kind != KindHostSnapshot {
		t.Fatalf("round-trip envelope = (%d, %q)", roundTrip.SchemaVersion, roundTrip.Kind)
	}

	// Verify status_v1.json and cached_probe_v1.json golden fixtures carry canonical envelope headers.
	for _, tc := range []struct {
		file string
		kind string
	}{
		{file: "status_v1.json", kind: KindForgeStatus},
		{file: "cached_probe_v1.json", kind: KindForgeProbeCache},
	} {
		b, err := os.ReadFile(filepath.Join("testdata", "contracts", tc.file))
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		var hdr Envelope
		if err := json.Unmarshal(b, &hdr); err != nil {
			t.Fatalf("json.Unmarshal(%s): %v", tc.file, err)
		}
		if hdr.SchemaVersion != SchemaVersion || hdr.Kind != tc.kind {
			t.Fatalf("%s envelope = (%d, %q), want (%d, %q)", tc.file, hdr.SchemaVersion, hdr.Kind, SchemaVersion, tc.kind)
		}
	}
}

func TestDecodeEnvelopeForwardCompatAndStrictHelper(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("accepts_unknown_additive_field_in_v1_envelope", func(t *testing.T) {
		raw := []byte(`{"schema_version":1,"kind":"host_snapshot","tier":"elevated","raw_tier":"elevated","reasons":["pressure_level=2 (elevated)"],"sampled_at_unix_ms":1797336000000,"future_additive_metric":{"nested":true},"extra_flag":123}`)
		var snap HostSnapshot
		if err := DecodeEnvelope(raw, KindHostSnapshot, &snap); err != nil {
			t.Fatalf("DecodeEnvelope(additive field) = %v, want nil", err)
		}
		if !snap.HasDaemonTier() || snap.Tier != TierElevated || snap.RawTier != TierElevated {
			t.Fatalf("decoded snapshot = %+v, want HasDaemonTier()==true and tier=elevated", snap)
		}

		// Strict helper still catches unknown fields for golden/contract tests.
		var strictSnap HostSnapshot
		if err := DecodeEnvelopeStrict(raw, KindHostSnapshot, &strictSnap); !errors.Is(err, ErrUnknownField) {
			t.Fatalf("DecodeEnvelopeStrict(additive field) = %v, want ErrUnknownField", err)
		}

		// ReadSnapshotFresh also accepts the forward-compatible v1 file with zero warnings.
		logs := captureSlog(t)
		p := filepath.Join(t.TempDir(), "state.json")
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		got, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if err != nil || !fresh {
			t.Fatalf("ReadSnapshotFresh(additive field) = (fresh=%v, err=%v), want fresh and nil err", fresh, err)
		}
		if !got.HasDaemonTier() || got.Tier != TierElevated {
			t.Fatalf("ReadSnapshotFresh tier = %q (HasDaemonTier=%v), want elevated", got.Tier, got.HasDaemonTier())
		}
		if logs.Len() != 0 {
			t.Fatalf("expected zero warning logs on forward-compatible v1 payload, got: %q", logs.String())
		}
	})

	t.Run("rejects_invalid_tier_with_unknown_field_present", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "state.json")
		raw := `{"schema_version":1,"kind":"host_snapshot","tier":"bogus","sampled_at_unix_ms":1797336000000,"future_additive_metric":1}`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if fresh || !errors.Is(err, ErrUnsupportedSchemaVersion) {
			t.Fatalf("ReadSnapshotFresh(invalid tier) = (fresh=%v, err=%v), want ErrUnsupportedSchemaVersion", fresh, err)
		}
	})

	t.Run("rejects_bad_version_and_wrong_kind_even_with_unknown_field", func(t *testing.T) {
		var snap HostSnapshot
		badVer := []byte(`{"schema_version":2,"kind":"host_snapshot","sampled_at_unix_ms":1797336000000,"future_field":1}`)
		if err := DecodeEnvelope(badVer, KindHostSnapshot, &snap); !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("DecodeEnvelope(v2 + unknown) = %v, want ErrUnsupportedVersion", err)
		}
		wrongKind := []byte(`{"schema_version":1,"kind":"forge_status","sampled_at_unix_ms":1797336000000,"future_field":1}`)
		if err := DecodeEnvelope(wrongKind, KindHostSnapshot, &snap); !errors.Is(err, ErrUnexpectedKind) {
			t.Fatalf("DecodeEnvelope(wrong kind + unknown) = %v, want ErrUnexpectedKind", err)
		}
	})
}

func TestEnvelopeVersionedStatusSupport(t *testing.T) {
	type dummyStatus struct {
		Envelope
		Tier string `json:"tier"`
	}

	// MarshalEnvelopeVersion stamps v1 by default and allows explicit v2.
	v1 := dummyStatus{Tier: "clear"}
	v1Bytes, err := MarshalEnvelopeVersion(&v1, KindForgeStatus, SchemaVersion, ForgeStatusSchemaVersionV2)
	if err != nil {
		t.Fatalf("MarshalEnvelopeVersion(default v1): %v", err)
	}
	if v1.SchemaVersion != SchemaVersion || v1.Kind != KindForgeStatus {
		t.Fatalf("v1 envelope = (%d, %q), want (1, %q)", v1.SchemaVersion, v1.Kind, KindForgeStatus)
	}

	v2 := dummyStatus{Envelope: Envelope{SchemaVersion: ForgeStatusSchemaVersionV2}, Tier: "elevated"}
	v2Bytes, err := MarshalEnvelopeVersion(&v2, KindForgeStatus, SchemaVersion, ForgeStatusSchemaVersionV2)
	if err != nil {
		t.Fatalf("MarshalEnvelopeVersion(v2): %v", err)
	}
	if v2.SchemaVersion != ForgeStatusSchemaVersionV2 || v2.Kind != KindForgeStatus {
		t.Fatalf("v2 envelope = (%d, %q), want (2, %q)", v2.SchemaVersion, v2.Kind, KindForgeStatus)
	}

	// v3 is rejected by PrepareEnvelopeVersion.
	v3 := dummyStatus{Envelope: Envelope{SchemaVersion: 3}, Tier: "clear"}
	if _, err := MarshalEnvelopeVersion(&v3, KindForgeStatus, SchemaVersion, ForgeStatusSchemaVersionV2); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("MarshalEnvelopeVersion(v3) = %v, want ErrUnsupportedVersion", err)
	}

	// DecodeEnvelopeVersions accepts both v1 and v2 (including additive fields),
	// and rejects v0, v3, and wrong kind.
	var gotV1, gotV2 dummyStatus
	if err := DecodeEnvelopeVersions(v1Bytes, KindForgeStatus, &gotV1, SchemaVersion, ForgeStatusSchemaVersionV2); err != nil {
		t.Fatalf("DecodeEnvelopeVersions(v1): %v", err)
	}
	if gotV1.SchemaVersion != SchemaVersion || gotV1.Tier != "clear" {
		t.Fatalf("gotV1 = %+v", gotV1)
	}
	if err := DecodeEnvelopeVersions(v2Bytes, KindForgeStatus, &gotV2, SchemaVersion, ForgeStatusSchemaVersionV2); err != nil {
		t.Fatalf("DecodeEnvelopeVersions(v2): %v", err)
	}
	if gotV2.SchemaVersion != ForgeStatusSchemaVersionV2 || gotV2.Tier != "elevated" {
		t.Fatalf("gotV2 = %+v", gotV2)
	}

	v2Additive := []byte(`{"schema_version":2,"kind":"forge_status","tier":"clear","future_v2_field":42}`)
	var gotAdditive dummyStatus
	if err := DecodeEnvelopeVersions(v2Additive, KindForgeStatus, &gotAdditive, SchemaVersion, ForgeStatusSchemaVersionV2); err != nil {
		t.Fatalf("DecodeEnvelopeVersions(v2 additive): %v", err)
	}
	if err := DecodeEnvelopeStrictVersions(v2Additive, KindForgeStatus, &gotAdditive, SchemaVersion, ForgeStatusSchemaVersionV2); !errors.Is(err, ErrUnknownField) {
		t.Fatalf("DecodeEnvelopeStrictVersions(v2 additive) = %v, want ErrUnknownField", err)
	}

	for name, raw := range map[string]struct {
		body    string
		wantErr error
	}{
		"missing_version": {`{"kind":"forge_status","tier":"clear"}`, ErrUnsupportedVersion},
		"v3":              {`{"schema_version":3,"kind":"forge_status","tier":"clear"}`, ErrUnsupportedVersion},
		"wrong_kind":      {`{"schema_version":2,"kind":"host_snapshot","tier":"clear"}`, ErrUnexpectedKind},
	} {
		var dst dummyStatus
		if err := DecodeEnvelopeVersions([]byte(raw.body), KindForgeStatus, &dst, SchemaVersion, ForgeStatusSchemaVersionV2); !errors.Is(err, raw.wantErr) {
			t.Fatalf("%s: DecodeEnvelopeVersions = %v, want %v", name, err, raw.wantErr)
		}
	}
}

func TestEnvelopeRejectsUnknownFieldsAndBadVersionLoudly(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	t.Run("strict_decoder_rejects_unknown_field", func(t *testing.T) {
		raw := []byte(`{"schema_version":1,"kind":"host_snapshot","sampled_at_unix_ms":1797336000000,"unexpected_field":123}`)
		var snap HostSnapshot
		if err := DecodeEnvelopeStrict(raw, KindHostSnapshot, &snap); !errors.Is(err, ErrUnknownField) {
			t.Fatalf("DecodeEnvelopeStrict(unknown field) = %v, want ErrUnknownField", err)
		}
	})

	t.Run("missing_schema_version", func(t *testing.T) {
		logs := captureSlog(t)
		p := filepath.Join(t.TempDir(), "state.json")
		raw := `{"kind":"host_snapshot","sampled_at_unix_ms":1797336000000}`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if fresh || !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("ReadSnapshotFresh(missing version) = (fresh=%v, err=%v), want ErrUnsupportedVersion", fresh, err)
		}
		if !strings.Contains(logs.String(), "unsupported schema_version") {
			t.Fatalf("expected loud log entry for missing version, got: %q", logs.String())
		}
	})

	t.Run("unsupported_schema_version", func(t *testing.T) {
		logs := captureSlog(t)
		p := filepath.Join(t.TempDir(), "state.json")
		raw := `{"schema_version":99,"kind":"host_snapshot","sampled_at_unix_ms":1797336000000}`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if fresh || !errors.Is(err, ErrUnsupportedVersion) {
			t.Fatalf("ReadSnapshotFresh(v99) = (fresh=%v, err=%v), want ErrUnsupportedVersion", fresh, err)
		}
		if !strings.Contains(logs.String(), "unsupported schema_version") {
			t.Fatalf("expected loud log entry for unsupported version, got: %q", logs.String())
		}
	})

	t.Run("wrong_kind", func(t *testing.T) {
		logs := captureSlog(t)
		p := filepath.Join(t.TempDir(), "state.json")
		raw := `{"schema_version":1,"kind":"forge_status","sampled_at_unix_ms":1797336000000}`
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if fresh || !errors.Is(err, ErrUnexpectedKind) {
			t.Fatalf("ReadSnapshotFresh(wrong kind) = (fresh=%v, err=%v), want ErrUnexpectedKind", fresh, err)
		}
		if !strings.Contains(logs.String(), "unexpected envelope kind") {
			t.Fatalf("expected loud log entry for wrong kind, got: %q", logs.String())
		}
	})
}

func TestReadSnapshotFreshRejectsFutureTimestampAndUntrustedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix owner/mode checks")
	}
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("future_timestamp_rejected", func(t *testing.T) {
		logs := captureSlog(t)
		p := filepath.Join(t.TempDir(), "state.json")
		snap := calmSnap(now.Add(time.Minute))
		if err := WriteSnapshotAtomic(p, snap); err != nil {
			t.Fatalf("WriteSnapshotAtomic: %v", err)
		}
		_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if fresh || !errors.Is(err, ErrFutureTimestamp) {
			t.Fatalf("ReadSnapshotFresh(future) = (fresh=%v, err=%v), want ErrFutureTimestamp", fresh, err)
		}
		if !strings.Contains(logs.String(), "future") {
			t.Fatalf("expected loud log entry for future timestamp, got: %q", logs.String())
		}
	})

	t.Run("group_and_world_writable_rejected", func(t *testing.T) {
		for _, mode := range []os.FileMode{0o620, 0o602, 0o666} {
			logs := captureSlog(t)
			p := filepath.Join(t.TempDir(), "state.json")
			if err := WriteSnapshotAtomic(p, calmSnap(now)); err != nil {
				t.Fatalf("WriteSnapshotAtomic: %v", err)
			}
			if err := os.Chmod(p, mode); err != nil {
				t.Fatal(err)
			}
			_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
			if fresh || !errors.Is(err, ErrUntrustedFile) {
				t.Fatalf("mode %04o: ReadSnapshotFresh = (fresh=%v, err=%v), want ErrUntrustedFile", mode, fresh, err)
			}
			if !strings.Contains(logs.String(), "writable") {
				t.Fatalf("mode %04o: expected loud log entry, got: %q", mode, logs.String())
			}
		}
	})

	t.Run("foreign_owner_rejected", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "state.json")
		if err := WriteSnapshotAtomic(p, calmSnap(now)); err != nil {
			t.Fatalf("WriteSnapshotAtomic: %v", err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateTrustedFileInfo(fi, os.Geteuid()+1); !errors.Is(err, ErrUntrustedFile) {
			t.Fatalf("ValidateTrustedFileInfo(foreign uid) = %v, want ErrUntrustedFile", err)
		}
	})

	t.Run("local_state_file_rejects_small_forward_skew", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "state.json")
		if err := WriteSnapshotAtomic(p, calmSnap(now.Add(time.Millisecond))); err != nil {
			t.Fatalf("WriteSnapshotAtomic: %v", err)
		}
		_, fresh, err := ReadSnapshotFresh(p, now, DefaultMaxAge)
		if fresh || !errors.Is(err, ErrFutureTimestamp) {
			t.Fatalf("ReadSnapshotFresh(+1ms) = (fresh=%v, err=%v), want ErrFutureTimestamp", fresh, err)
		}
	})
}

func TestCheckRemoteTimestamp(t *testing.T) {
	if MaxCrossHostClockSkew != 5*time.Second {
		t.Fatalf("MaxCrossHostClockSkew = %s, want 5s", MaxCrossHostClockSkew)
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name    string
		ts      time.Time
		wantErr bool
	}{
		{name: "zero_timestamp_ignored", ts: time.Time{}, wantErr: false},
		{name: "past_1s_accepted", ts: now.Add(-time.Second), wantErr: false},
		{name: "0s_skew_accepted", ts: now, wantErr: false},
		{name: "900ms_skew_accepted", ts: now.Add(900 * time.Millisecond), wantErr: false},
		{name: "5s_skew_accepted", ts: now.Add(MaxCrossHostClockSkew), wantErr: false},
		{name: "5s_plus_1ns_skew_rejected", ts: now.Add(MaxCrossHostClockSkew + time.Nanosecond), wantErr: true},
		{name: "6s_skew_rejected", ts: now.Add(6 * time.Second), wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckRemoteTimestamp(tc.ts, now)
			if tc.wantErr {
				if !errors.Is(err, ErrFutureTimestamp) {
					t.Fatalf("CheckRemoteTimestamp(%s, %s) = %v, want wrapped ErrFutureTimestamp", tc.ts, now, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckRemoteTimestamp(%s, %s) = %v, want nil", tc.ts, now, err)
			}
		})
	}
}
