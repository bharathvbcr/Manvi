package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Markup is dropped when reasoning is drawn, so a watched value split by it is
// spelled on screen unless the surface that draws it lends the scrubber.
func TestReasoningSurfacesScrubACredentialSplitByMarkup(t *testing.T) {
	const secret = "sk-ant-Abcdefgh1234567890" // #nosec G101 -- a made-up value
	const split = "key sk-**ant**-Abcdefgh1234567890 end"

	r := scrubbedRunner(t, secret)
	r.testText(ui.KindReasoning, split)
	v := r.app.Current()
	entry := v.Scroll.Entries()[0]

	if line := v.liveThoughtPreviewLine(r.app.Theme, 60).Text(); line == "" || strings.Contains(line, secret) {
		t.Fatalf("live strip drew %q", line)
	}
	var think strings.Builder
	for _, l := range v.Inspector.cachedThinkLines(entry, r.app.Theme, 60) {
		think.WriteString(l.Text())
	}
	if think.Len() == 0 || strings.Contains(think.String(), secret) {
		t.Fatalf("Think tab drew %q", think.String())
	}
}
