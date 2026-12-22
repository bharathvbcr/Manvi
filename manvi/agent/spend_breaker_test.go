package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func writeSpendBreakersJSON(t *testing.T, dir string, enabled bool, daily, sess float64) {
	t.Helper()
	cfg := spendBreakerConfig{
		Enabled:       enabled,
		DailyCapUSD:   &daily,
		SessionCapUSD: &sess,
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal breakers: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, spendBreakersFile), raw, 0o600); err != nil {
		t.Fatalf("write breakers: %v", err)
	}
}

func TestSpendBreakerRecordsLiveStepsAndEnforcesSessionIsolation(t *testing.T) {
	cfgDir := t.TempDir()
	writeSpendBreakersJSON(t, cfgDir, true, 25.0, 1.0)

	// Step 1 costs $1.20 (> $1.00 session cap, < $25.00 daily cap).
	// Because it returns a tool call, the loop will try to enter step 2 and must be halted.
	h := build(t, []replay.Turn{
		toolTurn("c1", "noop", `{}`),
		textTurn("should not run"),
	}, func(c *Config) {
		c.SessionID = "sess-runaway"
		c.RepoPath = "/tmp/repo-a"
		c.SpendConfigDir = cfgDir
		c.Price = func(_ llm.Usage) (int64, error) {
			return 1_200_000_000, nil // $1.20
		}
	})

	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "noop", Description: "test noop"},
		ReadOnly: true,
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("register tool: %v", err)
	}

	_, runErr := h.loop.Run(context.Background(), userMsg("go"))
	if !errors.Is(runErr, ErrSpendBreakerTripped) {
		t.Fatalf("expected ErrSpendBreakerTripped on step 2, got %v", runErr)
	}
	if h.provider.Remaining() != 1 {
		t.Fatalf("expected 1 unplayed turn (step 2 blocked), got %d remaining", h.provider.Remaining())
	}

	// Verify live spend journal contains the recorded step.
	journalBytes, err := os.ReadFile(filepath.Join(cfgDir, spendLiveJournalFile))
	if err != nil {
		t.Fatalf("read live journal: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(journalBytes)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 journal line, got %d", len(lines))
	}
	var ev liveSpendEvent
	if err := json.Unmarshal([]byte(lines[0]), &ev); err != nil {
		t.Fatalf("unmarshal journal line: %v", err)
	}
	if ev.SessionID != "sess-runaway" || ev.CostNanoUSD != 1_200_000_000 || ev.AgentKind != "manvi" {
		t.Fatalf("unexpected live spend event: %+v", ev)
	}

	// Sibling session must NOT be blocked by sess-runaway's per-session cap
	// because today's total ($1.20) is well below the $25.00 daily cap.
	if err := CheckSpendBreaker(cfgDir, "sess-sibling"); err != nil {
		t.Fatalf("sibling session must not be blocked: %v", err)
	}

	// Tripped session stays blocked on a new turn until breaker is disabled.
	if err := CheckSpendBreaker(cfgDir, "sess-runaway"); !errors.Is(err, ErrSpendBreakerTripped) {
		t.Fatalf("expected sess-runaway to remain blocked, got %v", err)
	}

	// Disabling the breaker in Settings takes effect immediately.
	writeSpendBreakersJSON(t, cfgDir, false, 25.0, 1.0)
	if err := CheckSpendBreaker(cfgDir, "sess-runaway"); err != nil {
		t.Fatalf("disabling breaker should immediately unblock, got %v", err)
	}
}

func TestSpendBreakerDailyCapAndSnapshotPlusJournalDelta(t *testing.T) {
	cfgDir := t.TempDir()
	writeSpendBreakersJSON(t, cfgDir, true, 5.0, 10.0)

	// Snapshot has $4.50 already spent today by another repo/tool.
	snap := spendSnapshot{
		DayUTC:            time.Now().UTC().Format("2006-01-02"),
		TodayCostNanoUSD:  4_500_000_000,
		Sessions:          map[string]uint64{"claude-other": 4_500_000_000},
		LiveJournalOffset: 0,
		UpdatedAtMs:       uint64(time.Now().UnixMilli()),
	}
	rawSnap, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, spendSnapshotFile), rawSnap, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}

	// Before adding $0.60, $4.50 < $5.00 is allowed.
	if err := CheckSpendBreaker(cfgDir, "manvi-sess-2"); err != nil {
		t.Fatalf("expected under daily cap to pass, got %v", err)
	}

	// Record $0.60 live step -> combined $5.10 >= $5.00 daily cap.
	if err := RecordSpendStep(cfgDir, "manvi-sess-2", "/tmp/repo-b", "gemini-2.5-pro", llm.Usage{InputTokens: 100}, 600_000_000, 1, 1); err != nil {
		t.Fatalf("RecordSpendStep: %v", err)
	}
	if err := CheckSpendBreaker(cfgDir, "manvi-sess-3"); !errors.Is(err, ErrSpendBreakerTripped) {
		t.Fatalf("expected daily cap to block new session, got %v", err)
	}
}

func TestSpendBreakerFailsClosedOnCorruptFiles(t *testing.T) {
	cfgDir := t.TempDir()

	// Corrupt spend-breakers.json -> fail closed.
	if err := os.WriteFile(filepath.Join(cfgDir, spendBreakersFile), []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write corrupt breakers: %v", err)
	}
	if err := CheckSpendBreaker(cfgDir, "s1"); !errors.Is(err, ErrSpendBreakerTripped) {
		t.Fatalf("corrupt spend-breakers.json must fail closed, got %v", err)
	}

	// Valid armed breakers + corrupt spend-snapshot.json -> fail closed.
	writeSpendBreakersJSON(t, cfgDir, true, 25.0, 5.0)
	if err := os.WriteFile(filepath.Join(cfgDir, spendSnapshotFile), []byte("{broken"), 0o600); err != nil {
		t.Fatalf("write corrupt snapshot: %v", err)
	}
	if err := CheckSpendBreaker(cfgDir, "s1"); !errors.Is(err, ErrSpendBreakerTripped) {
		t.Fatalf("corrupt spend-snapshot.json must fail closed, got %v", err)
	}

	// Disabling breakers immediately overrides corrupt snapshot.
	writeSpendBreakersJSON(t, cfgDir, false, 25.0, 5.0)
	if err := CheckSpendBreaker(cfgDir, "s1"); err != nil {
		t.Fatalf("disabled breaker should allow even with corrupt snapshot, got %v", err)
	}
}

func clearWaylodeSpendEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"WAYLODE_HOME",
		"WAYLODE_CONFIG_DIR",
		"WAYLODE_STATE_DIR",
		"WAYLODE_TOOL_CONFIG",
		"GITPULSE_TOOL_CONFIG",
	} {
		t.Setenv(k, "")
	}
}

func TestSpendBreakerHonorsWaylodeHomeAndCategoryOverrides(t *testing.T) {
	t.Run("WAYLODE_HOME splits config and state subdirectories", func(t *testing.T) {
		clearWaylodeSpendEnv(t)
		home := t.TempDir()
		t.Setenv("WAYLODE_HOME", home)

		cfgDir := filepath.Join(home, "config")
		stateDir := filepath.Join(home, "state")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeSpendBreakersJSON(t, cfgDir, true, 2.0, 1.0)

		if err := RecordSpendStep("", "sess-home", "/tmp/repo", "claude-sonnet-4-6", llm.Usage{InputTokens: 10}, 1_100_000_000, 1, 1); err != nil {
			t.Fatalf("RecordSpendStep: %v", err)
		}
		if _, err := os.Stat(filepath.Join(stateDir, spendLiveJournalFile)); err != nil {
			t.Fatalf("expected live journal in WAYLODE_HOME/state: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cfgDir, spendLiveJournalFile)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("did not expect live journal in WAYLODE_HOME/config, err=%v", err)
		}
		if err := CheckSpendBreaker("", "sess-home"); !errors.Is(err, ErrSpendBreakerTripped) {
			t.Fatalf("expected session cap to trip via WAYLODE_HOME, got %v", err)
		}
	})

	t.Run("WAYLODE_CONFIG_DIR and WAYLODE_STATE_DIR override WAYLODE_HOME", func(t *testing.T) {
		clearWaylodeSpendEnv(t)
		waylodeHome := t.TempDir()
		cfgDir := t.TempDir()
		stateDir := t.TempDir()
		t.Setenv("WAYLODE_HOME", waylodeHome)
		t.Setenv("WAYLODE_CONFIG_DIR", cfgDir)
		t.Setenv("WAYLODE_STATE_DIR", stateDir)

		writeSpendBreakersJSON(t, cfgDir, true, 3.0, 5.0)
		snap := spendSnapshot{
			DayUTC:           time.Now().UTC().Format("2006-01-02"),
			TodayCostNanoUSD: 3_500_000_000,
		}
		raw, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, spendSnapshotFile), raw, 0o600); err != nil {
			t.Fatal(err)
		}

		gotCfg, gotState, explicit, err := resolveSpendDirs("")
		if err != nil {
			t.Fatalf("resolveSpendDirs: %v", err)
		}
		if gotCfg != cfgDir || gotState != stateDir || !explicit {
			t.Fatalf("got (%q, %q, %v), want (%q, %q, true)", gotCfg, gotState, explicit, cfgDir, stateDir)
		}
		if err := CheckSpendBreaker("", "sess-cat"); !errors.Is(err, ErrSpendBreakerTripped) {
			t.Fatalf("expected daily cap to trip via WAYLODE_CONFIG_DIR+WAYLODE_STATE_DIR, got %v", err)
		}
	})

	t.Run("relative WAYLODE_* overrides fail closed", func(t *testing.T) {
		for _, envKey := range []string{"WAYLODE_HOME", "WAYLODE_CONFIG_DIR", "WAYLODE_STATE_DIR"} {
			t.Run(envKey, func(t *testing.T) {
				clearWaylodeSpendEnv(t)
				t.Setenv(envKey, "relative/path")
				if err := CheckSpendBreaker("", "sess-rel"); !errors.Is(err, ErrSpendBreakerTripped) {
					t.Fatalf("expected %s relative path to fail closed, got %v", envKey, err)
				}
			})
		}
	})
}

func TestSpendBreakerLinuxXDGSplitAndLegacyFallback(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux XDG split defaults apply on Linux")
	}
	clearWaylodeSpendEnv(t)
	xdgCfg := t.TempDir()
	xdgState := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_STATE_HOME", xdgState)

	cfgDir, stateDir, explicit, err := resolveSpendDirs("")
	if err != nil {
		t.Fatalf("resolveSpendDirs: %v", err)
	}
	if explicit {
		t.Fatalf("expected explicit=false for XDG defaults")
	}
	if cfgDir != filepath.Join(xdgCfg, "waylode") {
		t.Fatalf("cfgDir = %q, want %q", cfgDir, filepath.Join(xdgCfg, "waylode"))
	}
	if stateDir != filepath.Join(xdgState, "waylode") {
		t.Fatalf("stateDir = %q, want %q", stateDir, filepath.Join(xdgState, "waylode"))
	}

	// Legacy profile: spend-breakers.json AND spend-snapshot.json still reside in XDG_CONFIG_HOME/waylode.
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeSpendBreakersJSON(t, cfgDir, true, 4.0, 10.0)
	snap := spendSnapshot{
		DayUTC:           time.Now().UTC().Format("2006-01-02"),
		TodayCostNanoUSD: 4_500_000_000,
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, spendSnapshotFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Read fallback should pick up legacy spend-snapshot.json from configDir and trip the daily cap.
	if err := CheckSpendBreaker("", "sess-legacy"); !errors.Is(err, ErrSpendBreakerTripped) {
		t.Fatalf("expected legacy config-dir fallback to trip daily cap, got %v", err)
	}

	// Once stateDir has its own snapshot, stateDir wins over legacy configDir.
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	freshSnap := spendSnapshot{
		DayUTC:           time.Now().UTC().Format("2006-01-02"),
		TodayCostNanoUSD: 500_000_000, // $0.50 < $4.00
	}
	freshRaw, err := json.Marshal(freshSnap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, spendSnapshotFile), freshRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckSpendBreaker("", "sess-fresh"); err != nil {
		t.Fatalf("expected stateDir snapshot ($0.50) to take precedence over legacy configDir, got %v", err)
	}
}

// A test that names no Waylode folder must not touch the one belonging to
// whoever runs the suite: these tests once wrote years of fake spend into it.
func TestRecordSpendStepInATestLeavesTheRealJournalAlone(t *testing.T) {
	clearWaylodeSpendEnv(t)
	_, stateDir, explicit, err := resolveSpendDirs("")
	if err != nil {
		t.Fatal(err)
	}
	if !inTestWithRealHome(explicit) {
		t.Fatal("the default folder is not recognised as the real one")
	}
	session := "manvi-real-journal-probe-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	// Priced at the least that is recorded, in case the guard is broken.
	if err := RecordSpendStep("", session, "", "test", llm.Usage{}, 1, 1, 1); err != nil {
		t.Fatal(err)
	}
	raw, err := fs.ReadFile(os.DirFS(stateDir), spendLiveJournalFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), session) {
		t.Fatalf("the test wrote to the real journal in %s", stateDir)
	}

	// A test that moves its home gets the ordinary behaviour, in that home.
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		t.Setenv(key, home)
	}
	_, stateDir, _, err = resolveSpendDirs("")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RecordSpendStep("", session, "", "test", llm.Usage{}, 1, 1, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, spendLiveJournalFile)); err != nil {
		t.Fatalf("no journal in the test's own home: %v", err)
	}
}
