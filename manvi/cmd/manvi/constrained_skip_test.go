package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// An operator who switched constrained local tool decoding on must be told
// when a turn went out without it, and why.
func TestConstrainedToolsSkippedBecomesADegradedNotice(t *testing.T) {
	reason := "constrained local tool decoding (MANVI_EXP_LOCAL_CONSTRAINED_TOOLS) not applied: constrained decoding unsupported on vLLM"
	ns := outcomeNotices(agent.Outcome{Steps: 1, Decoding: llm.DecodingReport{ConstrainedToolsSkipped: reason}}, 500)
	if !strings.Contains(noticeText(ns), "unsupported on vLLM") {
		t.Fatalf("no notice names the reason; notices:\n%q", noticeText(ns))
	}
	var degraded bool
	for _, n := range ns {
		for _, d := range n.Degraded {
			if d == "constrained local tool decoding not applied" {
				degraded = true
			}
		}
	}
	if !degraded {
		t.Fatalf("the notice carried no degraded label: %+v", ns)
	}
}
