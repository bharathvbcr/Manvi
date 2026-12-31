//go:build unix

package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHostResourceStewardStructuredCauseMessages(t *testing.T) {
	t.Run("missing sensor emits sensor-unavailable guidance instead of severe pressure", func(t *testing.T) {
		steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
		broken := calmSample()
		broken.MemAvailMiB = nil

		st := steward.Observe(broken)
		if st.Tier != ResourceTierSevere {
			t.Fatalf("tier=%q, want severe", st.Tier)
		}
		if st.Cause != EscalationCauseSensorUnavailable {
			t.Fatalf("status.Cause=%q, want %q", st.Cause, EscalationCauseSensorUnavailable)
		}

		dirs := steward.Directives()
		if dirs.Cause != EscalationCauseSensorUnavailable {
			t.Fatalf("directives.Cause=%q, want %q", dirs.Cause, EscalationCauseSensorUnavailable)
		}
		if !dirs.PauseNewLaunches {
			t.Fatal("expected PauseNewLaunches=true for fail-closed missing sensor")
		}
		if strings.Contains(strings.ToLower(dirs.Hint), "host resource pressure is severe") {
			t.Fatalf("directives.Hint falsely claims severe pressure: %q", dirs.Hint)
		}
		if !strings.Contains(strings.ToLower(dirs.Hint), "sensor") {
			t.Fatalf("directives.Hint missing sensor guidance: %q", dirs.Hint)
		}
		for _, d := range dirs.Directives {
			if strings.Contains(strings.ToLower(d.Message), "host resource pressure is severe") {
				t.Fatalf("directive %q falsely claims severe pressure: %q", d.Code, d.Message)
			}
			if !strings.Contains(strings.ToLower(d.Message), "sensor") {
				t.Fatalf("directive %q missing sensor guidance: %q", d.Code, d.Message)
			}
		}

		err := steward.CheckAdmission()
		if err == nil || err.Code != ErrBusy || !err.Retryable || err.Reason != ReasonHostSensorUnavailable || err.RetryAfterMs != retryAfterPressureMs {
			t.Fatalf("CheckAdmission()=%+v, want retryable E_BUSY with reason %q and retry_after_ms=%d", err, ReasonHostSensorUnavailable, retryAfterPressureMs)
		}
		if strings.Contains(strings.ToLower(err.Message), "host resource pressure is severe") {
			t.Fatalf("CheckAdmission() falsely claims severe pressure: %q", err.Message)
		}
		if !strings.Contains(strings.ToLower(err.Message), "sensor") {
			t.Fatalf("CheckAdmission() missing sensor guidance: %q", err.Message)
		}
	})

	t.Run("real severe threshold emits severe pressure guidance", func(t *testing.T) {
		steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
		sev := calmSample()
		sev.MemAvailMiB = float64Ptr(512)
		var st HostResourceStatusResult
		for range MinHostResourceEnterSamples {
			st = steward.Observe(sev)
		}
		if st.Tier != ResourceTierSevere || st.Cause != EscalationCausePressure {
			t.Fatalf("tier=%q cause=%q, want severe/%q", st.Tier, st.Cause, EscalationCausePressure)
		}
		err := steward.CheckAdmission()
		if err == nil || !strings.Contains(err.Message, "host resource pressure is severe") {
			t.Fatalf("CheckAdmission()=%+v, want severe pressure wording", err)
		}
	})

	t.Run("mixed cause mentions both severe pressure and unavailable sensors", func(t *testing.T) {
		steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
		mixed := calmSample()
		mixed.MemAvailMiB = float64Ptr(512)
		mixed.DiskFreeGiB = nil
		st := steward.Observe(mixed)
		if st.Tier != ResourceTierSevere || st.Cause != EscalationCauseMixed {
			t.Fatalf("tier=%q cause=%q, want severe/%q", st.Tier, st.Cause, EscalationCauseMixed)
		}
		err := steward.CheckAdmission()
		if err == nil || !strings.Contains(err.Message, "host resource pressure is severe") || !strings.Contains(err.Message, "telemetry sensors are unavailable") {
			t.Fatalf("CheckAdmission()=%+v, want mixed pressure+sensor wording", err)
		}
	})
}

func TestUnifiedMemguardAndForgeAdmissionFormatting(t *testing.T) {
	srv := startMockMemguardServer(t)
	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	waitUntil(t, mg.Connected, "memguard client did not connect")

	// 1. Critical level=4 reports "critical" without raw "level=" and matches caller operation.
	srv.send(t, `{"type":"pressure","level":4,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == memguardPressureCritical
	}, "memguard did not observe level=4")

	opCases := []struct {
		op      AdmissionOperation
		subject string
	}{
		{AdmissionOpLaunch, "new managed runs"},
		{AdmissionOpContinue, "managed run continuations"},
		{AdmissionOpMavi, "Mavi sessions"},
	}
	for _, tc := range opCases {
		err := mg.AdmissionErrorWithForgeFor(tc.op, true, "forge tier clear available")
		if err == nil || err.Code != ErrBusy || !err.Retryable {
			t.Fatalf("op=%q level=4: got %+v, want retryable E_BUSY", tc.op, err)
		}
		if !strings.Contains(err.Message, tc.subject) {
			t.Fatalf("op=%q: message %q missing operation subject %q", tc.op, err.Message, tc.subject)
		}
		if !strings.Contains(err.Message, "critical") {
			t.Fatalf("op=%q: level=4 message %q must report critical", tc.op, err.Message)
		}
		if strings.Contains(err.Message, "level=") || strings.Contains(err.Message, "elevated") {
			t.Fatalf("op=%q: level=4 message %q must not contain raw level= or elevated", tc.op, err.Message)
		}
	}

	// 2. Warning level=2 reports "warning" without raw "level=" and sanitizes Forge cache errors.
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == memguardPressureWarning
	}, "memguard did not observe level=2")

	missingDir := t.TempDir()
	missingPath := filepath.Join(missingDir, "secret-local-dir", "status.json")
	stMissing := ReadCachedForgeStatus(missingPath, time.Now(), 30*time.Second)
	if stMissing.Available {
		t.Fatalf("missing cache unexpectedly available: %+v", stMissing)
	}
	if strings.Contains(stMissing.Reason, missingDir) || strings.Contains(stMissing.Reason, "secret-local-dir") || strings.Contains(stMissing.Reason, "open host state file") {
		t.Fatalf("ForgeStatus.Reason leaked local path or raw OS error: %q", stMissing.Reason)
	}
	if stMissing.Reason != "forge status cache missing" {
		t.Fatalf("missing cache reason = %q, want %q", stMissing.Reason, "forge status cache missing")
	}

	// Symlink cache must be sanitized as untrusted without leaking path.
	target := writeForgeCacheFile(t, t.TempDir(), healthyForgeCache(time.Now()))
	symlinkDir := t.TempDir()
	symlinkPath := filepath.Join(symlinkDir, "symlink-status.json")
	if err := os.Symlink(target, symlinkPath); err != nil {
		t.Skipf("symlink: %v", err)
	}
	stSymlink := ReadCachedForgeStatus(symlinkPath, time.Now(), 30*time.Second)
	if stSymlink.Available || stSymlink.Reason != "forge status cache untrusted" {
		t.Fatalf("symlink cache = %+v, want unavailable with 'forge status cache untrusted'", stSymlink)
	}
	if strings.Contains(stSymlink.Reason, symlinkDir) {
		t.Fatalf("symlink reason leaked local path: %q", stSymlink.Reason)
	}

	warnErr := mg.AdmissionErrorWithForgeFor(AdmissionOpMavi, stMissing.Available, stMissing.Reason)
	if warnErr == nil || warnErr.Code != ErrBusy {
		t.Fatalf("level=2 warning err = %+v, want E_BUSY", warnErr)
	}
	if !strings.Contains(warnErr.Message, "Mavi sessions") || !strings.Contains(warnErr.Message, "warning") {
		t.Fatalf("warning message %q missing Mavi subject or warning label", warnErr.Message)
	}
	if strings.Contains(warnErr.Message, "level=") || strings.Contains(warnErr.Message, missingDir) {
		t.Fatalf("warning message %q leaked raw level or local path", warnErr.Message)
	}
	if !strings.Contains(warnErr.Message, "forge status cache missing") {
		t.Fatalf("warning message %q missing sanitized forge cache reason", warnErr.Message)
	}
}

type continuablePressureSession struct {
	ctxOnlySession
}

func (s *continuablePressureSession) ContinueTurn(context.Context, string) error {
	return nil
}

func TestBoundedPressureHoldContinuationLifecycle(t *testing.T) {
	t.Run("exposes pressure_held fields and resumes cleanly when pressure clears within hold cap", func(t *testing.T) {
		srv := startMockMemguardServer(t)
		mg := NewMemguardClient(srv.path, nil)
		t.Cleanup(func() { _ = mg.Close() })
		waitUntil(t, mg.Connected, "memguard client did not connect")

		srv.send(t, `{"type":"pressure","level":4,"swap_hot":false}`)
		waitUntil(t, func() bool {
			lvl, _, _ := mg.PressureState()
			return lvl == memguardPressureCritical
		}, "memguard did not observe critical pressure")

		wasRecheck := managedPressureRecheck
		wasHold := managedPressureHoldBudget
		wasIdle := managedIdleBudget
		managedPressureRecheck = 15 * time.Millisecond
		managedPressureHoldBudget = 2 * time.Second
		// Make managedIdleBudget shorter than our hold dwell to prove pressure hold
		// does not silently expire against managedIdleBudget.
		managedIdleBudget = 80 * time.Millisecond
		t.Cleanup(func() {
			managedPressureRecheck = wasRecheck
			managedPressureHoldBudget = wasHold
			managedIdleBudget = wasIdle
		})

		root := t.TempDir()
		runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-hold-resume", root), nil)
		runner.SetMemguardClient(mg)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		c := newContinuation(2)
		c.turns = 1
		job := &managedJob{
			id:       "run-hold-resume",
			owner:    "o1",
			session:  "s1",
			ctx:      ctx,
			done:     make(chan struct{}),
			provider: &continuablePressureSession{},
			cont:     c,
		}

		msg := "resume after spike"
		sum := sha256.Sum256([]byte(msg))
		digest := hex.EncodeToString(sum[:])
		rc := &continueReceipt{digest: digest, turn: 2, queued: true, done: make(chan struct{})}
		c.receipts["req-hold-1"] = rc
		c.queued = append(c.queued, &continueRequest{id: "req-hold-1", message: msg, fromQueue: true, receipt: rc})

		doneAwait := make(chan bool, 1)
		go func() {
			resumed, _, _ := runner.awaitContinuation(job, "thread-1", nil)
			doneAwait <- resumed
		}()

		var status ManagedContinueResult
		waitUntil(t, func() bool {
			st, err := job.continueStatus()
			if err != nil {
				return false
			}
			status = st
			return st.PressureHeld
		}, "continueStatus did not report pressure_held=true")

		if !status.PressureHeld {
			t.Fatalf("expected pressure_held=true, got %+v", status)
		}
		if !strings.Contains(status.HoldReason, "managed run continuations") || !strings.Contains(status.HoldReason, "critical") {
			t.Fatalf("unexpected hold_reason: %q", status.HoldReason)
		}
		if status.HoldDeadline <= 0 {
			t.Fatalf("expected positive hold_deadline, got %d", status.HoldDeadline)
		}
		if status.IdleDeadline != 0 {
			t.Fatalf("expected idle_deadline to be paused/omitted while pressure-held, got %d", status.IdleDeadline)
		}

		// Wait longer than managedIdleBudget (80ms) while still within managedPressureHoldBudget (2s).
		time.Sleep(150 * time.Millisecond)
		stStillHeld, err := job.continueStatus()
		if err != nil {
			t.Fatalf("continueStatus: %v", err)
		}
		if !stStillHeld.PressureHeld || stStillHeld.State != "parked" || stStillHeld.QueuedCount != 1 {
			t.Fatalf("queued continuation should still be pressure-held past idle budget, got %+v", stStillHeld)
		}

		// Clear pressure; the queued continuation must resume cleanly.
		srv.send(t, `{"type":"pressure","level":1,"swap_hot":false}`)
		select {
		case resumed := <-doneAwait:
			if !resumed {
				t.Fatal("awaitContinuation returned resumed=false after pressure cleared")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("awaitContinuation did not resume after pressure cleared")
		}
		select {
		case <-rc.done:
			if rc.err != nil {
				t.Fatalf("queued receipt finished with error: %v", rc.err)
			}
		default:
			t.Fatal("queued receipt was not completed")
		}
	})

	t.Run("records explicit expiration reason when bounded hold cap expires", func(t *testing.T) {
		srv := startMockMemguardServer(t)
		mg := NewMemguardClient(srv.path, nil)
		t.Cleanup(func() { _ = mg.Close() })
		waitUntil(t, mg.Connected, "memguard client did not connect")

		srv.send(t, `{"type":"pressure","level":4,"swap_hot":false}`)
		waitUntil(t, func() bool {
			lvl, _, _ := mg.PressureState()
			return lvl == memguardPressureCritical
		}, "memguard did not observe critical pressure")

		wasRecheck := managedPressureRecheck
		wasHold := managedPressureHoldBudget
		wasIdle := managedIdleBudget
		managedPressureRecheck = 15 * time.Millisecond
		managedPressureHoldBudget = 75 * time.Millisecond
		managedIdleBudget = 10 * time.Minute
		t.Cleanup(func() {
			managedPressureRecheck = wasRecheck
			managedPressureHoldBudget = wasHold
			managedIdleBudget = wasIdle
		})

		root := t.TempDir()
		runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-hold-expire", root), nil)
		runner.SetMemguardClient(mg)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		c := newContinuation(2)
		c.turns = 1
		job := &managedJob{
			id:       "run-hold-expire",
			owner:    "o1",
			session:  "s1",
			ctx:      ctx,
			done:     make(chan struct{}),
			provider: &ctxOnlySession{},
			cont:     c,
		}

		msg := "expire after hold cap"
		sum := sha256.Sum256([]byte(msg))
		digest := hex.EncodeToString(sum[:])
		rc := &continueReceipt{digest: digest, turn: 2, queued: true, done: make(chan struct{})}
		c.receipts["req-expire-1"] = rc
		c.queued = append(c.queued, &continueRequest{id: "req-expire-1", message: msg, fromQueue: true, receipt: rc})

		doneAwait := make(chan bool, 1)
		go func() {
			resumed, _, _ := runner.awaitContinuation(job, "thread-1", nil)
			doneAwait <- resumed
		}()

		select {
		case resumed := <-doneAwait:
			if resumed {
				t.Fatal("expected resumed=false when bounded pressure hold expired")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("awaitContinuation did not exit after bounded pressure hold cap expired")
		}

		select {
		case <-rc.done:
			if rc.err == nil || rc.err.Code != ErrClosed || rc.err.Retryable || rc.err.Reason != ReasonPressureHoldExpired || rc.err.RetryAfterMs != 0 || !strings.Contains(rc.err.Message, "bounded pressure hold") {
				t.Fatalf("queued receipt err = %+v, want non-retryable E_CLOSED (%q) mentioning bounded pressure hold", rc.err, ReasonPressureHoldExpired)
			}
		default:
			t.Fatal("queued receipt was not finished on hold expiration")
		}

		st, err := job.continueStatus()
		if err != nil {
			t.Fatalf("continueStatus: %v", err)
		}
		if st.State != "ended" || st.PressureHeld {
			t.Fatalf("after hold expiry: state=%q pressure_held=%v, want ended/false", st.State, st.PressureHeld)
		}
		if st.LastRefusal == nil || st.LastRefusal.RequestID != "req-expire-1" || st.LastRefusal.Code != ErrClosed || st.LastRefusal.Retryable || !strings.Contains(st.LastRefusal.Message, "bounded pressure hold") {
			t.Fatalf("after hold expiry: last_refusal = %+v, want non-retryable E_CLOSED bounded pressure hold expiration", st.LastRefusal)
		}

		// Snapshot into history also preserves last_refusal.
		hist := snapshotJobHistory(job)
		histStatus, err := hist.continueStatus()
		if err != nil {
			t.Fatalf("history continueStatus: %v", err)
		}
		if histStatus.LastRefusal == nil || !strings.Contains(histStatus.LastRefusal.Message, "bounded pressure hold") {
			t.Fatalf("history continueStatus lost last_refusal: %+v", histStatus)
		}
	})
}
