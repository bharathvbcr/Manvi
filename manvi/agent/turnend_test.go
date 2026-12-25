package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/core/bus"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/budget"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/llm/transport"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

// recordedEnd is what the log's one turn/end says.
func recordedEnd(t *testing.T, log *session.Log) session.TurnEndData {
	t.Helper()
	var end session.TurnEndData
	n := 0
	for _, e := range log.Events() {
		if e.Type != session.TurnEnd {
			continue
		}
		n++
		if len(e.Data) == 0 {
			continue
		}
		if err := json.Unmarshal(e.Data, &end); err != nil {
			t.Fatal(err)
		}
	}
	if n != 1 {
		t.Fatalf("%d turn/end events, want 1", n)
	}
	return end
}

func TestATurnsEndIsInTheLog(t *testing.T) {
	refusal := answerTurn("no way")
	refusal.StopReason = llm.StopRefusal
	loop, log := loopOver(t, []replay.Turn{refusal})
	out := run(t, loop)
	if got := recordedEnd(t, log); got != (session.TurnEndData{StopReason: llm.StopRefusal}) {
		t.Errorf("a refusal is recorded as %+v", got)
	}
	if got := RecordedOutcome(log.Events()); got.StopReason != out.StopReason || got.Steps != out.Steps {
		t.Errorf("read back as %q after %d steps, want %q after %d", got.StopReason, got.Steps, out.StopReason, out.Steps)
	}

	loop, log = loopOver(t, []replay.Turn{nullTurn(), nullTurn()})
	loop.cfg.MaxSteps = 1
	run(t, loop)
	if got := RecordedOutcome(log.Events()); !got.TruncatedBySteps || got.Steps != 1 {
		t.Errorf("the step ceiling reads back as %+v", got)
	}

	loop, log = loopOver(t, []replay.Turn{{Err: "boom with sk-looking text"}})
	if _, err := loop.Run(t.Context(), goPrompt()); err == nil {
		t.Fatal("the turn did not fail")
	}
	if got := recordedEnd(t, log); got.Failure == "" || got.Failure == session.TurnCancelled {
		t.Errorf("a failed turn is recorded as %+v", got)
	}
	for _, e := range log.Events() {
		if e.Type == session.TurnEnd && strings.Contains(string(e.Data), "boom") {
			t.Errorf("turn/end holds the error's text: %s", e.Data)
		}
	}

	loop, log = loopOver(t, []replay.Turn{answerTurn("never delivered")})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := loop.Run(ctx, goPrompt()); err == nil {
		t.Fatal("the turn was not cancelled")
	}
	if got := recordedEnd(t, log); got.Failure != session.TurnCancelled {
		t.Errorf("a cancelled turn is recorded as %+v", got)
	}
}

// A panic reaches the deferred closer with no error. It is not a clean end.
func TestATurnThatPanickedIsNotRecordedAsClean(t *testing.T) {
	loop, log := loopOver(t, []replay.Turn{answerTurn("x")})
	if _, err := bus.OnWaterfall(loop.bus, func(PreStep, bus.Next[PreStep]) PreStep { panic("listener") }); err != nil {
		t.Fatal(err)
	}
	var err error
	func() {
		defer func() { _ = recover() }()
		_, err = loop.Run(t.Context(), goPrompt())
	}()
	if got := recordedEnd(t, log); got.Failure != session.TurnFailedOther {
		t.Errorf("recorded as %+v (Run's error: %v)", got, err)
	}
}

func TestTurnFailureNamesAClass(t *testing.T) {
	http429 := &transport.Error{Provider: "p", Status: http.StatusTooManyRequests, Body: "slow down"}
	for _, tc := range []struct {
		err  error
		want session.TurnEndData
	}{
		{nil, session.TurnEndData{Failure: session.TurnFailedOther}},
		{errors.New("x"), session.TurnEndData{Failure: session.TurnFailedOther}},
		{fmt.Errorf("w: %w", context.Canceled), session.TurnEndData{Failure: session.TurnCancelled}},
		{context.DeadlineExceeded, session.TurnEndData{Failure: session.TurnTimedOut}},
		{fmt.Errorf("w: %w", budget.ErrExhausted), session.TurnEndData{Failure: session.TurnOverSpend}},
		{fmt.Errorf("w: %w", ErrSpendBreakerTripped), session.TurnEndData{Failure: session.TurnOverSpend}},
		{fmt.Errorf("w: %w", http429), session.TurnEndData{Failure: session.TurnFailedProvider, HTTPStatus: 429}},
		{&transport.Error{Provider: "p", Err: errors.New("dial")}, session.TurnEndData{Failure: session.TurnFailedProvider}},
	} {
		if got := turnFailure(tc.err); got != tc.want {
			t.Errorf("%v: %+v, want %+v", tc.err, got, tc.want)
		}
	}
}
