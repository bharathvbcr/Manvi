package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// maxReplayEvents bounds the transcript a resumed tab opens with. The app holds
// at most 512 events for a tab it has not registered yet and drops the newest
// past that, so this leaves room for the banner and the notices around it.
const maxReplayEvents = 400

// replayResumedLog shows a resumed session's saved transcript: its last
// maxReplayEvents events from the start of a prompt, with a notice saying what
// was left out. It ends by stating the lease this session holds, as
// replayResumedLeases does and for the same reason.
func replayResumedLog(sink ui.Sink, events []session.Event, held string) {
	shown := ""
	var replay replayBuffer
	for _, e := range events {
		for _, out := range ui.Project(e) {
			if out.Kind.WireOnly() || out.Kind == ui.KindStatus {
				// Not drawn, or what a turn was doing at the time: neither is
				// true of a session that is only being opened.
				continue
			}
			if out.Kind == ui.KindLease {
				shown = out.TaskID
			}
			replay.add(out)
		}
	}
	replay.flush()

	tail := replay.events
	if cut := len(tail) - maxReplayEvents; cut > 0 {
		for i := cut; i < len(tail); i++ {
			if tail[i].Kind == ui.KindTurnStart {
				cut = i
				break
			}
		}
		prompts := 0
		for _, ev := range tail[:cut] {
			if ev.Kind == ui.KindTurnStart {
				prompts++
			}
		}
		tail = tail[cut:]
		sink.Emit(ui.Event{
			Kind: ui.KindNotice, At: time.Now().UTC(),
			Text: fmt.Sprintf("earlier turns not shown: %d event(s) from %d prompt(s) are in the saved session", cut, prompts),
		})
	}
	for _, ev := range tail {
		sink.Emit(ev)
	}
	if n := len(tail); n > 0 && tail[n-1].Kind != ui.KindTurnEnd {
		// The log stops inside a turn. Nothing is still arriving, so whatever
		// came last must not be drawn as though it were.
		sink.Emit(ui.Event{Kind: ui.KindTurnEnd, At: tail[n-1].At})
	}
	settleResumedLease(sink, shown, held)
}

// replayBuffer collects projected events, joining the deltas a reply or a
// thought streamed in: each is an event of its own in the log, and a long reply
// alone would fill the bound.
type replayBuffer struct {
	events []ui.Event
	// run is the stream being joined, body its text up to last, its newest delta.
	run  *ui.Event
	body strings.Builder
	last *ui.Event
}

func (b *replayBuffer) add(ev ui.Event) {
	if ev.Kind != ui.KindText && ev.Kind != ui.KindReasoning {
		b.flush()
		b.events = append(b.events, ev)
		return
	}
	if b.run != nil && b.run.Kind == ev.Kind && ev.ReasoningState == "" {
		if b.last != nil {
			b.body.WriteString(b.last.Text)
		}
		b.last = &ev
		return
	}
	b.flush()
	b.run = &ev
	b.body.WriteString(ev.Text)
}

// flush ends the stream being joined. Its last delta stays an event of its own,
// because its time is when the stream stopped.
func (b *replayBuffer) flush() {
	if b.run != nil {
		b.run.Text = b.body.String()
		b.events = append(b.events, *b.run)
	}
	if b.last != nil {
		b.events = append(b.events, *b.last)
	}
	b.run, b.last = nil, nil
	b.body.Reset()
}
