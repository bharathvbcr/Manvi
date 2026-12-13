package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/agent"
)

func TestMalformedExhaustedCLIStatusNoticeAndEscalation(t *testing.T) {
	o := agent.Outcome{
		Steps:              3,
		Malformed:          3,
		MalformedExhausted: true,
	}

	gotErr := outcomeStatus(o)
	if !errors.Is(gotErr, errMalformedExhausted) {
		t.Fatalf("outcomeStatus = %v, want %v", gotErr, errMalformedExhausted)
	}

	var notes bytes.Buffer
	if code := statusFor(gotErr, &notes); code == 0 {
		t.Fatalf("statusFor(errMalformedExhausted) = 0, want non-zero")
	}

	notices := outcomeNotices(o, 500)
	var sawDegraded, sawExhausted bool
	for _, n := range notices {
		if len(n.Degraded) > 0 {
			sawDegraded = true
		}
		if strings.Contains(n.Text, "exhausted") && strings.Contains(n.Text, "malformed") {
			sawExhausted = true
		}
	}
	if !sawDegraded {
		t.Errorf("outcomeNotices did not mark MalformedExhausted as Degraded: %+v", notices)
	}
	if !sawExhausted {
		t.Errorf("outcomeNotices did not mention malformed retry exhaustion: %q", noticeText(notices))
	}

	ev := escalationEvidence(o, "some summary", 500)
	if ev == "" {
		t.Fatal("escalationEvidence returned empty string for MalformedExhausted")
	}
	if !strings.Contains(ev, "malformed") {
		t.Errorf("escalationEvidence = %q, want mention of malformed tool calls", ev)
	}

	// Even when summary is empty, MalformedExhausted should report its specific reason.
	evEmpty := escalationEvidence(o, "", 500)
	if !strings.Contains(evEmpty, "malformed") {
		t.Errorf("escalationEvidence with empty summary = %q, want malformed reason", evEmpty)
	}

	evTotalNarrowed := escalationEvidence(agent.Outcome{
		Steps:                    8,
		Malformed:                6,
		MalformedExhausted:       true,
		MalformedExhaustedReason: "total",
		ToolSurfaceNarrowed:      true,
	}, "summary", 500)
	if !strings.Contains(evTotalNarrowed, "per-turn total") || !strings.Contains(evTotalNarrowed, "core tools") {
		t.Errorf("escalationEvidence(total+narrowed) = %q, want mention of per-turn total and core tools", evTotalNarrowed)
	}
}
