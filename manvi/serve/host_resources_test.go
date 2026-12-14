package serve

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
)

type countingEvidenceStore struct {
	mu      sync.Mutex
	rows    []store.EvidenceRow
	nextID  int64
	appends atomic.Int64
}

func (c *countingEvidenceStore) EvidenceAppend(_ context.Context, kind, taskID, _, _ string, data json.RawMessage) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	c.appends.Add(1)
	c.rows = append(c.rows, store.EvidenceRow{
		ID:       c.nextID,
		Type:     kind,
		TaskID:   taskID,
		DataJSON: append(json.RawMessage(nil), data...),
	})
	return c.nextID, nil
}

func (c *countingEvidenceStore) EvidenceList(_ context.Context, taskID string) ([]store.EvidenceRow, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []store.EvidenceRow
	for _, r := range c.rows {
		if r.TaskID == taskID {
			out = append(out, r)
		}
	}
	return out, false, nil
}

func calmSample() HostResourceSample {
	return HostResourceSample{
		CPUPercent:         25,
		MemoryUsedPercent:  40,
		MemoryAvailableMiB: 8192,
		MemoryTotalMiB:     16384,
		SwapUsedPercent:    5,
		DiskFreeMiB:        32768,
		DiskTotalMiB:       65536,
		DiskUsedPercent:    50,
		NumCPU:             8,
	}
}

func elevatedSample() HostResourceSample {
	return HostResourceSample{
		CPUPercent:         82,
		MemoryUsedPercent:  81,
		MemoryAvailableMiB: 2048,
		MemoryTotalMiB:     16384,
		SwapUsedPercent:    55,
		DiskFreeMiB:        3072,
		DiskTotalMiB:       65536,
		DiskUsedPercent:    88,
		NumCPU:             8,
	}
}

func severeSample() HostResourceSample {
	return HostResourceSample{
		CPUPercent:         96,
		MemoryUsedPercent:  94,
		MemoryAvailableMiB: 512,
		MemoryTotalMiB:     16384,
		SwapUsedPercent:    90,
		DiskFreeMiB:        512,
		DiskTotalMiB:       65536,
		DiskUsedPercent:    97,
		NumCPU:             8,
	}
}

func TestHostResourceGovernorHysteresisAndWriteThrottling(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	curSample := calmSample()
	evStore := &countingEvidenceStore{}

	gov, err := NewHostResourceGovernorWithStore(context.Background(), evStore, HostResourceConfig{
		HostID:          "host-a",
		PersistInterval: 30 * time.Second,
		EscalateSamples: 2,
		CalmSamples:     3,
		Now:             func() time.Time { return now },
		Sampler:         func(context.Context) (HostResourceSample, error) { return curSample, nil },
	})
	if err != nil {
		t.Fatalf("NewHostResourceGovernorWithStore: %v", err)
	}

	// First calm sample persists initial state.
	if _, err := gov.SampleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := evStore.appends.Load(); got != 1 {
		t.Fatalf("expected 1 persist after initial sample, got %d", got)
	}

	// Subsequent calm samples within PersistInterval must NOT write to SQLite.
	for range 5 {
		now = now.Add(5 * time.Second)
		if _, err := gov.SampleOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := evStore.appends.Load(); got != 1 {
		t.Fatalf("expected throttled writes (still 1) within PersistInterval, got %d", got)
	}

	// Single elevated spike must NOT escalate (hysteresis EscalateSamples=2).
	curSample = elevatedSample()
	now = now.Add(2 * time.Second)
	snap, err := gov.SampleOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Tier != string(HostTierCalm) {
		t.Fatalf("single elevated spike should remain calm, got %q", snap.Tier)
	}

	// Second consecutive elevated sample escalates immediately and persists.
	now = now.Add(2 * time.Second)
	snap, err = gov.SampleOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Tier != string(HostTierElevated) {
		t.Fatalf("expected elevated tier after 2 samples, got %q", snap.Tier)
	}
	if snap.EffectiveConcurrencyLimit != 1 {
		t.Fatalf("expected effective_concurrency_limit=1 under elevated, got %d", snap.EffectiveConcurrencyLimit)
	}
	if got := evStore.appends.Load(); got != 2 {
		t.Fatalf("expected persist on tier transition (count=2), got %d", got)
	}

	// Escalate to severe (2 consecutive severe samples).
	curSample = severeSample()
	now = now.Add(2 * time.Second)
	_, _ = gov.SampleOnce(context.Background())
	now = now.Add(2 * time.Second)
	snap, err = gov.SampleOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Tier != string(HostTierSevere) || !snap.PauseNewLeases || snap.EffectiveConcurrencyLimit != 0 {
		t.Fatalf("expected severe paused state, got %+v", snap)
	}
	if got := evStore.appends.Load(); got != 3 {
		t.Fatalf("expected persist on severe transition (count=3), got %d", got)
	}

	// De-escalation requires CalmSamples=3 consecutive calm samples.
	curSample = calmSample()
	for i := range 2 {
		now = now.Add(2 * time.Second)
		snap, _ = gov.SampleOnce(context.Background())
		if snap.Tier != string(HostTierSevere) {
			t.Fatalf("calm sample %d should not clear severe yet, got %q", i+1, snap.Tier)
		}
	}
	now = now.Add(2 * time.Second)
	snap, _ = gov.SampleOnce(context.Background())
	if snap.Tier != string(HostTierCalm) || snap.EffectiveConcurrencyLimit != DefaultWorkQueueConcurrencyLimit {
		t.Fatalf("expected calm tier after 3 calm samples, got %+v", snap)
	}
}

func TestHostResourceGovernorMultiHostWorkQueueAdmission(t *testing.T) {
	gov := NewHostResourceGovernor(HostResourceConfig{
		HostID:               "host-primary",
		BaseConcurrencyLimit: 4,
	})
	// Under calm, up to 4 active work_queue leases are admitted.
	if err := gov.CheckQueueAdmission(3); err != nil {
		t.Fatalf("calm should admit 4th lease, got %v", err)
	}
	if err := gov.CheckQueueAdmission(4); err == nil || err.Code != ErrHostResourcePressure {
		t.Fatalf("calm should refuse 5th lease, got %v", err)
	}

	// Remote host enters elevated pressure -> fleet throttles to 1.
	if err := gov.RecordRemoteSnapshot(context.Background(), HostResourceSnapshot{
		HostID:                    "host-worker-2",
		Tier:                      string(HostTierElevated),
		EffectiveConcurrencyLimit: 1,
		Sample:                    elevatedSample(),
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := gov.CheckQueueAdmission(0); err != nil {
		t.Fatalf("elevated should allow 1st lease, got %v", err)
	}
	if err := gov.CheckQueueAdmission(1); err == nil || err.Code != ErrHostResourcePressure {
		t.Fatalf("elevated should refuse 2nd lease across hosts, got %v", err)
	}

	// Remote host enters severe pressure -> fleet pauses all new leases.
	if err := gov.RecordRemoteSnapshot(context.Background(), HostResourceSnapshot{
		HostID:                    "host-worker-2",
		Tier:                      string(HostTierSevere),
		EffectiveConcurrencyLimit: 0,
		PauseNewLeases:            true,
		Sample:                    severeSample(),
	}, false); err != nil {
		t.Fatal(err)
	}
	if err := gov.CheckQueueAdmission(0); err == nil || err.Code != ErrHostResourcePressure {
		t.Fatalf("severe should pause all new leases, got %v", err)
	}
}

func TestManagedRunnerHydratesResourceStateAcrossRestarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "profile.sqlite")
	client1 := storeguard.NewClient(t, testsupport.DCStore(t), dbPath)
	t.Cleanup(client1.Close)

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	sample := severeSample()
	gov1, err := NewHostResourceGovernorWithStore(context.Background(), client1, HostResourceConfig{
		HostID:          "restart-host",
		EscalateSamples: 1,
		CalmSamples:     2,
		Now:             func() time.Time { return now },
		Sampler:         func(context.Context) (HostResourceSample, error) { return sample, nil },
	})
	if err != nil {
		t.Fatalf("gov1: %v", err)
	}
	if _, err := gov1.SampleOnce(context.Background()); err != nil {
		t.Fatalf("gov1.SampleOnce: %v", err)
	}

	// Simulate sidecar restart: open a fresh dc-store client and NewManagedRunner.
	client2 := storeguard.NewClient(t, testsupport.DCStore(t), dbPath)
	t.Cleanup(client2.Close)

	runner2, err := NewManagedRunner(client2, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("should not launch while severe")
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatalf("NewManagedRunner after restart: %v", err)
	}
	t.Cleanup(func() { _ = runner2.Close() })

	status := runner2.ResourceGovernor().Status("")
	if !status.HydratedFromStore {
		t.Fatal("expected HydratedFromStore=true after restart")
	}
	if status.Tier != string(HostTierSevere) || !status.PauseNewLeases {
		t.Fatalf("restarted runner did not preserve severe throttle state: %+v", status)
	}

	// Admission gate in ManagedRunner.Prepare must refuse immediately after restart.
	_, prepErr := runner2.Prepare(context.Background(), json.RawMessage(`{"id":"run-1","request_id":"req-1","expected_revision":1}`))
	if prepErr == nil {
		t.Fatal("expected Prepare to be refused under hydrated severe pressure")
	}
	var wireErr *Error
	if !errors.As(prepErr, &wireErr) || wireErr.Code != ErrHostResourcePressure {
		t.Fatalf("expected E_HOST_RESOURCE_PRESSURE, got %v", prepErr)
	}

	// Fresh calm samples on the same host clear the hydrated severe tier.
	calm := calmSample()
	gov2, err := NewHostResourceGovernorWithStore(context.Background(), client2, HostResourceConfig{
		HostID:          "restart-host",
		EscalateSamples: 1,
		CalmSamples:     2,
		Now:             func() time.Time { return now },
		Sampler:         func(context.Context) (HostResourceSample, error) { return calm, nil },
	})
	if err != nil {
		t.Fatalf("gov2: %v", err)
	}
	if st := gov2.Status(""); st.Tier != string(HostTierSevere) {
		t.Fatalf("expected severe before calm samples, got %q", st.Tier)
	}
	now = now.Add(5 * time.Second)
	_, _ = gov2.SampleOnce(context.Background())
	if st := gov2.Status(""); st.Tier != string(HostTierSevere) {
		t.Fatalf("single calm sample must not clear severe (CalmSamples=2), got %q", st.Tier)
	}
	now = now.Add(5 * time.Second)
	_, _ = gov2.SampleOnce(context.Background())
	if st := gov2.Status(""); st.Tier != string(HostTierCalm) {
		t.Fatalf("two calm samples should clear severe to calm, got %q", st.Tier)
	}
}

func TestHostResourcesWireOpsAndHelloCapabilityAndMaviTelemetry(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	t.Cleanup(client.Close)

	sess := newScriptedSupervisorSession(4242,
		codingagent.Event{Status: "running", Text: "working"},
	)
	sess.blockOnEnd = true
	runner, err := NewManagedRunner(client, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return sess, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })

	// Configure a deterministic elevated governor.
	cgroupYes := true
	gov := NewHostResourceGovernor(HostResourceConfig{
		HostID:          "test-host",
		EscalateSamples: 1,
		GOOS:            "linux",
		CgroupAvailable: &cgroupYes,
		Sampler:         func(context.Context) (HostResourceSample, error) { return elevatedSample(), nil },
	})
	if _, err := gov.SampleOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	runner.SetResourceGovernor(gov)

	// 1. Verify hello advertises host_resource_governor and inline op limits.
	resps := roundTrip(t, Options{
		Modules: []Module{WorkbenchModule{Client: client, Managed: runner}},
	},
		Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
		Request{ID: "s1", Op: OpHostResourcesStatus, Params: json.RawMessage(`{}`)},
		Request{ID: "d1", Op: OpHostResourcesDirectives, Params: json.RawMessage(`{}`)},
		Request{ID: "bad1", Op: OpHostResourcesStatus, Params: json.RawMessage(`{"unknown_field":true}`)},
	)
	if !resps[0].OK {
		t.Fatalf("hello failed: %+v", resps[0].Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resps[0].Result, &hello); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(hello.ManagedCapabilities, "host_resource_governor") {
		t.Fatalf("expected host_resource_governor in hello.ManagedCapabilities=%v", hello.ManagedCapabilities)
	}
	for _, op := range []string{OpHostResourcesStatus, OpHostResourcesDirectives} {
		if !slices.Contains(hello.Ops, op) {
			t.Fatalf("expected %q in hello.Ops", op)
		}
		if lim, ok := hello.OpLimits[op]; !ok || lim.Lane != "inline" {
			t.Fatalf("expected %q on inline lane, got %+v", op, lim)
		}
	}

	// 2. Verify host.resources.status response.
	if !resps[1].OK {
		t.Fatalf("host.resources.status failed: %+v", resps[1].Error)
	}
	var statusRes HostResourcesStatusResult
	if err := json.Unmarshal(resps[1].Result, &statusRes); err != nil {
		t.Fatal(err)
	}
	if statusRes.Tier != string(HostTierElevated) || statusRes.EffectiveConcurrencyLimit != 1 {
		t.Fatalf("unexpected status result: %+v", statusRes)
	}
	if statusRes.Limits.DiskScratchMiB <= 0 || statusRes.Limits.MemoryMiB <= 0 || statusRes.Limits.CPUs <= 0 || statusRes.Limits.PidsLimit <= 0 {
		t.Fatalf("expected all four dynamic limits populated, got %+v", statusRes.Limits)
	}
	if statusRes.EffectiveIsolation.Limits != statusRes.Limits {
		t.Fatalf("EffectiveIsolation.Limits mismatch: %+v vs %+v", statusRes.EffectiveIsolation.Limits, statusRes.Limits)
	}

	// 3. Verify host.resources.directives response.
	if !resps[2].OK {
		t.Fatalf("host.resources.directives failed: %+v", resps[2].Error)
	}
	var dirRes HostResourcesDirectivesResult
	if err := json.Unmarshal(resps[2].Result, &dirRes); err != nil {
		t.Fatal(err)
	}
	if dirRes.Tier != string(HostTierElevated) || len(dirRes.Directives) == 0 {
		t.Fatalf("expected active directives under elevated tier, got %+v", dirRes)
	}

	// 4. Verify unknown request fields are rejected.
	if resps[3].OK {
		t.Fatal("expected unknown field on host.resources.status to be rejected")
	}

	// 5. Verify Mavi session poll surfaces SupervisorTelemetry with host tier,
	// active directives, and effective sandbox caps.
	startParams, _ := json.Marshal(MaviStartParams{
		SessionID: "mavi-gov-1",
		Provider:  "codex",
		Cwd:       t.TempDir(),
		Mode:      "workspace-write",
	})
	if _, serr := runner.MaviStart(context.Background(), startParams); serr != nil {
		t.Fatalf("MaviStart: %v", serr)
	}
	pollRes, perr := runner.MaviPoll(context.Background(), json.RawMessage(`{"session_id":"mavi-gov-1","wait_ms":50}`))
	if perr != nil {
		t.Fatalf("MaviPoll: %v", perr)
	}
	if pollRes.HostTier != string(HostTierElevated) {
		t.Fatalf("MaviPoll HostTier = %q, want elevated", pollRes.HostTier)
	}
	if len(pollRes.ActiveDirectives) == 0 {
		t.Fatal("expected active directives in MaviPollResult")
	}
	if pollRes.EffectiveIsolation == nil || pollRes.EffectiveIsolation.Limits.DiskScratchMiB <= 0 {
		t.Fatalf("expected effective_isolation with DiskScratchMiB in MaviPollResult, got %+v", pollRes.EffectiveIsolation)
	}

	// Second Mavi session must be refused under elevated tier (effective concurrency = 1).
	startParams2, _ := json.Marshal(MaviStartParams{
		SessionID: "mavi-gov-2",
		Provider:  "codex",
		Cwd:       t.TempDir(),
		Mode:      "workspace-write",
	})
	if _, serr := runner.MaviStart(context.Background(), startParams2); serr == nil || serr.Code != ErrHostResourcePressure {
		t.Fatalf("expected 2nd Mavi session refused with E_HOST_RESOURCE_PRESSURE under elevated tier, got %v", serr)
	}

	// 6. Verify managedJob.applyTelemetry propagates the same SupervisorTelemetry fields.
	sup := newSupervisedSession(sess, SupervisorConfig{
		RunID:    "run-telemetry-1",
		Governor: gov,
	})
	job := &managedJob{supervisor: sup}
	var contRes ManagedContinueResult
	job.applyTelemetry(&contRes)
	if contRes.HostTier != string(HostTierElevated) || len(contRes.ActiveDirectives) == 0 || contRes.EffectiveIsolation == nil {
		t.Fatalf("ManagedContinueResult missing host resource telemetry: %+v", contRes)
	}
	if contRes.EffectiveIsolation.Limits != statusRes.Limits {
		t.Fatalf("ManagedContinueResult EffectiveIsolation.Limits = %+v, want %+v", contRes.EffectiveIsolation.Limits, statusRes.Limits)
	}
	if contRes.EffectiveIsolation.Degraded() {
		t.Fatalf("Linux cgroup-enabled session should not be degraded, got %q", contRes.EffectiveIsolation.DegradedReason)
	}
	// Verify macOS governor reports DegradedReason honestly in telemetry.
	macGov := NewHostResourceGovernor(HostResourceConfig{
		HostID: "mac-host",
		GOOS:   "darwin",
	})
	macSup := newSupervisedSession(sess, SupervisorConfig{
		RunID:    "run-mac-1",
		Governor: macGov,
	})
	macSnap := macSup.Snapshot()
	if macSnap.EffectiveIsolation == nil || !macSnap.EffectiveIsolation.Degraded() || macSnap.EffectiveIsolation.DegradedReason != sandbox.DegradedReasonMacOSNoCgroups {
		t.Fatalf("expected macOS telemetry to report DegradedReason honestly, got %+v", macSnap.EffectiveIsolation)
	}
}
