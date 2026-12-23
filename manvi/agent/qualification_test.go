package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/tools"
)

func TestOutcomeTracksQualifiedByKindAndPersistsOnSessionLog(t *testing.T) {
	h := build(t, []replay.Turn{
		toolTurn("c-posture-soft", "posture_soft", `{}`),
		toolTurn("c-posture-yolo-hard", "posture_yolo_hard", `{}`),
		toolTurn("c-grant", "grant_tool", `{}`),
		toolTurn("c-degraded", "degraded_tool", `{}`),
		textTurn("done"),
	}, nil)

	register := func(name string, res tools.Result) {
		t.Helper()
		if err := h.tools.Register(tools.Tool{
			Schema:  llm.ToolSchema{Name: name},
			Handler: func(context.Context, tools.Call) tools.Result { return res },
		}); err != nil {
			t.Fatal(err)
		}
	}

	register("posture_soft", tools.Result{
		Text:     "ok",
		Rule:     "command.no_lease",
		Severity: "soft",
		Demoted:  "policy.command.mode=advisory (harness.posture=dev/override)",
	})
	register("posture_yolo_hard", tools.Result{
		Text:     "ok",
		Rule:     "command.heredoc",
		Severity: "hard",
		Demoted:  "policy.hard_rules=false (harness.posture=yolo)",
		Degraded: []string{"policy.hard_rules.disabled"},
	})
	register("grant_tool", tools.Result{
		Text:      "ok",
		Rule:      "scope.unplanned",
		Severity:  "soft",
		GrantID:   "G-42",
		GrantedBy: "human",
		Degraded:  []string{"policy.hard_rules.disabled"},
	})
	register("degraded_tool", tools.Result{
		Text:     "ok",
		Rule:     "verify.check",
		Severity: "soft",
		Demoted:  "policy.command.mode=advisory",
		Degraded: []string{"policy.hard_rules.disabled", "secret_scan"},
	})

	out, err := h.loop.Run(context.Background(), userMsg("run all"))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Qualified != 4 {
		t.Fatalf("Outcome.Qualified = %d, want 4", out.Qualified)
	}
	if got := out.QualifiedByKind[QualificationHardRule]; got != 1 {
		t.Fatalf("QualifiedByKind[hard_rule] = %d, want 1 (full map: %+v)", got, out.QualifiedByKind)
	}
	if got := out.QualifiedByKind[QualificationPosture]; got != 1 {
		t.Fatalf("QualifiedByKind[posture] = %d, want 1 (full map: %+v)", got, out.QualifiedByKind)
	}
	if got := out.QualifiedByKind[QualificationGrant]; got != 1 {
		t.Fatalf("QualifiedByKind[grant] = %d, want 1 (full map: %+v)", got, out.QualifiedByKind)
	}
	if got := out.QualifiedByKind[QualificationDegraded]; got != 1 {
		t.Fatalf("QualifiedByKind[degraded] = %d, want 1 (full map: %+v)", got, out.QualifiedByKind)
	}

	if out.HardRulesOff != 2 {
		t.Errorf("HardRulesOff = %d, want 2: the granted and the degraded call; the hard rule is known", out.HardRulesOff)
	}

	gotKinds := map[llm.CallID]QualificationKind{}
	for _, ev := range h.log.Events() {
		if ev.Type != session.PolicyQualified {
			continue
		}
		var d session.QualificationData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		gotKinds[d.ToolCallID] = d.QualificationKind
	}
	wantKinds := map[llm.CallID]QualificationKind{
		"c-posture-soft":      QualificationPosture,
		"c-posture-yolo-hard": QualificationHardRule,
		"c-grant":             QualificationGrant,
		"c-degraded":          QualificationDegraded,
	}
	for id, want := range wantKinds {
		if gotKinds[id] != want {
			t.Errorf("PolicyQualified[%s].QualificationKind = %q, want %q", id, gotKinds[id], want)
		}
	}
}
