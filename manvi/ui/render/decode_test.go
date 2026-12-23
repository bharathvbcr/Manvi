package render

import (
	"bytes"
	"image"
	"image/jpeg"
	"testing"
)

// A few kilobytes of JPEG can declare millions of pixels. Both full decodes
// refuse it from the header.
func TestImagesAboveThePixelLimitAreNotDecoded(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, 4000, 2001)), nil); err != nil {
		t.Fatal(err)
	}
	big := buf.Bytes()
	if rows := DecodeAndRenderHalfBlock(big, 10, 5, TrueColor, true, Color{}); rows != nil {
		t.Fatalf("an oversized image was decoded and drawn (%d rows)", len(rows))
	}
	if png := ensurePNG("image/jpeg", big); png != nil {
		t.Fatalf("an oversized image was decoded and re-encoded (%d bytes)", len(png))
	}
}
