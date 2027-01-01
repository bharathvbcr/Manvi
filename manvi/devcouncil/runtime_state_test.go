package devcouncil

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gate"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestDevCouncilRuntimeStateTool(t *testing.T) {
	t.Run("registered as read-only core tool and fails closed when unconfigured", func(t *testing.T) {
		root := t.TempDir()
		reg, err := New(Deps{Root: root, Store: storeguard.NewClient(t, "dcstore", root), Gate: &gate.Gate{}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		var found *tools.Tool
		for _, tl := range reg.Tools() {
			if tl.Schema.Name == "devcouncil_runtime_state" {
				cp := tl
				found = &cp
				break
			}
		}
		if found == nil {
			t.Fatal("devcouncil_runtime_state is not registered in Registry.Tools()")
		}
		if !found.ReadOnly {
			t.Fatal("devcouncil_runtime_state must be ReadOnly: true")
		}
		if found.Extended {
			t.Fatal("devcouncil_runtime_state must be available in the core profile (Extended: false)")
		}
		if found.Group != tools.GroupCore {
			t.Fatalf("devcouncil_runtime_state group = %q, want %q", found.Group, tools.GroupCore)
		}

		pipe := tools.NewRegistry(bus.New())
		if err := reg.Register(pipe); err != nil {
			t.Fatalf("Register: %v", err)
		}
		res := pipe.Run(t.Context(), tools.Call{
			ID:        llm.CallID("rs-unconfigured"),
			Name:      "devcouncil_runtime_state",
			Arguments: json.RawMessage(`{}`),
		})
		if !res.IsError || !strings.Contains(res.Text, "not configured") {
			t.Fatalf("unconfigured runtime state = %+v, want fail-closed error", res)
		}
	})

	t.Run("fails closed when provider returns error", func(t *testing.T) {
		root := t.TempDir()
		reg, err := New(Deps{
			Root:  root,
			Store: storeguard.NewClient(t, "dcstore", root),
			Gate:  &gate.Gate{},
			RuntimeState: func(context.Context) (RuntimeStateSnapshot, error) {
				return RuntimeStateSnapshot{}, errors.New("steward offline")
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		pipe := tools.NewRegistry(bus.New())
		if err := reg.Register(pipe); err != nil {
			t.Fatalf("Register: %v", err)
		}
		res := pipe.Run(t.Context(), tools.Call{
			ID:        llm.CallID("rs-err"),
			Name:      "devcouncil_runtime_state",
			Arguments: json.RawMessage(`{}`),
		})
		if !res.IsError || !strings.Contains(res.Text, "steward offline") {
			t.Fatalf("provider error runtime state = %+v, want error", res)
		}
	})

	t.Run("returns structured runtime snapshot when configured", func(t *testing.T) {
		load1 := 3.25
		memAvail := 4096.0
		root := t.TempDir()
		reg, err := New(Deps{
			Root:  root,
			Store: storeguard.NewClient(t, "dcstore", root),
			Gate:  &gate.Gate{},
			RuntimeState: func(context.Context) (RuntimeStateSnapshot, error) {
				return RuntimeStateSnapshot{
					HostResources: RuntimeHostPressure{
						Active:                 true,
						Tier:                   "elevated",
						Load1:                  &load1,
						CPUs:                   8,
						MemAvailMiB:            &memAvail,
						RecommendedMaxParallel: 2,
						Directives:             []string{"throttle_concurrency"},
					},
					Forge: RuntimeForgeState{
						Enabled:      true,
						Available:    true,
						Tier:         "clear",
						SlotsInForce: map[string]int{"heavy": 1, "light": 2},
						QueueDepth:   1,
						Running: RuntimeForgeRunning{
							Total:   2,
							CI:      1,
							Offload: 1,
							ByClass: map[string]int{"heavy": 1, "light": 1},
						},
					},
					Leases: RuntimeLeaseContention{
						Configured:  true,
						Available:   true,
						ActiveCount: 1,
						WaiterCount: 2,
						Contended:   true,
					},
					ActiveRuns: []RuntimeRunSummary{
						{ID: "run-1", Phase: "running", Provider: "codex", QueuedCount: 2, QueuedRequestIDs: []string{"q1", "q2"}},
					},
					BlockingPrompts: []RuntimeBlockingPrompt{
						{Source: "live", RunID: "run-1", ProtocolRequestID: "cb-1", Kind: "approval", Payload: "Allow write?"},
					},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		pipe := tools.NewRegistry(bus.New())
		if err := reg.Register(pipe); err != nil {
			t.Fatalf("Register: %v", err)
		}
		res := pipe.Run(t.Context(), tools.Call{
			ID:        llm.CallID("rs-ok"),
			Name:      "devcouncil_runtime_state",
			Arguments: json.RawMessage(`{}`),
		})
		if res.IsError {
			t.Fatalf("runtime state failed: %s", res.Text)
		}
		var snap RuntimeStateSnapshot
		if err := json.Unmarshal([]byte(res.Text), &snap); err != nil {
			t.Fatalf("unmarshal runtime state: %v (%s)", err, res.Text)
		}
		if snap.SchemaVersion != RuntimeStateSchemaVersion || snap.CapturedAtUnixMS == 0 {
			t.Fatalf("unexpected envelope: version=%d captured=%d", snap.SchemaVersion, snap.CapturedAtUnixMS)
		}
		if !snap.HostResources.Active || snap.HostResources.Tier != "elevated" || snap.HostResources.RecommendedMaxParallel != 2 {
			t.Fatalf("host_resources = %+v", snap.HostResources)
		}
		if !snap.Forge.Available || snap.Forge.QueueDepth != 1 || snap.Forge.Running.CI != 1 || snap.Forge.Running.Offload != 1 {
			t.Fatalf("forge = %+v", snap.Forge)
		}
		if !snap.Leases.Contended || snap.Leases.WaiterCount != 2 {
			t.Fatalf("leases = %+v", snap.Leases)
		}
		if len(snap.ActiveRuns) != 1 || len(snap.ActiveRuns[0].QueuedRequestIDs) != 2 {
			t.Fatalf("active_runs = %+v", snap.ActiveRuns)
		}
		if len(snap.BlockingPrompts) != 1 || snap.BlockingPrompts[0].Source != "live" {
			t.Fatalf("blocking_prompts = %+v", snap.BlockingPrompts)
		}
	})
}
