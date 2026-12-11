package serve

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
)

func TestVerifyRunnerPerTaskQuotaPersistsAcrossRestartsAndHonorsManualOverride(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
		d.MaxPerTask = 2
		d.MaxPerDay = 10
		d.Now = func() time.Time { return now }
	})
	h.change()

	// Seed a driver could_not_run evidence row; it must not consume quota.
	cnrData, err := json.Marshal(map[string]any{
		"request_id": "auto-t-cnr",
		"item_id":    "t",
		"state":      verifyStateCouldNotRun,
		"outcome":    "",
		"worktree":   h.repo,
		"head":       "HEAD",
		"degraded":   []string{"sidecar down"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.EvidenceAppend(t.Context(), verifyEvidenceType, "t", "", "", cnrData); err != nil {
		t.Fatal(err)
	}

	// First two auto-verifications succeed.
	h.settled("t", "auto-1")
	h.settled("t", "auto-2")

	// Simulate Manvi restart: construct a brand-new VerifyRunner against the same dc-store DB.
	restarted, err := NewVerifyRunner(VerifyDeps{
		Client:      h.client,
		Critic:      h.critic,
		Devmap:      func(string) DevmapClient { return h.devmap },
		NewVerifier: func(string, string, string) (devcouncil.PathChecker, error) { return passingChecker(), nil },
		MaxPerTask:  2,
		MaxPerDay:   10,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })

	// N+1 auto-verification for the same item_id must be rejected with quota_exceeded.
	raw3, _ := json.Marshal(VerifyTaskParams{
		RequestID: "auto-3", ItemID: "t", Worktree: h.repo, Base: h.base, Head: "HEAD",
	})
	_, err = restarted.Start(t.Context(), raw3)
	var refusal *store.WorkbenchError
	if !errors.As(err, &refusal) || refusal.Code != "quota_exceeded" {
		t.Fatalf("expected quota_exceeded on N+1 auto-verification after restart, got %v", err)
	}

	// Replaying an already-known request_id still replays rather than failing quota.
	replayRaw, _ := json.Marshal(VerifyTaskParams{
		RequestID: "auto-2", ItemID: "t", Worktree: h.repo, Base: h.base, Head: "HEAD",
	})
	replayed, err := restarted.Start(t.Context(), replayRaw)
	if err != nil || !replayed.Replayed {
		t.Fatalf("expected replay for known request_id, got %+v, err=%v", replayed, err)
	}

	// Human-triggered manual_override bypasses the automatic per-task cap.
	manualRaw, _ := json.Marshal(VerifyTaskParams{
		RequestID: "manual-3", ItemID: "t", Worktree: h.repo, Base: h.base, Head: "HEAD", ManualOverride: true,
	})
	res, err := restarted.Start(t.Context(), manualRaw)
	if err != nil {
		t.Fatalf("expected manual_override to bypass per-task quota, got %v", err)
	}
	if res.Record.RequestID != "manual-3" {
		t.Fatalf("unexpected manual record: %+v", res.Record)
	}

	// manual_override still honors verifyMaxActive.
	restarted.mu.Lock()
	for i := range verifyMaxActive {
		restarted.jobs[fmt.Sprintf("busy-%d", i)] = &verifyJob{cancel: func() {}, done: make(chan struct{})}
	}
	restarted.mu.Unlock()
	manualBusyRaw, _ := json.Marshal(VerifyTaskParams{
		RequestID: "manual-busy", ItemID: "t", Worktree: h.repo, Base: h.base, Head: "HEAD", ManualOverride: true,
	})
	_, err = restarted.Start(t.Context(), manualBusyRaw)
	restarted.mu.Lock()
	for i := range verifyMaxActive {
		delete(restarted.jobs, fmt.Sprintf("busy-%d", i))
	}
	restarted.mu.Unlock()
	if !errors.As(err, &refusal) || refusal.Code != "busy" {
		t.Fatalf("expected manual_override to still honor verifyMaxActive (busy), got %v", err)
	}
}

func TestVerifyRunnerDailyQuotaEnforcedAndResetsNextUTCDay(t *testing.T) {
	now := time.Date(2026, 12, 10, 23, 50, 0, 0, time.UTC)
	h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
		d.MaxPerTask = 10
		d.MaxPerDay = 2
		d.Now = func() time.Time { return now }
	})
	h.putItem("t2", `["adds B"]`)
	h.change()

	h.settled("t", "day-1")
	h.settled("t2", "day-2")

	// Third verification on the same UTC day must be rejected with quota_exceeded.
	raw3, _ := json.Marshal(VerifyTaskParams{
		RequestID: "day-3", ItemID: "t2", Worktree: h.repo, Base: h.base, Head: "HEAD",
	})
	_, err := h.runner.Start(t.Context(), raw3)
	var refusal *store.WorkbenchError
	if !errors.As(err, &refusal) || refusal.Code != "quota_exceeded" {
		t.Fatalf("expected daily quota_exceeded, got %v", err)
	}

	// Advance clock to the next UTC day: verification is admitted again.
	now = time.Date(2026, 12, 11, 0, 5, 0, 0, time.UTC)
	h.settled("t2", "day-next-1")
}

func TestVerifyRunnerDailyQuotaCountsSameRequestIDAcrossItems(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h := newVerifyHarness(t, []string{"adds A"}, func(d *VerifyDeps) {
		d.MaxPerTask = 10
		d.MaxPerDay = 2
		d.Now = func() time.Time { return now }
	})
	h.putItem("t2", `["adds B"]`)
	h.putItem("t3", `["adds C"]`)
	h.change()

	// Both items reuse the same request_id; daily quota must count them as 2 distinct runs.
	h.settled("t", "shared-req")
	h.settled("t2", "shared-req")

	raw3, _ := json.Marshal(VerifyTaskParams{
		RequestID: "shared-req", ItemID: "t3", Worktree: h.repo, Base: h.base, Head: "HEAD",
	})
	_, err := h.runner.Start(t.Context(), raw3)
	var refusal *store.WorkbenchError
	if !errors.As(err, &refusal) || refusal.Code != "quota_exceeded" {
		t.Fatalf("expected daily quota_exceeded when distinct items reuse request_id, got %v", err)
	}
}
