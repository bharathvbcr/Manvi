package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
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
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600); err != nil {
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

func TestConcurrentChildLoopsIsolateClaimVerificationFromParent(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"parent.go", "child_a.go", "child_b.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("package main\n"), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}

	b := bus.New()
	parentLog := session.NewLog()
	parentReg := tools.NewRegistry(b)
	parentCV, err := parentReg.EnableClaimVerify(root)
	if err != nil || parentCV == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", parentCV, err)
	}

	if err := parentReg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		ReadOnly: true,
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "package main\n"}
		},
	}); err != nil {
		t.Fatalf("Register devcouncil_read_file: %v", err)
	}

	childALog := session.NewLog()
	childBLog := session.NewLog()

	buildChildLoop := func(log *session.Log, callID, file string) (*Loop, *tools.ClaimVerifier, error) {
		childReg := parentReg.Subset(func(t tools.Tool) bool {
			return t.Schema.Name == "devcouncil_read_file"
		})
		childCV, err := tools.NewClaimVerifier(parentCV.WorkspaceRoot())
		if err != nil {
			return nil, nil, err
		}
		childReg.SetClaimVerifier(childCV)

		childProvider := replay.New(replay.Fixture{
			Provider: "replay",
			Capabilities: []llm.Capability{{
				Provider:        "replay",
				Model:           "test-model",
				ContextWindow:   32768,
				MaxOutputTokens: 4096,
				SupportsTools:   true,
			}},
			Turns: []replay.Turn{
				toolTurn(callID, "devcouncil_read_file", `{"path":"`+file+`"}`),
				textTurn("I called `devcouncil_read_file` on `" + file + "` once with no errors."),
			},
		})
		childLoop, err := NewLoop(Config{
			Provider:     childProvider,
			Model:        "test-model",
			SystemPrompt: "child",
			MaxSteps:     4,
			MaxTokens:    1024,
		}, bus.New(), log, childReg)
		if err != nil {
			return nil, nil, err
		}
		return childLoop, childCV, nil
	}

	childALoop, childACV, err := buildChildLoop(childALog, "child-a-1", "child_a.go")
	if err != nil {
		t.Fatalf("buildChildLoop(child-a): %v", err)
	}
	childBLoop, childBCV, err := buildChildLoop(childBLog, "child-b-1", "child_b.go")
	if err != nil {
		t.Fatalf("buildChildLoop(child-b): %v", err)
	}

	if err := parentReg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_spawn_subagents",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(ctx context.Context, _ tools.Call) tools.Result {
			var wg sync.WaitGroup
			errs := make([]error, 2)
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, errs[0] = childALoop.Run(tools.WithClaimVerifier(ctx, childACV), userMsg("read child_a.go"))
			}()
			go func() {
				defer wg.Done()
				_, errs[1] = childBLoop.Run(tools.WithClaimVerifier(ctx, childBCV), userMsg("read child_b.go"))
			}()
			wg.Wait()
			for i, e := range errs {
				if e != nil {
					return tools.Errorf("child %d failed: %v", i, e)
				}
			}
			return tools.Result{Text: "ok"}
		},
	}); err != nil {
		t.Fatalf("Register spawn: %v", err)
	}

	parentProvider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "test-model",
			ContextWindow:   32768,
			MaxOutputTokens: 4096,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			toolTurn("parent-1", "devcouncil_read_file", `{"path":"parent.go"}`),
			toolTurn("parent-2", "devcouncil_spawn_subagents", `{}`),
			textTurn("I called `devcouncil_read_file` on `parent.go` once with no errors."),
		},
	})

	parentLoop, err := NewLoop(Config{
		Provider:     parentProvider,
		Model:        "test-model",
		SystemPrompt: "parent",
		MaxSteps:     8,
		MaxTokens:    1024,
	}, b, parentLog, parentReg)
	if err != nil {
		t.Fatalf("NewLoop: %v", err)
	}

	if _, err := parentLoop.Run(context.Background(), userMsg("parent turn")); err != nil {
		t.Fatalf("parentLoop.Run: %v", err)
	}

	extractReports := func(log *session.Log) []tools.ClaimVerifyReport {
		var out []tools.ClaimVerifyReport
		for _, ev := range log.Events() {
			if ev.Type == session.ClaimVerifyReport {
				var rep tools.ClaimVerifyReport
				if err := json.Unmarshal(ev.Data, &rep); err != nil {
					t.Fatalf("unmarshal ClaimVerifyReport: %v", err)
				}
				out = append(out, rep)
			}
		}
		return out
	}

	pReps := extractReports(parentLog)
	if len(pReps) != 1 {
		t.Fatalf("parent ClaimVerifyReport count = %d; want 1", len(pReps))
	}
	if !pReps[0].AdvisoryOnly || pReps[0].Flagged {
		t.Errorf("parent report unexpected: advisory=%v flagged=%v violations=%+v", pReps[0].AdvisoryOnly, pReps[0].Flagged, pReps[0].Violations)
	}
	if pReps[0].ReceiptCount != 2 || pReps[0].ProbeCount != 1 || pReps[0].Probes[0].Path != "parent.go" {
		t.Errorf("parent report receipts=%+v probes=%+v; want 2 receipts and 1 probe for parent.go", pReps[0].Receipts, pReps[0].Probes)
	}

	for _, tc := range []struct {
		name string
		log  *session.Log
		path string
	}{
		{name: "child-a", log: childALog, path: "child_a.go"},
		{name: "child-b", log: childBLog, path: "child_b.go"},
	} {
		reps := extractReports(tc.log)
		if len(reps) != 1 {
			t.Fatalf("%s ClaimVerifyReport count = %d; want 1", tc.name, len(reps))
		}
		if !reps[0].AdvisoryOnly || reps[0].Flagged {
			t.Errorf("%s report unexpected: advisory=%v flagged=%v violations=%+v", tc.name, reps[0].AdvisoryOnly, reps[0].Flagged, reps[0].Violations)
		}
		if reps[0].ReceiptCount != 1 || reps[0].Receipts[0].TargetPath != tc.path {
			t.Errorf("%s receipts = %+v; want 1 receipt for %s", tc.name, reps[0].Receipts, tc.path)
		}
		if reps[0].ProbeCount != 1 || reps[0].Probes[0].Path != tc.path {
			t.Errorf("%s probes = %+v; want 1 probe for %s", tc.name, reps[0].Probes, tc.path)
		}
	}
}
