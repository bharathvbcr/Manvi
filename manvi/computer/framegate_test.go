package computer

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/workflow"
)

func solidTestImage(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func encodeTestPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestLumaGateThresholdAndDirtyBounds(t *testing.T) {
	gate := NewLumaGate()
	base := solidTestImage(512, 320, color.RGBA{100, 100, 100, 255})

	// First frame always reports changed with full dirty bounds.
	d1 := gate.EvaluateImage(base)
	if !d1.Changed || d1.DirtyCells != LumaGridWidth*LumaGridHeight || d1.DirtyBounds == nil {
		t.Fatalf("first frame diff = %+v, want full changed frame", d1)
	}
	if *d1.DirtyBounds != (PixelRect{X: 0, Y: 0, Width: 512, Height: 320}) {
		t.Fatalf("first frame dirty bounds = %+v, want full frame", *d1.DirtyBounds)
	}

	// Identical frame reports zero dirty cells.
	d2 := gate.EvaluateImage(base)
	if d2.Changed || d2.DirtyCells != 0 || d2.DirtyBounds != nil {
		t.Fatalf("unchanged frame diff = %+v, want unchanged", d2)
	}

	// Sub-threshold excursion (delta == 6, not exceeding threshold 6) stays unchanged.
	minor := solidTestImage(512, 320, color.RGBA{106, 106, 106, 255})
	d3 := gate.EvaluateImage(minor)
	if d3.Changed || d3.DirtyCells != 0 || d3.MaxDelta != 6 {
		t.Fatalf("sub-threshold diff = %+v, want unchanged with max_delta=6", d3)
	}

	// Pixel excursion > 6 in a localized rectangle triggers changed + localized dirty bounds.
	changed := solidTestImage(512, 320, color.RGBA{100, 100, 100, 255})
	for y := 40; y < 80; y++ {
		for x := 100; x < 160; x++ {
			changed.SetRGBA(x, y, color.RGBA{130, 130, 130, 255})
		}
	}
	d4 := gate.EvaluateImage(changed)
	if !d4.Changed || d4.DirtyCells == 0 || d4.DirtyBounds == nil {
		t.Fatalf("localized excursion diff = %+v, want changed with dirty bounds", d4)
	}
	if d4.MaxDelta < 25 {
		t.Fatalf("max_delta = %d, want >= 25", d4.MaxDelta)
	}
	// Dirty bounds must overlap the modified region and not overlap an untouched corner.
	if !RectsOverlap(*d4.DirtyBounds, PixelRect{X: 100, Y: 40, Width: 60, Height: 40}) {
		t.Fatalf("dirty bounds %+v did not overlap modified region", *d4.DirtyBounds)
	}
	if RectsOverlap(*d4.DirtyBounds, PixelRect{X: 400, Y: 240, Width: 80, Height: 60}) {
		t.Fatalf("dirty bounds %+v unexpectedly overlapped untouched corner", *d4.DirtyBounds)
	}

	// Reset forces the next frame to be treated as changed again.
	gate.Reset()
	d5 := gate.EvaluateImage(changed)
	if !d5.Changed || d5.DirtyCells != LumaGridWidth*LumaGridHeight {
		t.Fatalf("post-reset diff = %+v, want full changed frame", d5)
	}
}

type visualResolveDesktop struct {
	*brokerDesktop
	visualMatch VisualMatch
	resolveHits int
}

func (d *visualResolveDesktop) ResolveTarget(_ context.Context, _ Session, _ string, _ Selector) (ResolvedTarget, error) {
	d.resolveHits++
	v := d.visualMatch
	return ResolvedTarget{Kind: "visual", Visual: &v}, nil
}

func TestCaptureKeeperAndPerformResolveVisualAnchorReuse(t *testing.T) {
	// Build a 256x160 observation fixture so grid cells map 1:1 to pixels, with a
	// non-uniform pattern inside the visual anchor crop (200..220, 100..120).
	baseImg := solidTestImage(256, 160, color.RGBA{80, 80, 80, 255})
	for y := 102; y < 118; y++ {
		for x := 202; x < 218; x++ {
			if (x+y)%2 == 0 {
				baseImg.SetRGBA(x, y, color.RGBA{160, 160, 160, 255})
			}
		}
	}
	basePNG := encodeTestPNG(t, baseImg)
	safe := Observation{
		ID:       "cap-2",
		Epoch:    1,
		Complete: true,
		Surface: OSWindowSurface(Window{
			PID:    100,
			ID:     200,
			Title:  "Jarvis Bank",
			Bounds: Bounds{X: 0, Y: 0, Width: 256, Height: 160},
			Scale:  1,
		}),
		Screenshot: &Screenshot{
			MIMEType: "image/png",
			Base64:   base64.StdEncoding.EncodeToString(basePNG),
			Width:    256,
			Height:   160,
		},
	}

	anchor, err := CreateVisualAnchor(safe, PrivacyPolicy{PID: 100, WindowID: 200},
		PixelRect{X: 200, Y: 100, Width: 20, Height: 20},
		PixelRect{X: 190, Y: 90, Width: 40, Height: 40},
		PixelPoint{X: 10, Y: 10},
	)
	if err != nil {
		t.Fatalf("CreateVisualAnchor: %v", err)
	}

	// Frame 1 -> Frame 2 with change ONLY in top-left (10..30, 10..30), far from anchor search (190..230, 90..130).
	changedTopLeft := image.NewRGBA(baseImg.Bounds())
	copy(changedTopLeft.Pix, baseImg.Pix)
	for y := 10; y < 30; y++ {
		for x := 10; x < 30; x++ {
			changedTopLeft.SetRGBA(x, y, color.RGBA{180, 180, 180, 255})
		}
	}
	grid1 := SampleLumaGrid(baseImg)
	grid2 := SampleLumaGrid(changedTopLeft)

	var keeper captureKeeper
	keeper.captured(&retainedObservation{safe: safe, at: time.Now(), luma: &grid1})
	if keeper.kept != nil {
		t.Fatal("first frame must not be kept")
	}
	keeper.captured(&retainedObservation{safe: safe, at: time.Now(), luma: &grid2})
	if keeper.kept == nil || keeper.kept.unchanged || keeper.kept.dirtyBounds == nil {
		t.Fatalf("expected second frame kept with localized dirty bounds, got %+v", keeper.kept)
	}

	d := &visualResolveDesktop{
		brokerDesktop: &brokerDesktop{testDesktop: &testDesktop{}, current: "cap-2"},
		visualMatch: VisualMatch{
			TargetID:     "vis-1",
			AnchorSHA256: anchor.SHA256,
			Matched:      PixelRect{X: 200, Y: 100, Width: 20, Height: 20},
			ScreenBounds: workflow.VisualBounds{X: 200, Y: 100, Width: 20, Height: 20},
		},
	}
	opts := RunOptions{Desktop: d, Privacy: PrivacyPolicy{PID: 100, WindowID: 200}}
	session := Session{ID: "s", RunID: "run", Epoch: 1, Surface: safe.Surface}
	cmd := workflow.Command{
		Kind:          "resolve",
		ActionID:      "run:vis",
		ObservationID: "cap-2",
		Step:          workflow.Step{ID: "vis", Kind: "press", Target: "btn", Effect: "read"},
		Selector:      workflow.Selector{Strategies: []workflow.Selector{{Visual: &anchor}}},
	}

	// Anchor sits outside dirty region -> reuse succeeds!
	res := performResolve(context.Background(), opts, session, nil, cmd, keeper.kept)
	if res.err != nil || res.event.Kind != "observed" || res.event.Observation.Visual == nil || res.event.Observation.TargetID != "vis-1" {
		t.Fatalf("expected visual reuse outside dirty bounds, got %+v", res)
	}
	if d.resolveHits != 1 {
		t.Fatalf("resolveHits = %d, want 1", d.resolveHits)
	}

	// Now create a dirty excursion overlapping the visual anchor's search region -> must decline!
	changedOverAnchor := solidTestImage(256, 160, color.RGBA{80, 80, 80, 255})
	for y := 95; y < 120; y++ {
		for x := 195; x < 220; x++ {
			changedOverAnchor.SetRGBA(x, y, color.RGBA{220, 220, 220, 255})
		}
	}
	grid3 := SampleLumaGrid(changedOverAnchor)
	keeper.captured(&retainedObservation{safe: safe, at: time.Now(), luma: &grid3})
	resOverlap := performResolve(context.Background(), opts, session, nil, cmd, keeper.kept)
	if resOverlap.err != nil || resOverlap.event.Kind != "reuse_declined" || resOverlap.event.FailureCode != "dirty_region" {
		t.Fatalf("expected dirty_region decline when anchor overlaps dirty bounds, got %+v", resOverlap)
	}

	// Pixels the broker did not read again are no evidence either way.
	notRead := safe
	notRead.Unchanged = true
	keeper.captured(&retainedObservation{safe: notRead, at: time.Now(), luma: &grid3})
	if got := performResolve(context.Background(), opts, session, nil, cmd, keeper.kept); got.event.Kind != "reuse_declined" {
		t.Fatalf("resolved a visual anchor on pixels that were not read: %+v", got.event)
	}

	// Unchanged subsequent frame -> reuse succeeds again!
	grid4 := SampleLumaGrid(changedOverAnchor)
	keeper.captured(&retainedObservation{safe: safe, at: time.Now(), luma: &grid4})
	if !keeper.kept.unchanged {
		t.Fatalf("expected unchanged=true on identical frame, got %+v", keeper.kept)
	}
	resUnchanged := performResolve(context.Background(), opts, session, nil, cmd, keeper.kept)
	if resUnchanged.err != nil || resUnchanged.event.Kind != "observed" || resUnchanged.event.Observation.Visual == nil {
		t.Fatalf("expected visual reuse on unchanged frame, got %+v", resUnchanged)
	}
}
