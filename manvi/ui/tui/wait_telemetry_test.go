package tui

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func renderBufferText(b *render.Buffer) string {
	var sb strings.Builder
	bounds := b.Bounds()
	for y := bounds.Y; y < bounds.Y+bounds.H; y++ {
		for x := bounds.X; x < bounds.X+bounds.W; x++ {
			r := b.Cell(x, y).R
			if r == 0 {
				r = ' '
			}
			sb.WriteRune(r)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// hasStallWarning reports whether a rendered row carries either stall label.
func hasStallWarning(s string) bool {
	return strings.Contains(s, "(no response") || strings.Contains(s, "(waiting on provider")
}

func TestRetryCountdownAndStallSuppression(t *testing.T) {
	base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	now := base

	v := NewAgentView("S1", "retry-test")
	v.now = func() time.Time { return now }
	v.SetBusy(true, "working")

	// Simulate 429 retry with Retry-After: 20s (attempt 2/4).
	v.Apply(ui.Event{
		Kind:        ui.KindStatus,
		At:          now,
		Phase:       "retrying",
		Attempt:     2,
		MaxAttempts: 4,
		HTTPStatus:  http.StatusTooManyRequests,
		WaitMillis:  (20 * time.Second).Milliseconds(),
		Text:        "retrying (attempt 2/4)",
	})

	// Must not pollute the scrollback transcript.
	if got := len(v.Scroll.Entries()); got != 0 {
		t.Fatalf("scrollback entries = %d, want 0", got)
	}

	// Advance 2 seconds: 18s remaining, StallSecs suppressed, tab stays tabRunning.
	now = base.Add(2 * time.Second)
	buf := render.NewBuffer(100, 20)
	v.Draw(buf, buf.Bounds(), Dark(), 0, nil, false)
	frame := renderBufferText(buf)
	if !strings.Contains(frame, "retrying in 18s (attempt 2/4)") {
		t.Fatalf("working row missing retry countdown, frame:\n%s", frame)
	}
	if hasStallWarning(frame) {
		t.Fatalf("working row unexpectedly showed stall warning during retry backoff:\n%s", frame)
	}
	if v.Status.StallSecs != 0 {
		t.Errorf("StallSecs = %d, want 0 during active retry backoff", v.Status.StallSecs)
	}

	// Advance 16 seconds (past the 15s stall threshold, still inside 20s retry window).
	now = base.Add(16 * time.Second)
	buf2 := render.NewBuffer(100, 20)
	v.Draw(buf2, buf2.Bounds(), Dark(), 0, nil, false)
	frame2 := renderBufferText(buf2)
	if !strings.Contains(frame2, "retrying in 4s (attempt 2/4)") {
		t.Fatalf("working row missing updated retry countdown, frame:\n%s", frame2)
	}
	if hasStallWarning(frame2) {
		t.Fatalf("stall warning appeared while retry window still active:\n%s", frame2)
	}
	if state, words := v.tabState(now); state != tabRunning || words != "retrying" {
		t.Errorf("tabState = (%v, %q), want (tabRunning, %q)", state, words, "retrying")
	}

	// Also verify DrawActivity directly suppresses the stall warning while WaitSecs > 0.
	actBuf := render.NewBuffer(100, 1)
	DrawActivity(actBuf, actBuf.Bounds(), Dark(), Status{
		Busy:            true,
		BusyLabel:       "working",
		StallSecs:       25,
		WaitPhase:       "retrying",
		WaitSecs:        18,
		WaitAttempt:     2,
		WaitMaxAttempts: 4,
	}, 0, false)
	actLine := renderBufferText(actBuf)
	if !strings.Contains(actLine, "retrying in 18s (attempt 2/4)") || hasStallWarning(actLine) {
		t.Fatalf("DrawActivity = %q, want retry countdown without a stall warning", actLine)
	}

	// Advance past the 20s wait deadline (to 35s since lastActivity): stall warning resumes.
	now = base.Add(35 * time.Second)
	buf3 := render.NewBuffer(100, 20)
	v.Draw(buf3, buf3.Bounds(), Dark(), 0, nil, false)
	frame3 := renderBufferText(buf3)
	if !strings.Contains(frame3, "(no response 35s)") {
		t.Fatalf("stall warning did not resume after retry wait expired:\n%s", frame3)
	}
	if state, words := v.tabState(now); state != tabStalled || words != "no response" {
		t.Errorf("tabState after expiry = (%v, %q), want (tabStalled, %q)", state, words, "no response")
	}
}

func TestCompactionAndOverflowUpdatePhaseAndResetActivity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		typ     session.Type
		payload any
	}{
		{
			name: "ToolResultCompacted",
			typ:  session.ToolResultCompacted,
			payload: session.CompactionData{
				ToolCallID: "call-1",
				Text:       "shortened",
				FromBytes:  4000,
				ToBytes:    400,
			},
		},
		{
			name: "ContextOverflow",
			typ:  session.ContextOverflow,
			payload: session.OverflowData{
				EstimatedTokens: 12000,
				Threshold:       10000,
				ContextWindow:   16000,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
			now := base

			v := NewAgentView("S1", "compact-test")
			v.now = func() time.Time { return now }
			v.SetBusy(true, "working")

			// Advance 25s before compaction fires so we can verify lastActivity resets.
			now = base.Add(25 * time.Second)
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			projected := ui.Project(session.Event{Seq: 1, At: now, Type: tc.typ, Data: raw})
			for _, ev := range projected {
				v.Apply(ev)
			}

			if !v.lastActivity.Equal(now) {
				t.Errorf("lastActivity = %v, want reset to %v", v.lastActivity, now)
			}
			if got := len(v.Scroll.Entries()); got != 0 {
				t.Errorf("scrollback entries = %d, want 0 (no duplicate transcript entries)", got)
			}

			// 45s later (during local KV re-prefill), working row still shows compacting context and tab stays running.
			now = now.Add(45 * time.Second)
			buf := render.NewBuffer(100, 20)
			v.Draw(buf, buf.Bounds(), Dark(), 0, nil, false)
			frame := renderBufferText(buf)
			if !strings.Contains(frame, "compacting context") {
				t.Fatalf("working row missing compacting context:\n%s", frame)
			}
			if hasStallWarning(frame) {
				t.Fatalf("unexpected stall warning during compaction window:\n%s", frame)
			}
			if state, words := v.tabState(now); state != tabRunning || words != "compacting context" {
				t.Errorf("tabState = (%v, %q), want (tabRunning, %q)", state, words, "compacting context")
			}

			// When assistant text arrives, compaction phase clears.
			v.Apply(ui.Event{Kind: ui.KindText, At: now, Text: "done"})
			if v.waitPhase != "" {
				t.Errorf("waitPhase = %q after assistant text, want empty", v.waitPhase)
			}
		})
	}
}
