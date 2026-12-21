package serve

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// TestHostResourceDirectivesScenarioMissingSensorDirectives reproduces
// SCENARIO_MISSING_SENSOR_DIRECTIVES: all underlying steward reasons, concrete
// build flags, and Forge offload status must appear in both structured fields
// and directive text.
func TestHostResourceDirectivesScenarioMissingSensorDirectives(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.SetForgeStatusSource(func() ForgeStatus {
		return ForgeStatus{Available: false, Tier: "severe", Reason: "forge tier is severe"}
	})

	// All four core sensors missing plus an explicit pressure_level missing entry.
	missingAll := HostResourceSample{
		Missing: []string{sensorPressureLevel},
	}
	st := steward.Observe(missingAll)
	if st.Tier != ResourceTierSevere {
		t.Fatalf("tier = %q, want severe", st.Tier)
	}
	if len(st.Reasons) == 0 {
		t.Fatalf("expected non-empty steward status reasons, got %+v", st)
	}

	dirs := steward.Directives()
	if dirs.Tier != ResourceTierSevere {
		t.Fatalf("directives tier = %q, want severe", dirs.Tier)
	}
	if dirs.ForgeOffloadStatus != "unavailable: forge tier is severe" {
		t.Fatalf("ForgeOffloadStatus = %q, want %q", dirs.ForgeOffloadStatus, "unavailable: forge tier is severe")
	}
	wantFlags := []string{"GOFLAGS=-p=1", "CARGO_BUILD_JOBS=1", "MAKEFLAGS=-j1"}
	if !slices.Equal(dirs.RecommendedFlags, wantFlags) {
		t.Fatalf("RecommendedFlags = %v, want %v", dirs.RecommendedFlags, wantFlags)
	}
	for _, reason := range st.Reasons {
		if !slices.Contains(dirs.Reasons, reason) {
			t.Errorf("Directives().Reasons missing steward reason %q (got %v)", reason, dirs.Reasons)
		}
		if !strings.Contains(dirs.Hint, reason) {
			t.Errorf("Directives().Hint missing steward reason %q:\n%s", reason, dirs.Hint)
		}
	}
	for _, flag := range wantFlags {
		if !strings.Contains(dirs.Hint, flag) {
			t.Errorf("Directives().Hint missing concrete flag %q:\n%s", flag, dirs.Hint)
		}
	}
	if !strings.Contains(dirs.Hint, "unavailable: forge tier is severe") {
		t.Errorf("Directives().Hint missing Forge offload status:\n%s", dirs.Hint)
	}

	var throttle *HostResourceDirective
	for i := range dirs.Directives {
		if dirs.Directives[i].Code == DirectiveThrottleConcurrency {
			throttle = &dirs.Directives[i]
			break
		}
	}
	if throttle == nil {
		t.Fatalf("missing %q directive in %+v", DirectiveThrottleConcurrency, dirs.Directives)
	}
	for _, reason := range st.Reasons {
		if !slices.Contains(throttle.Reasons, reason) {
			t.Errorf("throttle directive Reasons missing %q (got %v)", reason, throttle.Reasons)
		}
		if !strings.Contains(throttle.Message, reason) {
			t.Errorf("throttle directive Message missing %q:\n%s", reason, throttle.Message)
		}
	}
	if !slices.Equal(throttle.RecommendedFlags, wantFlags) {
		t.Errorf("throttle directive RecommendedFlags = %v, want %v", throttle.RecommendedFlags, wantFlags)
	}
	if throttle.ForgeOffloadStatus != "unavailable: forge tier is severe" {
		t.Errorf("throttle directive ForgeOffloadStatus = %q", throttle.ForgeOffloadStatus)
	}
}

func TestApplyResourceDirectivesBannerIncludesReasonsFlagsAndForgeStatus(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.SetForgeStatusSource(func() ForgeStatus {
		return ForgeStatus{Available: true, Tier: "clear", Reason: "forge tier clear available"}
	})
	for range 3 {
		steward.Observe(elevatedMemSample())
	}

	inner := &recordingTurnSession{scriptedSupervisorSession: newScriptedSupervisorSession(9101)}
	sup := newSupervisedSession(inner, SupervisorConfig{
		RunID:   "run-banner-1",
		Steward: steward,
	})

	if err := sup.StartTurn(context.Background(), "run build"); err != nil {
		t.Fatal(err)
	}
	got := inner.startPrompts[0]
	if !containsAll(got,
		"[host-resource-directive:",
		"code=throttle_concurrency",
		"tier=elevated",
		"recommended_max_parallel=1",
		"reasons=mem_avail_mib=",
		"flags=GOFLAGS=-p=1,CARGO_BUILD_JOBS=1,MAKEFLAGS=-j1",
		"forge_offload=available (tier clear)",
		"run build",
	) {
		t.Fatalf("turn-boundary banner missing structured diagnostics:\n%s", got)
	}
}

func TestSupervisedSessionMidTurnEscalationAdvisoriesAndDeduplication(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.SetForgeStatusSource(func() ForgeStatus {
		return ForgeStatus{Available: false, Reason: "forge unreachable"}
	})
	steward.Observe(calmSample())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	inner := newScriptedSupervisorSession(
		9201,
		codingagent.Event{TurnID: "turn-1", Text: "step 1"},
		codingagent.Event{TurnID: "turn-1", Text: "step 2"},
		codingagent.Event{TurnID: "turn-1", Text: "step 3"},
		codingagent.Event{TurnID: "turn-1", Status: "completed"},
	)
	sup := newSupervisedSession(inner, SupervisorConfig{
		RunID:   "run-midturn-1",
		Steward: steward,
		Cancel:  cancel,
	})

	// 1. Clear tier: provider event flows through unmodified.
	ev1, err := sup.Next(ctx)
	if err != nil {
		t.Fatalf("step 1 err = %v", err)
	}
	if ev1.Text != "step 1" || ev1.ResourceAdvisory != nil {
		t.Fatalf("expected normal step 1 event, got %+v", ev1)
	}

	// 2. Escalate clear -> elevated mid-turn (3 samples).
	for range 3 {
		steward.Observe(elevatedMemSample())
	}
	advElev, err := sup.Next(ctx)
	if err != nil {
		t.Fatalf("mid-turn elevated advisory must not error, got %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("mid-turn elevated advisory must not cancel turn: %v", ctx.Err())
	}
	if advElev.Status != "" {
		t.Fatalf("mid-turn advisory must be non-terminal, got status=%q", advElev.Status)
	}
	if advElev.ResourceAdvisory == nil {
		t.Fatalf("expected typed ResourceAdvisory on mid-turn escalation, got %+v", advElev)
	}
	if advElev.ResourceAdvisory.Tier != string(ResourceTierElevated) {
		t.Fatalf("advisory tier = %q, want elevated", advElev.ResourceAdvisory.Tier)
	}
	if !containsAll(advElev.Text, "[host-resource-advisory:", "tier=elevated", "mem_avail_mib=", "GOFLAGS=-p=1", "forge_offload=unavailable: forge unreachable") {
		t.Fatalf("advisory text missing expected details: %q", advElev.Text)
	}

	// Telemetry must be refreshed with structured fields without stalling/repeating.
	snap := sup.Snapshot()
	if snap.Stalled || snap.Repeated {
		t.Fatalf("advisory tripped stall/repeat: %+v", snap)
	}
	if snap.ResourceTier != ResourceTierElevated || len(snap.ResourceReasons) == 0 || len(snap.ResourceRecommendedFlags) == 0 || snap.ForgeOffloadStatus == "" {
		t.Fatalf("SupervisorTelemetry missing structured fields: %+v", snap)
	}

	// 3. Repeated elevated samples with fluctuating metric values must be deduplicated.
	fluctuating := elevatedMemSample()
	fluctuating.MemAvailMiB = float64Ptr(1500)
	steward.Observe(fluctuating)
	fluctuating.MemAvailMiB = float64Ptr(1490)
	steward.Observe(fluctuating)

	ev2, err := sup.Next(ctx)
	if err != nil {
		t.Fatalf("step 2 err = %v", err)
	}
	if ev2.Text != "step 2" || ev2.ResourceAdvisory != nil {
		t.Fatalf("expected deduplicated step 2 event, got %+v", ev2)
	}

	// 4. Escalate elevated -> severe mid-turn (3 severe samples).
	for range 3 {
		steward.Observe(severeMemSample())
	}
	advSevere, err := sup.Next(ctx)
	if err != nil {
		t.Fatalf("mid-turn severe advisory must not error, got %v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("mid-turn severe advisory must not cancel turn: %v", ctx.Err())
	}
	if advSevere.Status != "" || advSevere.ResourceAdvisory == nil || advSevere.ResourceAdvisory.Tier != string(ResourceTierSevere) {
		t.Fatalf("expected non-terminal severe advisory, got %+v", advSevere)
	}
	if !slices.Contains(advSevere.ResourceAdvisory.Codes, DirectivePauseNewLaunches) || !slices.Contains(advSevere.ResourceAdvisory.Codes, DirectiveThrottleConcurrency) {
		t.Fatalf("severe advisory missing expected codes: %v", advSevere.ResourceAdvisory.Codes)
	}

	// 5. Repeated severe sample is deduplicated; remaining provider events complete cleanly.
	steward.Observe(severeMemSample())
	ev3, err := sup.Next(ctx)
	if err != nil || ev3.Text != "step 3" || ev3.ResourceAdvisory != nil {
		t.Fatalf("expected step 3, got ev=%+v err=%v", ev3, err)
	}
	evDone, err := sup.Next(ctx)
	if err != nil || evDone.Status != "completed" {
		t.Fatalf("expected completed event, got ev=%+v err=%v", evDone, err)
	}

	// 6. ManagedContinueResult carries structured fields via applyTelemetry.
	job := &managedJob{supervisor: sup}
	var contRes ManagedContinueResult
	job.applyTelemetry(&contRes)
	if len(contRes.ResourceReasons) == 0 || len(contRes.ResourceRecommendedFlags) == 0 || contRes.ForgeOffloadStatus != "unavailable: forge unreachable" {
		t.Fatalf("ManagedContinueResult missing structured slowdown telemetry: %+v", contRes)
	}
}

func TestStructuredSlowdownFieldsOmitEmptyWhenClear(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	dirs := steward.Directives()
	b, err := json.Marshal(dirs)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	for _, omitted := range []string{`"reasons"`, `"recommended_flags"`, `"forge_offload_status"`} {
		if strings.Contains(raw, omitted) {
			t.Errorf("clear unobserved HostResourceDirectivesResult unexpectedly serialized %s: %s", omitted, raw)
		}
	}

	var tel SupervisorTelemetry
	tb, err := json.Marshal(tel)
	if err != nil {
		t.Fatal(err)
	}
	traw := string(tb)
	for _, omitted := range []string{`"resource_reasons"`, `"resource_recommended_flags"`, `"forge_offload_status"`} {
		if strings.Contains(traw, omitted) {
			t.Errorf("empty SupervisorTelemetry unexpectedly serialized %s: %s", omitted, traw)
		}
	}
}
