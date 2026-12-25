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
		for _, want := range []string{"seed prompt", "nightly follow-up"} {
			if !strings.Contains(shown.String(), want) {
				t.Errorf("%s: transcript lacks %q; events shown: %q", how, want, shown.String())
			}
		}
	}
}

// A long session opens on its last turns, says that earlier ones are left out,
// and stays within what the app holds for a tab it has not registered.
func TestReplayedTranscriptIsBoundedAndKeepsTheLatestTurns(t *testing.T) {
	log := session.NewLog()
	add := func(kind session.Type, data any) {
		t.Helper()
		if _, err := log.Append(kind, data); err != nil {
			t.Fatal(err)
		}
	}
	add(session.LeaseChanged, session.LeaseChangedData{TaskID: "TASK-7", Action: "acquired"})
	for turn := range 300 {
		add(session.UserMessage, session.MessageData{Message: llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock{Text: fmt.Sprintf("prompt %d.", turn)}}}})
		for range 50 {
			add(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkText, Text: "word "})
		}
		add(session.StepEnd, session.StepEndData{})
		add(session.TurnEnd, nil)
	}
	add(session.AssistantChunk, llm.Chunk{Kind: llm.ChunkReasoning, Text: "cut off"})

	var got []ui.Event
	replayResumedLog(ui.SinkFunc(func(e ui.Event) { got = append(got, e) }), log.Events(), "")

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
