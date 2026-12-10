//go:build !unix

package term

import (
	"os"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func probeBackground(_, _ *os.File, _ time.Duration) (render.Color, bool) {
	return render.Default, false
}
