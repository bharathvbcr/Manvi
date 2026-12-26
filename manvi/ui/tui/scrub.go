package tui

import (
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// Scrubbing what is drawn.
//
// App.admit takes credentials out of every event on its way in, by looking
// for their own bytes. Two things happen after it that can put one together
// that no event held: a streamed reply is joined from its pieces, and the
// renderer drops markup and decodes characters. The first is scrubbed where the
// pieces are joined (Entry.join), the second where a line of markup becomes text
// (Theme.scrub), before the line is wrapped and its text is in several rows.
//
// Three things are left. The start of a credential shows until its end arrives.
// Where one watched value begins another, a piece that ends with the shorter has
// it marked, and the rest of the longer shows. And one the scrubber learns later
// stays in text already stored.
//
// The scrubber belongs to the transcript, which gives it to each entry, and an
// entry lends it to the theme it draws with. A theme the operator picks later
// has none of its own and so cannot be the one that lacks it.

// scrubKeep is the least drawn text kept behind an open line's finished rows,
// for a credential that ends in the next piece. It is more than any key in use
// so that one watched halfway through a line is still found.
const scrubKeep = 1024

// scrub is a drawn line without the credentials its text spells, and whether it
// had any. Such a line loses its styles: which of them the mark would take is
// not worth knowing.
func (th Theme) scrub(l render.Line) (render.Line, bool) {
	if th.secrets == nil || len(l) == 0 {
		return l, false
	}
	text := l.Text()
	clean := ui.ScrubText(th.secrets, text)
	if clean == text {
		return l, false
	}
	return render.Styled(clean, l[0].Style), true
}

// spells reports whether drawn text holds a credential.
func (th Theme) spells(text string) bool {
	return ui.ScrubText(th.secrets, text) != text
}

// lastDrawn is the end of text, as much as could begin a credential.
func (th Theme) lastDrawn(text string) string {
	if th.secrets == nil {
		return ""
	}
	return text[ui.ScrubReach(text, max(scrubKeep, th.secrets.MaxLen())):]
}

// join adds a piece of a streamed entry to its body. A credential cut between
// two pieces is in neither of them, so the seam is searched too: only as far
// back as one can reach, as the body ahead of that was searched before.
func (e *Entry) join(piece string) {
	e.settled = false
	held := e.Body.Len()
	e.Body.WriteString(piece)
	if e.secrets == nil || held == 0 || piece == "" {
		return
	}
	body := e.Body.String()
	seam := body[ui.ScrubReach(body[:held], e.secrets.MaxLen()):]
	if ui.ScrubText(e.secrets, seam) == seam {
		return
	}
	if clean := ui.ScrubText(e.secrets, body); clean != body {
		e.Body.Reset()
		e.Body.WriteString(clean)
	}
}

// setSecrets gives the app the scrubber its transcripts draw through, those
// already open included.
func (a *App) setSecrets(s *credentials.Scrubber) {
	if a.secrets == s {
		return
	}
	a.secrets = s
	for _, v := range a.views {
		v.Scroll.setSecrets(s)
	}
}

// setSecrets gives the transcript its scrubber, and drops what was drawn
// without it.
func (s *Scrollback) setSecrets(c *credentials.Scrubber) {
	s.secrets = c
	for _, e := range s.entries {
		e.secrets = c
		e.stream = [2]streamSlot{}
		e.Invalidate()
	}
	if len(s.entries) > 0 {
		s.changed(0)
	}
}

// cleared is an empty transcript with this one's settings.
func (s *Scrollback) cleared() *Scrollback {
	out := NewScrollback()
	out.StackWork, out.Verbosity, out.secrets = s.StackWork, s.Verbosity, s.secrets
	out.zone = s.zone
	return out
}
