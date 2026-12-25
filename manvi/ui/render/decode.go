package render

import (
	"bytes"
	"errors"
	"image"
)

// maxImagePixels bounds a full decode, as computer/privacy.go bounds a
// screenshot: a small compressed file can declare a very large canvas.
const maxImagePixels = 8_000_000

var errImageTooLarge = errors.New("image dimensions exceed the decode limit")

// CanDecodeSize reports whether an image of this pixel size is small enough to
// be decoded.
func CanDecodeSize(w, h int) bool {
	return w > 0 && h > 0 && int64(w)*int64(h) <= maxImagePixels
}

// decodeBounded decodes data only after its header declares a canvas within
// maxImagePixels.
func decodeBounded(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if !CanDecodeSize(cfg.Width, cfg.Height) {
		return nil, errImageTooLarge
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}
