package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

func TestExecPlacementJSONOmitempty(t *testing.T) {
	type envelope struct {
		Text          string         `json:"text"`
		ExecPlacement *ExecPlacement `json:"exec_placement,omitempty"`
	}
	plain := envelope{Text: "ok"}
	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatalf("marshal plain envelope: %v", err)
	}
	if strings.Contains(string(raw), "exec_placement") {
		t.Fatalf("plain envelope unexpectedly serialized exec_placement: %s", raw)
	}

	want := &ExecPlacement{
		Placement:   "split",
		RouteReason: "mixed compound command split into forge and local phases",
		ForgeJobID:  "20261230-101500-abc123",
		Phases: []ExecPhasePlacement{
			{
				Index:        1,
				PlannedRoute: "forge",
				ActualHost:   "forge",
				RouteReason:  "matched allowlisted heavy command: cargo test",
				ForgeJobID:   "20261230-101500-abc123",
				ExitCode:     0,
			},
			{
				Index:        2,
				PlannedRoute: "local",
				ActualHost:   "mac",
				Operator:     "&&",
				RouteReason:  "command is not on the heavy build/test allowlist",
				ExitCode:     0,
			},
		},
	}
	withPlacement := envelope{Text: "ok", ExecPlacement: want}
	raw, err = json.Marshal(withPlacement)
	if err != nil {
		t.Fatalf("marshal envelope with ExecPlacement: %v", err)
	}
	var decoded envelope
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	if !reflect.DeepEqual(decoded.ExecPlacement, want) {
		t.Fatalf("round-trip ExecPlacement mismatch:\ngot:  %+v\nwant: %+v", decoded.ExecPlacement, want)
	}
}

func TestExecPlacementCloneAndRegistryScrub(t *testing.T) {
	orig := &ExecPlacement{
		Placement:   "mac",
		RouteReason: "fallback secret-token-123",
		ForgeJobID:  "job-secret-token-123",
		Phases: []ExecPhasePlacement{
			{
				Index:          1,
				PlannedRoute:   "forge",
				ActualHost:     "mac",
				FallbackReason: "forge-route fallback secret-token-123",
				Error:          "err secret-token-123",
			},
		},
	}
	cloned := orig.Clone()
	if cloned == nil {
		t.Fatal("Clone lost the placement")
	}
	cloned.Phases[0].ActualHost = "forge"
	if orig.Phases[0].ActualHost != "mac" {
		t.Fatalf("Clone aliased Phases slice")
	}

	reg := NewRegistry(bus.New())
	reg.SetScrubber(func(s string) string {
		return strings.ReplaceAll(s, "secret-token-123", "[redacted]")
	})
	err := reg.Register(Tool{
		Schema: llm.ToolSchema{
			Name:        "fake_exec",
			Description: "fake",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(context.Context, Call) Result {
			return Result{
				Text:          "out secret-token-123",
				ExecPlacement: orig.Clone(),
			}
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	got := reg.Run(context.Background(), Call{ID: "c1", Name: "fake_exec", Arguments: json.RawMessage(`{}`)})
	if got.ExecPlacement == nil {
		t.Fatal("expected ExecPlacement on result")
	}
	for _, field := range []string{
		got.ExecPlacement.RouteReason,
		got.ExecPlacement.ForgeJobID,
		got.ExecPlacement.Phases[0].FallbackReason,
		got.ExecPlacement.Phases[0].Error,
	} {
		if strings.Contains(field, "secret-token-123") {
			t.Errorf("unscrubbed secret in ExecPlacement field: %q", field)
		}
		if !strings.Contains(field, "[redacted]") {
			t.Errorf("expected redacted marker in ExecPlacement field: %q", field)
		}
	}
}
