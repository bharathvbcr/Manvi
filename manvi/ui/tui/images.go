package tui

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/internal/winpath"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

const (
	// imagePreviewMaxCols and imagePreviewMaxRows bound inline image previews
	// inside the transcript viewport so screenshots stay sharp and never
	// dominate the whole terminal window.
	imagePreviewMaxCols = 48
	imagePreviewMaxRows = 14
)

// Reading an image file and decoding it are what drawing one costs. They are
// variables so that a test can count them.
var (
	loadWorkspaceImage = ui.ReadWorkspaceImage
	decodeHalfRows     = render.DecodeAndRenderHalfBlock
)

// entryImageSpan is a picture among the rows of its attachment, which a native
// graphics placement can cover when they are all in the viewport. StartRow is
// the first of them, past the header.
type entryImageSpan struct {
	StartRow   int
	ID         uint32
	Cols       int
	Rows       int
	Attachment ui.ImageAttachment
}

// formatImageHeader builds a foldable metadata header for an inline image:
// format, pixel dimensions, byte size, and optional alt text or source name.
func formatImageHeader(att ui.ImageAttachment, th Theme, folded bool) render.Line {
	g := th.Glyphs()
	badge := "[img]"
	if th.Unicode {
		badge = "▣"
	}
	parts := []string{ui.ShortMediaType(att.MediaType)}
	if att.Width > 0 && att.Height > 0 {
		sep := "x"
		if th.Unicode {
			sep = "×"
		}
		parts = append(parts, fmt.Sprintf("%d%s%d", att.Width, sep, att.Height))
	}
	size := att.ByteSize
	if size == 0 {
		size = len(att.Data)
	}
	if size > 0 {
		parts = append(parts, ui.FormatByteSize(size))
	}
	label := strings.TrimSpace(att.Alt)
	if label == "" && att.Source != "" {
		label = filepath.Base(att.Source)
	}
	if label != "" {
		parts = append(parts, label)
	}

	if !folded && len(att.Data) > 0 {
		if why := noPreviewReason(att, th); why != "" {
			parts = append(parts, why)
		}
	}

	line := render.Styled(badge+" ", th.Status(StatusInfo))
	line = line.Append(strings.Join(parts, " "+g.Dot+" "), th.Muted())
	if folded {
		line = line.Append("  "+g.Collapsed+" preview", th.Subtle())
	}
	return line
}

// noPreviewReason says why an image's format or size leaves its header without a
// picture under it, or returns "" when neither does. A terminal without colour
// draws no picture at all, and no single image is told so.
func noPreviewReason(att ui.ImageAttachment, th Theme) string {
	switch {
	case th.Profile == render.NoColor, render.CanShowImage(th.Graphics, att.MediaType, att.Width, att.Height):
		return ""
	case att.MediaType == "image/webp":
		return "no preview: WebP"
	case att.Width > 0 && att.Height > 0 && !render.CanDecodeSize(att.Width, att.Height):
		return "no preview: over 8 MP"
	}
	return ""
}

// renderImageAttachment renders one image attachment as a metadata header row
// followed by half-block preview rows, or by reserved blank rows when only the
// terminal itself can draw the picture (WebP on iTerm2, a locale without
// half-blocks). When neither can, the header stands alone and says why. When
// folded is true, only the metadata header row is emitted.
func renderImageAttachment(att ui.ImageAttachment, th Theme, bodyWidth int, folded bool) ([]render.Line, *entryImageSpan) {
	return renderImageWithin(att, th, bodyWidth, imagePreviewMaxCols, imagePreviewMaxRows, folded)
}

// renderImageWithin is renderImageAttachment with the picture's size bound given.
func renderImageWithin(att ui.ImageAttachment, th Theme, bodyWidth, maxCols, maxRows int, folded bool) ([]render.Line, *entryImageSpan) {
	header := formatImageHeader(att, th, folded).Truncate(bodyWidth)
	if folded || len(att.Data) == 0 {
		return []render.Line{header}, nil
	}
	maxCols = min(bodyWidth, maxCols)
	if maxCols < 4 || maxRows < 1 {
		return []render.Line{header}, nil
	}

	// Render pure-Go half-block fallback rows (returns nil in NoColor or non-Unicode).
	hb := decodeHalfRows(att.Data, maxCols, maxRows, th.Profile, th.Unicode, th.Bg)
	if len(hb) == 0 && th.Unicode && th.Profile != render.NoColor && att.MediaType != "image/webp" &&
		(att.Width <= 0 || att.Height <= 0 || render.CanDecodeSize(att.Width, att.Height)) {
		// Small enough and of a type read here, so its bytes are at fault. The
		// terminal would refuse them too, and quietly.
		header = formatImageHeader(att, th, folded).Append(" "+th.Glyphs().Dot+" no preview: cannot decode", th.Muted())
		return []render.Line{header.Truncate(bodyWidth)}, nil
	}

	cols, rows := 0, 0
	if len(hb) > 0 {
		cols = hb[0].Width()
		rows = len(hb)
	} else if att.Width > 0 && att.Height > 0 && render.CanShowImage(th.Graphics, att.MediaType, att.Width, att.Height) {
		cols, rows = render.ImageCellSize(att.Width, att.Height, maxCols, maxRows)
	}

	out := make([]render.Line, 0, 1+rows)
	out = append(out, header)

	if th.Graphics != render.GraphicsNone && th.Profile != render.NoColor && cols > 0 && rows > 0 {
		if len(hb) > 0 {
			// Keep half-block rows underneath so partially scrolled images
			// still render cleanly when native placement is clipped.
			out = append(out, hb...)
		} else {
			// Reserve blank cells for native placement (e.g. WebP on iTerm2).
			blank := render.Styled(strings.Repeat(" ", cols), th.Base())
			for i := 0; i < rows; i++ {
				out = append(out, blank)
			}
		}
		return out, &entryImageSpan{
			StartRow:   1,
			ID:         render.ImageContentID(att.Data),
			Cols:       cols,
			Rows:       rows,
			Attachment: att,
		}
	}

	// Half-block fallback (or metadata-only in NoColor / non-Unicode mode).
	out = append(out, hb...)
	return out, nil
}

// imageRowMeta is the metadata of row i of an attachment's rows, set in by
// chrome columns: the picture is named on the row it starts at.
func imageRowMeta(span *entryImageSpan, i, chrome int) rowMeta {
	m := rowMeta{chromeCols: chrome}
	if span != nil && i == span.StartRow {
		m.image = span
	}
	return m
}

// localImage is an image a Markdown line names, and its alt text.
type localImage struct {
	*cachedImage
	alt string
}

// extractLocalMarkdownImages scans a single markdown line for `![alt](target)`
// image references pointing to verified local workspace files. Remote URLs
// (http://, https://, data:, etc.) are never fetched and are skipped.
func extractLocalMarkdownImages(raw string, th Theme) []localImage {
	if th.WorkspaceRoot == "" || !strings.Contains(raw, "![") {
		return nil
	}
	var out []localImage
	for i := 0; i < len(raw); {
		idx := strings.Index(raw[i:], "![")
		if idx < 0 {
			break
		}
		start := i + idx
		altStart := start + 2
		altEnd := strings.IndexByte(raw[altStart:], ']')
		if altEnd < 0 {
			break
		}
		altEnd += altStart
		if altEnd+1 >= len(raw) || raw[altEnd+1] != '(' {
			i = altEnd + 1
			continue
		}
		urlStart := altEnd + 2
		urlEnd := strings.IndexByte(raw[urlStart:], ')')
		if urlEnd < 0 {
			break
		}
		urlEnd += urlStart
		alt := strings.TrimSpace(raw[altStart:altEnd])
		target := strings.TrimSpace(raw[urlStart:urlEnd])
		// Strip optional markdown title: `path/to/img.png "title"`.
		if sp := strings.IndexAny(target, " \t"); sp > 0 {
			target = target[:sp]
		}
		target = strings.Trim(target, "<>")
		if img, err := th.images.load(th.WorkspaceRoot, target); err == nil {
			out = append(out, localImage{img, alt})
		}
		i = urlEnd + 1
	}
	return out
}

// isRemoteImageURL reports whether url uses a remote/non-local scheme or a
// Windows UNC/device/NT namespace path that must never be fetched or probed
// automatically during markdown rendering.
func isRemoteImageURL(url string) bool {
	u := strings.ToLower(strings.TrimSpace(url))
	return strings.HasPrefix(u, "http://") ||
		strings.HasPrefix(u, "https://") ||
		strings.HasPrefix(u, "data:") ||
		strings.HasPrefix(u, "file:") ||
		strings.Contains(u, "://") ||
		winpath.IsUNCOrDevicePath(url)
}
