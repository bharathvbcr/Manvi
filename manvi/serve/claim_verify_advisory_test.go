package serve

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// TestClaimVerifyAdvisoryTelemetryNeverMutatesVerifyOutcomes confirms that
// enabling claim verification emits advisory telemetry only (from both
// structured claims and extracted final-turn prose) and never alters blocking
// work.verify.task outcomes (passed, failed, degraded) or serialized
// VerifyRecord payloads.
func TestClaimVerifyAdvisoryTelemetryNeverMutatesVerifyOutcomes(t *testing.T) {
	outcomes := []string{VerifyPassed, VerifyFailed, VerifyDegraded}

	encodeWithClaimVerify := func(enable bool) []string {
		// Exercise a tool registry with a failing claim verification report.
		reg := tools.NewRegistry(bus.New())
		var cv *tools.ClaimVerifier
		if enable {
			var err error
			cv, err = reg.EnableClaimVerify(t.TempDir())
			if err != nil {
				t.Fatalf("EnableClaimVerify: %v", err)
			}
		}
		if err := reg.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "devcouncil_read_file",
				InputSchema: json.RawMessage(`{"type":"object"}`),
			},
			Handler: func(_ context.Context, _ tools.Call) tools.Result {
				return tools.Result{Text: "ok"}
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		_ = reg.Run(context.Background(), tools.Call{
			ID:        "c1",
			Name:      "devcouncil_read_file",
			Arguments: json.RawMessage(`{"path":"missing.go"}`),
		})
		if cv != nil {
			rep := cv.VerifyProse("I updated `fabricated.go` and ran `devcouncil_exec` with no errors.")
			if !rep.AdvisoryOnly {
				t.Fatalf("expected AdvisoryOnly=true")
			}
			if !rep.Flagged {
				t.Fatalf("expected advisory report to flag fabricated prose claims")
			}
		}

		encoded := make([]string, 0, len(outcomes))
		for _, outcome := range outcomes {
			rec := VerifyRecord{
				RequestID:      "req-" + outcome,
				ItemID:         "item-1",
				RunID:          "verify-item-1-req-" + outcome,
				State:          verifySettled,
				Outcome:        outcome,
				Worktree:       "/tmp/wt",
				Base:           "HEAD~1",
				Head:           "HEAD",
				StartedAt:      "2026-12-18T00:00:00Z",
				FinishedAt:     "2026-12-18T00:00:01Z",
				Changes:        VerifyChanges{Paths: []string{"a.go"}, Total: 1},
				Degraded:       []string{},
				Criteria:       []VerifyCriterion{},
				CriticReadOnly: true,
			}
			raw, err := encodeVerifyRecord(rec, &verifyOwner{PID: 1234})
			if err != nil {
				t.Fatalf("encodeVerifyRecord(%s): %v", outcome, err)
			}
			decoded, _, err := decodeStoredVerify(raw)
			if err != nil {
				t.Fatalf("decodeStoredVerify(%s): %v", outcome, err)
			}
			if decoded.Outcome != outcome {
				t.Fatalf("outcome mutated: got %q, want %q", decoded.Outcome, outcome)
			}
			encoded = append(encoded, string(raw))
		}
		return encoded
	}

	offEncoded := encodeWithClaimVerify(false)
	onEncoded := encodeWithClaimVerify(true)

	for i, outcome := range outcomes {
		if offEncoded[i] != onEncoded[i] {
			t.Errorf("VerifyRecord for outcome %q differed when claim verification enabled:\noff=%s\non=%s",
				outcome, offEncoded[i], onEncoded[i])
		}
	}
}
