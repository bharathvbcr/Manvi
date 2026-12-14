package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
)

// Below three rows the strict banner has no row, and the fallback strip may
// replace the status strip itself. A run that is not strict still says so on
// that strip (ported from PR #389's fallback strip).
func TestTinyPaneFallbackStripSaysTheRunIsNotStrict(t *testing.T) {
	for _, totalH := range []int{2, 1} {
		t.Run(fmt.Sprintf("200x%d", totalH), func(t *testing.T) {
			a, _ := newTestApp()
			raiseApprovalCold(a, true)
			a.Current().Status.Posture = flags.PostureYolo
			if strict, _ := a.Current().Status.StrictSummary(); strict {
				t.Fatal("fixture: the yolo posture should not be strict")
			}
			frame := renderFullFrame(a, 200, totalH)
			if !strings.Contains(frame, "approval pending") {
				t.Fatalf("no fallback strip:\n%s", frame)
			}
			if !strings.Contains(frame, "not a strict run") {
				t.Fatalf("fallback strip hides that the run is not strict:\n%s", frame)
			}
		})
	}
}
