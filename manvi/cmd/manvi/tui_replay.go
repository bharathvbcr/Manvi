package main

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/agent"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// maxReplayEvents bounds the transcript a resumed tab opens with. The app holds
// at most 512 events for a tab it has not registered yet and drops the newest
// past that, so this leaves room for the banner and the notices around it.
const maxReplayEvents = 400

// replayResumedLog shows a resumed session's saved transcript: its last
// maxReplayEvents events from the start of a prompt, with a notice saying what
// was left out and carrying the overrides and the checks that did not pass
// there: a session is as strict as all of its turns, not only the ones on
// screen. It ends by stating the lease this session holds, as
// replayResumedLeases does and for the same reason.
func replayResumedLog(sink ui.Sink, events []session.Event, held string) {
	tail := projectSaved(events)
	shown := ""
	for _, ev := range tail {
		if ev.Kind == ui.KindLease {
			shown = ev.TaskID
		}
	}
	if cut := len(tail) - maxReplayEvents; cut > 0 {
		for i := cut; i < len(tail); i++ {
			if tail[i].Kind == ui.KindTurnStart {
				cut = i
				break
			}
		}
		prompts := 0
		omitted := ui.Event{Kind: ui.KindNotice, At: time.Now().UTC()}
		for _, ev := range tail[:cut] {
			if ev.Kind == ui.KindTurnStart {
				prompts++
			}
			if ev.GrantID != "" {
				omitted.EarlierGrants++
			}
			omitted.Degraded = appendMissing(omitted.Degraded, ev.Degraded)
			omitted.Weakened = appendMissing(omitted.Weakened, ev.Weakened)
		}
		tail = tail[cut:]
		omitted.Text = fmt.Sprintf("earlier turns not shown: %d event(s) from %d prompt(s) are in the saved session", cut, prompts)
		if omitted.EarlierGrants > 0 {
			omitted.Text += fmt.Sprintf("; %d override(s) were applied in them", omitted.EarlierGrants)
		}
		sink.Emit(omitted)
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

// appendMissing adds to list the items it does not hold.
func appendMissing(list, items []string) []string {
	for _, item := range items {
		if !slices.Contains(list, item) {
			list = append(list, item)
		}
	}
	return list
}

// projectSaved is the transcript of events that ran somewhere else or earlier.
//
// It differs from ui.Project, which follows a turn as it runs, in the two things
// a saved log does not hold the way a live one does. The deltas a reply streamed
// in are not saved, so the reply is read from the message they settled into. And
// what a finished turn's outcome said (its check failed, or never ran) is in
// records a terminal does not draw, so it is said again from those, after the
// turn it belongs to.
func projectSaved(events []session.Event) []ui.Event {
	var replay replayBuffer
	var seen streamed
	var turn []session.Event
	for _, e := range events {
		if e.Type == session.TurnStart {
			replay.addOutcome(turn)
			turn = nil
		}
		turn = append(turn, e)
		for _, out := range append(ui.Project(e), seen.settled(e)...) {
			if out.Kind.WireOnly() || out.Kind == ui.KindStatus {
				// Not drawn, or what a turn was doing at the time: neither is
				// true of a session that is only being opened.
				continue
			}
			replay.add(out)
		}
	}
	replay.addOutcome(turn)
	return replay.events
}

// streamed is which parts of the reply being read arrived as deltas, and so are
// drawn already when the whole message follows them.
type streamed struct{ text, reasoning bool }

// settled is what e, a whole reply, shows beyond the deltas seen before it: all
// of it in a saved log, and nothing in one that still holds them.
func (s *streamed) settled(e session.Event) []ui.Event {
	switch e.Type {
	case session.AssistantChunk:
		var chunk llm.Chunk
		if err := json.Unmarshal(e.Data, &chunk); err != nil {
			return nil // ui.Project has reported it
		}
		s.text = s.text || chunk.Kind == llm.ChunkText
		s.reasoning = s.reasoning || chunk.Kind == llm.ChunkReasoning
		return nil
	case session.StepStart, session.StreamRetried:
		// What came before belongs to another reply, or was discarded.
		*s = streamed{}
		return nil
	case session.AssistantMessage:
	default:
		return nil
	}
	had := *s
	*s = streamed{}
	var data session.MessageData
	if err := json.Unmarshal(e.Data, &data); err != nil || data.Origin == session.OriginHarness {
		return nil // reported by ui.Project, or not the model's words
	}
	var out []ui.Event
	for _, block := range data.Message.Content {
		switch b := block.(type) {
		case llm.TextBlock:
			if !had.text && b.Text != "" {
				out = append(out, ui.Event{Kind: ui.KindText, At: e.At, Text: b.Text})
			}
		case llm.ReasoningBlock:
			if had.reasoning {
				continue
			}
			ev := ui.Event{Kind: ui.KindReasoning, At: e.At, Text: b.Text}
			switch {
			case b.Redacted:
				ev.ReasoningState = ui.ReasoningRedacted
			case b.Text == "":
				// The provider kept the text: a thought that opened and had none.
				ev.ReasoningState = ui.ReasoningStarted
				out = append(out, ev)
				ev.ReasoningState = ui.ReasoningOmitted
			}
			out = append(out, ev)
		}
	}
	return out
}

// addOutcome closes a turn with what its records say about how it ended, in the
// words the live run used.
func (b *replayBuffer) addOutcome(turn []session.Event) {
	b.flush()
	if len(turn) == 0 {
		return
	}
	at := turn[len(turn)-1].At
	for _, n := range outcomeNotices(agent.RecordedOutcome(turn), 0) {
		b.events = append(b.events, outcomeEvent(n, at))
	}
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
