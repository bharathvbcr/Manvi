package devcouncil

import (
	"context"
	"encoding/json"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// RuntimeStateSchemaVersion is the version of RuntimeStateSnapshot returned by
// devcouncil_runtime_state.
const RuntimeStateSchemaVersion = 1

// RuntimeHostPressure summarizes local host resource pressure aligned with
// serve.state's host_resources snapshot.
type RuntimeHostPressure struct {
	Active                 bool     `json:"active"`
	Tier                   string   `json:"tier,omitempty"`
	RawTier                string   `json:"raw_tier,omitempty"`
	Cause                  string   `json:"cause,omitempty"`
	PressureLevel          *int     `json:"pressure_level,omitempty"`
	Load1                  *float64 `json:"load1,omitempty"`
	Load1PerCPU            *float64 `json:"load1_per_cpu,omitempty"`
	CPUs                   int      `json:"cpus,omitempty"`
	MemAvailMiB            *float64 `json:"mem_avail_mib,omitempty"`
	SwapUsedMiB            *float64 `json:"swap_used_mib,omitempty"`
	SwapUsedFrac           *float64 `json:"swap_used_frac,omitempty"`
	DiskFreeGiB            *float64 `json:"disk_free_gib,omitempty"`
	RecommendedMaxParallel int      `json:"recommended_max_parallel,omitempty"`
	Reasons                []string `json:"reasons,omitempty"`
	MissingSensors         []string `json:"missing_sensors,omitempty"`
	Directives             []string `json:"directives,omitempty"`
	SampledAtUnixMS        int64    `json:"sampled_at_unix_ms,omitempty"`
}

// RuntimeForgeRunning summarizes currently running Forge jobs by safe class and
// redacted CI-versus-offload counts.
type RuntimeForgeRunning struct {
	Total   int            `json:"total"`
	CI      int            `json:"ci"`
	Offload int            `json:"offload"`
	ByClass map[string]int `json:"by_class,omitempty"`
}

// RuntimeForgeState summarizes cached Forge capacity and occupancy without
// performing synchronous SSH or network I/O.
type RuntimeForgeState struct {
	Enabled        bool                `json:"enabled"`
	Available      bool                `json:"available"`
	Tier           string              `json:"tier,omitempty"`
	Reason         string              `json:"reason,omitempty"`
	FetchedAt      string              `json:"fetched_at,omitempty"`
	UpdatedAt      string              `json:"updated_at,omitempty"`
	StaleOrMissing bool                `json:"stale_or_missing,omitempty"`
	SchemaError    bool                `json:"schema_error,omitempty"`
	SlotsInForce   map[string]int      `json:"slots_in_force,omitempty"`
	QueueDepth     int                 `json:"queue_depth"`
	Running        RuntimeForgeRunning `json:"running"`
}

// RuntimeLeaseContention summarizes local build-slot or task lease contention.
type RuntimeLeaseContention struct {
	Configured  bool   `json:"configured"`
	Available   bool   `json:"available"`
	ActiveCount int    `json:"active_count"`
	WaiterCount int    `json:"waiter_count"`
	Contended   bool   `json:"contended"`
	Reason      string `json:"reason,omitempty"`
}

// RuntimeRunSummary summarizes an active managed run and its follow-up queue.
type RuntimeRunSummary struct {
	ID               string   `json:"id"`
	Phase            string   `json:"phase"`
	Provider         string   `json:"provider,omitempty"`
	QueuedCount      int      `json:"queued_count,omitempty"`
	QueuedRequestIDs []string `json:"queued_request_ids,omitempty"`
	QueuePaused      bool     `json:"queue_paused,omitempty"`
	PressureHeld     bool     `json:"pressure_held,omitempty"`
}

// RuntimeBlockingPrompt summarizes one scheduled approval or live interactive
// prompt currently awaiting a decision.
type RuntimeBlockingPrompt struct {
	Source            string `json:"source"`
	RunID             string `json:"run_id,omitempty"`
	SessionID         string `json:"session_id,omitempty"`
	ApprovalID        string `json:"approval_id,omitempty"`
	ProtocolRequestID string `json:"protocol_request_id,omitempty"`
	Kind              string `json:"kind,omitempty"`
	Rule              string `json:"rule,omitempty"`
	Reason            string `json:"reason,omitempty"`
	Payload           string `json:"payload,omitempty"`
	PayloadTruncated  bool   `json:"payload_truncated,omitempty"`
}

// RuntimeStateSnapshot is the unified read-only runtime state returned by
// devcouncil_runtime_state, aligned with serve.state.
type RuntimeStateSnapshot struct {
	SchemaVersion    int                     `json:"schema_version"`
	CapturedAtUnixMS int64                   `json:"captured_at_unix_ms,omitempty"`
	HostResources    RuntimeHostPressure     `json:"host_resources"`
	Forge            RuntimeForgeState       `json:"forge"`
	Leases           RuntimeLeaseContention  `json:"leases"`
	ActiveRuns       []RuntimeRunSummary     `json:"active_runs,omitempty"`
	BlockingPrompts  []RuntimeBlockingPrompt `json:"blocking_prompts,omitempty"`
}

func (r *Registry) runtimeState(ctx context.Context, call tools.Call) tools.Result {
	var args struct{}
	if err := decode(call, &args); err != nil {
		return tools.Errorf("invalid arguments: %v", err)
	}
	if r.deps.RuntimeState == nil {
		return tools.Errorf("runtime state provider is not configured")
	}
	snap, err := r.deps.RuntimeState(ctx)
	if err != nil {
		return tools.Errorf("runtime state unavailable: %v", err)
	}
	if snap.SchemaVersion == 0 {
		snap.SchemaVersion = RuntimeStateSchemaVersion
	}
	if snap.CapturedAtUnixMS == 0 {
		snap.CapturedAtUnixMS = time.Now().UTC().UnixMilli()
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return tools.Errorf("encode runtime state: %v", err)
	}
	return tools.Result{Text: string(b)}
}
