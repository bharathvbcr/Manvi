package tui

import (
	"fmt"
	"path/filepath"
	"strings"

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

// entryImageSpan records the row span within an Entry's rendered lines where a
// native graphics placement can be anchored when fully visible in the viewport.
type entryImageSpan struct {
	StartRow   int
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

	line := render.Styled(badge+" ", th.Status(StatusInfo))
	line = line.Append(strings.Join(parts, " "+g.Dot+" "), th.Muted())
	if folded {
		line = line.Append("  "+g.Collapsed+" preview", th.Subtle())
	}
	return line
}

// renderImageAttachment renders one image attachment as a metadata header row
// followed by half-block preview rows (or reserved blank rows when native
// graphics are active and the format is e.g. WebP). When folded is true, only
// the metadata header row is emitted.
func renderImageAttachment(att ui.ImageAttachment, th Theme, bodyWidth int, folded bool) ([]render.Line, *entryImageSpan) {
	header := formatImageHeader(att, th, folded).Truncate(bodyWidth)
	if folded || len(att.Data) == 0 {
		return []render.Line{header}, nil
	}
	maxCols := min(bodyWidth, imagePreviewMaxCols)
	if maxCols < 4 {
		return []render.Line{header}, nil
	}

	// Render pure-Go half-block fallback rows (returns nil in NoColor or non-Unicode).
	hb := render.DecodeAndRenderHalfBlock(att.Data, maxCols, imagePreviewMaxRows, th.Profile, th.Unicode, th.Bg)

	cols, rows := 0, 0
	if len(hb) > 0 {
		cols = hb[0].Width()
		rows = len(hb)
	} else if att.Width > 0 && att.Height > 0 {
		cols, rows = render.ImageCellSize(att.Width, att.Height, maxCols, imagePreviewMaxRows)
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
			Cols:       cols,
			Rows:       rows,
			Attachment: att,
		}
	}

	// Half-block fallback (or metadata-only in NoColor / non-Unicode mode).
	out = append(out, hb...)
	return out, nil
}

// extractLocalMarkdownImages scans a single markdown line for `![alt](target)`
// image references pointing to verified local workspace files. Remote URLs
// (http://, https://, data:, etc.) are never fetched and are skipped.
func extractLocalMarkdownImages(raw, workspaceRoot string) []ui.ImageAttachment {
	if workspaceRoot == "" || !strings.Contains(raw, "![") {
		return nil
	}
	var out []ui.ImageAttachment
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
		if att, err := ui.LoadWorkspaceImage(workspaceRoot, target); err == nil {
			att.Alt = alt
			out = append(out, att)
		}
		i = urlEnd + 1
	}
	return out
}

// isRemoteImageURL reports whether url uses a remote or non-local scheme that
// must never be fetched automatically during markdown rendering.
func isRemoteImageURL(url string) bool {
	u := strings.ToLower(strings.TrimSpace(url))
	return strings.HasPrefix(u, "http://") ||
		strings.HasPrefix(u, "https://") ||
		strings.HasPrefix(u, "data:") ||
		strings.Contains(u, "://")
}
