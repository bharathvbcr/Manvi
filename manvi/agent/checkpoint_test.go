package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The terminal checkpoint runs once when a turn finishes so listeners can
// verify changes and record their verdict without bouncing the turn back.

// TestCheckpointRecordsVerdictAndClosesWithoutBounce verifies that a failing
// checkpoint verdict is recorded on Outcome and closes the turn in a single
// pass without injecting any harness RoleUser prompt.
func TestCheckpointRecordsVerdictAndClosesWithoutBounce(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("first"), textTurn("second")}, nil)

	asked := 0
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		asked++
		e.Verdict = SensorFailed
		return nil
	}); err != nil {
		t.Fatalf("listen: %v", err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if asked != 1 {
		t.Fatalf("checkpoint consulted %d times, want 1", asked)
	}
	if out.Steps != 1 {
		t.Fatalf("steps = %d, want 1", out.Steps)
	}
	if out.Sensor != SensorFailed {
		t.Fatalf("sensor = %q, want %q", out.Sensor, SensorFailed)
	}
	if out.Final.Text() != "first" {
		t.Fatalf("final = %q, want %q", out.Final.Text(), "first")
	}

	for _, e := range h.log.Events() {
		if e.Type != session.UserMessage {
			continue
		}
		var data session.MessageData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if data.Origin == session.OriginHarness {
			t.Fatalf("unexpected harness RoleUser bounce prompt injected: %q", data.Message.Text())
		}
	}
}

// TestCheckpointErrorClosesRatherThanSpins is the falsified behaviour, stated
// as a rule. A listener that fails has not asked for another step, and re-
// sending an identical history is not a recovery — it is the same request with
// the same answer, charged again.
func TestCheckpointErrorClosesRatherThanSpins(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("done")}, nil)

	if _, err := bus.OnSerial(h.bus, func(_ context.Context, _ *TurnStopping) error {
		return errors.New("the sensor could not run")
	}); err != nil {
		t.Fatalf("listen: %v", err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Steps != 1 {
		t.Fatalf("steps = %d, want 1 — the turn re-asked the model after a listener error", out.Steps)
	}
	if out.Sensor != SensorDegraded {
		t.Fatalf("sensor = %q, want %q", out.Sensor, SensorDegraded)
	}
	if h.provider.Remaining() != 0 {
		t.Fatalf("%d turns unplayed", h.provider.Remaining())
	}
}

// TestCheckpointSeesMutationAndTruncation gives the listener the two facts it
// cannot otherwise learn: whether this turn changed anything, and whether the
// answer it is about to certify was cut off mid-sentence.
func TestCheckpointSeesMutationAndTruncation(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "write", `{"path":"a.go"}`),
		textTurn("done"),
	}, nil)
	registerWriteTool(t, h)

	var seen *TurnStopping
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		copied := *e
		seen = &copied
		return nil
	}); err != nil {
		t.Fatalf("listen: %v", err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatalf("run: %v", err)
	}
	if seen == nil {
		t.Fatal("checkpoint never fired")
	}
	if !seen.Mutated {
		t.Fatal("a turn that ran a successful write reported Mutated = false")
	}
	if got := seen.Wrote; len(got) != 1 || got[0] != "a.go" {
		t.Fatalf("wrote = %v, want [a.go]", got)
	}
	if seen.Truncated {
		t.Fatal("a turn that ended on a clean stop reported Truncated = true")
	}
}

// TestCheckpointSkipsAQuestion is the other half: a turn that only read must
// not be handed to a sensor, and must not be bounced.
func TestCheckpointSkipsAQuestion(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "read", `{"path":"a.go"}`),
		textTurn("it reads a file"),
	}, nil)
	if err := h.tools.Register(tools.Tool{
		Schema:   llm.ToolSchema{Name: "read", Description: "read"},
		ReadOnly: true,
		Handler: func(context.Context, tools.Call) tools.Result {
			return tools.Result{Text: "package main"}
		},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	var seen *TurnStopping
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		copied := *e
		seen = &copied
		return nil
	}); err != nil {
		t.Fatalf("listen: %v", err)
	}

	if _, err := h.loop.Run(context.Background(), userMsg("what does a.go do")); err != nil {
		t.Fatalf("run: %v", err)
	}
	if seen == nil {
		t.Fatal("checkpoint never fired")
	}
	if seen.Mutated {
		t.Fatal("a read-only turn reported Mutated = true")
	}
	if len(seen.Wrote) != 0 {
		t.Fatalf("wrote = %v, want none", seen.Wrote)
	}
}

// TestCheckpointClosesACancelledTurn: cancellation ends the turn without
// extra steps.
func TestCheckpointClosesACancelledTurn(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("done"), textTurn("second")}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, _ *TurnStopping) error {
		cancel()
		return nil
	}); err != nil {
		t.Fatalf("listen: %v", err)
	}

	out, err := h.loop.Run(ctx, userMsg("go"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Steps != 1 {
		t.Fatalf("steps = %d, want 1", out.Steps)
	}
}

// registerWriteTool registers a mutating tool that reports the path it wrote,
// which is the signal the sensor keys on.
func registerWriteTool(t *testing.T, h *harness) {
	t.Helper()
	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "write", Description: "write"},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var args struct {
				Path string `json:"path"`
			}
			_ = json.Unmarshal(call.Arguments, &args)
			return tools.Result{Text: "wrote " + args.Path, Wrote: []string{args.Path}}
		},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
}
