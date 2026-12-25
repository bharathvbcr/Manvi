package render

import (
	"bytes"
	"encoding/base64"
	"hash/fnv"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"strconv"
	"strings"
)

// GraphicsProtocol identifies the native inline image protocol supported by
// the destination terminal, if any.
type GraphicsProtocol int

const (
	// GraphicsNone disables native graphics escape sequences; callers fall
	// back to pure-Go half-block cells or metadata-only headers.
	GraphicsNone GraphicsProtocol = iota
	// GraphicsKitty emits Kitty Graphics Protocol APC sequences.
	GraphicsKitty
	// GraphicsITerm2 emits iTerm2 OSC 1337 inline image sequences.
	GraphicsITerm2
)

// String returns the human-readable protocol name.
func (g GraphicsProtocol) String() string {
	switch g {
	case GraphicsKitty:
		return "kitty"
	case GraphicsITerm2:
		return "iterm2"
	default:
		return "none"
	}
}

// KittyClearAll deletes all active Kitty Graphics placements and frees their
// image data, with q=2 (quiet) so the terminal emits no unsolicited responses.
const KittyClearAll = "\x1b_Ga=d,d=A,q=2\x1b\\"

// kittyClearPlacements takes every placement down and keeps the image data, so
// kittyPlace can put a picture back without its pixels being sent again.
const kittyClearPlacements = "\x1b_Ga=d,d=a,q=2\x1b\\"

// kittyPlace places an image the terminal already holds at the cursor, without
// moving it. nth tells apart the copies of one image on a screen.
func kittyPlace(p ImagePlacement, nth int) string {
	return "\x1b_Ga=p,i=" + strconv.FormatUint(uint64(p.ID), 10) + ",p=" + strconv.Itoa(nth) +
		",c=" + strconv.Itoa(p.Cols) + ",r=" + strconv.Itoa(p.Rows) + ",C=1,q=2\x1b\\"
}

// CanShowImage reports whether a terminal speaking g draws an image of this
// type and pixel size itself. iTerm2 takes the file as it is. Kitty takes PNG,
// and a JPEG or GIF only when it is small enough to be converted to one.
func CanShowImage(g GraphicsProtocol, mediaType string, w, h int) bool {
	switch g {
	case GraphicsITerm2:
		return true
	case GraphicsKitty:
		switch mediaType {
		case "image/png":
			return true
		case "image/jpeg", "image/gif":
			return CanDecodeSize(w, h)
		}
	}
	return false
}

// KittyDeleteID returns a Kitty Graphics APC sequence that deletes a specific
// image ID and its placements quietly.
func KittyDeleteID(id uint32) string {
	return "\x1b_Ga=d,d=i,i=" + strconv.FormatUint(uint64(id), 10) + ",q=2\x1b\\"
}

// ImagePlacement describes one native inline image anchored to a bounded cell
// rectangle inside the frame buffer.
type ImagePlacement struct {
	// ID is a non-zero stable identifier derived from image content.
	ID uint32
	// X, Y are 0-indexed top-left cell coordinates in the terminal buffer.
	X, Y int
	// Cols, Rows are the bounded width and height in terminal cells.
	Cols, Rows int
	// MediaType is the image MIME type (e.g., "image/png").
	MediaType string
	// Data holds the raw image bytes (PNG, JPEG, GIF, or WebP).
	Data []byte
	// PNGData optionally caches PNG-encoded bytes for Kitty f=100 transmission.
	PNGData []byte
}

// Rect returns the cell rectangle occupied by this placement.
func (p ImagePlacement) Rect() Rect {
	return Rect{X: p.X, Y: p.Y, W: p.Cols, H: p.Rows}
}

// EqualGeometry reports whether two placements occupy the same rectangle with
// the same image ID.
func (p ImagePlacement) EqualGeometry(other ImagePlacement) bool {
	return p.ID == other.ID &&
		p.X == other.X && p.Y == other.Y &&
		p.Cols == other.Cols && p.Rows == other.Rows &&
		len(p.Data) == len(other.Data)
}

// ImageContentID computes a deterministic non-zero 32-bit Kitty image ID from
// raw image bytes.
func ImageContentID(data []byte) uint32 {
	h := fnv.New32a()
	_, _ = h.Write(data)
	id := h.Sum32() & 0x7fffffff // keep positive 31-bit for broadest terminal compatibility
	if id == 0 {
		id = 1
	}
	return id
}

// kittyChunkSize is the maximum base64 payload per Kitty Graphics APC chunk.
const kittyChunkSize = 4096

// EncodeKittyImage encodes placement as a sequence of Kitty Graphics Protocol
// APC chunks (f=100 PNG format, quiet q=2) positioned at the current cursor.
// Non-PNG inputs (JPEG/GIF) are converted to PNG in pure Go if PNGData is not
// already populated. Returns "" if no valid PNG bytes can be produced.
func EncodeKittyImage(p ImagePlacement) string {
	if p.Cols <= 0 || p.Rows <= 0 {
		return ""
	}
	pngBytes := p.PNGData
	if len(pngBytes) == 0 {
		pngBytes = ensurePNG(p.MediaType, p.Data)
	}
	if len(pngBytes) == 0 {
		return ""
	}
	id := p.ID
	if id == 0 {
		id = ImageContentID(pngBytes)
	}
	encoded := base64.StdEncoding.EncodeToString(pngBytes)
	var b strings.Builder
	b.Grow(len(encoded) + (len(encoded)/kittyChunkSize+1)*48)
	for offset := 0; offset < len(encoded); offset += kittyChunkSize {
		end := offset + kittyChunkSize
		more := 1
		if end >= len(encoded) {
			end = len(encoded)
			more = 0
		}
		if offset == 0 {
			b.WriteString("\x1b_Ga=T,f=100,i=")
			b.WriteString(strconv.FormatUint(uint64(id), 10))
			b.WriteString(",c=")
			b.WriteString(strconv.Itoa(p.Cols))
			b.WriteString(",r=")
			b.WriteString(strconv.Itoa(p.Rows))
			b.WriteString(",q=2,m=")
			b.WriteString(strconv.Itoa(more))
			b.WriteByte(';')
		} else {
			b.WriteString("\x1b_Gm=")
			b.WriteString(strconv.Itoa(more))
			b.WriteString(",q=2;")
		}
		b.WriteString(encoded[offset:end])
		b.WriteString("\x1b\\")
	}
	return b.String()
}

// EncodeITerm2Image encodes placement as an iTerm2 OSC 1337 inline image
// escape sequence positioned at the current cursor.
func EncodeITerm2Image(p ImagePlacement) string {
	if p.Cols <= 0 || p.Rows <= 0 || len(p.Data) == 0 {
		return ""
	}
	encoded := base64.StdEncoding.EncodeToString(p.Data)
	var b strings.Builder
	b.Grow(len(encoded) + 96)
	b.WriteString("\x1b]1337;File=inline=1;size=")
	b.WriteString(strconv.Itoa(len(p.Data)))
	b.WriteString(";width=")
	b.WriteString(strconv.Itoa(p.Cols))
	b.WriteString(";height=")
	b.WriteString(strconv.Itoa(p.Rows))
	b.WriteString(";preserveAspectRatio=1:")
	b.WriteString(encoded)
	b.WriteByte('\x07')
	return b.String()
}

// ensurePNG returns data unchanged if it is already PNG, or decodes and
// re-encodes JPEG/GIF bytes to PNG in pure Go for Kitty f=100 transmission.
func ensurePNG(mediaType string, data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	if mediaType == "image/png" || (len(data) >= 8 && string(data[:8]) == "\x89PNG\r\n\x1a\n") {
		return data
	}
	img, err := decodeBounded(data)
	if err != nil {
		return nil
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil
	}
	return out.Bytes()
}

// rectsOverlap reports whether two cell rectangles share at least one cell.
func rectsOverlap(a, b Rect) bool {
	if a.Empty() || b.Empty() {
		return false
	}
	return a.X < b.Right() && a.Right() > b.X && a.Y < b.Bottom() && a.Bottom() > b.Y
}
