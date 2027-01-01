package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

type failingBudgetStore struct {
	managedStore
	listErr   error
	appendErr error
}

func (f *failingBudgetStore) EvidenceList(context.Context, string) ([]store.EvidenceRow, bool, error) {
	if f.listErr != nil {
		return nil, false, f.listErr
	}
	return nil, false, nil
}

func (f *failingBudgetStore) EvidenceAppend(context.Context, string, string, string, string, json.RawMessage) (int64, error) {
	if f.appendErr != nil {
		return 0, f.appendErr
	}
	return 1, nil
}

type stubCreditAuthorizer struct {
	res RelayCreditAuthResult
	err error
}

func (s stubCreditAuthorizer) AuthorizeSpend(context.Context, RelayCreditAuthRequest) (RelayCreditAuthResult, error) {
	return s.res, s.err
}

func assertWireError(t *testing.T, label string, err error, wantCode string, wantRetryable bool, wantReason string, wantRetryAfter bool) {
	t.Helper()
	assertWireFields(t, label, wireError(t, label, err), wantCode, wantRetryable, wantReason, wantRetryAfter)
}

// wireError is err as the host sends it.
func wireError(t *testing.T, label string, err error) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: got nil error, want one", label)
	}
	wire := workbenchHostError(label, err)
	if wire == nil {
		t.Fatalf("%s: workbenchHostError returned nil for %v", label, err)
	}
	return wire
}

func assertWireFields(t *testing.T, label string, wire *Error, wantCode string, wantRetryable bool, wantReason string, wantRetryAfter bool) {
	t.Helper()
	if wire.Code != wantCode {
		t.Errorf("%s: code = %q, want %q (err=%+v)", label, wire.Code, wantCode, wire)
	}
	if wire.Retryable != wantRetryable {
		t.Errorf("%s: retryable = %v, want %v (err=%+v)", label, wire.Retryable, wantRetryable, wire)
	}
	if wire.Reason != wantReason {
		t.Errorf("%s: reason = %q, want %q (err=%+v)", label, wire.Reason, wantReason, wire)
	}
	if wantRetryAfter {
		if wire.RetryAfterMs <= 0 || wire.RetryAfterMs > 60_000 {
			t.Errorf("%s: retry_after_ms = %d, want bounded positive (1..60000)", label, wire.RetryAfterMs)
		}
	} else if wire.RetryAfterMs != 0 {
		t.Errorf("%s: retry_after_ms = %d, want 0 (omitted for non-retryable)", label, wire.RetryAfterMs)
	}
}

func TestErrorWireJSONOmitEmpty(t *testing.T) {
	plain := &Error{Code: ErrBadRequest, Message: "bad"}
	raw, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "reason") || strings.Contains(string(raw), "retry_after_ms") {
		t.Fatalf("empty optional fields should be omitted, got %s", raw)
	}

	enriched := &Error{
		Code:         ErrBusy,
		Message:      "busy",
		Retryable:    true,
		Reason:       ReasonSessionCapReached,
		RetryAfterMs: retryAfterSessionCapMs,
	}
	raw, err = json.Marshal(enriched)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["reason"] != ReasonSessionCapReached {
		t.Fatalf("decoded reason = %v, want %q", decoded["reason"], ReasonSessionCapReached)
	}
	if int(decoded["retry_after_ms"].(float64)) != retryAfterSessionCapMs {
		t.Fatalf("decoded retry_after_ms = %v, want %d", decoded["retry_after_ms"], retryAfterSessionCapMs)
	}
}

func TestManagedRunnerPrepareBudgetAndStoreErrors(t *testing.T) {
	key := budgetTestKey()
	now := time.UnixMilli(1_900_000_000_000)

	newRunner := func(st managedStore, credit RelayCreditAuthorizer) *ManagedRunner {
		r := &ManagedRunner{
			client:        st,
			jobs:          map[string]*managedJob{},
			history:       map[string]*runHistoryEntry{},
			budgetKey:     &key,
			requireBudget: true,
			now:           func() time.Time { return now },
		}
		if credit != nil {
			r.creditAuthorizer = func() RelayCreditAuthorizer { return credit }
		}
		return r
	}

	t.Run("missing envelope returns E_BUDGET_REFUSED", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{}, nil)
		_, err := r.Prepare(context.Background(), managedPrepareInput("run-missing-env"))
		assertWireError(t, "missing envelope", err, ErrBudgetRefused, false, ReasonBudgetEnvelopeMissing, false)
	})

	t.Run("invalid envelope returns E_BUDGET_REFUSED without leaking token", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{}, nil)
		badTok := BudgetEnvelopePrefix + "forged-payload.forged-sig"
		raw, _ := json.Marshal(map[string]any{
			"id":                "run-bad-env",
			"request_id":        "req-bad-env",
			"expected_revision": 1,
			"budget_envelope":   badTok,
		})
		_, err := r.Prepare(context.Background(), raw)
		wire := wireError(t, "invalid envelope", err)
		assertWireFields(t, "invalid envelope", wire, ErrBudgetRefused, false, ReasonBudgetEnvelopeInvalid, false)
		if strings.Contains(wire.Message, badTok) {
			t.Fatalf("raw budget envelope leaked in wire message: %q", wire.Message)
		}
	})

	t.Run("expired envelope returns E_BUDGET_REFUSED with expired reason", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{}, nil)
		tok, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
			V:               1,
			RootTaskID:      "task-exp",
			RemainingDepth:  2,
			RemainingSpawns: 4,
			USDCeilingNano:  1_000_000_000,
			ExpiresAtMs:     uint64(now.UnixMilli() - 1000),
			Issuer:          "desktop",
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{
			"id":                "run-exp",
			"request_id":        "req-exp",
			"expected_revision": 1,
			"budget_envelope":   tok,
		})
		_, err = r.Prepare(context.Background(), raw)
		assertWireError(t, "expired envelope", err, ErrBudgetRefused, false, ReasonBudgetEnvelopeExpired, false)
	})

	t.Run("usd ceiling exceeded returns E_BUDGET_REFUSED", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{}, nil)
		tok, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
			V:               1,
			RootTaskID:      "task-usd",
			RemainingDepth:  2,
			RemainingSpawns: 4,
			USDCeilingNano:  500_000_000,
			ExpiresAtMs:     uint64(now.UnixMilli() + 60_000),
			Issuer:          "desktop",
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{
			"id":                  "run-usd",
			"request_id":          "req-usd",
			"expected_revision":   1,
			"budget_envelope":     tok,
			"estimated_cost_nano": 600_000_000,
		})
		_, err = r.Prepare(context.Background(), raw)
		assertWireError(t, "usd ceiling", err, ErrBudgetRefused, false, ReasonBudgetUSDCeiling, false)
	})

	t.Run("relay credit denial returns E_BUDGET_REFUSED", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{}, stubCreditAuthorizer{
			res: RelayCreditAuthResult{Allowed: false, ReasonCode: "no_credits", Message: "insufficient balance"},
		})
		tok, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
			V:               1,
			RootTaskID:      "task-relay",
			RemainingDepth:  2,
			RemainingSpawns: 4,
			USDCeilingNano:  5_000_000_000,
			ExpiresAtMs:     uint64(now.UnixMilli() + 60_000),
			Issuer:          "desktop",
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{
			"id":                  "run-relay",
			"request_id":          "req-relay",
			"expected_revision":   1,
			"budget_envelope":     tok,
			"estimated_cost_nano": 100_000_000,
		})
		_, err = r.Prepare(context.Background(), raw)
		assertWireError(t, "relay credit denied", err, ErrBudgetRefused, false, ReasonBudgetCreditDenied, false)
	})

	t.Run("store read failure returns E_STORE_ERROR", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{listErr: errors.New("sqlite locked")}, nil)
		tok, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
			V:               1,
			RootTaskID:      "task-read-err",
			RemainingDepth:  2,
			RemainingSpawns: 4,
			USDCeilingNano:  5_000_000_000,
			ExpiresAtMs:     uint64(now.UnixMilli() + 60_000),
			Issuer:          "desktop",
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.authorizeBudgetEnvelope(context.Background(), "req-read-err", tok, 100)
		assertWireError(t, "store read error", err, ErrStoreError, false, "", false)
	})

	t.Run("store write failure returns E_STORE_ERROR", func(t *testing.T) {
		r := newRunner(&failingBudgetStore{appendErr: errors.New("disk full")}, nil)
		tok, err := SignBudgetEnvelope(BudgetEnvelopeClaims{
			V:               1,
			RootTaskID:      "task-write-err",
			RemainingDepth:  2,
			RemainingSpawns: 4,
			USDCeilingNano:  5_000_000_000,
			ExpiresAtMs:     uint64(now.UnixMilli() + 60_000),
			Issuer:          "desktop",
		}, key)
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.authorizeBudgetEnvelope(context.Background(), "req-write-err", tok, 100)
		assertWireError(t, "store write error", err, ErrStoreError, false, "", false)
	})
}

func TestManagedRunnerPrepareClosedAndSessionCap(t *testing.T) {
	t.Run("closed runner returns E_CLOSED", func(t *testing.T) {
		r := &ManagedRunner{
			jobs:    map[string]*managedJob{},
			history: map[string]*runHistoryEntry{},
			closed:  true,
		}
		_, err := r.Prepare(context.Background(), managedPrepareInput("run-closed"))
		assertWireError(t, "closed managed runner", err, ErrClosed, false, ReasonRunnerClosed, false)
	})

	t.Run("MaxManagedSessions returns retryable E_BUSY with session_cap_reached", func(t *testing.T) {
		r := &ManagedRunner{
			jobs:    map[string]*managedJob{},
			history: map[string]*runHistoryEntry{},
		}
		occupy(r, MaxManagedSessions)
		_, err := r.Prepare(context.Background(), managedPrepareInput("run-cap"))
		assertWireError(t, "managed session cap", err, ErrBusy, true, ReasonSessionCapReached, true)
	})
}

func TestMaviStartCapRefusalsReturnBusy(t *testing.T) {
	dir := t.TempDir()

	t.Run("pre-factory maxMaviSessions guard", func(t *testing.T) {
		r := &ManagedRunner{
			jobs:         map[string]*managedJob{},
			history:      map[string]*runHistoryEntry{},
			maviSessions: map[string]*maviSessionEntry{},
			factory: func(context.Context, codingagent.Options) (ManagedSession, error) {
				t.Fatal("factory should not be called when already at maxMaviSessions")
				return nil, nil
			},
		}
		for i := range maxMaviSessions {
			r.maviSessions[fmt.Sprintf("live-%d", i)] = &maviSessionEntry{
				id:   fmt.Sprintf("live-%d", i),
				done: make(chan struct{}),
			}
		}
		raw, _ := json.Marshal(MaviStartParams{
			SessionID: "over-cap-1",
			Provider:  "codex",
			Cwd:       dir,
		})
		_, err := r.MaviStart(context.Background(), raw)
		assertWireError(t, "mavi pre-factory cap", err, ErrBusy, true, ReasonMaviCapReached, true)
	})

	t.Run("post-factory race maxMaviSessions guard", func(t *testing.T) {
		prov := newFakeMaviProvider(4242)
		var r *ManagedRunner
		r = &ManagedRunner{
			jobs:         map[string]*managedJob{},
			history:      map[string]*runHistoryEntry{},
			maviSessions: map[string]*maviSessionEntry{},
			factory: func(context.Context, codingagent.Options) (ManagedSession, error) {
				// Simulate concurrent sessions filling the cap while factory was spawning.
				r.mu.Lock()
				for i := range maxMaviSessions {
					r.maviSessions[fmt.Sprintf("race-%d", i)] = &maviSessionEntry{
						id:   fmt.Sprintf("race-%d", i),
						done: make(chan struct{}),
					}
				}
				r.mu.Unlock()
				return prov, nil
			},
		}
		raw, _ := json.Marshal(MaviStartParams{
			SessionID: "over-cap-race",
			Provider:  "codex",
			Cwd:       dir,
		})
		_, err := r.MaviStart(context.Background(), raw)
		assertWireError(t, "mavi post-factory race cap", err, ErrBusy, true, ReasonMaviCapReached, true)
		if !prov.closeCalled.Load() {
			t.Fatal("provider was not closed after post-factory cap refusal")
		}
	})
}

func TestAssistClosedAndCapRefusals(t *testing.T) {
	r := &EnhancementRunner{
		closed: true,
	}
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, err := r.assist.begin(r, cancel, false)
	assertWireError(t, "assistState.begin closed", err, ErrClosed, false, ReasonRunnerClosed, false)

	_, err = r.assistDryRun(context.Background(), AssistParams{DryRun: true}, EnhancementConfiguration{
		OK:       true,
		Provider: "ollama",
		Model:    "qwen",
	})
	assertWireError(t, "assistDryRun closed", err, ErrClosed, false, ReasonRunnerClosed, false)

	openRunner := &EnhancementRunner{}
	openRunner.assist.inflight = map[int]context.CancelFunc{}
	for i := range maxAssistInFlight {
		openRunner.assist.inflight[i+1] = func() {}
	}
	_, err = openRunner.assist.begin(openRunner, cancel, false)
	assertWireError(t, "assistState.begin inflight cap", err, ErrBusy, true, ReasonAssistCapReached, true)
}

func TestScanRunnerClosedAndBusyRefusals(t *testing.T) {
	t.Run("closed scan runner returns E_CLOSED", func(t *testing.T) {
		root := scanRepo(t, map[string]string{"a.go": "package a\n"})
		h := newScanHarness(t, 0)
		if err := h.runner.Close(); err != nil {
			t.Fatal(err)
		}
		_, err := h.runner.Start(context.Background(), json.RawMessage(fmt.Sprintf(`{"repo_root":%q}`, root)))
		assertWireError(t, "scan closed", err, ErrClosed, false, ReasonRunnerClosed, false)
	})

	t.Run("conflicting root scan returns E_BUSY with scan_root_busy", func(t *testing.T) {
		root := scanRepo(t, map[string]string{"a.go": "package a\n"})
		h := newScanHarness(t, 0)
		h.runner.mu.Lock()
		h.runner.active[root] = &scanJob{
			cancel: func() {},
			view:   ScanView{ScanID: "s1", RepoRoot: root, MaxProposals: 5},
		}
		h.runner.mu.Unlock()

		_, err := h.runner.Start(context.Background(), json.RawMessage(fmt.Sprintf(`{"repo_root":%q,"max_proposals":10}`, root)))
		assertWireError(t, "scan root busy", err, ErrBusy, true, ReasonScanRootBusy, true)
	})

	t.Run("max active scans returns E_BUSY with scan_cap_reached", func(t *testing.T) {
		root := scanRepo(t, map[string]string{"a.go": "package a\n"})
		h := newScanHarness(t, 0)
		h.runner.mu.Lock()
		for i := range scanMaxActive {
			h.runner.active[fmt.Sprintf("/other/root-%d", i)] = &scanJob{
				cancel: func() {},
				view:   ScanView{ScanID: fmt.Sprintf("s-%d", i)},
			}
		}
		h.runner.mu.Unlock()

		_, err := h.runner.Start(context.Background(), json.RawMessage(fmt.Sprintf(`{"repo_root":%q}`, root)))
		assertWireError(t, "scan cap", err, ErrBusy, true, ReasonScanCapReached, true)
	})
}

func TestClaimContinuationQueuePausedIsNonRetryable(t *testing.T) {
	r := &ManagedRunner{
		jobs:    map[string]*managedJob{},
		history: map[string]*runHistoryEntry{},
	}
	job := &managedJob{
		id:   "run-paused",
		done: make(chan struct{}),
		cont: &continuation{
			max:         4,
			turns:       1,
			parked:      true,
			queuePaused: true,
			receipts:    map[string]*continueReceipt{},
		},
	}
	r.jobs[job.id] = job

	_, err := r.claimContinuation(context.Background(), job, "req-paused", "next turn", "digest-paused", true)
	wire := wireError(t, "queue paused", err)
	assertWireFields(t, "queue paused", wire, ErrBusy, false, ReasonQueuePaused, false)
	raw, mErr := json.Marshal(wire)
	if mErr != nil {
		t.Fatal(mErr)
	}
	if strings.Contains(string(raw), "retry_after_ms") {
		t.Fatalf("queue_paused wire JSON must omit retry_after_ms, got %s", raw)
	}
}

func TestAllBusyRefusalSourcesHaveDistinctReasonsAndBoundedRetryAfter(t *testing.T) {
	// Collect errors from the remaining E_BUSY sources (lanes, host_resources, memguard pressure & swap)
	// and verify distinct reasons and bounded retry_after_ms across all E_BUSY refusal sources.
	laneResp := busy(Request{ID: "lane-1"}, "chat")
	laneErr := wireError(t, "lane busy", laneResp.Error)
	assertWireFields(t, "lane busy", laneErr, ErrBusy, true, ReasonLaneQueueFull, true)

	steward := &HostResourceSteward{
		status: HostResourceStatusResult{
			Tier:    ResourceTierSevere,
			Reasons: []string{"cpu load elevated"},
		},
	}
	hostErr := wireError(t, "host pressure", steward.CheckAdmission())
	assertWireFields(t, "host pressure", hostErr, ErrBusy, true, ReasonHostPressureSevere, true)

	mgPressure := &MemguardClient{connected: true, pressureLevel: memguardPressureWarning}
	mgPressErrRaw := mgPressure.AdmissionError()
	mgPressErr := wireError(t, "memguard pressure", mgPressErrRaw)
	assertWireFields(t, "memguard pressure", mgPressErr, ErrBusy, true, ReasonMemguardPressure, true)

	mgSwap := &MemguardClient{connected: true, pressureLevel: memguardPressureNormal, swapHot: true, swapFrac: 0.85, swapFracLimit: 0.50}
	mgSwapErrRaw := mgSwap.AdmissionError()
	mgSwapErr := wireError(t, "memguard swap", mgSwapErrRaw)
	assertWireFields(t, "memguard swap", mgSwapErr, ErrBusy, true, ReasonMemguardSwap, true)

	allBusyReasons := []string{
		laneErr.Reason,
		hostErr.Reason,
		ReasonHostSensorUnavailable,
		mgPressErr.Reason,
		mgSwapErr.Reason,
		ReasonSessionCapReached,
		ReasonMaviCapReached,
		ReasonAssistCapReached,
		ReasonQueuePaused,
		ReasonScanRootBusy,
		ReasonScanCapReached,
		ReasonVerifyCapReached,
	}
	seen := make(map[string]bool, len(allBusyReasons))
	for _, reason := range allBusyReasons {
		if reason == "" {
			t.Fatal("empty E_BUSY reason")
		}
		if seen[reason] {
			t.Fatalf("duplicate E_BUSY reason %q", reason)
		}
		seen[reason] = true
	}
}

// calmSampler keeps a steward active on platforms with no sensors of their own
// (Windows), where one without a sampler is inactive and never refuses.
func calmSampler(context.Context) HostResourceSample { return calmSample() }

func TestLiveMemguardAndLocalStewardAdmissionRefusals(t *testing.T) {
	t.Run("live memguard severe pressure includes op subject, reason, and retry_after_ms", func(t *testing.T) {
		steward := NewHostResourceSteward(HostResourceConfig{
			SkipInitialSample: true,
			Sampler:           calmSampler,
		})
		steward.memguardTier = func() MemguardTierSnapshot {
			return MemguardTierSnapshot{
				Connected: true,
				HasTier:   true,
				Tier:      ResourceTierSevere,
				RawTier:   ResourceTierSevere,
				Reasons:   []string{"mem_avail_mib=512.0 (severe)"},
			}
		}
		for _, tc := range []struct {
			op      AdmissionOperation
			subject string
		}{
			{AdmissionOpLaunch, "new managed runs"},
			{AdmissionOpContinue, "managed run continuations"},
			{AdmissionOpMavi, "Mavi sessions"},
		} {
			err := steward.CheckAdmissionFor(tc.op)
			wire := wireError(t, "live memguard severe "+string(tc.op), err)
			assertWireFields(t, "live memguard severe "+string(tc.op), wire, ErrBusy, true, ReasonHostPressureSevere, true)
			if wire.RetryAfterMs != retryAfterPressureMs {
				t.Errorf("op=%q: retry_after_ms = %d, want %d", tc.op, wire.RetryAfterMs, retryAfterPressureMs)
			}
			if !strings.Contains(wire.Message, tc.subject) {
				t.Errorf("op=%q: message %q missing operation subject %q", tc.op, wire.Message, tc.subject)
			}
		}
	})

	t.Run("live memguard and daemon snapshots derive sensor_unavailable and mixed causes", func(t *testing.T) {
		cases := []struct {
			name        string
			reasons     []string
			wantCause   EscalationCause
			wantReason  string
			wantMsgSub  string
			rejectMsgIn string
		}{
			{
				name:        "sensor_unavailable only",
				reasons:     []string{"sensor_unavailable: mem_avail_mib (3/3); severe: missing for 3 consecutive samples"},
				wantCause:   EscalationCauseSensorUnavailable,
				wantReason:  ReasonHostSensorUnavailable,
				wantMsgSub:  "telemetry sensors are unavailable",
				rejectMsgIn: "host resource pressure is severe",
			},
			{
				name:       "mixed sensor and pressure",
				reasons:    []string{"sensor_unavailable: disk_free_gib (1/3); severe: no successful reading", "mem_avail_mib=512.0 (severe)"},
				wantCause:  EscalationCauseMixed,
				wantReason: ReasonHostSensorUnavailable,
				wantMsgSub: "telemetry sensors are unavailable",
			},
		}

		for _, tc := range cases {
			t.Run("live/"+tc.name, func(t *testing.T) {
				steward := NewHostResourceSteward(HostResourceConfig{
					SkipInitialSample: true,
					Sampler:           calmSampler,
				})
				steward.memguardTier = func() MemguardTierSnapshot {
					return MemguardTierSnapshot{
						Connected: true,
						HasTier:   true,
						Tier:      ResourceTierSevere,
						RawTier:   ResourceTierSevere,
						Reasons:   tc.reasons,
					}
				}
				if got := steward.Status().Cause; got != tc.wantCause {
					t.Errorf("Status().Cause = %q, want %q", got, tc.wantCause)
				}
				if got := steward.Directives().Cause; got != tc.wantCause {
					t.Errorf("Directives().Cause = %q, want %q", got, tc.wantCause)
				}
				err := steward.CheckAdmissionFor(AdmissionOpContinue)
				wire := wireError(t, tc.name, err)
				assertWireFields(t, tc.name, wire, ErrBusy, true, tc.wantReason, true)
				if wire.RetryAfterMs != retryAfterPressureMs {
					t.Errorf("retry_after_ms = %d, want %d", wire.RetryAfterMs, retryAfterPressureMs)
				}
				if !strings.Contains(wire.Message, "managed run continuations") {
					t.Errorf("message %q missing op subject", wire.Message)
				}
				if !strings.Contains(strings.ToLower(wire.Message), tc.wantMsgSub) {
					t.Errorf("message %q missing %q", wire.Message, tc.wantMsgSub)
				}
				if tc.rejectMsgIn != "" && strings.Contains(strings.ToLower(wire.Message), tc.rejectMsgIn) {
					t.Errorf("message %q unexpectedly contains %q", wire.Message, tc.rejectMsgIn)
				}
			})

			t.Run("daemon_snapshot/"+tc.name, func(t *testing.T) {
				steward := NewHostResourceSteward(HostResourceConfig{SkipInitialSample: true, Sampler: calmSampler})
				snap := hosttelemetry.HostSnapshot{
					Tier:    ResourceTierSevere,
					RawTier: ResourceTierSevere,
					Reasons: tc.reasons,
				}
				st := steward.observeDaemonSnapshot(calmSample(), snap)
				if st.Cause != tc.wantCause {
					t.Errorf("observeDaemonSnapshot Cause = %q, want %q", st.Cause, tc.wantCause)
				}
				if got := steward.Directives().Cause; got != tc.wantCause {
					t.Errorf("Directives().Cause = %q, want %q", got, tc.wantCause)
				}
				err := steward.CheckAdmissionFor(AdmissionOpMavi)
				wire := wireError(t, "daemon "+tc.name, err)
				assertWireFields(t, "daemon "+tc.name, wire, ErrBusy, true, tc.wantReason, true)
				if !strings.Contains(wire.Message, "Mavi sessions") {
					t.Errorf("message %q missing Mavi subject", wire.Message)
				}
			})
		}
	})

	t.Run("local steward sensor_unavailable emits non-pressure reason", func(t *testing.T) {
		steward := &HostResourceSteward{
			status: HostResourceStatusResult{
				Tier:    ResourceTierSevere,
				Cause:   EscalationCauseSensorUnavailable,
				Reasons: []string{"sensor_unavailable: mem_avail_mib (3/3)"},
			},
		}
		err := steward.CheckAdmissionFor(AdmissionOpLaunch)
		wire := wireError(t, "local sensor unavailable", err)
		assertWireFields(t, "local sensor unavailable", wire, ErrBusy, true, ReasonHostSensorUnavailable, true)
		if wire.RetryAfterMs != retryAfterPressureMs {
			t.Errorf("retry_after_ms = %d, want %d", wire.RetryAfterMs, retryAfterPressureMs)
		}
	})
}

func TestMemguardSchemaMismatchReturnsNonRetryableDependency(t *testing.T) {
	steward := NewHostResourceSteward(HostResourceConfig{
		SkipInitialSample: true,
		Sampler:           calmSampler,
	})
	steward.memguardTier = func() MemguardTierSnapshot {
		return MemguardTierSnapshot{
			Connected: true,
			SchemaErr: "unsupported schema_version 99",
		}
	}
	stErr := steward.CheckAdmissionFor(AdmissionOpContinue)
	stWire := wireError(t, "steward schema mismatch", stErr)
	assertWireFields(t, "steward schema mismatch", stWire, ErrDependency, false, ReasonMemguardSchemaMismatch, false)
	if !strings.Contains(stWire.Message, "managed run continuations") {
		t.Errorf("steward schema mismatch message %q missing op subject", stWire.Message)
	}
	if raw, err := json.Marshal(stWire); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), "retry_after_ms") {
		t.Errorf("steward schema mismatch JSON must omit retry_after_ms, got %s", raw)
	}

	mg := &MemguardClient{
		connected: true,
		schemaErr: "unsupported schema_version 99",
	}
	mgErr := mg.AdmissionErrorFor(AdmissionOpMavi)
	mgWire := wireError(t, "memguard client schema mismatch", mgErr)
	assertWireFields(t, "memguard client schema mismatch", mgWire, ErrDependency, false, ReasonMemguardSchemaMismatch, false)
	if !strings.Contains(mgWire.Message, "Mavi sessions") {
		t.Errorf("memguard client schema mismatch message %q missing op subject", mgWire.Message)
	}
	if raw, err := json.Marshal(mgWire); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), "retry_after_ms") {
		t.Errorf("memguard client schema mismatch JSON must omit retry_after_ms, got %s", raw)
	}
}

func TestMemguardFormatAdmissionWithForgeCauseAccuracy(t *testing.T) {
	t.Run("sensor_unavailable withForge does not blame critical memory pressure", func(t *testing.T) {
		mg := &MemguardClient{
			connected: true,
			hasTier:   true,
			tier:      hosttelemetry.TierSevere,
			reasons:   []string{"sensor_unavailable: disk_free_gib (3/3); severe: missing for 3 consecutive samples"},
		}
		err := mg.AdmissionErrorWithForgeFor(AdmissionOpLaunch, true, "forge available")
		wire := wireError(t, "memguard sensor withForge", err)
		assertWireFields(t, "memguard sensor withForge", wire, ErrBusy, true, ReasonHostSensorUnavailable, true)
		if strings.Contains(strings.ToLower(wire.Message), "critical memory pressure") {
			t.Errorf("sensor_unavailable withForge falsely blamed critical memory pressure: %q", wire.Message)
		}
		if !strings.Contains(strings.ToLower(wire.Message), "sensor") {
			t.Errorf("sensor_unavailable withForge missing sensor explanation: %q", wire.Message)
		}
	})

	t.Run("disk severe pressure withForge does not blame critical memory pressure", func(t *testing.T) {
		mg := &MemguardClient{
			connected: true,
			hasTier:   true,
			tier:      hosttelemetry.TierSevere,
			reasons:   []string{"disk_free_gib=1.0 (severe)"},
		}
		err := mg.AdmissionErrorWithForgeFor(AdmissionOpContinue, true, "forge available")
		wire := wireError(t, "memguard disk severe withForge", err)
		assertWireFields(t, "memguard disk severe withForge", wire, ErrBusy, true, ReasonMemguardPressure, true)
		if strings.Contains(strings.ToLower(wire.Message), "critical memory pressure") {
			t.Errorf("disk severe withForge falsely blamed critical memory pressure: %q", wire.Message)
		}
		if !strings.Contains(wire.Message, "managed run continuations") {
			t.Errorf("disk severe withForge missing op subject: %q", wire.Message)
		}
	})
}

func TestExpirePressureHoldReturnsNonRetryableClosedWithReason(t *testing.T) {
	r := &ManagedRunner{}
	rc := &continueReceipt{digest: "d1", turn: 2, queued: true, done: make(chan struct{})}
	c := &continuation{
		parked:       true,
		pressureHeld: true,
		holdReason:   "severe host pressure",
		receipts:     map[string]*continueReceipt{"req-1": rc},
		queued:       []*continueRequest{{id: "req-1", message: "next", fromQueue: true, receipt: rc}},
	}
	job := &managedJob{
		id:   "run-hold-expire",
		done: make(chan struct{}),
		cont: c,
	}

	if ok := r.expirePressureHold(job, c, "severe host pressure"); !ok {
		t.Fatal("expirePressureHold returned false, want true")
	}
	if !c.ended {
		t.Fatal("expected c.ended = true after expirePressureHold")
	}
	select {
	case <-rc.done:
	default:
		t.Fatal("queued receipt was not finished")
	}
	wire := wireError(t, "expirePressureHold", rc.err)
	assertWireFields(t, "expirePressureHold", wire, ErrClosed, false, ReasonPressureHoldExpired, false)
	if raw, err := json.Marshal(wire); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), "retry_after_ms") {
		t.Errorf("expirePressureHold JSON must omit retry_after_ms, got %s", raw)
	}
}
