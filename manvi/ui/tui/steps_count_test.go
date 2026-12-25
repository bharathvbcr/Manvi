package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// A status mark is two columns wide without Unicode, and the number of calls a
// row stands for has to fit beside it.
func TestStepsTabKeepsTheCountBesideAWideMark(t *testing.T) {
	for _, unicode := range []bool{false, true} {
		a, _ := newTestApp()
		a.Theme.Unicode = unicode
		v := currentView(t, a)
		for i := range 4 {
			for _, agent := range []string{"", "sub"} {
				a.Dispatch(ActionEvent{SessionID: "S1", Event: ui.Event{Kind: ui.KindPolicy, Agent: agent, CallID: fmt.Sprint("z", i),
					Degraded: []string{"diff coverage could not run: lcov is missing"}}})
			}
		}
		b := render.NewBuffer(44, 14)
		(&Inspector{}).drawStepsTab(b, b.Bounds(), a.Theme, v.Scroll.Entries())
		var drawn strings.Builder
		for y := range b.H {
			for x := range b.W {
				if c := b.Cell(x, y); c.R != 0 {
					drawn.WriteRune(c.R)
				}
			}
			drawn.WriteByte('\n')
		}
		if n := strings.Count(drawn.String(), "×4"); n != 2 {
			t.Errorf("unicode %v: the count is on %d of 2 rows:\n%s", unicode, n, drawn.String())
		}
	}
}
