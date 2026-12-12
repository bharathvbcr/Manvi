package agent

import (
	"context"
	"math"
	"strings"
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

// scaledProvider wraps a replay.Provider and reports prompt InputTokens as a
// fixed multiple of the harness's heuristic estimate, mimicking a local model
// whose tokenizer counts fewer tokens per byte than the heuristic.
type scaledProvider struct {
	inner *replay.Provider
	name  string
	scale float64
}

func (p *scaledProvider) Name() string { return p.name }

func (p *scaledProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}

func (p *scaledProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	s, err := p.inner.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	est := CountRequestTokens(req.System, req.Tools, req.Messages)
	actual := int(math.Round(float64(est) * p.scale))
	if actual < 1 {
		actual = 1
	}
	return &scaledStream{Stream: s, inputTokens: actual}, nil
}

type scaledStream struct {
	llm.Stream
	inputTokens int
}

func (s *scaledStream) Response() (llm.Response, error) {
	resp, err := s.Stream.Response()
	if err != nil {
		return resp, err
	}
	resp.Usage.InputTokens = s.inputTokens
	return resp, nil
}

func countCompactions(log *session.Log) int {
	n := 0
	for _, e := range log.Events() {
		if e.Type == session.ToolResultCompacted {
			n++
		}
	}
	return n
}

func registerLargeTool(t *testing.T, reg *tools.Registry, payload string) {
	t.Helper()
	err := reg.Register(tools.Tool{
		Schema: llm.ToolSchema{
			Name:        "inspect",
			Description: "returns a large JSON payload",
		},
		ReadOnly: true,
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			return tools.Result{Text: `{"call":"` + string(call.ID) + `"}` + "\n" + payload}
		},
	})
	if err != nil {
		t.Fatalf("register tool: %v", err)
	}
}

// Reproduces the two-turn TUI scenario: turn 1 runs tool calls on a local model
// whose real token count is 0.65x the heuristic estimate, leaving the history
// above Threshold uncalibrated (~18k > 15904) but comfortably below Threshold
// once calibrated (~11.7k < 15904). Turn 2 constructs a fresh Loop over the
// same session.Log and must inherit turn 1's Calibrator ratio and perform zero
// premature compactions on turn 2 step 1.
func TestCalibrationPersistsAcrossTurnsAndPreventsPrematureCompaction(t *testing.T) {
	const (
		providerName = "local"
		modelName    = "qwen-local"
	)
	cap := llm.Capability{
		Provider: providerName, Model: modelName,
		ContextWindow: 20000, MaxOutputTokens: 2048,
		SupportsTools: true, SupportsStreaming: true,
	}

	// Each tool result is ~4500 heuristic tokens (~18 KB of multi-line JSON).
	// Four tool calls in turn 1 push the uncalibrated turn-2 history to ~18.5k
	// tokens (> 15904 Threshold), while calibrated at 0.65x it is ~12k tokens.
	line := `{"key":"value","count":12345,"status":"ok","items":["alpha","beta","gamma"]}` + "\n"
	largePayload := strings.Repeat(line, 125)

	log := session.NewLog()

	// Turn 1: 4 tool calls + final text answer.
	b1 := bus.New()
	reg1 := tools.NewRegistry(b1)
	registerLargeTool(t, reg1, largePayload)
	p1 := &scaledProvider{
		name:  providerName,
		scale: 0.65,
		inner: replay.New(replay.Fixture{
			Provider:     providerName,
			Capabilities: []llm.Capability{cap},
			Turns: []replay.Turn{
				toolTurn("call-1", "inspect", `{"id":"1"}`),
				toolTurn("call-2", "inspect", `{"id":"2"}`),
				toolTurn("call-3", "inspect", `{"id":"3"}`),
				toolTurn("call-4", "inspect", `{"id":"4"}`),
				textTurn("turn 1 done"),
			},
		}),
	}
	loop1, err := NewLoop(Config{
		Provider: p1, Model: modelName,
		SystemPrompt: "you are a builder", MaxSteps: 10, MaxTokens: 2048,
		AssertInvariant: true,
		SessionID:       "test-session",
	}, b1, log, reg1)
	if err != nil {
		t.Fatalf("NewLoop turn 1: %v", err)
	}
	if got := loop1.Budget().Threshold(); got != 15904 {
		t.Fatalf("Budget.Threshold() = %d, want 15904", got)
	}
	if _, err := loop1.Run(context.Background(), userMsg("inspect four items")); err != nil {
		t.Fatalf("Run turn 1: %v", err)
	}
	if countCompactions(log) != 0 {
		t.Fatalf("turn 1 compacted %d time(s), want 0", countCompactions(log))
	}
	turn1Ratio := loop1.calib.Ratio()
	turn1Samples := loop1.calib.Samples()
	if turn1Samples != 5 {
		t.Fatalf("turn 1 Samples = %d, want 5", turn1Samples)
	}
	if turn1Ratio < 0.60 || turn1Ratio > 0.70 {
		t.Fatalf("turn 1 Ratio = %.4f, want ~0.65", turn1Ratio)
	}

	// Sanity check: without calibration, the history entering turn 2 would exceed
	// Threshold and trigger compaction.
	msgs, err := log.DeriveMessages()
	if err != nil {
		t.Fatalf("DeriveMessages: %v", err)
	}
	msgs = append(msgs, userMsg("follow-up question"))
	uncal := PlanCompactionCalibrated(msgs, "you are a builder", reg1.Schemas(), loop1.Budget(), map[llm.CallID]struct{}{}, nil)
	if len(uncal.Steps) == 0 {
		t.Fatalf("test setup invalid: uncalibrated history (est %d vs threshold %d) would not have prematurely compacted",
			uncal.Before, loop1.Budget().Threshold())
	}

	// Turn 2: fresh Loop over the same log (as TUI does on every prompt).
	b2 := bus.New()
	reg2 := tools.NewRegistry(b2)
	registerLargeTool(t, reg2, largePayload)
	p2 := &scaledProvider{
		name:  providerName,
		scale: 0.65,
		inner: replay.New(replay.Fixture{
			Provider:     providerName,
			Capabilities: []llm.Capability{cap},
			Turns:        []replay.Turn{textTurn("turn 2 done")},
		}),
	}
	loop2, err := NewLoop(Config{
		Provider: p2, Model: modelName,
		SystemPrompt: "you are a builder", MaxSteps: 10, MaxTokens: 2048,
		AssertInvariant: true,
		SessionID:       "test-session",
	}, b2, log, reg2)
	if err != nil {
		t.Fatalf("NewLoop turn 2: %v", err)
	}
	if loop2.calib.Samples() != turn1Samples {
		t.Fatalf("turn 2 initial Samples = %d, want %d", loop2.calib.Samples(), turn1Samples)
	}
	if math.Abs(loop2.calib.Ratio()-turn1Ratio) > 1e-12 {
		t.Fatalf("turn 2 initial Ratio = %.12f, want %.12f", loop2.calib.Ratio(), turn1Ratio)
	}

	if _, err := loop2.Run(context.Background(), userMsg("follow-up question")); err != nil {
		t.Fatalf("Run turn 2: %v", err)
	}
	if got := countCompactions(log); got != 0 {
		t.Fatalf("turn 2 performed %d premature compaction(s), want 0", got)
	}
}

func TestCalibrationSurvivesStoreSaveAndLoad(t *testing.T) {
	const (
		providerName = "local"
		modelName    = "qwen-local"
	)
	cap := llm.Capability{
		Provider: providerName, Model: modelName,
		ContextWindow: 20000, MaxOutputTokens: 2048,
		SupportsTools: true, SupportsStreaming: true,
	}

	log := session.NewLog()
	b1 := bus.New()
	p1 := &scaledProvider{
		name:  providerName,
		scale: 0.65,
		inner: replay.New(replay.Fixture{
			Provider:     providerName,
			Capabilities: []llm.Capability{cap},
			Turns:        []replay.Turn{textTurn("hello")},
		}),
	}
	loop1, err := NewLoop(Config{
		Provider: p1, Model: modelName,
		SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024,
		SessionID: "test-session",
	}, b1, log, tools.NewRegistry(b1))
	if err != nil {
		t.Fatalf("NewLoop turn 1: %v", err)
	}
	if _, err := loop1.Run(context.Background(), userMsg("hi")); err != nil {
		t.Fatalf("Run turn 1: %v", err)
	}
	wantRatio := loop1.calib.Ratio()
	wantSamples := loop1.calib.Samples()

	store := session.NewStore(t.TempDir())
	id, err := session.NewID()
	if err != nil {
		t.Fatalf("NewID: %v", err)
	}
	if _, err := store.Save(id, log); err != nil {
		t.Fatalf("Save: %v", err)
	}
	restored, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	b2 := bus.New()
	p2 := &scaledProvider{
		name:  providerName,
		scale: 0.65,
		inner: replay.New(replay.Fixture{
			Provider:     providerName,
			Capabilities: []llm.Capability{cap},
		}),
	}
	loop2, err := NewLoop(Config{
		Provider: p2, Model: modelName,
		SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024,
		SessionID: "test-session",
	}, b2, restored, tools.NewRegistry(b2))
	if err != nil {
		t.Fatalf("NewLoop resumed: %v", err)
	}
	if loop2.calib.Samples() != wantSamples {
		t.Fatalf("resumed Samples = %d, want %d", loop2.calib.Samples(), wantSamples)
	}
	if math.Abs(loop2.calib.Ratio()-wantRatio) > 1e-12 {
		t.Fatalf("resumed Ratio = %.12f, want %.12f", loop2.calib.Ratio(), wantRatio)
	}
}

func TestCalibrationResetsOnModelOrProviderSwitch(t *testing.T) {
	log := session.NewLog()
	if _, err := log.Append(session.StepStart, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(session.StepEnd, session.StepEndData{
		Usage:                llm.Usage{InputTokens: 650},
		EstimatedInputTokens: 1000,
		Provider:             "local",
		Model:                "model-a",
	}); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		provider string
		model    string
	}{
		{name: "different model", provider: "local", model: "model-b"},
		{name: "different provider", provider: "cloud", model: "model-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := bus.New()
			p := replay.New(replay.Fixture{
				Provider: tc.provider,
				Capabilities: []llm.Capability{{
					Provider: tc.provider, Model: tc.model,
					ContextWindow: 20000, MaxOutputTokens: 2048,
				}},
			})
			loop, err := NewLoop(Config{
				Provider: p, Model: tc.model,
				SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024,
				SessionID: "test-session",
			}, b, log, tools.NewRegistry(b))
			if err != nil {
				t.Fatalf("NewLoop: %v", err)
			}
			if loop.calib.Samples() != 0 {
				t.Errorf("Samples = %d, want 0", loop.calib.Samples())
			}
			if loop.calib.Ratio() != 1 {
				t.Errorf("Ratio = %v, want 1", loop.calib.Ratio())
			}
		})
	}
}

func TestCalibrationLegacyLogAndGuardrails(t *testing.T) {
	// FormatVersion = 1 log with legacy step/end (no calibration fields) loads cleanly.
	legacy := session.NewLog()
	for _, ev := range []struct {
		typ  session.Type
		data any
	}{
		{session.TurnStart, nil},
		{session.UserMessage, session.MessageData{Message: userMsg("old")}},
		{session.StepStart, nil},
		{session.AssistantMessage, session.MessageData{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock{Text: "ok"}}}}},
		{session.StepEnd, session.StepEndData{Usage: llm.Usage{InputTokens: 500, OutputTokens: 10}, Priced: true, CostNanoUSD: 7}},
		{session.TurnEnd, nil},
	} {
		if _, err := legacy.Append(ev.typ, ev.data); err != nil {
			t.Fatal(err)
		}
	}
	store := session.NewStore(t.TempDir())
	id, err := session.NewID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(id, legacy); err != nil {
		t.Fatalf("Save legacy: %v", err)
	}
	loadedLegacy, _, err := store.Load(id)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}

	b := bus.New()
	p := replay.New(replay.Fixture{
		Provider:     "replay",
		Capabilities: []llm.Capability{caps("test-model")},
	})
	loopLegacy, err := NewLoop(Config{
		Provider: p, Model: "test-model",
		SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024,
		SessionID: "test-session",
	}, b, loadedLegacy, tools.NewRegistry(b))
	if err != nil {
		t.Fatalf("NewLoop on legacy log: %v", err)
	}
	if loopLegacy.calib.Ratio() != 1 || loopLegacy.calib.Samples() != 0 {
		t.Fatalf("legacy log hydrated Ratio=%v Samples=%d, want 1 and 0",
			loopLegacy.calib.Ratio(), loopLegacy.calib.Samples())
	}

	// NoResponse and out-of-bounds ratios (< 0.4 or > 2.5) must not corrupt Ratio.
	guarded := session.NewLog()
	appendEnd := func(d session.StepEndData) {
		if _, err := guarded.Append(session.StepStart, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := guarded.Append(session.StepEnd, d); err != nil {
			t.Fatal(err)
		}
	}
	appendEnd(session.StepEndData{
		Usage: llm.Usage{InputTokens: 700}, EstimatedInputTokens: 1000,
		Provider: "replay", Model: "test-model",
	})
	appendEnd(session.StepEndData{NoResponse: true})
	appendEnd(session.StepEndData{
		Usage: llm.Usage{InputTokens: 200}, EstimatedInputTokens: 1000, // 0.2 < 0.4
		Provider: "replay", Model: "test-model",
	})
	appendEnd(session.StepEndData{
		Usage: llm.Usage{InputTokens: 3000}, EstimatedInputTokens: 1000, // 3.0 > 2.5
		Provider: "replay", Model: "test-model",
	})

	loopGuarded, err := NewLoop(Config{
		Provider: p, Model: "test-model",
		SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024,
		SessionID: "test-session",
	}, bus.New(), guarded, tools.NewRegistry(bus.New()))
	if err != nil {
		t.Fatalf("NewLoop on guarded log: %v", err)
	}
	if loopGuarded.calib.Samples() != 1 {
		t.Fatalf("guarded Samples = %d, want 1", loopGuarded.calib.Samples())
	}
	if math.Abs(loopGuarded.calib.Ratio()-0.7) > 1e-12 {
		t.Fatalf("guarded Ratio = %.12f, want 0.7", loopGuarded.calib.Ratio())
	}

	// log == nil must not panic.
	loopNil, err := NewLoop(Config{
		Provider: p, Model: "test-model",
		SystemPrompt: "sys", MaxSteps: 4, MaxTokens: 1024,
		SessionID: "test-session",
	}, bus.New(), nil, tools.NewRegistry(bus.New()))
	if err != nil {
		t.Fatalf("NewLoop with nil log: %v", err)
	}
	if loopNil.calib.Ratio() != 1 || loopNil.calib.Samples() != 0 {
		t.Fatalf("nil log Ratio=%v Samples=%d, want 1 and 0",
			loopNil.calib.Ratio(), loopNil.calib.Samples())
	}
}
