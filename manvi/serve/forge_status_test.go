package serve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

func writeForgeCacheFile(t *testing.T, dir string, payload any) string {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "status.json")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadCachedForgeStatus(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	t.Run("healthy clear cache", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-2 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-3 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 1},
				"queue":          []any{},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if !st.Available || st.Tier != "clear" {
			t.Fatalf("want clear available, got %+v", st)
		}
	})

	t.Run("healthy elevated cache", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "elevated",
				"slots_in_force": map[string]int{"heavy": 1, "light": 0},
				"queue":          []any{},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if !st.Available || st.Tier != "elevated" {
			t.Fatalf("want elevated available, got %+v", st)
		}
	})

	t.Run("severe tier unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "severe",
				"reasons":        []string{"cpu_temp_c=96"},
				"slots_in_force": map[string]int{"heavy": 0, "light": 0},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "severe") {
			t.Fatalf("want severe unavailable, got %+v", st)
		}
	})

	t.Run("windows ssh 255 error unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"error":      "forge unreachable over ssh (exit 255: box offline or booted into Windows)",
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "Windows") {
			t.Fatalf("want Windows unavailable, got %+v", st)
		}
	})

	t.Run("stale fetched_at unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-2 * time.Minute),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 1},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "stale") {
			t.Fatalf("want stale cache unavailable, got %+v", st)
		}
	})

	t.Run("stale status updated unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-45 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 1},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "stale") {
			t.Fatalf("want stale status unavailable, got %+v", st)
		}
	})

	t.Run("missing file unavailable", func(t *testing.T) {
		st := ReadCachedForgeStatus(filepath.Join(t.TempDir(), "missing.json"), now, 30*time.Second)
		if st.Available {
			t.Fatalf("want missing file unavailable, got %+v", st)
		}
	})
}

func TestForgeAwareAdmissionAcrossPrepareMaviAndContinuations(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	st := newFakeMemguardStore("run-forge-admit", root)

	var sessions []*ctxOnlySession
	var mu sync.Mutex
	runner := newTestManagedRunnerWithStore(t, st, ctxOnlyFactory(&sessions, &mu))

	var logBuf bytes.Buffer
	mg := NewMemguardClient(srv.path, &logBuf)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	steward := NewHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.Observe(calmSample())
	runner.SetResourceSteward(steward)

	// Drive memguard to warning pressure (level=2).
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.3}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	now := time.Now()
	cacheDir := t.TempDir()
	healthyCache := writeForgeCacheFile(t, cacheDir, map[string]any{
		"fetched_at": now,
		"status": map[string]any{
			"updated":        now,
			"tier":           "clear",
			"slots_in_force": map[string]int{"heavy": 1, "light": 1},
			"queue":          []any{},
		},
	})
	windowsCache := writeForgeCacheFile(t, t.TempDir(), map[string]any{
		"fetched_at": now,
		"error":      "forge unreachable over ssh (exit 255: box offline or booted into Windows)",
	})
	staleCache := writeForgeCacheFile(t, t.TempDir(), map[string]any{
		"fetched_at": now.Add(-2 * time.Minute),
		"status": map[string]any{
			"updated":        now.Add(-2 * time.Minute),
			"tier":           "clear",
			"slots_in_force": map[string]int{"heavy": 1, "light": 1},
		},
	})

	prepReq := json.RawMessage(`{"id":"run-forge-admit","request_id":"req-1","expected_revision":1}`)
	maviStartReq, _ := json.Marshal(MaviStartParams{
		SessionID: "mavi-forge-1",
		Provider:  "claude",
		Cwd:       root,
		Mode:      "ask",
	})
	maviSendReq, _ := json.Marshal(MaviSendParams{
		SessionID: "mavi-forge-1",
		Message:   "run tests",
	})

	// 1. With MANVI_FORGE_OFFLOAD=1 and Windows/unavailable/stale cache -> E_BUSY.
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	for name, cachePath := range map[string]string{
		"windows": windowsCache,
		"stale":   staleCache,
		"missing": filepath.Join(t.TempDir(), "nope.json"),
	} {
		t.Run("blocked_"+name, func(t *testing.T) {
			t.Setenv("FORGE_ROUTE_CACHE_FILE", cachePath)
			_, err := runner.Prepare(context.Background(), prepReq)
			var se *Error
			if !errors.As(err, &se) || se.Code != ErrBusy || !se.Retryable {
				t.Fatalf("Prepare under %s cache: want retryable E_BUSY, got %v", name, err)
			}
			_, merr := runner.MaviStart(context.Background(), maviStartReq)
			if merr == nil || merr.Code != ErrBusy || !merr.Retryable {
				t.Fatalf("MaviStart under %s cache: want retryable E_BUSY, got %+v", name, merr)
			}
		})
	}

	// 2. With MANVI_FORGE_OFFLOAD=1 and healthy Forge cache -> warning pressure is ADMITTED!
	t.Setenv("FORGE_ROUTE_CACHE_FILE", healthyCache)
	if _, err := runner.Prepare(context.Background(), prepReq); err != nil {
		t.Fatalf("Prepare should succeed at warning pressure when Forge cache is healthy, got %v", err)
	}
	if _, merr := runner.MaviStart(context.Background(), maviStartReq); merr != nil {
		t.Fatalf("MaviStart should succeed at warning pressure when Forge cache is healthy, got %+v", merr)
	}
	if _, serr := runner.MaviSend(context.Background(), maviSendReq); serr != nil {
		t.Fatalf("MaviSend should succeed at warning pressure when Forge cache is healthy, got %+v", serr)
	}

	// 3. When Forge switches to Windows, MaviSend blocks with retryable E_BUSY.
	t.Setenv("FORGE_ROUTE_CACHE_FILE", windowsCache)
	if _, serr := runner.MaviSend(context.Background(), maviSendReq); serr == nil || serr.Code != ErrBusy || !serr.Retryable {
		t.Fatalf("MaviSend should block with retryable E_BUSY when Forge is in Windows, got %+v", serr)
	}

	// 4. Critical pressure (level=4) ALWAYS blocks even when Forge cache is healthy.
	t.Setenv("FORGE_ROUTE_CACHE_FILE", healthyCache)
	srv.send(t, `{"type":"pressure","level":4,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 4
	}, "client did not observe critical pressure")
	if _, serr := runner.MaviSend(context.Background(), maviSendReq); serr == nil || serr.Code != ErrBusy || !serr.Retryable {
		t.Fatalf("MaviSend must block under critical pressure even with healthy Forge, got %+v", serr)
	}

	// 5. BuildPressureSnapshot combines steward + memguard coherently.
	snap, ok := BuildPressureSnapshot(steward, mg, now)
	if !ok || snap.Version != 1 || snap.PressureLevel != 4 || snap.Tier != "severe" || snap.RecommendedMaxParallel != 1 {
		t.Fatalf("unexpected BuildPressureSnapshot: ok=%v %+v", ok, snap)
	}
}

func TestClaimContinuationAndQueuedDequeueObeyPressureAdmission(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	st := newFakeMemguardStore("run-cont-gate", root)
	sess := newScriptedSupervisorSession(7001, codingagent.Event{Status: "completed"})
	runner := newTestManagedRunnerWithStore(t, st, func(context.Context, codingagent.Options) (ManagedSession, error) {
		return sess, nil
	})
	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	// Set warning pressure with Forge offload disabled -> admission must refuse.
	t.Setenv("MANVI_FORGE_OFFLOAD", "0")
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &continuation{
		max:       3,
		turns:     1,
		parked:    true,
		receipts:  make(map[string]*continueReceipt),
		requests:  make(chan *continueRequest, 1),
		queueWake: make(chan struct{}, 1),
	}
	job := &managedJob{
		id:       "run-cont-gate",
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
		provider: sess,
		cont:     c,
	}

	msg := "please continue"
	sum := sha256.Sum256([]byte(msg))
	digest := hex.EncodeToString(sum[:])

	// 1. claimContinuation refuses with retryable E_BUSY while pressure blocks.
	_, err := runner.claimContinuation(context.Background(), job, "req-c1", msg, digest, false)
	var se *Error
	if !errors.As(err, &se) || se.Code != ErrBusy || !se.Retryable {
		t.Fatalf("claimContinuation should refuse with retryable E_BUSY, got %v", err)
	}

	// 2. Queued follow-up in awaitContinuation pauses the queue under pressure instead of dequeuing.
	rc := &continueReceipt{digest: digest, turn: 2, queued: true, done: make(chan struct{})}
	c.receipts["req-q1"] = rc
	c.queued = append(c.queued, &continueRequest{id: "req-q1", message: msg, fromQueue: true, receipt: rc})
	c.parked = false

	doneAwait := make(chan struct{})
	go func() {
		defer close(doneAwait)
		_, _, _ = runner.awaitContinuation(job, "thread-1", nil)
	}()

	waitUntil(t, func() bool {
		job.mu.Lock()
		defer job.mu.Unlock()
		return c.queuePaused && c.lastRefusal != nil && c.lastRefusal.Code == ErrBusy && len(c.queued) == 1
	}, "awaitContinuation did not pause queued follow-up under pressure")

	// 3. When pressure clears and queue is resumed, awaitContinuation dequeues and delivers it.
	srv.send(t, `{"type":"pressure","level":1,"swap_hot":false}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 1
	}, "client did not observe pressure recovery")

	if _, err := job.applyQueueAction("resume"); err != nil {
		t.Fatalf("applyQueueAction(resume) failed: %v", err)
	}
	select {
	case <-doneAwait:
	case <-time.After(2 * time.Second):
		t.Fatal("awaitContinuation did not resume and deliver queued follow-up after pressure cleared")
	}
	select {
	case <-rc.done:
		if rc.err != nil {
			t.Fatalf("queued receipt finished with error: %v", rc.err)
		}
	default:
		t.Fatal("queued receipt was not completed")
	}
}
