package term

import (
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

const (
	// osc11Query asks the host terminal emulator for its default background
	// colour. Terminals that do not know OSC 11 ignore it.
	osc11Query = "\x1b]11;?\x07"

	// defaultProbeTimeout bounds how long Terminal.Start waits for a reply
	// before settling for what the environment says. A terminal that answers
	// does so in a millisecond or two; one that never will must not hold up
	// startup, so the wait is short and the reply, if it is merely late, is
	// drained by the input decoder.
	defaultProbeTimeout = 75 * time.Millisecond

	// lightLuminance is the WCAG relative luminance above which dark text
	// contrasts better with a background than light text does (the point where
	// the contrast ratios against black and white are equal).
	lightLuminance = 0.179
)

// probeTimeout is the timeout Terminal.Start uses. Tests shorten it.
var probeTimeout = defaultProbeTimeout

// shouldProbeBackground reports whether Start should ask the terminal for its
// background. The question is only worth asking when nothing else has already
// answered it, so it is skipped when colour is off, when an operator named a
// theme, when COLORFGBG already states the polarity, and for a terminal that
// declares itself unable to answer (TERM unset or dumb).
func shouldProbeBackground(profile render.Profile) bool {
	if profile == render.NoColor {
		return false
	}
	if strings.TrimSpace(os.Getenv("MANVI_TUI_THEME")) != "" {
		return false
	}
	if strings.TrimSpace(os.Getenv("COLORFGBG")) != "" {
		return false
	}
	switch os.Getenv("TERM") {
	case "", "dumb":
		return false
	}
	return true
}

// isLightColor reports whether c is a light background, by WCAG relative
// luminance. A Default colour has no components and reports (false, false).
func isLightColor(c render.Color) (light, ok bool) {
	r, g, b, ok := c.RGBA()
	if !ok {
		return false, false
	}
	channel := func(v uint8) float64 {
		f := float64(v) / 255
		if f <= 0.04045 {
			return f / 12.92
		}
		return math.Pow((f+0.055)/1.055, 2.4)
	}
	lum := 0.2126*channel(r) + 0.7152*channel(g) + 0.0722*channel(b)
	return lum > lightLuminance, true
}

// parseOSC11Reply extracts the colour from a complete OSC 11 reply terminated
// by BEL or ST, such as "\x1b]11;rgb:ffff/ffff/ffff\x07". It reports false when
// data holds no complete, well-formed reply.
func parseOSC11Reply(data []byte) (render.Color, bool) {
	const prefix = "\x1b]11;"
	s := string(data)
	start := strings.Index(s, prefix)
	if start < 0 {
		return render.Default, false
	}
	rest := s[start+len(prefix):]
	end := -1
	for i := 0; i < len(rest); i++ {
		if rest[i] == 0x07 || (rest[i] == 0x1b && i+1 < len(rest) && rest[i+1] == '\\') {
			end = i
			break
		}
	}
	if end < 0 {
		return render.Default, false
	}
	return parseXColor(strings.TrimSpace(rest[:end]))
}

// parseXColor parses an XParseColor "rgb:r/g/b" (or "rgba:r/g/b/a") value
// whose channels have one to four hex digits.
func parseXColor(s string) (render.Color, bool) {
	lower := strings.ToLower(s)
	var body string
	switch {
	case strings.HasPrefix(lower, "rgb:"):
		body = lower[len("rgb:"):]
	case strings.HasPrefix(lower, "rgba:"):
		body = lower[len("rgba:"):]
	default:
		return render.Default, false
	}
	parts := strings.Split(body, "/")
	if len(parts) < 3 || len(parts) > 4 {
		return render.Default, false
	}
	var rgb [3]uint8
	for i := range rgb {
		v, ok := parseHexChannel(parts[i])
		if !ok {
			return render.Default, false
		}
		rgb[i] = v
	}
	return render.RGB(rgb[0], rgb[1], rgb[2]), true
}

// parseHexChannel scales a one-to-four digit hex component to 8 bits.
func parseHexChannel(s string) (uint8, bool) {
	if len(s) < 1 || len(s) > 4 {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 16, 16)
	if err != nil {
		return 0, false
	}
	switch len(s) {
	case 1:
		return uint8(v * 0x11), true
	case 2:
		return uint8(v), true
	case 3:
		return uint8(v >> 4), true
	default:
		return uint8(v >> 8), true
	}
}
