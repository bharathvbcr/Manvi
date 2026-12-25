package ui

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/llm"
)

const (
	// MaxImagesPerTurn bounds how many images may be attached to one prompt turn,
	// matching headless `manvi run --image`.
	MaxImagesPerTurn = 4
	// MaxImageBytes bounds the byte size of any single image attachment (8 MiB).
	MaxImageBytes = 8 << 20
)

// SniffImageMediaType reports the image media type http.DetectContentType
// recognises, without parameters. Only PNG, JPEG, GIF, and WebP are accepted;
// file extensions are never trusted on their own.
func SniffImageMediaType(data []byte) (string, bool) {
	if len(data) == 0 {
		return "application/octet-stream", false
	}
	ct := http.DetectContentType(data)
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	switch ct {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return ct, true
	default:
		return ct, false
	}
}

// DecodeImageDimensions extracts pixel dimensions from PNG, JPEG, GIF, or WebP
// bytes using pure Go without decoding full pixel buffers.
func DecodeImageDimensions(data []byte) (width, height int, ok bool) {
	if len(data) == 0 {
		return 0, 0, false
	}
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil && cfg.Width > 0 && cfg.Height > 0 {
		return cfg.Width, cfg.Height, true
	}
	if w, h, ok := decodeWebPDimensions(data); ok {
		return w, h, true
	}
	return 0, 0, false
}

// decodeWebPDimensions parses VP8, VP8L, and VP8X chunk headers inside a RIFF
// WEBP container so WebP dimensions are reported without external dependencies.
func decodeWebPDimensions(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8 ":
		// Lossy bitstream: 10-byte VP8 frame header starts at offset 20.
		// Sync code 0x9d 0x01 0x2a at offsets 23..25, followed by 16-bit LE w, h.
		if len(data) < 30 || data[23] != 0x9d || data[24] != 0x01 || data[25] != 0x2a {
			return 0, 0, false
		}
		w := int(binary.LittleEndian.Uint16(data[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(data[28:30]) & 0x3fff)
		return w, h, w > 0 && h > 0
	case "VP8L":
		// Lossless bitstream: signature byte 0x2f at offset 20, followed by 28 bits (14-bit w-1, 14-bit h-1).
		if len(data) < 25 || data[20] != 0x2f {
			return 0, 0, false
		}
		bits := binary.LittleEndian.Uint32(data[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return w, h, w > 0 && h > 0
	case "VP8X":
		// Extended format: 24-bit LE (w-1) at 24..26, 24-bit LE (h-1) at 27..29.
		if len(data) < 30 {
			return 0, 0, false
		}
		w := int(data[24]) | int(data[25])<<8 | int(data[26])<<16 + 1
		h := int(data[27]) | int(data[28])<<8 | int(data[29])<<16 + 1
		return w, h, w > 0 && h > 0
	default:
		return 0, 0, false
	}
}

// ValidateImageBytes checks that data is non-empty, within MaxImageBytes, and
// sniffs as PNG, JPEG, GIF, or WebP. It returns the sniffed media type and
// pixel dimensions when decodable.
func ValidateImageBytes(data []byte) (mediaType string, width, height int, err error) {
	if len(data) == 0 {
		return "", 0, 0, errors.New("image is empty")
	}
	if len(data) > MaxImageBytes {
		return "", 0, 0, fmt.Errorf("%d bytes exceeds the 8 MiB limit", len(data))
	}
	media, ok := SniffImageMediaType(data)
	if !ok {
		return "", 0, 0, fmt.Errorf("content type %s is not png, jpeg, gif or webp", media)
	}
	w, h, _ := DecodeImageDimensions(data)
	return media, w, h, nil
}

// ValidateImages validates a slice of llm.ImageBlock attachments against the
// turn count cap, byte limit, and content-sniffed media type rules.
func ValidateImages(images []llm.ImageBlock) error {
	if len(images) > MaxImagesPerTurn {
		return fmt.Errorf("at most %d images per turn, got %d", MaxImagesPerTurn, len(images))
	}
	for i, img := range images {
		if _, _, _, err := ValidateImageBytes(img.Data); err != nil {
			return fmt.Errorf("image %d: %w", i+1, err)
		}
	}
	return nil
}

// ImageAttachmentFromBlock constructs a wire ImageAttachment from an
// llm.ImageBlock, populating sniffed media type fallback, pixel dimensions, and
// byte size.
func ImageAttachmentFromBlock(b llm.ImageBlock, alt, source string) ImageAttachment {
	media := b.MediaType
	if media == "" && len(b.Data) > 0 {
		if sniffed, ok := SniffImageMediaType(b.Data); ok {
			media = sniffed
		}
	}
	w, h, _ := DecodeImageDimensions(b.Data)
	return ImageAttachment{
		MediaType: media,
		Width:     w,
		Height:    h,
		ByteSize:  len(b.Data),
		Alt:       alt,
		Source:    source,
		Data:      b.Data,
	}
}

// LoadImageFile reads and validates a regular local image file from disk.
// Directories, devices, sockets, and oversized or non-image files are refused.
func LoadImageFile(path string) (ImageAttachment, error) {
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		return ImageAttachment{}, errors.New("image path is empty")
	}
	info, err := os.Stat(cleanPath)
	if err != nil {
		return ImageAttachment{}, err
	}
	if !info.Mode().IsRegular() {
		return ImageAttachment{}, fmt.Errorf("%s: not a regular file", cleanPath)
	}
	if info.Size() > MaxImageBytes {
		return ImageAttachment{}, fmt.Errorf("%s: %d bytes exceeds the 8 MiB limit", cleanPath, info.Size())
	}
	f, err := os.Open(cleanPath) //nolint:gosec // operator-supplied image path validated below
	if err != nil {
		return ImageAttachment{}, err
	}
	defer func() { _ = f.Close() }()

	finfo, err := f.Stat()
	if err != nil {
		return ImageAttachment{}, err
	}
	if !finfo.Mode().IsRegular() {
		return ImageAttachment{}, fmt.Errorf("%s: not a regular file", cleanPath)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxImageBytes+1))
	if err != nil {
		return ImageAttachment{}, err
	}
	media, w, h, err := ValidateImageBytes(data)
	if err != nil {
		return ImageAttachment{}, fmt.Errorf("%s: %w", cleanPath, err)
	}
	return ImageAttachment{
		MediaType: media,
		Width:     w,
		Height:    h,
		ByteSize:  len(data),
		Source:    cleanPath,
		Data:      data,
	}, nil
}

// LoadWorkspaceImage loads a markdown image target only if it points to a
// verified regular image file inside workspaceRoot; see ResolveWorkspaceImage.
func LoadWorkspaceImage(workspaceRoot, rawTarget string) (ImageAttachment, error) {
	path, source, err := ResolveWorkspaceImage(workspaceRoot, rawTarget)
	if err != nil {
		return ImageAttachment{}, err
	}
	att, err := LoadImageFile(path)
	if err != nil {
		return ImageAttachment{}, err
	}
	att.Source = source
	return att, nil
}

// ResolveWorkspaceImage finds the file a markdown image target names, with its
// links followed, and its path from workspaceRoot. Remote URLs (http, https,
// data, etc.), parent traversal, and symlinks escaping workspaceRoot are
// refused without any network I/O. The file is not read.
func ResolveWorkspaceImage(workspaceRoot, rawTarget string) (path, source string, err error) {
	target := strings.TrimSpace(rawTarget)
	if target == "" || workspaceRoot == "" {
		return "", "", errors.New("empty workspace or target")
	}
	lower := strings.ToLower(target)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "data:") || strings.HasPrefix(lower, "file://") ||
		strings.Contains(target, "://") {
		return "", "", errors.New("remote URLs are not fetched")
	}
	// Strip optional fragment or query string from local markdown paths.
	if i := strings.IndexAny(target, "#?"); i >= 0 {
		target = target[:i]
	}
	if target == "" {
		return "", "", errors.New("empty path")
	}
	absRoot, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return "", "", err
	}
	evalRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		evalRoot = absRoot
	}
	candidate := target
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(evalRoot, candidate)
	}
	absCandidate, err := filepath.Abs(candidate)
	if err != nil {
		return "", "", err
	}
	evalCandidate, err := filepath.EvalSymlinks(absCandidate)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(evalRoot, evalCandidate)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", errors.New("image path escapes workspace root")
	}
	return evalCandidate, filepath.ToSlash(rel), nil
}

// HasImageExtension reports whether path ends with a supported image extension.
func HasImageExtension(path string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

// FormatByteSize formats byte sizes concisely for image metadata headers.
func FormatByteSize(n int) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// ShortMediaType returns a short uppercase format label such as "PNG" or "WEBP".
func ShortMediaType(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/png":
		return "PNG"
	case "image/jpeg":
		return "JPEG"
	case "image/gif":
		return "GIF"
	case "image/webp":
		return "WEBP"
	default:
		if mediaType == "" {
			return "IMAGE"
		}
		return strings.ToUpper(strings.TrimPrefix(mediaType, "image/"))
	}
}
