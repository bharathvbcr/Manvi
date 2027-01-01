package hosttelemetry

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseForgeStatusGateEnvelopeValidation(t *testing.T) {
	t.Run("golden_status_v1", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "contracts", "status_v1.json"))
		if err != nil {
			t.Fatalf("read status_v1.json: %v", err)
		}
		gate, err := ParseForgeStatusGate(raw)
		if err != nil {
			t.Fatalf("ParseForgeStatusGate(status_v1.json): %v", err)
		}
		now := time.Date(2026, 12, 15, 12, 0, 5, 0, time.UTC)
		avail := EvaluateForgeAvailability(gate, ForgeAvailabilityOptions{Now: now})
		if !avail.Available || avail.Tier != "clear" {
			t.Fatalf("EvaluateForgeAvailability(status_v1.json) = %+v, want clear available", avail)
		}
	})

	t.Run("v2_forge_status_accepted", func(t *testing.T) {
		raw := []byte(`{"schema_version":2,"kind":"forge_status","updated":"2026-12-15T12:00:00Z","tier":"clear","rebalance_enabled":true,"slots_in_force":{"heavy":1},"class_priority_eta_sec":{"heavy":{"land":10,"adhoc":120}}}`)
		gate, err := ParseForgeStatusGate(raw)
		if err != nil {
			t.Fatalf("ParseForgeStatusGate(v2): %v", err)
		}
		if gate.SchemaVersion != ForgeStatusSchemaVersionV2 || gate.Kind != KindForgeStatus {
			t.Fatalf("envelope = (%d, %q), want (%d, %q)", gate.SchemaVersion, gate.Kind, ForgeStatusSchemaVersionV2, KindForgeStatus)
		}
		now := time.Date(2026, 12, 15, 12, 0, 5, 0, time.UTC)
		avail := EvaluateForgeAvailability(gate, ForgeAvailabilityOptions{Now: now})
		if !avail.Available || avail.Tier != "clear" {
			t.Fatalf("EvaluateForgeAvailability(v2) = %+v, want clear available", avail)
		}
	})

	t.Run("unsupported_version", func(t *testing.T) {
		for _, raw := range []string{
			`{"kind":"forge_status"}`,
			`{"schema_version":3,"kind":"forge_status"}`,
			`{"schema_version":99,"kind":"forge_status"}`,
		} {
			_, err := ParseForgeStatusGate([]byte(raw))
			if !errors.Is(err, ErrUnsupportedVersion) {
				t.Fatalf("ParseForgeStatusGate(%s) err=%v, want ErrUnsupportedVersion", raw, err)
			}
		}
	})

	t.Run("unexpected_kind", func(t *testing.T) {
		_, err := ParseForgeStatusGate([]byte(`{"schema_version":1,"kind":"host_snapshot"}`))
		if !errors.Is(err, ErrUnexpectedKind) {
			t.Fatalf("got err=%v, want ErrUnexpectedKind", err)
		}
	})
}

func TestEvaluateForgeAvailabilityContractFixtures(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 10, 0, time.UTC)

	tests := []struct {
		name          string
		jsonPayload   string
		opts          ForgeAvailabilityOptions
		wantAvailable bool
		wantStale     bool
		wantReasonSub string
		wantQueue     int
	}{
		{
			name: "healthy_clear_overall",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"queue": [],
				"leases": [{"id": "l1", "class": "heavy"}],
				"lease_waiting": [{"class": "heavy"}]
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, MaxQueue: 6},
			wantAvailable: true,
			wantReasonSub: "forge tier clear available",
			wantQueue:     1,
		},
		{
			name: "missing_updated",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"tier": "clear",
				"slots_in_force": {"heavy": 1}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "no updated timestamp",
		},
		{
			name: "future_updated_rejected_with_zero_skew",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:12Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "in the future",
		},
		{
			name: "future_updated_allowed_within_clock_skew",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:12Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, MaxClockSkew: 5 * time.Second},
			wantAvailable: true,
			wantReasonSub: "forge tier clear available",
		},
		{
			name: "stale_updated",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T11:59:30Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, MaxAge: 20 * time.Second},
			wantAvailable: false,
			wantStale:     true,
			wantReasonSub: "stale",
		},
		{
			name: "paused_with_reason",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"paused": true,
				"pause_reason": "operator maintenance"
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "forge scheduler paused: operator maintenance",
		},
		{
			name: "paused_without_reason",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"paused": true
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "forge scheduler paused",
		},
		{
			name: "draining_with_reason",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"draining": true,
				"drain_reason": "windows reboot"
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "forge scheduler is draining: windows reboot",
		},
		{
			name: "paused_precedes_draining_and_tier",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "severe",
				"draining": true,
				"paused": true,
				"slots_in_force": {"heavy": 0}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "paused",
		},
		{
			name: "severe_tier_with_reasons",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "severe",
				"reasons": ["cpu_temp_c=96"],
				"slots_in_force": {"heavy": 0, "light": 0}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "forge tier is severe (cpu_temp_c=96)",
		},
		{
			name: "gpu_tier_elevated_refuses_gpu_class",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"gpu_tier": "elevated",
				"gpu_reasons": ["gpu_temp_c=84"],
				"slots_in_force": {"heavy": 1, "gpu": 1}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "gpu"},
			wantAvailable: false,
			wantReasonSub: "forge gpu tier is elevated (gpu_temp_c=84)",
		},
		{
			name: "gpu_tier_elevated_allows_heavy_class",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"gpu_tier": "elevated",
				"slots_in_force": {"heavy": 1, "gpu": 0}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy"},
			wantAvailable: true,
			wantReasonSub: "1 heavy slot(s)",
		},
		{
			name: "missing_slots_in_force",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear"
			}`,
			opts:          ForgeAvailabilityOptions{Now: now},
			wantAvailable: false,
			wantReasonSub: "slots_in_force",
		},
		{
			name: "zero_class_slots",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "elevated",
				"slots_in_force": {"heavy": 1, "light": 0}
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "light"},
			wantAvailable: false,
			wantReasonSub: "0 light slots",
		},
		{
			name: "combined_queue_and_lease_waiting_saturates_at_maxQueue",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"queue": [{"id": "q1"}, {"id": "q2"}],
				"leases": [{"id": "l1", "class": "heavy"}],
				"lease_waiting": [{"class": "heavy"}, {"class": "heavy"}, {"class": "heavy"}, {"class": "heavy"}]
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, MaxQueue: 6},
			wantAvailable: false,
			wantReasonSub: "forge queue is full (6/6)",
			wantQueue:     6,
		},
		{
			name: "lease_waiting_alone_saturates_at_maxQueue",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"queue": [],
				"lease_waiting": [{"class": "heavy"}, {"class": "heavy"}, {"class": "heavy"}]
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy", MaxQueue: 3},
			wantAvailable: false,
			wantReasonSub: "forge queue is full (3/3)",
			wantQueue:     3,
		},
		{
			name: "short_eta_admits_a_long_queue",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"class_eta_sec": {"heavy": 40}, "queue": [{"id": "q1"}, {"id": "q2"}, {"id": "q3"}]
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy", MaxClassETA: 5 * time.Minute, MaxQueue: 2},
			wantAvailable: true,
			wantReasonSub: "1 heavy slot(s)",
		},
		{
			name: "long_eta_refuses_a_short_queue",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"class_eta_sec": {"heavy": 301}, "queue": []
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy", MaxClassETA: 5 * time.Minute, MaxQueue: 2},
			wantAvailable: false,
			wantReasonSub: "heavy queue ETA 301s exceeds limit 300s",
		},
		{
			name: "negative_eta_is_refused",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"class_eta_sec": {"heavy": -1}, "queue": []
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy", MaxClassETA: 5 * time.Minute, MaxQueue: 2},
			wantAvailable: false,
			wantReasonSub: "invalid heavy queue ETA",
		},
		{
			name: "eta_does_not_excuse_ci_lease_waiters",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"class_eta_sec": {"heavy": 0}, "lease_waiting": [{"class": "heavy"}, {"class": "heavy"}]
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy", MaxClassETA: 5 * time.Minute, MaxQueue: 2},
			wantAvailable: false,
			wantReasonSub: "forge queue is full (2/2)",
		},
		{
			name: "eta_of_another_class_leaves_the_queue_cap",
			jsonPayload: `{
				"schema_version": 1,
				"kind": "forge_status",
				"updated": "2026-12-15T12:00:08Z",
				"tier": "clear",
				"slots_in_force": {"heavy": 1, "light": 2},
				"class_eta_sec": {"light": 1}, "queue": [{"id": "q1"}, {"id": "q2"}, {"id": "q3"}]
			}`,
			opts:          ForgeAvailabilityOptions{Now: now, Class: "heavy", MaxClassETA: 5 * time.Minute, MaxQueue: 2},
			wantAvailable: false,
			wantReasonSub: "forge queue is full (3/2)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gate, err := ParseForgeStatusGate([]byte(tc.jsonPayload))
			if err != nil {
				t.Fatalf("ParseForgeStatusGate: %v", err)
			}
			got := EvaluateForgeAvailability(gate, tc.opts)
			if got.Available != tc.wantAvailable {
				t.Fatalf("Available = %v, want %v (got=%+v)", got.Available, tc.wantAvailable, got)
			}
			if got.Stale != tc.wantStale {
				t.Fatalf("Stale = %v, want %v (got=%+v)", got.Stale, tc.wantStale, got)
			}
			if tc.wantReasonSub != "" && !strings.Contains(got.Reason, tc.wantReasonSub) {
				t.Fatalf("Reason = %q, want substring %q", got.Reason, tc.wantReasonSub)
			}
			if tc.wantQueue > 0 && got.QueueDepth != tc.wantQueue {
				t.Fatalf("QueueDepth = %d, want %d", got.QueueDepth, tc.wantQueue)
			}
		})
	}
}
