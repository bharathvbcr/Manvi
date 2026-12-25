package main

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

func TestResumeShowsTheSavedTranscript(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	sc := rig.schedule(t, "nightly follow-up")
	if err := rig.wake(t, sc); err != nil {
		t.Fatal(err)
	}
	for _, how := range []string{"/sessions", "--resume"} {
		var mu sync.Mutex
		var shown strings.Builder
		h := &harnessHost{
			reg: scheduledTestRegistry(t), sessions: map[string]*tuiSession{},
			daemon: rig.host.daemon, noDaemonSpawn: true, firstSession: make(chan string, 1),
			sinks: func(string) ui.Sink {
				return ui.SinkFunc(func(e ui.Event) {
					mu.Lock()
					defer mu.Unlock()
					shown.WriteString(string(e.Kind) + ": " + e.Text + "\n")
				})
			},
		}
		t.Cleanup(func() { _ = h.closeSessionStore() })
		var err error
		if how == "--resume" {
			h.initialOpts.resume = sc.SessionID
			_, _, err = h.NewSession(t.Context())
		} else {
			_, _, err = h.ResumeSession(t.Context(), sc.SessionID)
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"turn.start: seed prompt", "turn.start: nightly follow-up", "assistant.text: done"} {
			if !strings.Contains(shown.String(), want) {
				t.Errorf("%s: transcript lacks %q; events shown: %q", how, want, shown.String())
			}
		}
	}
}

// A long session opens on its last turns, says that earlier ones are left out,
// and stays within what the app holds for a tab it has not registered.
func TestReplayedTranscriptIsBoundedAndKeepsTheLatestTurns(t *testing.T) {
	s := newSavedLog(t)
	s.add(session.LeaseChanged, session.LeaseChangedData{TaskID: "TASK-7", Action: "acquired"})
	for turn := range 300 {
		s.prompt(fmt.Sprintf("prompt %d.", turn))
		s.answer(llm.TextBlock{Text: strings.Repeat("word ", 50)})
		s.add(session.TurnEnd, nil)
	}
	s.add(session.TurnStart, nil)
	s.answer(llm.ReasoningBlock{Text: "cut off"})

	check := func(events []session.Event) {
		t.Helper()
		var got []ui.Event
		replayResumedLog(ui.SinkFunc(func(e ui.Event) { got = append(got, e) }), events, "")

		if len(got) == 0 || len(got) > maxReplayEvents+3 {
			t.Fatalf("%d events replayed", len(got))
		}
		if got[0].Kind != ui.KindNotice || !strings.Contains(got[0].Text, "earlier turns not shown") {
			t.Errorf("first event = %+v, want the omission notice", got[0])
		}
		if got[1].Kind != ui.KindTurnStart {
			t.Errorf("the tail opens on %s, not on a prompt", got[1].Kind)
		}
		last, reply, thought := "", 0, false
		leases := 0
		for i, e := range got {
			switch e.Kind {
			case ui.KindTurnStart:
				last, reply = e.Text, 0
			case ui.KindText:
				reply += len(e.Text)
			case ui.KindReasoning:
				thought = got[i+1].Kind == ui.KindTurnEnd
			case ui.KindLease:
				leases++
				if e.TaskID != "" {
					t.Errorf("the tab claims the lease on %s", e.TaskID)
				}
			}
			if e.Kind.WireOnly() {
				t.Errorf("a %s event was replayed", e.Kind)
			}
		}
		if last != "prompt 299." || reply != 50*len("word ") {
			t.Errorf("last turn = %q with %d bytes of reply", last, reply)
		}
		if !thought {
			t.Error("the thought the log stops in was left arriving")
		}
		if leases != 1 {
			t.Errorf("%d lease events, want the closing one", leases)
		}
	}
	check(s.reopened())
	// And a log that still holds its deltas, one event for every word.
	streamed := newSavedLog(t)
	streamed.add(session.LeaseChanged, session.LeaseChangedData{TaskID: "TASK-7", Action: "acquired"})
	for turn := range 300 {
		streamed.prompt(fmt.Sprintf("prompt %d.", turn))
		for range 50 {
			streamed.add(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "word "})
		}
		streamed.add(session.StepEnd, session.StepEndData{})
		streamed.add(session.TurnEnd, nil)
	}
	streamed.add(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkReasoning, Text: "cut off"})
	check(streamed.log.Events())
}

// A tab whose session a wake-up added to shows what the wake-up answered when it
// takes the saved copy in, not only the prompt.
func TestAReloadAfterAWakeUpShowsItsReply(t *testing.T) {
	rig := newScheduledRig(t, permissionModeAsk, func(turn int) (map[string]any, string) {
		return map[string]any{"content": fmt.Sprintf("answer %d", turn)}, "stop"
	})
	if err := rig.wake(t, rig.schedule(t, "nightly follow-up")); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []ui.Event
	rig.host.sinks = func(string) ui.Sink {
		return ui.SinkFunc(func(e ui.Event) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, e)
		})
	}
	if err := rig.host.Submit(t.Context(), "S1", "and now"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	text := transcriptText(got)
	woke := strings.Index(text, "turn.start: nightly follow-up")
	reply := strings.Index(text, "assistant.text: answer 2")
	now := strings.Index(text, "turn.start: and now")
	if woke < 0 || reply < woke || now < reply {
		t.Errorf("wake-up at %d, its reply at %d, the next prompt at %d:\n%s", woke, reply, now, text)
	}
	if n := strings.Count(text, "answer 3"); n != 1 {
		t.Errorf("the live reply is drawn %d times", n)
	}
}
