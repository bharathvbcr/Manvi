package agent

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestExecPlacementRecordCallOutcomePersistsToSessionLog(t *testing.T) {
	log := session.NewLog()
	loop := &Loop{log: log}

	want := &tools.ExecPlacement{
		Placement:   "forge",
		RouteReason: "matched allowlisted heavy command: go test",
		ForgeJobID:  "20261230-101500-xyz789",
	}
	out := &Outcome{}
	if err := loop.recordCallOutcome(out, scopeTopLevel, llm.CallID("call_1"), "devcouncil_exec_command", tools.Result{
		Text:          "[exec-placement: placement=forge job_id=20261230-101500-xyz789 reason=matched allowlisted heavy command: go test]\nexit code 0 (took 10ms)\nok",
		ExecPlacement: want,
	}); err != nil {
		t.Fatalf("recordCallOutcome(exec): %v", err)
	}

	if err := loop.recordCallOutcome(out, scopeTopLevel, llm.CallID("call_2"), "devcouncil_read_file", tools.Result{
		Text: "file contents",
	}); err != nil {
		t.Fatalf("recordCallOutcome(read): %v", err)
	}

	restored, err := session.RestoreLog(log.Events())
	if err != nil {
		t.Fatalf("RestoreLog: %v", err)
	}

	var sawCall1, sawCall2 bool
	for _, ev := range restored.Events() {
		if ev.Type != session.ToolResult {
			continue
		}
		var d session.ToolResultData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("unmarshal ToolResult seq %d: %v", ev.Seq, err)
		}
		switch d.ToolCallID {
		case "call_1":
			sawCall1 = true
			if !reflect.DeepEqual(d.ExecPlacement, want) {
				t.Fatalf("call_1 ExecPlacement mismatch:\ngot:  %+v\nwant: %+v", d.ExecPlacement, want)
			}
		case "call_2":
			sawCall2 = true
			if d.ExecPlacement != nil {
				t.Fatalf("call_2 expected nil ExecPlacement, got %+v", d.ExecPlacement)
			}
			if strings.Contains(string(ev.Data), "exec_placement") {
				t.Fatalf("call_2 unexpectedly serialized exec_placement: %s", ev.Data)
			}
		}
	}
	if !sawCall1 || !sawCall2 {
		t.Fatalf("expected both call_1 and call_2 in log, got sawCall1=%v sawCall2=%v", sawCall1, sawCall2)
	}
}
