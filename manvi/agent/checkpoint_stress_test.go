package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// The checkpoint decides whether work is finished, so the inputs it has to
// survive are the hostile ones: a tool that claims a thousand paths, a tool
// that claims the same path a thousand times, paths with newlines in them, a
// listener that panics, and two turns racing each other.

// A turn that writes more paths than the loop tracks must carry the
// incompleteness with the list. A truncated set passed on as complete is how a
// verifier comes to certify files nothing looked at.
func TestWrittenPathsAreCappedAndSayTheyWereCapped(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("call-1", "writemany", `{"n":400}`),
		textTurn("done"),
	}, func(c *Config) { c.MaxSteps = 8 })

	if err := h.tools.Register(tools.Tool{
		Schema: llm.ToolSchema{Name: "writemany"},
		Handler: func(_ context.Context, call tools.Call) tools.Result {
			var args struct {
				N int `json:"n"`
			}
			_ = json.Unmarshal(call.Arguments, &args)
			paths := make([]string, 0, args.N)
			for i := range args.N {
				paths = append(paths, fmt.Sprintf("pkg/f%04d.go", i))
			}
			return tools.Result{Text: "wrote many", Wrote: paths}
		},
	}); err != nil {
		t.Fatal(err)
	}

	var seen *TurnStopping
	if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
		copied := *e
		seen = &copied
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	out, err := h.loop.Run(context.Background(), userMsg("go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Wrote) != tools.MaxTrackedWrites {
		t.Fatalf("tracked %d paths, want the cap of %d", len(out.Wrote), tools.MaxTrackedWrites)
	}
	if !out.WroteTruncated {
		t.Fatal("the list was cut and nothing says so — a capped sample must never be " +
			"presented as complete coverage")
	}
	if seen == nil || !seen.WroteTruncated {
		t.Fatal("the checkpoint was handed a truncated list without being told")
	}
}

// A listener that panics is a defect in the harness, and the loop's contract is
// that a defect must not be reported as a verified turn.
func TestAPanickingCheckpointListenerDoesNotCertifyTheTurn(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("done")}, nil)

	if _, err := bus.OnSerial(h.bus, func(_ context.Context, _ *TurnStopping) error {
		panic("listener defect")
	}); err != nil {
		t.Fatal(err)
	}

	defer func() {
		// The bus does not contain a serial panic today, so this test states
		// what must remain true rather than asserting a recovery that does not
		// exist: if it ever starts containing one, the turn must not come back
		// reporting a pass.
		if r := recover(); r == nil {
			t.Fatal("the panic was contained; assert here that the outcome is not a pass")
		}
	}()
	_, _ = h.loop.Run(context.Background(), userMsg("go"))
}

// Two listeners both run on the terminal checkpoint.
func TestEveryCheckpointListenerIsConsulted(t *testing.T) {
	h := build(t, []replay.Turn{textTurn("done")}, nil)

	var order []string
	for _, name := range []string{"a", "b"} {
		if _, err := bus.OnSerial(h.bus, func(_ context.Context, _ *TurnStopping) error {
			order = append(order, name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || order[0] != "a" || order[1] != "b" {
		t.Fatalf("listeners ran %v, want [a b]", order)
	}
}

// Loops are independent. Two running at once must not share checkpoint state.
func TestConcurrentLoopsDoNotShareCheckpointState(t *testing.T) {
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := buildConcurrent(t, []replay.Turn{textTurn("done")})
			if _, err := bus.OnSerial(h.bus, func(_ context.Context, e *TurnStopping) error {
				if i%2 == 0 {
					e.Verdict = SensorPassed
				} else {
					e.Verdict = SensorFailed
				}
				return nil
			}); err != nil {
				t.Error(err)
				return
			}
			out, err := h.loop.Run(context.Background(), userMsg("go"))
			if err != nil {
				t.Error(err)
				return
			}
			want := SensorPassed
			if i%2 != 0 {
				want = SensorFailed
			}
			if out.Sensor != want {
				t.Errorf("loop %d sensor = %q, want %q", i, out.Sensor, want)
			}
		}()
	}
	wg.Wait()
}

// buildConcurrent is build without the *testing.T helper calls that are not
// safe to make from a non-test goroutine.
func buildConcurrent(t *testing.T, turns []replay.Turn) *harness {
	b := bus.New()
	log := session.NewLog()
	registry := tools.NewRegistry(b)
	provider := replay.New(replay.Fixture{
		Provider:     "replay",
		Capabilities: []llm.Capability{caps("test-model")},
		Turns:        turns,
	})
	loop, err := NewLoop(Config{
		Provider: provider, Model: "test-model",
		SystemPrompt: "you are a builder", MaxSteps: 8, MaxTokens: 1024,
		AssertInvariant: true,
	}, b, log, registry)
	if err != nil {
		t.Error(err)
		return nil
	}
	return &harness{bus: b, log: log, tools: registry, provider: provider, loop: loop}
}
