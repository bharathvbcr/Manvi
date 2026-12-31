package serve

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func TestServeStateUnifiedSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	forgeCachePayload, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"kind":           "forge_probe_cache",
		"fetched_at":     now.Add(-2 * time.Second),
		"status": map[string]any{
			"schema_version": 1,
			"kind":           "forge_status",
			"updated":        now.Add(-3 * time.Second),
			"tier":           "clear",
			"slots_in_force": map[string]int{"heavy": 1, "light": 2},
			"running": []map[string]any{
				{"id": "ci-1", "class": "heavy", "gha": true, "command": "SUPER_SECRET_CMD"},
				{"id": "off-1", "class": "light", "source": "offload", "account": "dev"},
			},
			"queue": []map[string]any{
				{"id": "q-1", "class": "heavy"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	forgeCachePath := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(forgeCachePath, forgeCachePayload, 0o600); err != nil {
		t.Fatal(err)
	}

	load1 := 6.0
	load1PerCPU := 1.5
	memAvail := 1500.0
	swapUsed := 1024.0
	diskFree := 40.0
	steward := NewHostResourceSteward(HostResourceConfig{
		SkipInitialSample: true,
		EnterSamples:      1,
		ExitSamples:       1,
		Sampler: func(context.Context) HostResourceSample {
			return HostResourceSample{
				Load1:           &load1,
				Load1PerCPU:     &load1PerCPU,
				CPUs:            4,
				MemAvailMiB:     &memAvail,
				SwapUsedMiB:     &swapUsed,
				DiskFreeGiB:     &diskFree,
				SampledAtUnixMS: now.UnixMilli(),
			}
		},
	})
	steward.SetForgeStatusSource(func() ForgeStatus {
		return ReadCachedForgeStatus(forgeCachePath, now, 30*time.Second)
	})
	for range MinHostResourceEnterSamples {
		steward.Tick(t.Context())
	}

	cont := newContinuation(4)
	cont.turns = 1
	cont.parked = false
	rc1 := &continueReceipt{digest: "d1", turn: 2, queued: true, done: make(chan struct{})}
	rc2 := &continueReceipt{digest: "d2", turn: 3, queued: true, done: make(chan struct{})}
	cont.receipts["req-1"] = rc1
	cont.receipts["req-2"] = rc2
	cont.queued = []*continueRequest{
		{id: "req-1", message: "first follow-up", fromQueue: true, receipt: rc1},
		{id: "req-2", message: "second follow-up", fromQueue: true, receipt: rc2},
	}

	oversizedPayload := strings.Repeat("A", maxServePromptPayloadBytes+200)
	ready := make(chan struct{})
	close(ready)
	job := &managedJob{
		id:           "run-live-1",
		owner:        "manvi-owner",
		session:      "sess-1",
		phase:        "running",
		activated:    true,
		providerName: "codex",
		ready:        ready,
		done:         make(chan struct{}),
		cont:         cont,
		callbacks: map[string]*managedCallback{
			"cb-approval": {
				request: codingagent.Request{
					ID:        "cb-approval",
					ThreadID:  "th-1",
					TurnID:    "turn-1",
					Kind:      "approval",
					Payload:   oversizedPayload,
					Digest:    "dig-1",
					ExpiresAt: now.Add(2 * time.Minute),
				},
				captured: store.DecisionRequest{ID: "dec-1"},
			},
			"cb-question": {
				request: codingagent.Request{
					ID:      "cb-question",
					Kind:    "question",
					Payload: "Choose target branch?",
					Questions: []codingagent.Question{
						{ID: "q1"},
					},
				},
				captured: store.DecisionRequest{ID: "dec-2"},
			},
			"cb-delivered": {
				request:   codingagent.Request{ID: "cb-delivered", Kind: "approval", Payload: "already answered"},
				delivered: true,
			},
			"cb-refused": {
				request: codingagent.Request{ID: "cb-refused", Kind: "approval", Payload: "already refused"},
				refused: true,
			},
		},
	}
	runner := &ManagedRunner{
		jobs:    map[string]*managedJob{"run-live-1": job},
		follows: map[string]*armedFollow{},
		now:     func() time.Time { return now },
	}
	runner.SetResourceSteward(steward)

	schedRunner := &ScheduleRunner{
		approvals: map[string]*parkedApproval{
			"appr-sched-1": {
				info: SessionApproval{
					ApprovalID: "appr-sched-1",
					ScheduleID: "sched-1",
					SessionID:  "sess-sched-1",
					Rule:       "policy.write.outside_scope",
					Reason:     "needs operator approval",
					ParkedAt:   now.Format(time.RFC3339),
				},
			},
		},
	}

	opts := hostOpts()
	opts.ResourceSteward = steward
	h := startSocketServer(t, SocketConfig{
		Options:   opts,
		Managed:   runner,
		Scheduler: schedRunner,
	})

	ctrl := h.dial()
	hello := socketResult[HelloResult](t, ctrl.call(OpHello, map[string]any{"protocol": ProtocolVersion, "host": "test"}))
	if got := hello.OpLimits[OpServeState]; got.Lane != "inline" {
		t.Fatalf("%s lane = %q, want inline", OpServeState, got.Lane)
	}

	stateResp := ctrl.call(OpServeState, nil)
	if !stateResp.OK {
		t.Fatalf("serve.state failed: %+v", stateResp.Error)
	}
	if strings.Contains(string(stateResp.Result), "SUPER_SECRET_CMD") {
		t.Fatalf("serve.state leaked running Forge command: %s", string(stateResp.Result))
	}
	state := socketResult[ServeStateResult](t, stateResp)

	if state.SchemaVersion != ServeStateSchemaVersion {
		t.Fatalf("schema_version = %d, want %d", state.SchemaVersion, ServeStateSchemaVersion)
	}
	if state.Protocol != ProtocolVersion || !state.Controller {
		t.Fatalf("unexpected control header: protocol=%d controller=%v", state.Protocol, state.Controller)
	}
	if !state.HostResources.Active || state.HostResources.Tier != ResourceTierElevated {
		t.Fatalf("host_resources = %+v, want active elevated", state.HostResources)
	}
	if !state.Forge.Enabled || !state.Forge.Available || state.Forge.Tier != "clear" {
		t.Fatalf("forge = %+v, want enabled clear available", state.Forge)
	}
	if state.Forge.SlotsInForce["heavy"] != 1 || state.Forge.SlotsInForce["light"] != 2 || state.Forge.QueueDepth != 1 {
		t.Fatalf("forge slots/queue = %+v, want heavy=1 light=2 queue=1", state.Forge)
	}
	if state.Forge.Running.Total != 2 || state.Forge.Running.CI != 1 || state.Forge.Running.Offload != 1 {
		t.Fatalf("forge running = %+v, want total=2 ci=1 offload=1", state.Forge.Running)
	}
	if len(state.Jobs) != 1 || state.Jobs[0].ID != "run-live-1" || state.Jobs[0].Continue == nil {
		t.Fatalf("jobs = %+v, want run-live-1 with continue state", state.Jobs)
	}
	if gotIDs := state.Jobs[0].Continue.QueuedRequestIDs; len(gotIDs) != 2 || gotIDs[0] != "req-1" || gotIDs[1] != "req-2" {
		t.Fatalf("queued_request_ids = %v, want [req-1 req-2]", gotIDs)
	}
	if len(state.PendingApprovals) != 1 || state.PendingApprovals[0].ApprovalID != "appr-sched-1" {
		t.Fatalf("pending_approvals = %+v, want appr-sched-1", state.PendingApprovals)
	}
	if len(state.LivePrompts) != 2 {
		t.Fatalf("live_prompts = %+v, want 2 pending prompts (excluding delivered/refused)", state.LivePrompts)
	}
	if state.LivePrompts[0].ProtocolRequestID != "cb-approval" || !state.LivePrompts[0].PayloadTruncated || len(state.LivePrompts[0].Payload) > maxServePromptPayloadBytes {
		t.Fatalf("cb-approval prompt = %+v, want truncated <= %d bytes", state.LivePrompts[0], maxServePromptPayloadBytes)
	}
	if state.LivePrompts[1].ProtocolRequestID != "cb-question" || state.LivePrompts[1].QuestionCount != 1 || state.LivePrompts[1].PayloadTruncated {
		t.Fatalf("cb-question prompt = %+v, want 1 question and untruncated", state.LivePrompts[1])
	}

	// Waiting (non-controlling) client may also read serve.state without taking over.
	waiter := h.dial()
	waiterState := socketResult[ServeStateResult](t, waiter.call(OpServeState, nil))
	if waiterState.Controller {
		t.Fatalf("waiting client serve.state reported controller=true")
	}
	if len(waiterState.LivePrompts) != 2 || len(waiterState.PendingApprovals) != 1 {
		t.Fatalf("waiting client serve.state missing prompts: live=%d sched=%d", len(waiterState.LivePrompts), len(waiterState.PendingApprovals))
	}

	// Existing serve.status and host.resources.status remain intact.
	legacyStatus := socketResult[ServeStatusResult](t, ctrl.call(OpServeStatus, nil))
	if legacyStatus.Protocol != ProtocolVersion || len(legacyStatus.Jobs) != 1 {
		t.Fatalf("legacy serve.status regressed: %+v", legacyStatus)
	}
	legacyHost := socketResult[HostResourceStatusResult](t, ctrl.call(OpHostResourcesStatus, json.RawMessage(`{}`)))
	if !legacyHost.Active || legacyHost.Tier != ResourceTierElevated {
		t.Fatalf("legacy host.resources.status regressed: %+v", legacyHost)
	}
}
