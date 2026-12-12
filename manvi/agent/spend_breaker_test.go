package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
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

func TestNewLoopRequiresSessionID(t *testing.T) {
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	prov := replay.New(replay.Fixture{Provider: "mock"})

	for _, bad := range []string{"", "   ", "\t\n"} {
		_, err := NewLoop(Config{
			Provider:  prov,
			Model:     "m",
			MaxSteps:  4,
			SessionID: bad,
		}, b, log, reg)
		if err == nil {
			t.Fatalf("NewLoop(SessionID=%q) = nil error, want validation error", bad)
		}
	}

	if err := RecordSpendStep(t.TempDir(), "", "/tmp/repo", "m", llm.Usage{InputTokens: 1}, 100, 1, 1); err == nil {
		t.Fatal("RecordSpendStep with empty sessionID = nil, want error")
	}
}

func TestInspectSpendBreakerReportsHeadroom(t *testing.T) {
	cfgDir := t.TempDir()
	writeSpendBreakersJSON(t, cfgDir, true, 10.0, 2.5)
	if err := RecordSpendStep(cfgDir, "sess-acp-1", "/tmp/repo", "claude-sonnet-5", llm.Usage{InputTokens: 100}, 750_000_000, 1, 1); err != nil {
		t.Fatalf("RecordSpendStep: %v", err)
	}
	status, err := InspectSpendBreaker(cfgDir, "sess-acp-1")
	if err != nil {
		t.Fatalf("InspectSpendBreaker: %v", err)
	}
	if !status.Armed {
		t.Fatal("expected Armed=true")
	}
	if status.DailyRemainingUSD == nil || *status.DailyRemainingUSD < 9.24 || *status.DailyRemainingUSD > 9.26 {
		t.Fatalf("unexpected DailyRemainingUSD: %v", status.DailyRemainingUSD)
	}
	if status.SessionRemainingUSD == nil || *status.SessionRemainingUSD < 1.74 || *status.SessionRemainingUSD > 1.76 {
		t.Fatalf("unexpected SessionRemainingUSD: %v", status.SessionRemainingUSD)
	}
}
