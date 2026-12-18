package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

// BenchmarkTopLevelVsBatchDispatch compares top-level multi-call dispatch in
// Loop.dispatchCalls against devcouncil_batch concurrent dispatch across
// representative read-only lookup workloads.
func BenchmarkTopLevelVsBatchDispatch(b *testing.B) {
	cases := []struct {
		name  string
		calls int
		delay time.Duration
	}{
		{name: "4x25ms", calls: 4, delay: 25 * time.Millisecond},
		{name: "8x25ms", calls: 8, delay: 25 * time.Millisecond},
		{name: "4x50ms", calls: 4, delay: 50 * time.Millisecond},
	}

	for _, tc := range cases {
		b.Run(tc.name+"/TopLevel", func(b *testing.B) {
			benchDispatch(b, tc.calls, tc.delay, false)
		})
		b.Run(tc.name+"/BatchConcurrent", func(b *testing.B) {
			benchDispatch(b, tc.calls, tc.delay, true)
		})
	}
}

func benchDispatch(b *testing.B, n int, delay time.Duration, asBatch bool) {
	b.Helper()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		bBus := bus.New()
		log := session.NewLog()
		reg := tools.NewRegistry(bBus)
		if err := reg.Register(tools.BatchTool("lookup")); err != nil {
			b.Fatal(err)
		}
		if err := reg.Register(tools.Tool{
			Schema: llm.ToolSchema{
				Name:        "lookup",
				Description: "lookup",
				InputSchema: []byte(`{"type":"object","properties":{"id":{"type":"integer"}}}`),
			},
			ReadOnly:  true,
			Batchable: true,
			Handler: func(ctx context.Context, call tools.Call) tools.Result {
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-timer.C:
					return tools.Result{Text: "ok:" + string(call.Arguments)}
				case <-ctx.Done():
					return tools.Errorf("cancelled")
				}
			},
		}); err != nil {
			b.Fatal(err)
		}

		var toolCalls []llm.ToolCallBlock
		if asBatch {
			items := make([]map[string]any, n)
			for j := range n {
				items[j] = map[string]any{
					"tool": "lookup",
					"args": map[string]any{"id": j},
				}
			}
			raw, err := json.Marshal(map[string]any{"calls": items})
			if err != nil {
				b.Fatal(err)
			}
			toolCalls = []llm.ToolCallBlock{{
				ID:        "b1",
				Name:      tools.BatchToolName,
				Arguments: raw,
			}}
		} else {
			toolCalls = make([]llm.ToolCallBlock, n)
			for j := range n {
				toolCalls[j] = llm.ToolCallBlock{
					ID:        llm.CallID(fmt.Sprintf("c%d", j+1)),
					Name:      "lookup",
					Arguments: json.RawMessage(fmt.Sprintf(`{"id":%d}`, j)),
				}
			}
		}

		prov := replay.New(replay.Fixture{
			Provider:     "replay",
			Capabilities: []llm.Capability{caps("test-model")},
			Turns: []replay.Turn{
				multiCallTurn(toolCalls...),
				textTurn("done"),
			},
		})
		loop, err := NewLoop(Config{
			Provider:  prov,
			Model:     "test-model",
			MaxSteps:  4,
			MaxTokens: 1024,
		}, bBus, log, reg)
		if err != nil {
			b.Fatal(err)
		}

		b.StartTimer()
		if _, err := loop.Run(context.Background(), userMsg("go")); err != nil {
			b.Fatal(err)
		}
	}
}
