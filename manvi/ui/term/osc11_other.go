//go:build !unix

package term

import (
	"os"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// probeBackground is unavailable off unix: there is no poll(2) to bound the
// wait with, and an unbounded read of the console could hang startup.
func probeBackground(_, _ *os.File, _ time.Duration) (render.Color, bool) {
	return render.Default, false
}
