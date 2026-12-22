package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/childenv"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

type clipboardBackend struct {
	name           string
	args           []string
	requireWayland bool
	requireX11     bool
	requireWSL     bool
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

const (
	// clipboardTimeout bounds native clipboard subprocesses so a hung Wayland or
	// X11 clipboard daemon can never stall the TUI.
	clipboardTimeout = 2 * time.Second
	// screenDCSChunkSize keeps each GNU screen DCS passthrough frame well below
	// screen's ~768-byte DCS buffer cap.
	screenDCSChunkSize = 76
	// osc52MaxEncodedBytes is the common 100,000-byte encoded OSC 52 cap
	// enforced by terminals such as xterm, tmux, Alacritty, and iTerm2.
	osc52MaxEncodedBytes     = 100000
	clipboardTruncatedNotice = "[truncated to 1 MiB]"
)

var errClipboardImageInvalid = errors.New("clipboard image invalid")

type clipboardPayload struct {
	Text  string
	Image *ui.ImageAttachment
}

var clipboardImageTypes = []string{
	"image/png",
	"image/jpeg",
	"image/gif",
	"image/webp",
}

var (
	darwinWriteBackends = []clipboardBackend{
		{name: "pbcopy"},
	}
	linuxWriteBackends = []clipboardBackend{
		{name: "wl-copy", requireWayland: true},
		{name: "xclip", args: []string{"-selection", "clipboard"}, requireX11: true},
		{name: "xsel", args: []string{"--clipboard", "--input"}, requireX11: true},
		{name: "clip.exe", requireWSL: true},
	}
	windowsWriteBackends = []clipboardBackend{
		{name: "clip.exe"},
	}
	darwinReadBackends = []clipboardBackend{
		{name: "pbpaste"},
	}
	linuxReadBackends = []clipboardBackend{
		{name: "wl-paste", args: []string{"--no-newline"}, requireWayland: true},
		{name: "xclip", args: []string{"-o", "-selection", "clipboard"}, requireX11: true},
		{name: "xsel", args: []string{"--clipboard", "--output"}, requireX11: true},
	}
)

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit <= 0 {
		l.truncated = true
		return len(p), nil
	}
	rem := l.limit - l.buf.Len()
	if rem <= 0 {
		l.truncated = true
		return len(p), nil
	}
	if len(p) > rem {
		l.buf.Write(p[:rem])
		l.truncated = true
		return len(p), nil
	}
	l.buf.Write(p)
	return len(p), nil
}

// osc52RawLimit returns the maximum raw UTF-8 byte length that fits within
// osc52MaxEncodedBytes (100,000 bytes) after base64 encoding and OSC 52 / DCS
// framing for the active terminal environment.
func osc52RawLimit(getenv func(string) string) int {
	if getenv == nil {
		getenv = os.Getenv
	}
	const osc52Overhead = len("\x1b]52;c;") + len("\x07") // 8 bytes
	switch {
	case getenv("TMUX") != "":
		// "\x1bPtmux;" (7) + doubled ESC (+1) + osc52Overhead (8) + "\x1b\\" (2) = 18 bytes.
		const tmuxOverhead = len("\x1bPtmux;") + 1 + osc52Overhead + len("\x1b\\")
		maxB64 := (osc52MaxEncodedBytes - tmuxOverhead) / 4 * 4
		return min(osc52Limit, maxB64/4*3)
	case getenv("STY") != "":
		// Each screen DCS chunk wraps up to screenDCSChunkSize bytes with "\x1bP" + "\x1b\\" (+4 bytes).
		const chunkFrame = screenDCSChunkSize + len("\x1bP") + len("\x1b\\")
		fullChunks := osc52MaxEncodedBytes / chunkFrame
		maxRawSeq := fullChunks * screenDCSChunkSize
		if rem := osc52MaxEncodedBytes % chunkFrame; rem > len("\x1bP")+len("\x1b\\") {
			maxRawSeq += rem - (len("\x1bP") + len("\x1b\\"))
		}
		maxB64 := (maxRawSeq - osc52Overhead) / 4 * 4
		return min(osc52Limit, maxB64/4*3)
	default:
		return osc52Limit
	}
}

// osc52Encode builds an OSC 52 clipboard write escape sequence for text and
// reports the actual raw UTF-8 bytes encoded, whether truncation occurred, and
// whether tmux DCS passthrough framing was used.
func osc52Encode(text string, getenv func(string) string) (seq string, copiedBytes int, truncated bool, tmuxPassthrough bool) {
	if getenv == nil {
		getenv = os.Getenv
	}
	rawLimit := osc52RawLimit(getenv)
	if len(text) > rawLimit {
		cut := rawLimit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
		truncated = true
	}
	copiedBytes = len(text)
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	raw := "\x1b]52;c;" + encoded + "\x07"
	switch {
	case getenv("TMUX") != "":
		// tmux DCS passthrough: ESC P tmux ; <payload with every ESC doubled> ESC \
		return "\x1bPtmux;" + strings.ReplaceAll(raw, "\x1b", "\x1b\x1b") + "\x1b\\", copiedBytes, truncated, true
	case getenv("STY") != "":
		// GNU screen DCS passthrough: chunked ESC P <chunk> ESC \ frames.
		var b strings.Builder
		b.Grow(len(raw) + (len(raw)/screenDCSChunkSize+1)*4)
		for i := 0; i < len(raw); i += screenDCSChunkSize {
			end := i + screenDCSChunkSize
			if end > len(raw) {
				end = len(raw)
			}
			b.WriteString("\x1bP")
			b.WriteString(raw[i:end])
			b.WriteString("\x1b\\")
		}
		return b.String(), copiedBytes, truncated, false
	default:
		return raw, copiedBytes, truncated, false
	}
}

// osc52Sequence builds an OSC 52 clipboard write escape sequence for text.
//
// Inside tmux ($TMUX) or GNU screen ($STY), raw OSC 52 is intercepted by the
// multiplexer unless wrapped in a Device Control String (DCS) passthrough
// envelope. Note: tmux 3.3+ defaults `allow-passthrough` to off, so users must
// enable `set -g allow-passthrough on` in tmux.conf for nested OSC 52 to reach
// the outer terminal. Under GNU screen, payloads are split into small DCS
// chunks so large copies never overflow screen's ~768-byte DCS limit.
func osc52Sequence(text string, getenv func(string) string) (seq string, truncated bool) {
	seq, _, truncated, _ = osc52Encode(text, getenv)
	return seq, truncated
}

// formatCopyResultNotice formats the status bar message and severity for an
// ActionCopyResult.
func formatCopyResultNotice(r ActionCopyResult) (string, StatusKind) {
	if r.Err != nil {
		if r.Label != "" {
			return "copy " + r.Label + " failed: " + r.Err.Error(), StatusWarn
		}
		return "copy failed: " + r.Err.Error(), StatusWarn
	}
	var msg string
	if r.Label != "" {
		msg = "copied " + r.Label + " (" + sizeLabel(r.Bytes)
		if r.Truncated {
			msg += ", truncated to OSC 52 limit"
		}
		msg += ")"
	} else {
		msg = "copied " + sizeLabel(r.Bytes)
		if r.Truncated {
			msg += " (truncated to OSC 52 limit)"
		}
	}
	status := StatusInfo
	if r.Truncated {
		status = StatusWarn
	}
	if r.TmuxPassthrough {
		msg += " — if empty in tmux, enable allow-passthrough on"
		status = StatusWarn
	}
	return msg, status
}

// isRemoteSession reports whether this terminal appears to be running over SSH.
func isRemoteSession(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv("SSH_TTY") != "" || getenv("SSH_CONNECTION") != "" || getenv("SSH_CLIENT") != ""
}

// isWSL reports whether this process is running inside Windows Subsystem for Linux.
func isWSL(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	return getenv("WSL_DISTRO_NAME") != "" || getenv("WSL_INTEROP") != ""
}

// isAllowedClipboardTool reports whether name is one of the audited local
// clipboard executables.
func isAllowedClipboardTool(name string) bool {
	switch name {
	case "pbcopy", "pbpaste", "pngpaste", "osascript", "wl-copy", "wl-paste", "xclip", "xsel", "clip.exe":
		return true
	default:
		return false
	}
}

// resolveClipboardBinary locates an audited clipboard executable on PATH while
// rejecting empty, relative, working-directory, and workspace PATH entries.
func resolveClipboardBinary(name string, getenv func(string) string) (string, error) {
	if !isAllowedClipboardTool(name) {
		return "", fmt.Errorf("disallowed clipboard tool %q", name)
	}
	resolved, err := resolveTrustedPathBinary(name, getenv)
	if err != nil {
		return "", fmt.Errorf("clipboard binary %q not found in trusted PATH: %w", name, err)
	}
	return resolved, nil
}

func clipboardBackends(write bool) []clipboardBackend {
	return clipboardBackendsForOS(runtime.GOOS, write)
}

func clipboardBackendsForOS(goos string, write bool) []clipboardBackend {
	switch goos {
	case "darwin":
		if write {
			return darwinWriteBackends
		}
		return darwinReadBackends
	case "linux":
		if write {
			return linuxWriteBackends
		}
		return linuxReadBackends
	case "windows":
		if write {
			return windowsWriteBackends
		}
		return nil
	default:
		return nil
	}
}

func backendEligible(b clipboardBackend, getenv func(string) string) bool {
	if b.requireWayland && getenv("WAYLAND_DISPLAY") == "" {
		return false
	}
	if b.requireX11 && getenv("DISPLAY") == "" {
		return false
	}
	if b.requireWSL && !isWSL(getenv) {
		return false
	}
	return true
}

func runClipboardWrite(ctx context.Context, path, text string, args ...string) error {
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- path is a backend from the fixed per-OS tables above, resolved to an absolute path; args are that table's own
	cmd.Env = childenv.Inherit()
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

func runClipboardRead(ctx context.Context, path string, args ...string) (string, bool, error) {
	out := &limitedBuffer{limit: maxPasteBytes}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- path is a backend from the fixed per-OS tables above, resolved to an absolute path; args are that table's own
	cmd.Env = childenv.Inherit()
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return "", false, err
	}
	raw := out.buf.String()
	if out.truncated {
		for len(raw) > 0 && !utf8.RuneStart(raw[len(raw)-1]) {
			raw = raw[:len(raw)-1]
		}
		if len(raw) > 0 && !utf8.FullRuneInString(raw[len(raw)-1:]) {
			raw = raw[:len(raw)-1]
		}
	}
	clean, sanTruncated := sanitizePasteText(raw)
	return clean, out.truncated || sanTruncated, nil
}

func appendClipboardTruncatedNotice(text string) string {
	if text == "" {
		return clipboardTruncatedNotice
	}
	if strings.HasSuffix(text, "\n") && len(text)+len(clipboardTruncatedNotice) <= maxPasteBytes {
		return text + clipboardTruncatedNotice
	}
	suffix := "\n" + clipboardTruncatedNotice
	limit := maxPasteBytes - len(suffix)
	if len(text) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	return text + suffix
}

// writeNativeClipboard copies text via the local OS clipboard tool when running
// locally (not over SSH). It returns the backend name on success.
func writeNativeClipboard(ctx context.Context, text string, getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if isRemoteSession(getenv) {
		return "", errors.New("remote session")
	}
	tctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()

	for _, b := range clipboardBackends(true) {
		if !backendEligible(b, getenv) {
			continue
		}
		binPath, err := resolveClipboardBinary(b.name, getenv)
		if err != nil {
			continue
		}
		if err := runClipboardWrite(tctx, binPath, text, b.args...); err == nil {
			return b.name, nil
		}
	}
	return "", errors.New("no native clipboard backend available")
}

// readNativeClipboard reads plain text from the local OS clipboard for explicit
// Ctrl+V paste when running locally.
func readNativeClipboard(ctx context.Context, getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if isRemoteSession(getenv) {
		return "", errors.New("remote session")
	}
	tctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()

	for _, b := range clipboardBackends(false) {
		if !backendEligible(b, getenv) {
			continue
		}
		binPath, err := resolveClipboardBinary(b.name, getenv)
		if err != nil {
			continue
		}
		if text, truncated, err := runClipboardRead(tctx, binPath, b.args...); err == nil {
			if truncated {
				text = appendClipboardTruncatedNotice(text)
			}
			return text, nil
		}
	}
	return "", errors.New("no native clipboard backend available")
}

// runClipboardReadBytes executes an audited clipboard command and reads raw
// binary output capped at limit+1 bytes so oversized images are rejected cleanly.
func runClipboardReadBytes(ctx context.Context, limit int, path string, args ...string) ([]byte, bool, error) {
	out := &limitedBuffer{limit: limit}
	cmd := exec.CommandContext(ctx, path, args...) // #nosec G204 -- path is resolved via resolveClipboardBinary from audited allow-list
	cmd.Env = childenv.Inherit()
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return nil, false, err
	}
	return out.buf.Bytes(), out.truncated, nil
}

// parseClipboardImageBytes validates raw clipboard image bytes against the
// 8 MiB limit and sniffed PNG/JPEG/GIF/WebP media type rules.
func parseClipboardImageBytes(data []byte, truncated bool) (*ui.ImageAttachment, error) {
	if truncated || len(data) > ui.MaxImageBytes {
		return nil, fmt.Errorf("%w: clipboard image exceeds 8 MiB limit", errClipboardImageInvalid)
	}
	if len(data) == 0 {
		return nil, nil
	}
	media, w, h, err := ui.ValidateImageBytes(data)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errClipboardImageInvalid, err)
	}
	return &ui.ImageAttachment{
		MediaType: media,
		Width:     w,
		Height:    h,
		ByteSize:  len(data),
		Source:    "clipboard." + strings.ToLower(ui.ShortMediaType(media)),
		Data:      data,
	}, nil
}

// selectClipboardImageType picks the first supported image MIME type advertised
// in a newline-separated target list (from wl-paste --list-types or xclip -t TARGETS).
func selectClipboardImageType(targetList string) string {
	have := make(map[string]bool)
	for _, line := range strings.Split(targetList, "\n") {
		t := strings.ToLower(strings.TrimSpace(line))
		if t != "" {
			have[t] = true
		}
	}
	for _, want := range clipboardImageTypes {
		if have[want] {
			return want
		}
	}
	return ""
}

// readNativeClipboardImage attempts to read an image from the local OS
// clipboard via audited utilities, bounded by clipboardTimeout and 8 MiB.
func readNativeClipboardImage(ctx context.Context, getenv func(string) string) (*ui.ImageAttachment, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if isRemoteSession(getenv) {
		return nil, errors.New("remote session")
	}
	tctx, cancel := context.WithTimeout(ctx, clipboardTimeout)
	defer cancel()

	switch runtime.GOOS {
	case "linux":
		if getenv("WAYLAND_DISPLAY") != "" {
			if wlPaste, err := resolveClipboardBinary("wl-paste", getenv); err == nil {
				if rawTargets, _, err := runClipboardReadBytes(tctx, 64<<10, wlPaste, "--list-types"); err == nil {
					if mime := selectClipboardImageType(string(rawTargets)); mime != "" {
						data, trunc, err := runClipboardReadBytes(tctx, ui.MaxImageBytes+1, wlPaste, "--no-newline", "--type", mime)
						if err == nil {
							return parseClipboardImageBytes(data, trunc)
						}
					}
				}
			}
		}
		if xclip, err := resolveClipboardBinary("xclip", getenv); err == nil {
			if rawTargets, _, err := runClipboardReadBytes(tctx, 64<<10, xclip, "-selection", "clipboard", "-t", "TARGETS", "-o"); err == nil {
				if mime := selectClipboardImageType(string(rawTargets)); mime != "" {
					data, trunc, err := runClipboardReadBytes(tctx, ui.MaxImageBytes+1, xclip, "-selection", "clipboard", "-t", mime, "-o")
					if err == nil {
						return parseClipboardImageBytes(data, trunc)
					}
				}
			}
		}
	case "darwin":
		if pngpaste, err := resolveClipboardBinary("pngpaste", getenv); err == nil {
			if data, trunc, err := runClipboardReadBytes(tctx, ui.MaxImageBytes+1, pngpaste, "-"); err == nil && len(data) > 0 {
				return parseClipboardImageBytes(data, trunc)
			}
		}
		if osascript, err := resolveClipboardBinary("osascript", getenv); err == nil {
			// Check whether the macOS pasteboard currently holds PNG or JPEG data.
			info, _, err := runClipboardReadBytes(tctx, 8<<10, osascript, "-e", "clipboard info")
			if err == nil && (strings.Contains(string(info), "PNGf") || strings.Contains(string(info), "JPEG")) {
				// Use JXA (ObjC NSPasteboard) to write PNG bytes directly to stdout as base64.
				const jxa = `ObjC.import('AppKit'); ObjC.import('Foundation'); ` +
					`var pb = $.NSPasteboard.generalPasteboard; ` +
					`var d = pb.dataForType($.NSPasteboardTypePNG); ` +
					`if (!d || d.isNil()) { var img = $.NSImage.alloc.initWithPasteboard(pb); if (img && !img.isNil()) { var tiff = img.TIFFRepresentation; if (tiff && !tiff.isNil()) { var rep = $.NSBitmapImageRep.imageRepWithData(tiff); if (rep && !rep.isNil()) { d = rep.representationUsingTypeProperties($.NSBitmapImageFileTypePNG, $({})); } } } } ` +
					`if (d && !d.isNil()) { d.base64EncodedStringWithOptions(0).js; } else { ""; }`
				b64Limit := base64.StdEncoding.EncodedLen(ui.MaxImageBytes+1) + 64
				rawB64, trunc, err := runClipboardReadBytes(tctx, b64Limit, osascript, "-l", "JavaScript", "-e", jxa)
				if err == nil {
					if trunc {
						return nil, fmt.Errorf("%w: clipboard image exceeds 8 MiB limit", errClipboardImageInvalid)
					}
					trimmed := strings.TrimSpace(string(rawB64))
					if trimmed != "" {
						decoded, decErr := base64.StdEncoding.DecodeString(trimmed)
						if decErr == nil && len(decoded) > 0 {
							return parseClipboardImageBytes(decoded, false)
						}
					}
				}
			}
		}
	}
	return nil, nil
}

// readNativeClipboardPayload reads an image or plain text from the local OS
// clipboard. When an image format is active (or when no text is present), image
// bytes are preferred; otherwise plain text is returned.
func readNativeClipboardPayload(ctx context.Context, getenv func(string) string) (clipboardPayload, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if isRemoteSession(getenv) {
		return clipboardPayload{}, errors.New("remote session")
	}
	// Check for an active clipboard image first so copying a screenshot works
	// even when the OS also places a filename or metadata string in text/plain.
	img, imgErr := readNativeClipboardImage(ctx, getenv)
	if imgErr != nil && errors.Is(imgErr, errClipboardImageInvalid) {
		return clipboardPayload{}, imgErr
	}
	if img != nil {
		return clipboardPayload{Image: img}, nil
	}
	text, err := readNativeClipboard(ctx, getenv)
	if err != nil {
		return clipboardPayload{}, err
	}
	return clipboardPayload{Text: text}, nil
}
