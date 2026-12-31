package harnessrun

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// The loop runs on the registry BuildTurnSurface projects, so a claim has to be
// checked there and not only on the base one.
func TestNewTurnLoopWiresClaimVerifierDiagnosticTelemetry(t *testing.T) {
	for name, surface := range map[string]func(*tools.Registry) *tools.Registry{
		"base": func(r *tools.Registry) *tools.Registry { return r },
		"full": func(r *tools.Registry) *tools.Registry { return BuildTurnSurface(r, false, false, nil).Tools },
		"core": func(r *tools.Registry) *tools.Registry { return BuildTurnSurface(r, true, false, nil).Tools },
		"dynamic": func(r *tools.Registry) *tools.Registry {
			return BuildTurnSurface(r, false, true, BuildTurnSurface(r, false, true, nil).Tools).Tools
		},
	} {
		t.Run(name, func(t *testing.T) { testClaimVerifierDiagnosticTelemetry(t, surface) })
	}
}

func testClaimVerifierDiagnosticTelemetry(t *testing.T, surface func(*tools.Registry) *tools.Registry) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.go"), []byte("package app\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "m",
			ContextWindow:   32768,
			MaxOutputTokens: 4096,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			{
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{
							ID:        "c1",
							Name:      "devcouncil_read_file",
							Arguments: json.RawMessage(`{"path":"app.go"}`),
						},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
			},
			{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "I updated `ghost.go` with no errors."}},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
			},
		},
	})
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}

	log := session.NewLog()
	pipe := tools.NewRegistry(bus.New())
	cv, err := pipe.EnableClaimVerify(root)
	if err != nil || cv == nil {
		t.Fatalf("EnableClaimVerify: cv=%v err=%v", cv, err)
	}
	if err := pipe.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "devcouncil_read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		},
		Handler: func(_ context.Context, _ tools.Call) tools.Result {
			return tools.Result{Text: "package app\n"}
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	turnEndedFired := false
	loop, err := NewTurnLoop(t.Context(), TurnFace{
		MaxSteps: 5,
		AttachBus: func(b *bus.Bus) error {
			_, err := bus.OnSerial(b, func(_ context.Context, _ *agent.TurnEnded) error {
				turnEndedFired = true
				if got := len(cv.Receipts()); got != 0 {
					t.Errorf("expected receipts cleared before TurnEnded, got %d", got)
				}
				return nil
			})
			return err
		},
	}, TurnDeps{
		Provider: provider,
		Models:   models,
		Model:    "m",
		Log:      log,
		Tools:    surface(pipe),
	})
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}

	outcome, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "check app.go"}},
	})
	if err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	if outcome.Steps != 2 {
		t.Fatalf("outcome.Steps = %d, want 2", outcome.Steps)
	}
	if !turnEndedFired {
		t.Fatal("expected TurnEnded to fire")
	}

	var found *tools.ClaimVerifyReport
	for _, ev := range log.Events() {
		for _, uiEv := range ui.Project(ev) {
			if uiEv.Kind == ui.KindDiagnostic && uiEv.Type == string(session.ClaimVerifyReport) {
				if !uiEv.Kind.WireOnly() {
					t.Fatalf("expected wire-only diagnostic event")
				}
				var rep tools.ClaimVerifyReport
				if err := json.Unmarshal(uiEv.Data, &rep); err != nil {
					t.Fatalf("unmarshal ClaimVerifyReport: %v", err)
				}
				found = &rep
			}
		}
	}
	if found == nil {
		t.Fatal("expected advisory ui.KindDiagnostic claim verification event")
	}
	if !found.AdvisoryOnly {
		t.Fatal("expected AdvisoryOnly=true")
	}
	if !found.Flagged {
		t.Fatalf("expected fabricated edit claim to be flagged, got %+v", found)
	}
	if found.ReceiptCount != 1 {
		t.Fatalf("ReceiptCount = %d; want 1", found.ReceiptCount)
	}
}

func TestNewTurnLoopSkipsClaimVerifyWhenVerifierNil(t *testing.T) {
	t.Setenv(tools.ClaimVerifyEnvVar, "")
	provider := replay.New(replay.Fixture{
		Provider: "replay",
		Capabilities: []llm.Capability{{
			Provider:        "replay",
			Model:           "m",
			ContextWindow:   32768,
			MaxOutputTokens: 4096,
			SupportsTools:   true,
		}},
		Turns: []replay.Turn{
			{
				Message: llm.Message{
					Role:    llm.RoleAssistant,
					Content: []llm.ContentBlock{llm.TextBlock{Text: "I updated `ghost.go` with no errors."}},
				},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{InputTokens: 10, OutputTokens: 5},
			},
		},
	})
	models := llm.NewRegistry()
	if err := models.Register(provider); err != nil {
		t.Fatal(err)
	}

	log := session.NewLog()
	pipe := tools.NewRegistry(bus.New())
	if pipe.ClaimVerifier() != nil {
		t.Fatal("expected ClaimVerifier() == nil by default")
	}

	loop, err := NewTurnLoop(t.Context(), TurnFace{MaxSteps: 3}, TurnDeps{
		Provider: provider,
		Models:   models,
		Model:    "m",
		Log:      log,
		Tools:    pipe,
	})
	if err != nil {
		t.Fatalf("NewTurnLoop: %v", err)
	}
	if _, err := loop.Run(context.Background(), llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "check app.go"}},
	}); err != nil {
		t.Fatalf("loop.Run: %v", err)
	}
	for _, ev := range log.Events() {
		if ev.Type == session.ClaimVerifyReport {
			t.Fatalf("unexpected verify/claim_report event when ClaimVerifier is nil: %+v", ev)
		}
	}
}

// The variable decides, in the pipeline a run really gets.
func TestBuildPipelineChecksClaimsOnlyWhenAsked(t *testing.T) {
	for value, want := range map[string]bool{"": false, "0": false, "1": true} {
		t.Run("value "+value, func(t *testing.T) {
			t.Setenv(tools.ClaimVerifyEnvVar, value)
			reg, err := BuildFlagRegistry(nil)
			if err != nil {
				t.Fatal(err)
			}
			pipe, err := BuildPipeline(context.Background(), PipelineConfig{
				Flags:                 reg,
				Root:                  t.TempDir(),
				ExecContainment:       devcouncil.ContainmentOff,
				ExecContainmentTmpDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer pipe.Close()
			if got := pipe.Tools.ClaimVerifier() != nil; got != want {
				t.Errorf("claim check on = %t, want %t", got, want)
			}
		})
	}
}
