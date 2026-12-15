package main

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
)

// A turn that dropped a block type must say so to the operator; Clean() is
// false for it, so the notice path is entered, and has to name the cause.
func TestOpenB31SettleOutcomeNoticeNamesUnknownKinds(t *testing.T) {
	ns := outcomeNotices(agent.Outcome{
		Steps: 1, Decoding: llm.DecodingReport{UnknownKinds: []string{"mystery_block"}, UnknownKindsMore: 2},
	}, 500)
	got := noticeText(ns)
	if !strings.Contains(got, "mystery_block") {
		t.Fatalf("an unrecognised block type was dropped from the turn and no notice names it; notices:\n%q", got)
	}
	if !strings.Contains(got, "2") {
		t.Fatalf("unknown-kind overflow count was not mentioned; notices:\n%q", got)
	}
	var hasDegraded bool
	for _, n := range ns {
		if len(n.Degraded) > 0 {
			hasDegraded = true
		}
	}
	if !hasDegraded {
		t.Fatalf("unknown-kind notice did not carry a Degraded label: %+v", ns)
	}

	overflowOnly := outcomeNotices(agent.Outcome{
		Steps: 1, Decoding: llm.DecodingReport{UnknownKindsMore: 4},
	}, 500)
	overflowText := noticeText(overflowOnly)
	if !strings.Contains(overflowText, "4") || len(overflowOnly) == 0 || len(overflowOnly[0].Degraded) == 0 {
		t.Fatalf("overflow-only unknown kinds did not emit a degraded warning naming the count: %+v", overflowOnly)
	}
}
