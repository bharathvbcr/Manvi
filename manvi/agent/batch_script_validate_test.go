package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestBatchRejectsSchemaViolationsBeforeExecution(t *testing.T) {
	t.Run("batch", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
			want string
		}{
			{"aliased top-level key", `{"items":[{"tool":"probe"}]}`, "items"},
			{"aliased item key", `{"calls":[{"tool":"probe","regex":"x"}]}`, "regex"},
			{"missing required tool", `{"calls":[{"args":{"n":1}}]}`, "tool"},
			{"duplicate key", `{"calls":[{"tool":"probe"}],"calls":[{"tool":"probe"}]}`, "duplicate"},
			{"null payload", `null`, "null"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := build(t, []replay.Turn{toolTurn("b1", tools.BatchToolName, tc.raw), textTurn("done")}, nil)
				withBatch(t, h)
				ran := 0
				registerBatchable(t, h, "probe", func(context.Context, tools.Call) tools.Result {
					ran++
					return tools.Result{Text: "ok"}
				})
				if _, err := h.loop.Run(context.Background(), userMsg("go")); err != nil {
					t.Fatal(err)
				}
				if ran != 0 {
					t.Fatalf("batch inner tool ran %d times on invalid payload %s", ran, tc.raw)
				}
				text := toolResults(t, h)["b1"]
				if !strings.Contains(strings.ToLower(text), strings.ToLower(tc.want)) {
					t.Errorf("batch error %q missing %q", text, tc.want)
				}
			})
		}
	})

}
