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

// decodeBounded decodes data only after its header declares a canvas within
// maxImagePixels.
func decodeBounded(data []byte) (image.Image, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width < 1 || cfg.Height < 1 || int64(cfg.Width)*int64(cfg.Height) > maxImagePixels {
		return nil, errImageTooLarge
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	return img, err
}
