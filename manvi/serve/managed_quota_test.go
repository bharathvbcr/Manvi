package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
	"github.com/bharathvbcr/Manvi/manvi/internal/storeguard"
)

func prepareAndFinishManagedRun(t *testing.T, client *store.Client, runner *ManagedRunner, root, common, taskID, runID string) {
	t.Helper()
	prep := fmt.Sprintf(
		`{"id":%q,"request_id":%q,"expected_revision":0,"kind":"managed","task_id":%q,"source_revision":1,"repository_id":"r","repository_revision":1,"provider":"codex","permission_mode":"ask","cwd":%q,"git_dir":%q,"git_common_dir":%q,"head_oid":null}`,
		runID, "prep-"+runID, taskID, root, common, common,
	)
	enhancementCall(t, client, "runs.prepare", prep)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	prepared, err := runner.Prepare(ctx, managedPrepareInput(runID))
	if err != nil {
		t.Fatalf("Prepare(%s): %v", runID, err)
	}
	activateRaw, _ := json.Marshal(map[string]any{
		"id":            prepared.ID,
		"owner_id":      prepared.Owner,
		"session_id":    prepared.Session,
		"process_id":    prepared.PID,
		"process_start": "fixture-birth-" + runID,
	})
	if _, err := runner.Activate(ctx, activateRaw); err != nil {
		t.Fatalf("Activate(%s): %v", runID, err)
	}
	// Wait for the job to finish and release the checkout.
	runner.mu.Lock()
	job := runner.jobs[runID]
	runner.mu.Unlock()
	if job != nil {
		select {
		case <-job.done:
		case <-ctx.Done():
			t.Fatalf("run %s did not finish: %v", runID, ctx.Err())
		}
	}
}

func TestManagedRunnerPerTaskQuotaPersistsAcrossRestartsBeforeFactory(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	root := t.TempDir()
	common := fixtureGitDir(t, root)
	enhancementCall(t, client, "repositories.put", fmt.Sprintf(`{"id":"r","request_id":"r","expected_revision":0,"name":"Repo","identity_key":%q}`, "local:"+common))
	enhancementCall(t, client, "items.put", `{"id":"t","request_id":"t","expected_revision":0,"title":"Quota task","repository_ids":["r"],"primary_repository_id":"r"}`)

	var factoryCalls atomic.Int32
	factory := func(ctx context.Context, _ codingagent.Options) (ManagedSession, error) {
		factoryCalls.Add(1)
		return &managedTestSession{ctx: ctx, events: make(chan codingagent.Event, 8)}, nil
	}
	runner, err := NewManagedRunner(client, factory, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	runner.SetQuotas(2, 10)

	prepareAndFinishManagedRun(t, client, runner, root, common, "t", "run-1")
	prepareAndFinishManagedRun(t, client, runner, root, common, "t", "run-2")
	if factoryCalls.Load() != 2 {
		t.Fatalf("expected 2 factory calls, got %d", factoryCalls.Load())
	}

	// Simulate desktop/Manvi restart: create a brand-new ManagedRunner over the same store.
	var restartedFactoryCalls atomic.Int32
	restarted, err := NewManagedRunner(client, func(ctx context.Context, _ codingagent.Options) (ManagedSession, error) {
		restartedFactoryCalls.Add(1)
		return &managedTestSession{ctx: ctx, events: make(chan codingagent.Event, 8)}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	restarted.SetQuotas(2, 10)

	prep3 := fmt.Sprintf(
		`{"id":"run-3","request_id":"prep-run-3","expected_revision":0,"kind":"managed","task_id":"t","source_revision":1,"repository_id":"r","repository_revision":1,"provider":"codex","permission_mode":"ask","cwd":%q,"git_dir":%q,"git_common_dir":%q,"head_oid":null}`,
		root, common, common,
	)
	enhancementCall(t, client, "runs.prepare", prep3)

	_, err = restarted.Prepare(t.Context(), managedPrepareInput("run-3"))
	var refusal *store.WorkbenchError
	if !errors.As(err, &refusal) || refusal.Code != "quota_exceeded" {
		t.Fatalf("expected quota_exceeded on 3rd managed run after restart, got %v", err)
	}
	if restartedFactoryCalls.Load() != 0 {
		t.Fatalf("provider factory must not be called when quota is exceeded, got %d calls", restartedFactoryCalls.Load())
	}
}

func TestManagedRunnerDailyQuotaEnforcedBeforeFactory(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	root := t.TempDir()
	common := fixtureGitDir(t, root)
	enhancementCall(t, client, "repositories.put", fmt.Sprintf(`{"id":"r","request_id":"r","expected_revision":0,"name":"Repo","identity_key":%q}`, "local:"+common))
	enhancementCall(t, client, "items.put", `{"id":"t1","request_id":"t1","expected_revision":0,"title":"Task 1","repository_ids":["r"],"primary_repository_id":"r"}`)
	enhancementCall(t, client, "items.put", `{"id":"t2","request_id":"t2","expected_revision":0,"title":"Task 2","repository_ids":["r"],"primary_repository_id":"r"}`)

	var factoryCalls atomic.Int32
	runner, err := NewManagedRunner(client, func(ctx context.Context, _ codingagent.Options) (ManagedSession, error) {
		factoryCalls.Add(1)
		return &managedTestSession{ctx: ctx, events: make(chan codingagent.Event, 8)}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	runner.SetQuotas(10, 2)

	prepareAndFinishManagedRun(t, client, runner, root, common, "t1", "day-run-1")
	prepareAndFinishManagedRun(t, client, runner, root, common, "t2", "day-run-2")

	prep3 := fmt.Sprintf(
		`{"id":"day-run-3","request_id":"prep-day-run-3","expected_revision":0,"kind":"managed","task_id":"t2","source_revision":1,"repository_id":"r","repository_revision":1,"provider":"codex","permission_mode":"ask","cwd":%q,"git_dir":%q,"git_common_dir":%q,"head_oid":null}`,
		root, common, common,
	)
	enhancementCall(t, client, "runs.prepare", prep3)

	_, err = runner.Prepare(t.Context(), managedPrepareInput("day-run-3"))
	var refusal *store.WorkbenchError
	if !errors.As(err, &refusal) || refusal.Code != "quota_exceeded" {
		t.Fatalf("expected daily quota_exceeded, got %v", err)
	}
	if factoryCalls.Load() != 2 {
		t.Fatalf("provider factory must not be called on daily quota refusal, got %d calls", factoryCalls.Load())
	}

	// Advancing the runner clock to the next UTC day admits the run.
	runner.quotaMu.Lock()
	runner.now = func() time.Time { return time.Now().UTC().Add(25 * time.Hour) }
	runner.quotaMu.Unlock()

	prepared, err := runner.Prepare(t.Context(), managedPrepareInput("day-run-3"))
	if err != nil {
		t.Fatalf("expected run to be admitted on next UTC day, got %v", err)
	}
	if prepared.ID != "day-run-3" || factoryCalls.Load() != 3 {
		t.Fatalf("unexpected prepared result %+v or factoryCalls %d", prepared, factoryCalls.Load())
	}
}

func TestManagedRunnerUnclaimedCancelledRunDoesNotConsumeQuota(t *testing.T) {
	client := storeguard.NewClient(t, testsupport.DCStore(t), filepath.Join(t.TempDir(), "profile.sqlite"))
	root := t.TempDir()
	common := fixtureGitDir(t, root)
	enhancementCall(t, client, "repositories.put", fmt.Sprintf(`{"id":"r","request_id":"r","expected_revision":0,"name":"Repo","identity_key":%q}`, "local:"+common))
	enhancementCall(t, client, "items.put", `{"id":"t","request_id":"t","expected_revision":0,"title":"Task","repository_ids":["r"],"primary_repository_id":"r"}`)

	var factoryCalls atomic.Int32
	runner, err := NewManagedRunner(client, func(ctx context.Context, _ codingagent.Options) (ManagedSession, error) {
		factoryCalls.Add(1)
		return &managedTestSession{ctx: ctx, events: make(chan codingagent.Event, 8)}, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	runner.SetQuotas(1, 10)

	// Prepare and cancel a run before it is ever claimed: must not consume quota.
	prepCancelled := fmt.Sprintf(
		`{"id":"cancelled-unclaimed","request_id":"prep-cancelled-unclaimed","expected_revision":0,"kind":"managed","task_id":"t","source_revision":1,"repository_id":"r","repository_revision":1,"provider":"codex","permission_mode":"ask","cwd":%q,"git_dir":%q,"git_common_dir":%q,"head_oid":null}`,
		root, common, common,
	)
	enhancementCall(t, client, "runs.prepare", prepCancelled)
	enhancementCall(t, client, "runs.cancel", `{"id":"cancelled-unclaimed","request_id":"cancel-unclaimed","expected_revision":1}`)

	// Next managed run on the same task must still be admitted under maxPerTask=1.
	prepareAndFinishManagedRun(t, client, runner, root, common, "t", "admitted-run")
	if factoryCalls.Load() != 1 {
		t.Fatalf("expected 1 factory call after unclaimed cancellation, got %d", factoryCalls.Load())
	}
}
