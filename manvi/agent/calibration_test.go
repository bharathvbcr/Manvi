package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// Measured against Qwen3.8-27B's own tokenizer, the byte heuristic runs about
// 25% high overall and 58% high on JSON. Uncorrected, compaction fires that
// much earlier than it needs to and destroys context the model could have kept.
func TestCalibrationConvergesOnTheServersCount(t *testing.T) {
	var c Calibrator
	if c.Ratio() != 1 {
		t.Fatalf("an uncalibrated ratio must be 1, got %v", c.Ratio())
	}

	// The harness estimates 25870 where the tokenizer counts 20680.
	for i := 0; i < 8; i++ {
		c.Observe(25870, 20680)
	}
	want := 20680.0 / 25870.0
	if got := c.Ratio(); got < want-0.01 || got > want+0.01 {
		t.Fatalf("ratio = %.4f, want ~%.4f", got, want)
	}
	if got := c.Calibrated(10000); got > 8100 || got < 7900 {
		t.Fatalf("Calibrated(10000) = %d, want ~8000", got)
	}
	if c.Samples() != 8 {
		t.Fatalf("Samples = %d", c.Samples())
	}
}

func TestOneOddSampleDoesNotSwingTheBudget(t *testing.T) {
	var c Calibrator
	for i := 0; i < 10; i++ {
		c.Observe(1000, 800)
	}
	steady := c.Ratio()

	// A step whose prompt was reshaped by something the estimator cannot see.
	c.Observe(1000, 1600)
	moved := c.Ratio() - steady
	if moved > 0.25 {
		t.Fatalf("a single sample moved the ratio by %.3f; compaction would fire at a "+
			"different point each step for no visible reason", moved)
	}
}

func TestNonsenseObservationsAreRejected(t *testing.T) {
	var c Calibrator
	for _, tc := range []struct{ est, actual int }{
		{0, 100},      // nothing was estimated
		{100, 0},      // the server reported nothing
		{-5, 100},     // impossible
		{100, 100000}, // a cumulative counter, not this request
		{100000, 100}, // a rejected request
	} {
		c.Observe(tc.est, tc.actual)
	}
	if c.Samples() != 0 {
		t.Fatalf("accepted %d nonsense observation(s); a budget derived from one is "+
			"worse than an uncalibrated budget", c.Samples())
	}
	if c.Ratio() != 1 {
		t.Fatalf("ratio = %v after only nonsense", c.Ratio())
	}
}

func TestANilCalibratorIsUsable(t *testing.T) {
	var c *Calibrator
	if c.Ratio() != 1 || c.Samples() != 0 {
		t.Fatal("a nil calibrator must behave as uncalibrated rather than panic")
	}
}

// A calibrated estimate that the server says is smaller than the heuristic
// thought means more history fits, so compaction should do strictly less work.
func TestCalibrationLetsMoreHistorySurvive(t *testing.T) {
	msgs := history(24, 40)
	budget := testBudget(8192)

	uncalibrated := PlanCompactionCalibrated(msgs, "sys", nil, budget, map[llm.CallID]struct{}{}, nil)

	var c Calibrator
	for i := 0; i < 8; i++ {
		c.Observe(1000, 700) // the tokenizer counts 30% fewer than estimated
	}
	calibrated := PlanCompactionCalibrated(msgs, "sys", nil, budget, map[llm.CallID]struct{}{}, &c)

	if len(calibrated.Steps) > len(uncalibrated.Steps) {
		t.Fatalf("calibration made compaction more aggressive (%d vs %d steps) despite the "+
			"server counting fewer tokens", len(calibrated.Steps), len(uncalibrated.Steps))
	}
	if calibrated.Before >= uncalibrated.Before {
		t.Fatalf("calibrated estimate %d not below uncalibrated %d",
			calibrated.Before, uncalibrated.Before)
	}
}

// Two sequential agent.NewLoop instances sharing one *Calibrator via
// Config.Calibrator retain the ratio learned on turn 1 and perform zero
// premature compactions on turn 2 step 1. Without a shared calibrator (nil
// Config.Calibrator), turn 2 resets to ratio 1.0 and prematurely compacts the
// turn 1 tool results.
func TestSharedCalibratorPreventsPrematureCompactionAcrossTurns(t *testing.T) {
	const serverRatio = 0.64
	runTwoTurns := func(t *testing.T, shareCalibrator bool) ([]llm.ResultKey, *Calibrator) {
		t.Helper()
		log := session.NewLog()
		cap := llm.Capability{
			Provider: "replay", Model: "local-qwen",
			ContextWindow: 7168, MaxOutputTokens: 1024,
			SupportsTools: true, SupportsStreaming: true,
		}

		// Five medium multi-line tool results plus four small tail results
		// push raw history above the compaction threshold, while a ~0.64
		// calibrated ratio keeps it well below threshold. Each medium result
		// stays under the PostExecute output cap (toolResultCapBytes), so the
		// session log holds it whole: a capped result would shrink the history
		// this test needs to be over budget uncalibrated.
		// Distinct per call, so the progress guard does not refuse a repeat.
		bigText := func(call tools.Call) string { return bigOutput(64, string(call.ID)) }
		toolCall := func(id, name, args string) replay.Turn {
			return replay.Turn{
				Chunks: []llm.Chunk{{Kind: llm.ChunkToolCallStart, ToolCallID: llm.CallID(id), ToolName: name}},
				Message: llm.Message{
					Role: llm.RoleAssistant,
					Content: []llm.ContentBlock{
						llm.ToolCallBlock{ID: llm.CallID(id), Name: name, Arguments: json.RawMessage(args)},
					},
				},
				StopReason: llm.StopToolUse,
				Usage:      llm.Usage{OutputTokens: 16},
			}
		}
		doneTurn := func(text string) replay.Turn {
			return replay.Turn{
				Chunks:     []llm.Chunk{{Kind: llm.ChunkText, Text: text}},
				Message:    llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: text}}},
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{OutputTokens: 16},
			}
		}

		registerTools := func(b *bus.Bus) *tools.Registry {
			reg := tools.NewRegistry(b)
			if err := reg.Register(tools.Tool{
				Schema:   llm.ToolSchema{Name: "big_read", Description: "return a large payload"},
				ReadOnly: true,
				Handler:  func(_ context.Context, call tools.Call) tools.Result { return tools.Result{Text: bigText(call)} },
			}); err != nil {
				t.Fatal(err)
			}
			if err := reg.Register(tools.Tool{
				Schema:   llm.ToolSchema{Name: "small_read", Description: "return a small payload"},
				ReadOnly: true,
				Handler:  func(context.Context, tools.Call) tools.Result { return tools.Result{Text: "ok"} },
			}); err != nil {
				t.Fatal(err)
			}
			return reg
		}

		var shared *Calibrator
		if shareCalibrator {
			shared = &Calibrator{}
		}

		// Turn 1: provider reports 64% of the raw heuristic estimate of each
		// request it is sent, so the calibrator converges around 0.64 and
		// turn 1 stays under the compaction threshold.
		turn1Bus := bus.New()
		turn1Tools := registerTools(turn1Bus)
		turn1Replay := replay.New(replay.Fixture{
			Provider:     "replay",
			Capabilities: []llm.Capability{cap},
			Turns: []replay.Turn{
				toolCall("call-1", "big_read", `{"n":1}`),
				toolCall("call-2", "big_read", `{"n":2}`),
				toolCall("call-3", "big_read", `{"n":3}`),
				toolCall("call-4", "big_read", `{"n":4}`),
				toolCall("call-5", "big_read", `{"n":5}`),
				toolCall("call-6", "small_read", `{"n":1}`),
				toolCall("call-7", "small_read", `{"n":2}`),
				toolCall("call-8", "small_read", `{"n":3}`),
				toolCall("call-9", "small_read", `{"n":4}`),
				doneTurn("turn 1 done"),
			},
		})
		turn1Provider := scaledPromptProvider{Provider: turn1Replay, ratio: serverRatio}
		turn1Models := llm.NewRegistry()
		if err := turn1Models.Register(turn1Replay); err != nil {
			t.Fatal(err)
		}
		loop1, err := NewLoop(Config{
			Provider:        turn1Provider,
			Registry:        turn1Models,
			Model:           "local-qwen",
			SystemPrompt:    "you are a builder",
			MaxSteps:        16,
			MaxTokens:       1024,
			AssertInvariant: true,
			Calibrator:      shared,
		}, turn1Bus, log, turn1Tools)
		if err != nil {
			t.Fatalf("turn 1 NewLoop: %v", err)
		}
		if _, err := loop1.Run(context.Background(), userMsg("gather files")); err != nil {
			t.Fatalf("turn 1 Run: %v", err)
		}

		afterTurn1, err := log.CompactedResults()
		if err != nil {
			t.Fatalf("CompactedResults after turn 1: %v", err)
		}
		if len(afterTurn1) != 0 {
			t.Fatalf("turn 1 unexpectedly compacted %d result(s): %v", len(afterTurn1), afterTurn1)
		}

		// Turn 2: fresh Loop against the same log.
		turn2Bus := bus.New()
		turn2Tools := registerTools(turn2Bus)
		turn2Replay := replay.New(replay.Fixture{
			Provider:     "replay",
			Capabilities: []llm.Capability{cap},
			Turns:        []replay.Turn{doneTurn("turn 2 done")},
		})
		turn2Provider := scaledPromptProvider{Provider: turn2Replay, ratio: serverRatio}
		turn2Models := llm.NewRegistry()
		if err := turn2Models.Register(turn2Replay); err != nil {
			t.Fatal(err)
		}
		loop2, err := NewLoop(Config{
			Provider:        turn2Provider,
			Registry:        turn2Models,
			Model:           "local-qwen",
			SystemPrompt:    "you are a builder",
			MaxSteps:        8,
			MaxTokens:       1024,
			AssertInvariant: true,
			Calibrator:      shared,
		}, turn2Bus, log, turn2Tools)
		if err != nil {
			t.Fatalf("turn 2 NewLoop: %v", err)
		}
		if _, err := loop2.Run(context.Background(), userMsg("follow up")); err != nil {
			t.Fatalf("turn 2 Run: %v", err)
		}

		afterTurn2, err := log.CompactedResults()
		if err != nil {
			t.Fatalf("CompactedResults after turn 2: %v", err)
		}
		return afterTurn2, shared
	}

	compactedShared, shared := runTwoTurns(t, true)
	if len(compactedShared) != 0 {
		t.Fatalf("shared calibrator compacted %d result(s) on turn 2 step 1 (%v); want 0", len(compactedShared), compactedShared)
	}
	if shared.Samples() < 7 {
		t.Fatalf("shared calibrator Samples = %d, want >= 7", shared.Samples())
	}
	if r := shared.Ratio(); r >= 0.85 {
		t.Fatalf("shared calibrator Ratio = %.4f, want < 0.85", r)
	}

	// Control: nil Config.Calibrator allocates a fresh uncalibrated instance
	// without panicking, demonstrating that without sharing turn 2 compacts.
	compactedReset, _ := runTwoTurns(t, false)
	if len(compactedReset) == 0 {
		t.Fatal("control run with nil Config.Calibrator did not compact on turn 2; test threshold setup is too loose")
	}
}

// scaledPromptProvider is a replay provider whose server counts every prompt
// at ratio times the harness's own estimate of the request it was sent, the
// way a real tokenizer runs consistently below the byte heuristic. Deriving the
// count from the request rather than scripting it keeps the ratio the same
// whatever shape the history takes on the way (tool output capping, wire
// projection), so the calibrator converges on ratio.
type scaledPromptProvider struct {
	*replay.Provider
	ratio float64
}

func (p scaledPromptProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	stream, err := p.Provider.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	estimate := CountRequestTokens(req.System, req.Tools, req.Messages)
	return &scaledPromptStream{Stream: stream, input: int(float64(estimate) * p.ratio)}, nil
}

type scaledPromptStream struct {
	llm.Stream
	input int
}

func (s *scaledPromptStream) Response() (llm.Response, error) {
	resp, err := s.Stream.Response()
	resp.Usage.InputTokens = s.input
	return resp, err
}
