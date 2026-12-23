package ui

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// Stream holds back the end of a streamed reply while it could be the start of
// a credential.
//
// A reply arrives in pieces and each is scrubbed alone, so a credential cut
// between two of them is in neither. A face that has passed the first piece on
// cannot take it back, so the end of what it has is kept until the next piece
// shows what it was, or the text ends. Only text a watched value could begin
// with is kept: a character or two of ordinary prose, and mostly none.
//
// What it hands on is not cleaned. That is the face's own rule, and is applied
// after this one. A caller that shares a Stream between goroutines holds its own
// lock across Next and whatever writes the events.
//
// Two things are left. When the text ends inside a credential, what there was of
// it is handed on, so a value with another event in the middle of it reaches a
// reader who joins the two. And one the scrubber learns later was already
// written.
type Stream struct {
	// Secrets holds the watched values. Without one nothing is kept.
	Secrets *credentials.Scrubber
	// open is, for each agent whose text has an end that is kept, the event that
	// will carry it. Each agent has its own: their pieces interleave, and one
	// must neither complete nor cut short a value in another.
	open []Event
}

// Next takes one event and calls emit with those to show for it, in order: the
// text an agent had waiting comes before that agent's next event of another
// kind. The end of the turn ends every agent's text.
func (s *Stream) Next(e Event, emit func(Event)) {
	if s.Secrets == nil {
		emit(e)
		return
	}
	if e.Kind == KindTurnEnd && e.Agent == "" {
		s.End(emit)
	}
	for i, held := range s.open {
		if held.Agent != e.Agent {
			continue
		}
		if drawsNoText(e) && (e.Text == "" || held.Kind != e.Kind) {
			// Nothing of it comes between the text ahead and the text after, so
			// that ahead still waits. The event goes on by itself, as it may say
			// something else, and so may arrive before the text that waits.
			emit(e)
			return
		}
		s.open = append(s.open[:i], s.open[i+1:]...)
		if held.Kind == e.Kind {
			e.Text = held.Text + e.Text
		} else {
			emit(held)
		}
		break
	}
	if e.Kind == KindText || e.Kind == KindReasoning {
		if cut := safeCut(s.Secrets, e.Text); cut < len(e.Text) {
			held := e
			held.Text = e.Text[cut:]
			s.open = append(s.open, held)
			if cut == 0 {
				return
			}
			e.Text = e.Text[:cut]
		}
	}
	emit(e)
}

// drawsNoText reports a piece of a reply or a thought that has nothing to show:
// no text, or only carriage returns, which a face drops.
func drawsNoText(e Event) bool {
	return (e.Kind == KindText || e.Kind == KindReasoning) && strings.Trim(e.Text, "\r") == ""
}

// End hands on everything kept, when no more text is coming.
func (s *Stream) End(emit func(Event)) {
	open := s.open
	s.open = nil
	for _, held := range open {
		emit(held)
	}
}

// safeCut is how much of text can be handed on with more to come. Characters a
// face drops or a reader cannot see do not hide a value from ScrubText, so they
// do not hide the start of one here, up to the bound ScrubReach has: without it
// a run of them would be kept, and searched again at each piece, for as long as
// it went on.
func safeCut(secrets *credentials.Scrubber, text string) int {
	seen, at := withoutUnseen(text)
	for cut := len(text); ; {
		next := secrets.SafeCut(text, cut)
		if at != nil {
			limit := sort.SearchInts(at, next)
			c := secrets.SafeCut(seen, limit)
			if c < limit && len(text)-at[c]-(len(seen)-c) <= unseenMax {
				next = at[c]
			}
		}
		for next > 0 && next < len(text) && !utf8.RuneStart(text[next]) {
			next--
		}
		if next == cut {
			return cut
		}
		cut = next
	}
}

// withoutUnseen is text without its carriage returns and the characters that
// draw nothing, and where in text each byte of that was. The offsets are nil
// when text has none of them.
func withoutUnseen(text string) (string, []int) {
	unseen := func(r rune) bool { return r == '\r' || drawsNothing(r) }
	found := false
	for _, r := range text {
		if found = unseen(r); found {
			break
		}
	}
	if !found {
		return text, nil
	}
	seen, at := make([]byte, 0, len(text)), make([]int, 0, len(text))
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		for j := i; j < i+size && !unseen(r); j++ {
			seen, at = append(seen, text[j]), append(at, j)
		}
		i += size
	}
	return string(seen), at
}
