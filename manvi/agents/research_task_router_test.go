//go:build research_task_router

package agents

import "testing"

func TestTaskRouterBypassWhenEnvUnsetOrZero(t *testing.T) {
	writer := Definition{Name: "builder", EnableWriteTools: true, Tier: TierHeavy}
	lowBlast := &BlastSignals{
		ImpactedFiles:   1,
		ImpactedSymbols: 2,
		AffectedTests:   2,
		MaxDistance:     1,
		Complete:        true,
	}
	highBlast := &BlastSignals{
		ImpactedFiles:   8,
		ImpactedSymbols: 20,
		AffectedTests:   4,
		MaxDistance:     4,
		Complete:        true,
	}

	for _, val := range []string{"", "0", "false"} {
		t.Setenv(ResearchTaskRouterEnv, val)
		if TaskRouterEnabled() {
			t.Fatalf("TaskRouterEnabled() = true for %q, want false", val)
		}
		got := RouteWithContext(DispatchContext{
			Role:        writer,
			ReadOnly:    false,
			Verdict:     false,
			Width:       1,
			Blast:       lowBlast,
			HasVerifier: true,
		})
		if got.Tier != TierHeavy || !got.Fallback || got.FanoutN != 1 || got.Mechanical {
			t.Fatalf("env=%q lowBlast: got %+v, want static TierHeavy fallback with N=1", val, got)
		}
		gotHigh := RouteWithContext(DispatchContext{
			Role:        writer,
			ReadOnly:    false,
			Verdict:     false,
			Width:       1,
			Blast:       highBlast,
			HasVerifier: true,
		})
		if gotHigh.Tier != TierHeavy || !gotHigh.Fallback || gotHigh.FanoutN != 1 {
			t.Fatalf("env=%q highBlast: got %+v, want static TierHeavy fallback with N=1", val, gotHigh)
		}
	}
}

func TestTaskRouterFallbackOnAbsentOrTimedOutBlast(t *testing.T) {
	t.Setenv(ResearchTaskRouterEnv, "1")
	writer := Definition{Name: "builder", EnableWriteTools: true, Tier: TierHeavy}

	for name, blast := range map[string]*BlastSignals{
		"nil blast": nil,
		"timed out": {
			ImpactedFiles:   1,
			ImpactedSymbols: 1,
			AffectedTests:   3,
			MaxDistance:     1,
			Complete:        true,
			TimedOut:        true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := RouteWithContext(DispatchContext{
				Role:        writer,
				ReadOnly:    false,
				Verdict:     false,
				Width:       1,
				Blast:       blast,
				HasVerifier: true,
			})
			want := Route(writer, false, false, 1)
			if got.Tier != want || !got.Fallback || got.FanoutN != 1 || got.Mechanical {
				t.Fatalf("got %+v, want static fallback %s with N=1", got, want)
			}
		})
	}
}

func TestTaskRouterDevMapBlastGating(t *testing.T) {
	t.Setenv(ResearchTaskRouterEnv, "1")
	writer := Definition{Name: "builder", EnableWriteTools: true, Tier: TierHeavy}

	cases := []struct {
		name           string
		blast          *BlastSignals
		hasVerifier    bool
		wantTier       Tier
		wantMechanical bool
		wantFanoutN    int
	}{
		{
			name: "localized test-covered mechanical edit routes to lite",
			blast: &BlastSignals{
				ImpactedFiles:   1,
				ImpactedSymbols: 3,
				AffectedTests:   2,
				MaxDistance:     1,
				Complete:        true,
			},
			hasVerifier:    true,
			wantTier:       TierLite,
			wantMechanical: true,
			wantFanoutN:    1,
		},
		{
			name: "boundary mechanical edit routes to lite",
			blast: &BlastSignals{
				ImpactedFiles:   2,
				ImpactedSymbols: 6,
				AffectedTests:   1,
				MaxDistance:     1,
				Complete:        true,
			},
			hasVerifier:    false,
			wantTier:       TierLite,
			wantMechanical: true,
			wantFanoutN:    1,
		},
		{
			name: "no affected tests reserves heavy",
			blast: &BlastSignals{
				ImpactedFiles:   1,
				ImpactedSymbols: 2,
				AffectedTests:   0,
				MaxDistance:     1,
				Complete:        true,
			},
			hasVerifier:    true,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    1,
		},
		{
			name: "incomplete blast reserves heavy",
			blast: &BlastSignals{
				ImpactedFiles:    1,
				ImpactedSymbols:  2,
				AffectedTests:    2,
				MaxDistance:      1,
				Complete:         false,
				UnavailableCount: 1,
			},
			hasVerifier:    true,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    1,
		},
		{
			name: "unavailable signals with complete=true still reserves heavy",
			blast: &BlastSignals{
				ImpactedFiles:    1,
				ImpactedSymbols:  2,
				AffectedTests:    2,
				MaxDistance:      1,
				Complete:         true,
				UnavailableCount: 1,
			},
			hasVerifier:    true,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    1,
		},
		{
			name: "moderate cross-module edit reserves heavy with N=1",
			blast: &BlastSignals{
				ImpactedFiles:   3,
				ImpactedSymbols: 8,
				AffectedTests:   2,
				MaxDistance:     2,
				Complete:        true,
			},
			hasVerifier:    true,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    1,
		},
		{
			name: "high-risk blast with verifier triggers selective N=2 fanout",
			blast: &BlastSignals{
				ImpactedFiles:   6,
				ImpactedSymbols: 14,
				AffectedTests:   3,
				MaxDistance:     3,
				Complete:        true,
			},
			hasVerifier:    true,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    2,
		},
		{
			name: "high-risk blast without verifier stays N=1",
			blast: &BlastSignals{
				ImpactedFiles:   6,
				ImpactedSymbols: 14,
				AffectedTests:   3,
				MaxDistance:     3,
				Complete:        true,
			},
			hasVerifier:    false,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    1,
		},
		{
			name: "negative blast counts are rejected as non-mechanical",
			blast: &BlastSignals{
				ImpactedFiles:   -1,
				ImpactedSymbols: 1,
				AffectedTests:   1,
				MaxDistance:     0,
				Complete:        true,
			},
			hasVerifier:    true,
			wantTier:       TierHeavy,
			wantMechanical: false,
			wantFanoutN:    1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RouteWithContext(DispatchContext{
				Role:        writer,
				ReadOnly:    false,
				Verdict:     false,
				Width:       1,
				Blast:       tc.blast,
				HasVerifier: tc.hasVerifier,
			})
			if got.Tier != tc.wantTier || got.Mechanical != tc.wantMechanical || got.FanoutN != tc.wantFanoutN {
				t.Fatalf("got %+v; want Tier=%s Mechanical=%v FanoutN=%d",
					got, tc.wantTier, tc.wantMechanical, tc.wantFanoutN)
			}
			if got.Fallback {
				t.Fatalf("unexpected fallback=true: %+v", got)
			}
		})
	}
}

func TestTaskRouterRespectsCeilingsAndNeverRoutesToMain(t *testing.T) {
	t.Setenv(ResearchTaskRouterEnv, "1")
	lowBlast := &BlastSignals{ImpactedFiles: 1, ImpactedSymbols: 2, AffectedTests: 2, MaxDistance: 1, Complete: true}
	highBlast := &BlastSignals{ImpactedFiles: 10, ImpactedSymbols: 30, AffectedTests: 5, MaxDistance: 4, Complete: true}

	// Writer capped at TierBasic stays on TierBasic even on low or high blast.
	cheapWriter := Definition{Name: "cheap-writer", EnableWriteTools: true, Tier: TierBasic}
	if got := RouteWithContext(DispatchContext{Role: cheapWriter, Blast: lowBlast}); got.Tier != TierBasic {
		t.Fatalf("cheapWriter lowBlast routed to %s, want basic", got.Tier)
	}
	if got := RouteWithContext(DispatchContext{Role: cheapWriter, Blast: highBlast, HasVerifier: true}); got.Tier != TierBasic {
		t.Fatalf("cheapWriter highBlast routed to %s, want basic", got.Tier)
	}

	// Unstated read-only role is capped by PermissionCeiling (TierLite) and never gets N=2.
	unstatedReader := Definition{Name: "reader"}
	gotRO := RouteWithContext(DispatchContext{Role: unstatedReader, Blast: highBlast, HasVerifier: true})
	if gotRO.Tier != TierLite || gotRO.FanoutN != 1 {
		t.Fatalf("unstatedReader got %+v, want TierLite N=1", gotRO)
	}

	// Role explicitly naming TierMain is clamped away from TierMain.
	mainRole := Definition{Name: "bad-main", EnableWriteTools: true, Tier: TierMain}
	if got := RouteWithContext(DispatchContext{Role: mainRole, Verdict: true, Blast: highBlast}); got.Tier == TierMain {
		t.Fatalf("verdict child routed to TierMain: %+v", got)
	}
	if got := RouteWithContext(DispatchContext{Role: mainRole, Blast: highBlast}); got.Tier == TierMain {
		t.Fatalf("write child routed to TierMain: %+v", got)
	}
}

func TestNextEscalationTierSkipsSameModelAndRespectsCeiling(t *testing.T) {
	defaultProfile := DefaultTierProfile()
	writer := Definition{Name: "builder", EnableWriteTools: true, Tier: TierHeavy}
	critic := Definition{Name: "critic", EnableWriteTools: false, Tier: TierAdvisor}
	reader := Definition{Name: "reader", EnableWriteTools: false} // PermissionCeiling = TierLite

	// Cheap-first write child on TierLite climbs to TierHeavy (sonnet -> opus).
	if next, ok := NextEscalationTier(defaultProfile, TierLite, writer); !ok || next != TierHeavy {
		t.Fatalf("NextEscalationTier(lite, writer) = %q, %v; want heavy, true", next, ok)
	}

	// Writer at TierHeavy cannot climb above role.Ceiling() (TierHeavy).
	if next, ok := NextEscalationTier(defaultProfile, TierHeavy, writer); ok {
		t.Fatalf("NextEscalationTier(heavy, writer) = %q, true; want false (ceiling)", next)
	}

	// Unstated reader at TierLite cannot climb above PermissionCeiling() (TierLite).
	if next, ok := NextEscalationTier(defaultProfile, TierLite, reader); ok {
		t.Fatalf("NextEscalationTier(lite, reader) = %q, true; want false (permission ceiling)", next)
	}

	// Critic at TierHeavy skips TierMain (both TierMain exclusion AND Same(opus)) and reaches TierAdvisor.
	if next, ok := NextEscalationTier(defaultProfile, TierHeavy, critic); !ok || next != TierAdvisor {
		t.Fatalf("NextEscalationTier(heavy, critic) = %q, %v; want advisor, true", next, ok)
	}

	// Deduplication via TierSpec.Same: when Lite and Heavy share the same model,
	// escalating from Lite must skip Heavy rather than re-running on a cold cache.
	sameLiteHeavy := TierProfile{
		TierBasic:   {Model: "haiku"},
		TierLite:    {Model: "sonnet"},
		TierHeavy:   {Model: " sonnet "}, // whitespace-padded identical model
		TierMain:    {Model: "opus"},
		TierAdvisor: {Model: "fable"},
	}
	if next, ok := NextEscalationTier(sameLiteHeavy, TierLite, writer); ok {
		t.Fatalf("expected TierSpec.Same to skip duplicate heavy model under writer ceiling, got %q", next)
	}
	if next, ok := NextEscalationTier(sameLiteHeavy, TierLite, critic); !ok || next != TierAdvisor {
		t.Fatalf("expected TierSpec.Same to skip heavy and TierMain to reach advisor, got %q, %v", next, ok)
	}
}

func TestEscalationStateClimbsAtMostOnce(t *testing.T) {
	profile := DefaultTierProfile()
	writer := Definition{Name: "builder", EnableWriteTools: true, Tier: TierHeavy}

	for _, trigger := range []EscalationTrigger{
		TriggerRepeatRefusal,
		TriggerProgressRefusal,
		TriggerVerificationFailure,
	} {
		t.Run(string(trigger), func(t *testing.T) {
			var state EscalationState
			to, ok := state.EscalateOnce(profile, TierLite, writer, trigger)
			if !ok || to != TierHeavy {
				t.Fatalf("first EscalateOnce(%s) = %q, %v; want heavy, true", trigger, to, ok)
			}
			// Second call must be refused even with a different trigger or lower tier.
			if to2, ok2 := state.EscalateOnce(profile, TierBasic, writer, TriggerVerificationFailure); ok2 {
				t.Fatalf("second EscalateOnce succeeded with %q; must climb at most once", to2)
			}
		})
	}
}
