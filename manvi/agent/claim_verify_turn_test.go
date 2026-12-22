package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestTurnEndClaimVerificationEmitsDiagnosticAndResetsBeforeTurnEnded(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	cv, err := reg.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}

	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "package main\n"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "test-model",
			ContextWindow:   32768,
			MaxOutputTokens: 4096,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			// Turn 1: reads main.go, then falsely claims to have updated fabricated.go.
			toolTurn("call-1", "devcouncil_read_file", `{"path":"main.go"}`),
			textTurn("I updated `fabricated.go` and ran `devcouncil_exec` with no errors."),
			// Turn 2: reads main.go and reports truthfully.
			toolTurn("call-2", "devcouncil_read_file", `{"path":"main.go"}`),
			textTurn("I called `devcouncil_read_file` on `main.go` once with no errors."),
		},
	})

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           "test-model",
		SystemPrompt:    "you are a builder",
		MaxSteps:        8,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	// Verify ordering: TurnEnded must fire AFTER VerifyProse emitted the
	// diagnostic report AND AFTER ResetTurn cleared per-turn buffers.
	var turnEndedChecks int
	if _, err := bus.OnSerial(b, func(_ context.Context, _ *TurnEnded) error {
		turnEndedChecks++
		if got := len(cv.Receipts()); got != 0 {
			t.Errorf("TurnEnded #%d: expected cv.Receipts() to be cleared by ResetTurn, got %d", turnEndedChecks, got)
		}
		if got := len(cv.Probes()); got != 0 {
			t.Errorf("TurnEnded #%d: expected cv.Probes() to be cleared by ResetTurn, got %d", turnEndedChecks, got)
		}
		var diagCount int
		for _, ev := range log.Events() {
			if ev.Type == session.ClaimVerifyReport {
				diagCount++
			}
		}
		if diagCount != turnEndedChecks {
			t.Errorf("TurnEnded #%d: expected %d claim_report events logged before TurnEnded, got %d",
				turnEndedChecks, turnEndedChecks, diagCount)
		}
		return nil
	}); err != nil {
		t.Fatalf("OnSerial TurnEnded: %v", err)
	}

	if _, err := loop.Run(context.Background(), userMsg("turn 1")); err != nil {
		t.Fatalf("turn 1 Run: %v", err)
	}
	if _, err := loop.Run(context.Background(), userMsg("turn 2")); err != nil {
		t.Fatalf("turn 2 Run: %v", err)
	}
	if turnEndedChecks != 2 {
		t.Fatalf("turnEndedChecks = %d; want 2", turnEndedChecks)
	}

	var diagReports []tools.ClaimVerifyReport
	for _, ev := range log.Events() {
		for _, uiEv := range ui.Project(ev) {
			if uiEv.Kind == ui.KindDiagnostic && uiEv.Type == string(session.ClaimVerifyReport) {
				if !uiEv.Kind.WireOnly() {
					t.Fatalf("expected %q to be wire-only", uiEv.Kind)
				}
				var rep tools.ClaimVerifyReport
				if err := json.Unmarshal(uiEv.Data, &rep); err != nil {
					t.Fatalf("unmarshal diagnostic ClaimVerifyReport: %v", err)
				}
				diagReports = append(diagReports, rep)
			}
		}
	}
	if len(diagReports) != 2 {
		t.Fatalf("got %d projected KindDiagnostic claim reports; want 2", len(diagReports))
	}

	// Turn 1 report: advisory only, flagged for fabricated claims, 1 receipt.
	if !diagReports[0].AdvisoryOnly || !diagReports[0].Flagged || diagReports[0].ReceiptCount != 1 {
		t.Fatalf("unexpected turn 1 report: %+v", diagReports[0])
	}
	// Turn 2 report: advisory only, clean (not flagged), 1 receipt (not 2: turn 1 was reset).
	if !diagReports[1].AdvisoryOnly || diagReports[1].Flagged || diagReports[1].ReceiptCount != 1 {
		t.Fatalf("unexpected turn 2 report (buffers should reset between turns): %+v", diagReports[1])
	}
}

func TestTurnEndClaimVerificationSkippedWhenVerifierNil(t *testing.T) {
	t.Setenv(tools.ClaimVerifyEnvVar, "")
	b := bus.New()
	log := session.NewLog()
	reg := tools.NewRegistry(b)
	if reg.ClaimVerifier() != nil {
		t.Fatal("expected ClaimVerifier() to be nil when MANVI_EXP_CLAIM_VERIFY is unset")
	}

	if err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "package main\n"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "test-model",
			ContextWindow:   32768,
			MaxOutputTokens: 4096,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			toolTurn("call-1", "devcouncil_read_file", `{"path":"main.go"}`),
			textTurn("I updated `fabricated.go` and ran `devcouncil_exec` with no errors."),
		},
	})

	loop, err := NewLoop(Config{
		Provider:        provider,
		Model:           "test-model",
		SystemPrompt:    "you are a builder",
		MaxSteps:        8,
		MaxTokens:       1024,
		AssertInvariant: true,
	}, b, log, reg)
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	if _, err := loop.Run(context.Background(), userMsg("turn 1")); err != nil {
		t.Fatalf("loop.Run: %v", err)
	}

	for _, ev := range log.Events() {
		if ev.Type == session.ClaimVerifyReport {
			t.Fatalf("unexpected verify/claim_report event emitted when ClaimVerifier is nil: %+v", ev)
		}
	}
}
