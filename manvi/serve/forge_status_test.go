//go:build unix

package serve

import (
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

	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// stampForgeCacheEnvelope fills in the v1 envelope (schema_version and kind)
// on a probe-cache payload and its nested status, as forge-route writes them
// (hosttelemetry testdata/contracts/cached_probe_v1.json). Fields the payload
// already sets are kept, so a test can still write a wrong version or kind.
func stampForgeCacheEnvelope(m map[string]any) map[string]any {
	if _, has := m["schema_version"]; !has {
		m["schema_version"] = 1
	}
	if _, has := m["kind"]; !has {
		m["kind"] = "forge_probe_cache"
	}
	if st, ok := m["status"].(map[string]any); ok {
		if _, has := st["schema_version"]; !has {
			st["schema_version"] = 1
		}
		if _, has := st["kind"]; !has {
			st["kind"] = "forge_status"
		}
	}
	return m
}

func writeForgeCacheFile(t *testing.T, dir string, payload any) string {
	t.Helper()
	if m, ok := payload.(map[string]any); ok {
		stampForgeCacheEnvelope(m)
	}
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
		if !st.Available || st.Tier != "clear" || st.CachedError {
			t.Fatalf("want clear available with CachedError=false, got %+v", st)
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
		if st.Available || !strings.Contains(st.Reason, "severe") || st.CachedError {
			t.Fatalf("want severe unavailable with CachedError=false, got %+v", st)
		}
	})

	t.Run("windows ssh 255 error unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"error":      "forge unreachable over ssh (exit 255: box offline or booted into Windows)",
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "Windows") || !st.CachedError || st.StaleOrMissing {
			t.Fatalf("want Windows unavailable with CachedError=true StaleOrMissing=false, got %+v", st)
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
		if st.Available || !strings.Contains(st.Reason, "stale") || !st.StaleOrMissing || st.CachedError {
			t.Fatalf("want stale cache unavailable with StaleOrMissing=true CachedError=false, got %+v", st)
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
		if st.Available || !st.StaleOrMissing || st.CachedError {
			t.Fatalf("want missing file unavailable with StaleOrMissing=true CachedError=false, got %+v", st)
		}
	})

	t.Run("zero heavy slots with open light slots unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "elevated",
				"slots_in_force": map[string]int{"heavy": 0, "light": 2},
				"queue":          []any{},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "0 heavy slots") {
			t.Fatalf("want unavailable when heavy=0 light=2, got %+v", st)
		}
	})

	t.Run("heavy queue ETA exceeding default cap unavailable", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 2},
				"class_eta_sec":  map[string]float64{"heavy": 900, "light": 0},
				"queue":          []any{map[string]any{"id": "q1"}},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "ETA") {
			t.Fatalf("want unavailable when heavy queue ETA exceeds cap, got %+v", st)
		}
	})

	t.Run("heavy queue ETA respects MANVI_FORGE_MAX_WAIT_ETA override", func(t *testing.T) {
		t.Setenv("MANVI_FORGE_MAX_WAIT_ETA", "60s")
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 2},
				"class_eta_sec":  map[string]float64{"heavy": 90, "light": 0},
				"queue":          []any{},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "ETA") {
			t.Fatalf("want unavailable when heavy ETA 90s exceeds 60s override, got %+v", st)
		}
	})

	t.Run("low heavy queue ETA admits even when queue length exceeds legacy cap", func(t *testing.T) {
		queue := make([]any, 8)
		for i := range queue {
			queue[i] = map[string]any{"id": "q"}
		}
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 2},
				"class_eta_sec":  map[string]float64{"heavy": 45, "light": 10},
				"queue":          queue,
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if !st.Available {
			t.Fatalf("want available when heavy ETA 45s is within cap despite 8 fast queued jobs, got %+v", st)
		}
	})

	t.Run("legacy status without class_eta_sec falls back to queue count cap", func(t *testing.T) {
		queue := make([]any, 6)
		for i := range queue {
			queue[i] = map[string]any{"id": "q"}
		}
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 2},
				"queue":          queue,
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available || !strings.Contains(st.Reason, "queue is full") {
			t.Fatalf("want legacy queue cap refusal when class_eta_sec is omitted, got %+v", st)
		}
	})
}

func TestReadCachedForgeStatusStructuredOccupancy(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	t.Run("parses slots queue and redacted CI vs offload running counts", func(t *testing.T) {
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-2 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-3 * time.Second),
				"tier":           "clear",
				"slots_in_force": map[string]int{"heavy": 1, "light": 2},
				"running": []map[string]any{
					{
						"id":      "job-ci-1",
						"class":   "heavy",
						"gha":     true,
						"repo":    "private/secret-repo",
						"command": "SECRET_TOKEN=abc123 make test",
					},
					{
						"id":      "job-ci-2",
						"class":   "light",
						"holder":  "forge-ci:DevCouncil",
						"command": "ci-gate-secret",
					},
					{
						"id":      "job-offload-1",
						"class":   "light",
						"account": "sarat",
						"source":  "offload",
						"command": "go test ./...",
					},
				},
				"queue": []map[string]any{
					{"id": "queued-1", "class": "heavy"},
					{"id": "queued-2", "class": "light"},
				},
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if !st.Available || st.Tier != "clear" {
			t.Fatalf("want clear available, got %+v", st)
		}
		if st.SlotsInForce["heavy"] != 1 || st.SlotsInForce["light"] != 2 {
			t.Fatalf("slots_in_force = %+v, want heavy=1 light=2", st.SlotsInForce)
		}
		if st.QueueDepth != 2 {
			t.Fatalf("queue_depth = %d, want 2", st.QueueDepth)
		}
		if st.Running.Total != 3 || st.Running.CI != 2 || st.Running.Offload != 1 {
			t.Fatalf("running = %+v, want total=3 ci=2 offload=1", st.Running)
		}
		if st.Running.ByClass["heavy"] != 1 || st.Running.ByClass["light"] != 2 {
			t.Fatalf("running.by_class = %+v, want heavy=1 light=2", st.Running.ByClass)
		}
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal ForgeStatus: %v", err)
		}
		encoded := string(raw)
		for _, secret := range []string{"SECRET_TOKEN", "private/secret-repo", "ci-gate-secret", "job-ci-1", "sarat", "forge-ci:DevCouncil"} {
			if strings.Contains(encoded, secret) {
				t.Fatalf("ForgeStatus JSON leaked %q: %s", secret, encoded)
			}
		}
	})

	t.Run("retains occupancy when queue is full or tier is severe", func(t *testing.T) {
		queue := make([]map[string]any, defaultForgeMaxQueue)
		for i := range queue {
			queue[i] = map[string]any{"id": "q"}
		}
		p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
			"fetched_at": now.Add(-1 * time.Second),
			"status": map[string]any{
				"updated":        now.Add(-2 * time.Second),
				"tier":           "elevated",
				"slots_in_force": map[string]int{"heavy": 1, "light": 0},
				"running":        []map[string]any{{"class": "heavy", "source": "ci"}},
				"queue":          queue,
			},
		})
		st := ReadCachedForgeStatus(p, now, 30*time.Second)
		if st.Available {
			t.Fatalf("want unavailable when queue is full, got %+v", st)
		}
		if st.QueueDepth != defaultForgeMaxQueue {
			t.Fatalf("queue_depth = %d, want %d", st.QueueDepth, defaultForgeMaxQueue)
		}
		if st.Running.Total != 1 || st.Running.CI != 1 || st.Running.Offload != 0 {
			t.Fatalf("running = %+v, want total=1 ci=1 offload=0", st.Running)
		}
		if st.SlotsInForce["heavy"] != 1 {
			t.Fatalf("slots_in_force = %+v, want heavy=1", st.SlotsInForce)
		}
	})

	t.Run("reads committed coherence clear fixture", func(t *testing.T) {
		fixturePath := filepath.Join("testdata", "coherence", "status_v1_clear.json")
		st := ReadCachedForgeStatus(fixturePath, now, 30*time.Second)
		if !st.Available || st.Tier != "clear" {
			t.Fatalf("want clear available from fixture, got %+v", st)
		}
		if st.SlotsInForce["heavy"] != 1 || st.SlotsInForce["light"] != 1 {
			t.Fatalf("fixture slots_in_force = %+v, want heavy=1 light=1", st.SlotsInForce)
		}
		if st.QueueDepth != 0 || st.Running.Total != 0 {
			t.Fatalf("fixture occupancy = queue:%d running:%+v, want 0", st.QueueDepth, st.Running)
		}
	})
}

// healthyForgeCache is a cache ReadCachedForgeStatus accepts at now; each
// trust test below breaks exactly one thing about it.
func healthyForgeCache(now time.Time) map[string]any {
	return map[string]any{
		"fetched_at": now.Add(-time.Second),
		"status": map[string]any{
			"updated":        now.Add(-2 * time.Second),
			"tier":           "clear",
			"slots_in_force": map[string]int{"heavy": 1, "light": 1},
			"queue":          []any{},
		},
	}
}

func TestForgeCacheHealthyBaselineIsAvailable(t *testing.T) {
	now := time.Now()
	p := writeForgeCacheFile(t, t.TempDir(), healthyForgeCache(now))
	if st := ReadCachedForgeStatus(p, now, 30*time.Second); !st.Available {
		t.Fatalf("baseline cache unavailable: %+v", st)
	}
}

func TestForgeCacheRefusesFutureFetchedAt(t *testing.T) {
	now := time.Now()
	c := healthyForgeCache(now)
	c["fetched_at"] = now.Add(time.Second)
	p := writeForgeCacheFile(t, t.TempDir(), c)
	if st := ReadCachedForgeStatus(p, now, 30*time.Second); st.Available || !strings.Contains(st.Reason, "future") {
		t.Fatalf("future fetched_at accepted: %+v", st)
	}
}

func TestForgeCacheAllowsBoundedUpdatedSkew(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		skew time.Duration
	}{
		{name: "500ms_ahead", skew: 500 * time.Millisecond},
		{name: "5s_ahead", skew: 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := healthyForgeCache(now)
			c["status"].(map[string]any)["updated"] = now.Add(tc.skew)
			p := writeForgeCacheFile(t, t.TempDir(), c)
			if st := ReadCachedForgeStatus(p, now, 30*time.Second); !st.Available {
				t.Fatalf("skew=%s: want available, got %+v", tc.skew, st)
			}
		})
	}
}

func TestForgeCacheRefusesFutureUpdated(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		skew time.Duration
	}{
		{name: "5s_plus_1ns_ahead", skew: 5*time.Second + time.Nanosecond},
		{name: "6s_ahead", skew: 6 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := healthyForgeCache(now)
			c["status"].(map[string]any)["updated"] = now.Add(tc.skew)
			p := writeForgeCacheFile(t, t.TempDir(), c)
			if st := ReadCachedForgeStatus(p, now, 30*time.Second); st.Available || !strings.Contains(st.Reason, "future") {
				t.Fatalf("skew=%s: future updated accepted: %+v", tc.skew, st)
			}
		})
	}
}

func TestForgeCacheRefusesMissingUpdated(t *testing.T) {
	now := time.Now()
	c := healthyForgeCache(now)
	delete(c["status"].(map[string]any), "updated")
	p := writeForgeCacheFile(t, t.TempDir(), c)
	if st := ReadCachedForgeStatus(p, now, 30*time.Second); st.Available || !strings.Contains(st.Reason, "no updated") {
		t.Fatalf("status without updated accepted: %+v", st)
	}
}

func TestForgeCacheRefusesMissingSlots(t *testing.T) {
	now := time.Now()
	c := healthyForgeCache(now)
	delete(c["status"].(map[string]any), "slots_in_force")
	p := writeForgeCacheFile(t, t.TempDir(), c)
	if st := ReadCachedForgeStatus(p, now, 30*time.Second); st.Available || !strings.Contains(st.Reason, "slots_in_force") {
		t.Fatalf("status without slots_in_force accepted: %+v", st)
	}
}

func TestForgeCacheRefusesANonRegularFile(t *testing.T) {
	now := time.Now()
	target := writeForgeCacheFile(t, t.TempDir(), healthyForgeCache(now))
	link := filepath.Join(t.TempDir(), "status.json")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if st := ReadCachedForgeStatus(link, now, 30*time.Second); st.Available {
		t.Fatalf("cache reached through a symlink accepted: %+v", st)
	}
	if st := ReadCachedForgeStatus(t.TempDir(), now, 30*time.Second); st.Available {
		t.Fatalf("a directory accepted as the cache: %+v", st)
	}
}

func TestForgeCacheRefusesAFileOwnedByAnotherUser(t *testing.T) {
	now := time.Now()
	p := writeForgeCacheFile(t, t.TempDir(), healthyForgeCache(now))
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	// The trust rule ReadCachedForgeStatus applies through readTrustedLocalFile,
	// asked about a different owner than the file's own.
	if err := hostStateFileTrusted(fi, os.Geteuid()+1); err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Fatalf("a cache owned by another uid was trusted: %v", err)
	}
}

func TestForgeCacheRefusesAGroupOrWorldWritableFile(t *testing.T) {
	now := time.Now()
	for _, mode := range []os.FileMode{0o620, 0o602} {
		p := writeForgeCacheFile(t, t.TempDir(), healthyForgeCache(now))
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if st := ReadCachedForgeStatus(p, now, 30*time.Second); st.Available {
			t.Fatalf("cache with mode %o accepted: %+v", mode, st)
		}
	}
}

func TestForgeCacheRefusesAFileOverOneMiB(t *testing.T) {
	now := time.Now()
	c := healthyForgeCache(now)
	c["pad"] = strings.Repeat("x", maxForgeCacheBytes)
	p := writeForgeCacheFile(t, t.TempDir(), c)
	if st := ReadCachedForgeStatus(p, now, 30*time.Second); st.Available || !strings.Contains(st.Reason, "exceeds") {
		t.Fatalf("cache over 1 MiB accepted: %+v", st)
	}
}

// With MANVI_FORGE_OFFLOAD=1 alone, a healthy Forge changes nothing: the
// memguard gate refuses exactly what, and with exactly the words, main does.
func TestForgeOffloadAloneLeavesMemguardAdmissionAsOnMain(t *testing.T) {
	srv := startMockMemguardServer(t)
	runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-main", t.TempDir()), nil)
	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")
	runner.SetForgeStatusReader(func() ForgeStatus { return ForgeStatus{Available: true, Tier: "clear"} })
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "")

	cases := []struct {
		line, want string
		level      int
		hot        bool
	}{
		{`{"type":"pressure","level":2,"swap_hot":false}`, "new managed runs are paused while host memory pressure is warning; retry once pressure returns to normal", 2, false},
		{`{"type":"pressure","level":4,"swap_hot":false}`, "new managed runs are paused while host memory pressure is critical; retry once pressure returns to normal", 4, false},
		{`{"type":"pressure","level":1,"swap_hot":true,"swap_frac":0.82,"swap_frac_limit":0.75}`, "new managed runs are paused while host swap usage is elevated (swap_frac=0.820, limit=0.750); retry once swap pressure clears", 1, true},
		{`{"type":"pressure","level":1,"swap_hot":false}`, "", 1, false},
	}
	for _, tc := range cases {
		srv.send(t, tc.line)
		waitUntil(t, func() bool {
			lvl, hot, _ := mg.PressureState()
			return lvl == tc.level && hot == tc.hot
		}, "client did not observe "+tc.line)
		got := runner.memguardAdmission()
		if tc.want == "" {
			if got != nil {
				t.Fatalf("%s: admission refused %+v, want admitted", tc.line, got)
			}
			continue
		}
		if got == nil || got.Code != ErrBusy || !got.Retryable || got.Message != tc.want {
			t.Fatalf("%s: admission = %+v, want main's retryable E_BUSY %q", tc.line, got, tc.want)
		}
		if mainErr := mg.AdmissionError(); mainErr == nil || mainErr.Message != got.Message {
			t.Fatalf("%s: runner admission %+v differs from AdmissionError %+v", tc.line, got, mainErr)
		}
	}
}

func TestForgeAwareAdmissionAcrossPrepareMaviAndContinuations(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	st := newFakeMemguardStore("run-forge-admit", root)

	var sessions []*ctxOnlySession
	var mu sync.Mutex
	runner := newTestManagedRunnerWithStore(t, st, ctxOnlyFactory(&sessions, &mu))

	var logBuf syncBuffer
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

	// 1. With MANVI_FORGE_OFFLOAD=1 and MANVI_FORGE_PRESSURE_ADMIT=1 and a
	// Windows/unavailable/stale cache -> E_BUSY.
	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")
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

	// 2. With both switches and a healthy Forge cache -> warning pressure is admitted.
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

	// 2. A queued follow-up under pressure is held, not paused: the queue stays
	// as it was (no queue_action needed later) and admission is asked again on
	// a bounded timer.
	wasRecheck := managedPressureRecheck
	managedPressureRecheck = 20 * time.Millisecond
	t.Cleanup(func() { managedPressureRecheck = wasRecheck })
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
		return c.parked && len(c.queued) == 1
	}, "awaitContinuation did not hold the queued follow-up under pressure")
	// Several re-checks pass under pressure; the item is still queued and the
	// queue was never paused or marked refused.
	time.Sleep(5 * managedPressureRecheck)
	job.mu.Lock()
	paused, refused, queued := c.queuePaused, c.lastRefusal, len(c.queued)
	job.mu.Unlock()
	if paused || refused != nil || queued != 1 {
		t.Fatalf("under pressure: queuePaused=%v lastRefusal=%+v queued=%d, want held (false, nil, 1)", paused, refused, queued)
	}
	select {
	case <-rc.done:
		t.Fatal("queued follow-up was delivered while pressure refused admission")
	default:
	}

	// 3. When pressure clears, the held follow-up drains on its own: no
	// queue_action "resume".
	srv.send(t, `{"type":"pressure","level":1,"swap_hot":false}`)
	select {
	case <-doneAwait:
	case <-time.After(2 * time.Second):
		t.Fatal("awaitContinuation did not deliver the held follow-up after pressure cleared")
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

func TestForgeRouteSkewedCacheAdmitsUnderWarningPressure(t *testing.T) {
	srv := startMockMemguardServer(t)
	root := t.TempDir()
	st := newFakeMemguardStore("run-forge-skew", root)
	runner := newTestManagedRunnerWithStore(t, st, nil)

	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	steward := NewHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.Observe(calmSample())
	runner.SetResourceSteward(steward)

	// Drive memguard to warning pressure (level=2) so admission depends on Forge availability.
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.3}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	runner.mu.Lock()
	runner.now = func() time.Time { return now }
	runner.mu.Unlock()

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")

	cases := []struct {
		name       string
		fetchedAt  time.Time
		updated    time.Time
		wantAccept bool
	}{
		{
			name:       "1ms_forward_skew_accepted",
			fetchedAt:  now,
			updated:    now.Add(time.Millisecond),
			wantAccept: true,
		},
		{
			name:       "900ms_forward_skew_accepted",
			fetchedAt:  now,
			updated:    now.Add(900 * time.Millisecond),
			wantAccept: true,
		},
		{
			name:       "5s_forward_skew_accepted",
			fetchedAt:  now,
			updated:    now.Add(hosttelemetry.MaxCrossHostClockSkew),
			wantAccept: true,
		},
		{
			name:       "5s_plus_1ns_forward_skew_rejected",
			fetchedAt:  now,
			updated:    now.Add(hosttelemetry.MaxCrossHostClockSkew + time.Nanosecond),
			wantAccept: false,
		},
		{
			name:       "6s_forward_skew_rejected",
			fetchedAt:  now,
			updated:    now.Add(hosttelemetry.MaxCrossHostClockSkew + time.Second),
			wantAccept: false,
		},
		{
			name:       "1ms_future_fetched_at_rejected",
			fetchedAt:  now.Add(time.Millisecond),
			updated:    now,
			wantAccept: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeForgeCacheFile(t, t.TempDir(), map[string]any{
				"fetched_at": tc.fetchedAt,
				"status": map[string]any{
					"updated":        tc.updated,
					"tier":           "clear",
					"slots_in_force": map[string]int{"heavy": 1, "light": 1},
					"queue":          []any{},
				},
			})
			t.Setenv("FORGE_ROUTE_CACHE_FILE", p)

			gotStatus := ReadCachedForgeStatus(p, now, defaultForgeCacheMaxAge)
			gotAdmit := runner.memguardAdmissionFor("prepare")
			gotSteward := steward.readForgeOffloadStatus(now)

			if tc.wantAccept {
				if !gotStatus.Available {
					t.Fatalf("ReadCachedForgeStatus = %+v, want Available=true", gotStatus)
				}
				if gotAdmit != nil {
					t.Fatalf("memguardAdmissionFor = %+v, want admitted (nil)", gotAdmit)
				}
				if !strings.HasPrefix(gotSteward, "available") {
					t.Fatalf("readForgeOffloadStatus = %q, want available", gotSteward)
				}
				return
			}

			if gotStatus.Available || !strings.Contains(gotStatus.Reason, "future") {
				t.Fatalf("ReadCachedForgeStatus = %+v, want unavailable with future reason", gotStatus)
			}
			if gotAdmit == nil || gotAdmit.Code != ErrBusy || !gotAdmit.Retryable {
				t.Fatalf("memguardAdmissionFor = %+v, want retryable E_BUSY", gotAdmit)
			}
			if !strings.Contains(gotSteward, "unavailable") || !strings.Contains(gotSteward, "future") {
				t.Fatalf("readForgeOffloadStatus = %q, want unavailable with future reason", gotSteward)
			}
		})
	}
}

func mustForgeStatusMap(t *testing.T, cache map[string]any) map[string]any {
	t.Helper()
	st, ok := cache["status"].(map[string]any)
	if !ok {
		t.Fatalf("healthyForgeCache status has type %T, want map[string]any", cache["status"])
	}
	return st
}

func TestReadCachedForgeStatusRefusesPausedDrainingAndCILeaseQueue(t *testing.T) {
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	t.Run("paused refuses", func(t *testing.T) {
		c := healthyForgeCache(now)
		stMap := mustForgeStatusMap(t, c)
		stMap["paused"] = true
		stMap["pause_reason"] = "operator maintenance"
		p := writeForgeCacheFile(t, t.TempDir(), c)
		got := ReadCachedForgeStatus(p, now, 30*time.Second)
		if got.Available || !strings.Contains(strings.ToLower(got.Reason), "paused") || !strings.Contains(got.Reason, "operator maintenance") {
			t.Fatalf("paused cache must be unavailable with pause reason, got %+v", got)
		}
	})

	t.Run("draining refuses", func(t *testing.T) {
		c := healthyForgeCache(now)
		stMap := mustForgeStatusMap(t, c)
		stMap["draining"] = true
		stMap["drain_reason"] = "rebooting into Windows"
		p := writeForgeCacheFile(t, t.TempDir(), c)
		got := ReadCachedForgeStatus(p, now, 30*time.Second)
		if got.Available || !strings.Contains(strings.ToLower(got.Reason), "draining") || !strings.Contains(got.Reason, "rebooting into Windows") {
			t.Fatalf("draining cache must be unavailable with drain reason, got %+v", got)
		}
	})

	t.Run("combined queue plus lease_waiting refuses at maxQueue", func(t *testing.T) {
		c := healthyForgeCache(now)
		stMap := mustForgeStatusMap(t, c)
		stMap["queue"] = []any{
			map[string]any{"id": "q1"},
			map[string]any{"id": "q2"},
		}
		stMap["leases"] = []any{
			map[string]any{"id": "l1", "class": "heavy"},
		}
		stMap["lease_waiting"] = []any{
			map[string]any{"class": "heavy"},
			map[string]any{"class": "heavy"},
			map[string]any{"class": "heavy"},
			map[string]any{"class": "heavy"},
		}
		p := writeForgeCacheFile(t, t.TempDir(), c)
		got := ReadCachedForgeStatus(p, now, 30*time.Second)
		if got.Available || !strings.Contains(got.Reason, "6/6") {
			t.Fatalf("CI-lease-saturated cache (2 queue + 4 lease_waiting = 6/6) must be unavailable, got %+v", got)
		}
	})
}

func TestManagedRunnerMemguardAdmissionRefusesPausedDrainingAndCISaturatedForge(t *testing.T) {
	srv := startMockMemguardServer(t)
	runner := newTestManagedRunnerWithStore(t, newFakeMemguardStore("run-forge-gate", t.TempDir()), nil)
	mg := NewMemguardClient(srv.path, nil)
	t.Cleanup(func() { _ = mg.Close() })
	runner.SetMemguardClient(mg)
	waitUntil(t, mg.Connected, "memguard client did not connect")

	// Drive memguard to warning pressure (level=2).
	srv.send(t, `{"type":"pressure","level":2,"swap_hot":false,"swap_frac":0.25}`)
	waitUntil(t, func() bool {
		lvl, _, _ := mg.PressureState()
		return lvl == 2
	}, "client did not observe warning pressure")

	t.Setenv("MANVI_FORGE_OFFLOAD", "1")
	t.Setenv("MANVI_FORGE_PRESSURE_ADMIT", "1")

	now := time.Now()
	makeCache := func(mutate func(st map[string]any)) string {
		c := healthyForgeCache(now)
		mutate(mustForgeStatusMap(t, c))
		return writeForgeCacheFile(t, t.TempDir(), c)
	}

	cases := []struct {
		name      string
		cachePath string
		wantSub   string
	}{
		{
			name: "paused",
			cachePath: makeCache(func(st map[string]any) {
				st["paused"] = true
				st["pause_reason"] = "thermal check"
			}),
			wantSub: "paused",
		},
		{
			name: "draining",
			cachePath: makeCache(func(st map[string]any) {
				st["draining"] = true
				st["drain_reason"] = "kernel upgrade"
			}),
			wantSub: "draining",
		},
		{
			name: "ci_lease_saturated",
			cachePath: makeCache(func(st map[string]any) {
				st["queue"] = []any{map[string]any{"id": "q1"}}
				st["lease_waiting"] = []any{
					map[string]any{"class": "heavy"},
					map[string]any{"class": "heavy"},
					map[string]any{"class": "heavy"},
					map[string]any{"class": "heavy"},
					map[string]any{"class": "heavy"},
				}
			}),
			wantSub: "queue is full (6/6)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("FORGE_ROUTE_CACHE_FILE", tc.cachePath)
			err := runner.memguardAdmissionFor(AdmissionOpLaunch)
			if err == nil || err.Code != ErrBusy || !err.Retryable {
				t.Fatalf("memguardAdmissionFor(%s) = %+v, want retryable E_BUSY refusal", tc.name, err)
			}
			if !strings.Contains(strings.ToLower(err.Message), strings.ToLower(tc.wantSub)) {
				t.Fatalf("memguardAdmissionFor(%s) message = %q, want substring %q", tc.name, err.Message, tc.wantSub)
			}
		})
	}
}
