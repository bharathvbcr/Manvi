package term

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

const (
	// osc11Query asks the host terminal emulator for its default background color.
	osc11Query = "\x1b]11;?\x07"

	// defaultProbeTimeout bounds how long Terminal.Start waits for an OSC 11
	// reply before falling back to COLORFGBG / Dark.
	defaultProbeTimeout = 75 * time.Millisecond

	// lightLuminanceThreshold separates dark host terminal backgrounds from
	// light ones on WCAG relative luminance [0, 1].
	lightLuminanceThreshold = 0.2
)

// probeTimeout is the active timeout used by Terminal.Start. Tests may shorten
// it to keep timeout-fallback cases fast.
var probeTimeout = defaultProbeTimeout

// shouldProbeBackground reports whether Terminal.Start should emit an OSC 11
// background query. Probing is skipped when colour is disabled (NO_COLOR,
// TERM=dumb, non-tty) or when MANVI_TUI_THEME is explicitly configured.
func shouldProbeBackground(profile render.Profile) bool {
	if profile == render.NoColor {
		return false
	}
	if strings.TrimSpace(os.Getenv("MANVI_TUI_THEME")) != "" {
		return false
	}
	termEnv := os.Getenv("TERM")
	if termEnv == "" || termEnv == "dumb" {
		return false
	}
	return true
}

// IsLightColor reports whether c has a WCAG relative luminance above the
// light-background threshold. Default colours report (false, false).
func IsLightColor(c render.Color) (light bool, ok bool) {
	lum, ok := c.Luminance()
	if !ok {
		return false, false
	}
	return lum > lightLuminanceThreshold, true
}

// DetectLightBackground infers host background polarity from COLORFGBG when
// active OSC 11 probing is unavailable or timed out.
func DetectLightBackground() (light bool, known bool) {
	return parseCOLORFGBG(os.Getenv("COLORFGBG"))
}

// parseCOLORFGBG parses the conventional "fg;bg" (or "fg;extra;bg") environment
// variable exported by some terminal emulators.
func parseCOLORFGBG(v string) (light bool, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return false, false
	}
	parts := strings.Split(v, ";")
	last := strings.TrimSpace(parts[len(parts)-1])
	idx, err := strconv.Atoi(last)
	if err != nil || idx < 0 || idx > 15 {
		return false, false
	}
	// ANSI indices 0..6 and 8 are dark backgrounds; 7 (light grey) and 9..15
	// (bright variants including white) are light backgrounds.
	if idx == 7 || idx >= 9 {
		return true, true
	}
	return false, true
}

// parseOSC11Reply extracts a render.Color from a complete OSC 11 response
// terminated by BEL (\x07) or ST (\x1b\\), such as:
//
//	\x1b]11;rgb:ffff/ffff/ffff\x07
//	\x1b]11;rgb:0d0d/1111/1717\x1b\\
//
// Returns (color, true) when a complete, valid reply is present in data.
func parseOSC11Reply(data []byte) (render.Color, bool) {
	prefix := []byte("\x1b]11;")
	start := bytes.Index(data, prefix)
	if start < 0 {
		return render.Default, false
	}
	rest := data[start+len(prefix):]

	end := -1
	for i := 0; i < len(rest); i++ {
		if rest[i] == 0x07 {
			end = i
			break
		}
		if rest[i] == 0x1b && i+1 < len(rest) && rest[i+1] == '\\' {
			end = i
			break
		}
	}
	if end < 0 {
		return render.Default, false
	}

	payload := strings.TrimSpace(string(rest[:end]))
	return parseXParseColor(payload)
}

// parseXParseColor parses XParseColor "rgb:r/g/b" (and "rgba:r/g/b/a") values
// where each channel has 1 to 4 hex digits.
func parseXParseColor(s string) (render.Color, bool) {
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
	for i := range 3 {
		v, ok := parseHexChannel(parts[i])
		if !ok {
			return render.Default, false
		}
		rgb[i] = v
	}
	return render.RGB(rgb[0], rgb[1], rgb[2]), true
}

// parseHexChannel converts a 1-to-4 hex digit X11 colour component into 8-bit.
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
	case 4:
		return uint8(v >> 8), true
	default:
		return 0, false
	}
}
