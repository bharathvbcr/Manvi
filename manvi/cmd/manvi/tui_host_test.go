package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/llm/replay"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// commandHost is a host with one idle session, S1, whose transcript is
// captured, so what a slash command reports there can be asserted.
func commandHost(t *testing.T) (*harnessHost, *capturingSink) {
	t.Helper()
	sink := &capturingSink{}
	h := &harnessHost{
		reg:       newTestRegistry(t),
		sessions:  map[string]*tuiSession{"S1": {id: "S1"}},
		busyTurns: func(string) []string { return nil },
		sinks:     func(string) ui.Sink { return sink },
	}
	return h, sink
}

// kinds is the sequence of event kinds a transcript received.
func kinds(events []ui.Event) []ui.Kind {
	out := make([]ui.Kind, 0, len(events))
	for _, e := range events {
		out = append(out, e.Kind)
	}
	return out
}

func sameKinds(got, want []ui.Kind) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestASlashCommandReportsIntoTheTranscript pins what Command puts in front of
// the operator for each way a command can end. A command's failure is reported
// into the transcript and never returned: a failed command is not a reason to
// end the session.
func TestASlashCommandReportsIntoTheTranscript(t *testing.T) {
	// A failure is answered with a failed result before the error: the start
	// row is paired with its result, and one left unanswered read "Running
	// /nope" for the rest of the session.
	cases := []struct {
		name, cmd, args string
		busy            []string
		want            []ui.Kind
		// text is a fragment the last event must carry.
		text string
	}{
		{
			name: "unreadable arguments", cmd: "flags", args: `set llm.local.stop "unterminated`,
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindError}, text: "unterminated",
		},
		{
			name: "unknown command", cmd: "nope",
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindError}, text: `unknown command "nope"`,
		},
		{
			name: "a command handled by the face", cmd: "quit",
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult}, text: "(no output)",
		},
		{
			name: "reading the flag table", cmd: "flags",
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindNotice}, text: "/settings opens",
		},
		{
			name: "pull while another session is busy", cmd: "pull", busy: []string{"S2"},
			want: []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindError}, text: "/pull needs every session idle; active sessions: S2",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, sink := commandHost(t)
			if c.busy != nil {
				h.busyTurns = func(string) []string { return c.busy }
			}
			if err := h.Command(context.Background(), "S1", c.cmd, c.args); err != nil {
				t.Fatalf("Command returned %v; a command's own failure belongs in the transcript", err)
			}
			if got := kinds(sink.events); !sameKinds(got, c.want) {
				t.Fatalf("transcript kinds = %v, want %v (%+v)", got, c.want, sink.events)
			}
			if start := sink.events[0]; start.Tool != "/"+c.cmd || start.Detail != c.args {
				t.Errorf("tool start = %q %q, want %q %q", start.Tool, start.Detail, "/"+c.cmd, c.args)
			}
			if last := sink.events[len(sink.events)-1]; !strings.Contains(last.Text, c.text) {
				t.Errorf("last event text = %q, want it to contain %q", last.Text, c.text)
			}
		})
	}
}

// TestASlashFlagsSetAppliesTheChange: a set that moved a flag hands the key to
// the host, which tells every session what the move reaches, and does not
// offer the /settings pointer that belongs to reading the table.
func TestASlashFlagsSetAppliesTheChange(t *testing.T) {
	h, sink := commandHost(t)
	if err := h.Command(context.Background(), "S1", "flags", "set "+flags.LLMLocalTemperature+" 0.2"); err != nil {
		t.Fatal(err)
	}
	if got, want := kinds(sink.events), []ui.Kind{ui.KindToolStart, ui.KindToolResult, ui.KindNotice}; !sameKinds(got, want) {
		t.Fatalf("transcript kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	if notice := sink.events[2].Text; strings.Contains(notice, "/settings opens") {
		t.Errorf("a set was followed by the read-only pointer rather than the change notice: %q", notice)
	}
	if v, _, err := h.reg.String(flags.LLMLocalTemperature); err != nil || v != "0.2" {
		t.Errorf("%s = %q, %v after the set", flags.LLMLocalTemperature, v, err)
	}
}

// TestASlashCommandForAnUnknownSessionIsAnError: the one failure Command
// returns rather than reports, because there is no transcript to report it in.
func TestASlashCommandForAnUnknownSessionIsAnError(t *testing.T) {
	h, sink := commandHost(t)
	if err := h.Command(context.Background(), "S9", "quit", ""); err == nil {
		t.Fatal("a command for a session that does not exist was accepted")
	}
	if len(sink.events) != 0 {
		t.Errorf("events were emitted for a session that does not exist: %+v", sink.events)
	}
}

// TestATurnReportsItsSpendAndOutcomeIntoTheTranscript pins what Submit puts in
// front of the operator after a turn: one usage line summing every step, then
// one line per outcome notice — here, the bounce the end-of-turn check made
// and the output cap the first answer hit.
func TestATurnReportsItsSpendAndOutcomeIntoTheTranscript(t *testing.T) {
	h := tuiTurnHost(t, truncatedThenDone(), nil)
	sink := &capturingSink{}
	h.sinks = func(string) ui.Sink { return sink }
	if err := h.Submit(context.Background(), "S1", "answer me"); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	if got, want := kinds(sink.events), []ui.Kind{ui.KindUsage, ui.KindReport, ui.KindReport}; !sameKinds(got, want) {
		t.Fatalf("transcript kinds = %v, want %v (%+v)", got, want, sink.events)
	}
	if usage := sink.events[0]; usage.InputTokens != 300 || usage.OutputTokens != 30 {
		t.Errorf("usage = %d in / %d out, want both steps summed: 300 / 30", usage.InputTokens, usage.OutputTokens)
	}
	for i, fragment := range []string{"sent this turn back 1 time", "output cap"} {
		if text := sink.events[i+1].Text; !strings.Contains(text, fragment) {
			t.Errorf("report %d = %q, want it to mention %q", i, text, fragment)
		}
	}
}

func TestHarnessHostCloseSessionSerializesTurnsAndRejectsNewWork(t *testing.T) {
	t.Run("rejects Submit and Command once CloseSession starts and waits for active turn", func(t *testing.T) {
		h, _ := commandHost(t)
		s := h.sessions["S1"]

		// Simulate an active turn already holding the session lifecycle guard.
		if err := s.beginTurn(); err != nil {
			t.Fatalf("beginTurn: %v", err)
		}

		var turnEnded atomic.Bool
		var closeReturned atomic.Bool
		closeErrCh := make(chan error, 1)
		go func() {
			err := h.CloseSession(context.Background(), "S1")
			closeReturned.Store(true)
			closeErrCh <- err
		}()

		// Wait until CloseSession marks s.closing.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			s.lifeMu.Lock()
			closing := s.closing
			s.lifeMu.Unlock()
			if closing {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if closeReturned.Load() {
			t.Fatal("CloseSession returned before the active turn finished")
		}

		// Concurrent Submit and Command must be rejected immediately once closing starts.
		if err := h.Submit(context.Background(), "S1", "hello"); err == nil || !strings.Contains(err.Error(), "closing") {
			t.Fatalf("Submit while closing = %v, want closing error", err)
		}
		if err := h.Command(context.Background(), "S1", "version", ""); err == nil || !strings.Contains(err.Error(), "closing") {
			t.Fatalf("Command while closing = %v, want closing error", err)
		}

		// Finish the active turn; CloseSession must then complete cleanly.
		turnEnded.Store(true)
		s.endTurn()

		select {
		case err := <-closeErrCh:
			if err != nil {
				t.Fatalf("CloseSession returned error after turn ended: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for CloseSession to complete after active turn ended")
		}
		if !turnEnded.Load() {
			t.Fatal("expected turn to have ended before CloseSession completed")
		}
	})

	t.Run("does not release session if CloseSession context expires during active turn", func(t *testing.T) {
		h, _ := commandHost(t)
		s := h.sessions["S1"]
		if err := s.beginTurn(); err != nil {
			t.Fatalf("beginTurn: %v", err)
		}
		defer s.endTurn()

		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		err := h.CloseSession(ctx, "S1")
		if err == nil || !strings.Contains(err.Error(), "active turn") {
			t.Fatalf("CloseSession with active turn and expiring ctx = %v, want active-turn error", err)
		}

		// Session remains registered so shutdown/retry can still observe it.
		h.mu.Lock()
		_, stillPresent := h.sessions["S1"]
		h.mu.Unlock()
		if !stillPresent {
			t.Fatal("session S1 was deleted from harnessHost despite CloseSession timing out")
		}
	})

	t.Run("concurrent CloseSession calls are idempotent", func(t *testing.T) {
		h, _ := commandHost(t)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- h.CloseSession(context.Background(), "S1")
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent CloseSession returned error: %v", err)
			}
		}
	})
}

// failAfterStepProvider completes one step (calling onStep) and then returns
// step2Err on the second step, modelling a mid-turn provider failure or cancel.
type failAfterStepProvider struct {
	inner    *replay.Provider
	step2Err error
	calls    int
	onStep1  func()
}

func (p *failAfterStepProvider) Name() string { return p.inner.Name() }
func (p *failAfterStepProvider) Capability(model string) (llm.Capability, bool) {
	return p.inner.Capability(model)
}
func (p *failAfterStepProvider) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	p.calls++
	if p.calls == 1 {
		if p.onStep1 != nil {
			p.onStep1()
		}
		return p.inner.Stream(ctx, req)
	}
	return nil, p.step2Err
}

func TestSubmitEmitsPartialUsageOnCancelledOrFailedTurn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		step2Err  error
		delegated bool
	}{
		{name: "canceled after step 1", step2Err: context.Canceled},
		{name: "provider error after step 1 with delegated spend", step2Err: errors.New("provider 503"), delegated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var h *harnessHost
			prov := &failAfterStepProvider{
				inner:    truncatedThenDone(),
				step2Err: tc.step2Err,
				onStep1: func() {
					if tc.delegated {
						h.sessions["S1"].subMeter.add(devcouncil.SubAgentUsage{
							Model:        "sub-m",
							InputTokens:  50,
							OutputTokens: 15,
						})
					}
				},
			}
			h = tuiTurnHostWithProvider(t, prov, "m", nil)
			sink := &capturingSink{}
			h.sinks = func(string) ui.Sink { return sink }

			err := h.Submit(context.Background(), "S1", "answer me")
			if !errors.Is(err, tc.step2Err) {
				t.Fatalf("Submit error = %v, want %v", err, tc.step2Err)
			}

			var usages []ui.Event
			for _, ev := range sink.events {
				if ev.Kind == ui.KindUsage {
					usages = append(usages, ev)
				}
			}
			if len(usages) != 1 {
				t.Fatalf("emitted %d KindUsage events on failed turn, want 1 (%+v)", len(usages), sink.events)
			}
			wantIn, wantOut := 100, 10
			if tc.delegated {
				wantIn += 50
				wantOut += 15
			}
			if usages[0].InputTokens != wantIn || usages[0].OutputTokens != wantOut {
				t.Errorf("partial KindUsage = %d in / %d out, want %d in / %d out",
					usages[0].InputTokens, usages[0].OutputTokens, wantIn, wantOut)
			}
		})
	}
}

func TestSubmitSkipsUsageOnErrorWhenNothingWasSpent(t *testing.T) {
	prov := &failAfterStepProvider{
		inner:    truncatedThenDone(),
		step2Err: errors.New("immediate failure"),
		calls:    1, // fail immediately on first Stream call
	}
	h := tuiTurnHostWithProvider(t, prov, "m", nil)
	sink := &capturingSink{}
	h.sinks = func(string) ui.Sink { return sink }

	if err := h.Submit(context.Background(), "S1", "answer me"); err == nil {
		t.Fatal("expected Submit to fail")
	}
	for _, ev := range sink.events {
		if ev.Kind == ui.KindUsage {
			t.Fatalf("unexpected KindUsage event when zero tokens were spent: %+v", ev)
		}
	}
}

func TestTUILeaseSinkEmitsKindLeaseWithoutToken(t *testing.T) {
	sink := &capturingSink{}
	ls := tuiLeaseSink{sink: sink}

	ls.HoldLease("TASK-99", "secret-lease-token")
	ls.DropLease("TASK-99")

	if got, want := kinds(sink.events), []ui.Kind{ui.KindLease, ui.KindLease}; !sameKinds(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	if sink.events[0].TaskID != "TASK-99" {
		t.Errorf("acquire TaskID = %q, want TASK-99", sink.events[0].TaskID)
	}
	if strings.Contains(sink.events[0].Text, "secret-lease-token") {
		t.Errorf("acquire event leaked lease token: %q", sink.events[0].Text)
	}
	if sink.events[1].TaskID != "" {
		t.Errorf("release TaskID = %q, want empty", sink.events[1].TaskID)
	}
}
