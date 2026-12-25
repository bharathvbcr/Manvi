package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestFailedEndOfTurnCheckIsSaidOnce(t *testing.T) {
	o := agent.Outcome{Steps: 5, StopReason: "end_turn", Sensor: agent.SensorFailed, Bounces: 3, BouncesExhausted: true}
	said := 0
	for _, n := range outcomeNotices(o, 500) {
		if strings.Contains(n.Text, "end-of-turn check") {
			said++
			if !strings.Contains(n.Text, "3 attempt(s)") || !strings.Contains(n.Text, "the limit") || len(n.Degraded) == 0 {
				t.Errorf("the one notice must carry the count, the limit and the warning: %+v", n)
			}
		}
	}
	if said != 1 {
		t.Fatalf("one failed end-of-turn check is announced by %d notices", said)
	}
	// Any other verdict at the limit still says so.
	for _, v := range []agent.SensorVerdict{agent.SensorPassed, agent.SensorDegraded} {
		o.Sensor = v
		if !slices.ContainsFunc(outcomeNotices(o, 500), func(n outcomeNotice) bool { return strings.Contains(n.Text, "still not satisfied") }) {
			t.Errorf("%s at the limit lost its notice", v)
		}
	}
}

// The faces tell an outcome from an unrun check by the exact text written here,
// so rewording one here without the other is a check called by the wrong name.
func TestOutcomeNotesAreLabelledForWhatHappened(t *testing.T) {
	labelled := func(o agent.Outcome) string {
		var buf bytes.Buffer
		r := ui.NewRenderer(&buf, nil)
		for _, n := range outcomeNotices(o, 500) {
			r.Emit(ui.Event{Kind: ui.KindToolResult, Text: n.Text, Degraded: n.Degraded})
		}
		return buf.String()
	}
	for _, o := range []agent.Outcome{
		{Sensor: agent.SensorFailed},
		{Sensor: agent.SensorPassed, BouncesExhausted: true},
		{FinalEmpty: true},
		{FinalTruncated: true},
		{TruncatedBySteps: true},
		{ContextOverflowed: true},
		{StopReason: llm.StopRefusal},
		{StopReason: llm.StopPause},
		{StopReason: llm.StopOther},
		{Malformed: 1},
		{Malformed: 1, MalformedExhausted: true},
		{Decoding: llm.DecodingReport{FallbackFormat: "hermes"}},
		{Decoding: llm.DecodingReport{PrefillDisproved: true}},
		{Decoding: llm.DecodingReport{ReasoningReclassified: true}},
		{Decoding: llm.DecodingReport{ArgumentsRepaired: true}},
		{Decoding: llm.DecodingReport{DuplicateIDsRefused: true}},
		{Decoding: llm.DecodingReport{UnknownKindsMore: 1}},
	} {
		if got := labelled(o); strings.Contains(got, "did not run") || !strings.Contains(got, "not a clean result") {
			t.Errorf("%+v is called an unrun check:\n%s", o, got)
		}
	}
	for _, o := range []agent.Outcome{
		{Sensor: agent.SensorDegraded},
		{Sensor: agent.SensorInterrupted},
		{Sensor: "new"},
		{InterruptLogFailed: "disk full"},
		{WroteTruncated: true},
		{Panicked: 1},
	} {
		if got := labelled(o); !strings.Contains(got, "checks that did not run") {
			t.Errorf("%+v is not called an unrun check:\n%s", o, got)
		}
	}
}
