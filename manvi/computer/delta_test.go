package computer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func solidPNGBase64(t *testing.T, w, h int, c color.RGBA) string {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func decodePNGBase64(t *testing.T, b64 string) *image.RGBA {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	out := image.NewRGBA(img.Bounds())
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			out.Set(x, y, img.At(x, y))
		}
	}
	return out
}

func scriptedBrokerClient(t *testing.T, handle func(req request) response) *Client {
	t.Helper()
	reqR, reqW := io.Pipe()
	respR, respW := io.Pipe()
	c := &Client{
		cmd:     &exec.Cmd{},
		in:      reqW,
		write:   make(chan struct{}, 1),
		pending: map[string]chan pendingResult{},
		done:    make(chan struct{}),
	}
	go c.read(respR)
	go func() {
		sc := bufio.NewScanner(reqR)
		sc.Buffer(make([]byte, 64<<10), maxRequestBytes)
		for sc.Scan() {
			var req request
			if json.Unmarshal(sc.Bytes(), &req) != nil {
				return
			}
			reply := handle(req)
			reply.ID = req.ID
			out, _ := json.Marshal(reply)
			if _, err := respW.Write(append(out, '\n')); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = respW.Close(); _ = reqR.Close() })
	return c
}

func TestAttachCapabilityNegotiationAndLegacyFallback(t *testing.T) {
	t.Run("negotiates screen.delta when broker supports it", func(t *testing.T) {
		var sawCaps []string
		c := scriptedBrokerClient(t, func(req request) response {
			var payload struct {
				PID          uint32   `json:"pid"`
				Capabilities []string `json:"capabilities"`
			}
			_ = json.Unmarshal(req.Payload, &payload)
			sawCaps = payload.Capabilities
			return response{
				OK:     true,
				Result: json.RawMessage(`{"session_id":"s1","epoch":1,"window":{"pid":42,"window_id":7,"process_identity":"p"},"capabilities":["screen.delta"]}`),
			}
		})
		s, err := c.Attach(context.Background(), "run-1", 42, nil)
		if err != nil {
			t.Fatalf("Attach failed: %v", err)
		}
		if len(sawCaps) != 1 || sawCaps[0] != CapabilityScreenDelta {
			t.Fatalf("expected screen.delta request, got %v", sawCaps)
		}
		if !s.HasCapability(CapabilityScreenDelta) {
			t.Fatalf("expected negotiated capability, got ScreenDelta=%v", s.ScreenDelta)
		}
	})

	t.Run("falls back cleanly when older broker rejects unknown capabilities field", func(t *testing.T) {
		attempts := 0
		c := scriptedBrokerClient(t, func(req request) response {
			attempts++
			if strings.Contains(string(req.Payload), `"capabilities"`) {
				return response{
					OK: false,
					Error: &BrokerError{
						Code:     "invalid_request",
						Message:  "unknown field `capabilities`, expected one of `pid`, `window_id`, `focus`, `read_only_targets`",
						Delivery: "not_sent",
					},
				}
			}
			return response{
				OK:     true,
				Result: json.RawMessage(`{"session_id":"s-legacy","epoch":1,"window":{"pid":42,"window_id":7,"process_identity":"p"}}`),
			}
		})
		s, err := c.Attach(context.Background(), "run-1", 42, nil)
		if err != nil {
			t.Fatalf("legacy Attach fallback failed: %v", err)
		}
		if attempts != 2 {
			t.Fatalf("expected 2 attach attempts (with fallback), got %d", attempts)
		}
		if s.HasCapability(CapabilityScreenDelta) {
			t.Fatalf("legacy broker must not report screen.delta capability")
		}
	})
}

func TestObserveReconstructsRegionDeltaAndUnchangedFrames(t *testing.T) {
	baseColor := color.RGBA{R: 10, G: 20, B: 30, A: 255}
	patchColor := color.RGBA{R: 200, G: 100, B: 50, A: 255}
	keyframeB64 := solidPNGBase64(t, 32, 32, baseColor)
	patchB64 := solidPNGBase64(t, 8, 8, patchColor)

	step := 0
	c := scriptedBrokerClient(t, func(req request) response {
		step++
		win := Window{PID: 42, ID: 7, ProcessIdentity: "p", Bounds: Bounds{Width: 32, Height: 32}, Scale: 1}
		var obs Observation
		switch step {
		case 1:
			rect := []uint32{0, 0, 32, 32}
			obs = Observation{
				ID: "obs-1", Epoch: 1, CapturedAtMillis: 1000, TreeAtMillis: 1000,
				Surface: OSWindowSurface(win), Complete: true,
				Screenshot:       &Screenshot{MIMEType: "image/png", Base64: keyframeB64, Width: 32, Height: 32},
				ChangedRect:      &rect,
				VerifiedAtMillis: 1000,
			}
		case 2:
			rect := []uint32{4, 6, 8, 8}
			delta := [4]uint32{4, 6, 8, 8}
			obs = Observation{
				ID: "obs-2", Epoch: 1, CapturedAtMillis: 1200, TreeAtMillis: 1200,
				Surface: OSWindowSurface(win), Complete: true,
				Screenshot:       &Screenshot{MIMEType: "image/png", Base64: patchB64, Width: 32, Height: 32, DeltaRect: &delta},
				ChangedRect:      &rect,
				VerifiedAtMillis: 1200,
			}
		default:
			empty := []uint32{}
			obs = Observation{
				ID: "obs-3", Epoch: 1, CapturedAtMillis: 1500, TreeAtMillis: 1500,
				Surface: OSWindowSurface(win), Complete: true,
				Screenshot:       &Screenshot{MIMEType: "image/png", Base64: "", Width: 32, Height: 32},
				ChangedRect:      &empty,
				VerifiedAtMillis: 1500,
			}
		}
		raw, _ := json.Marshal(obs)
		return response{OK: true, Result: raw}
	})

	s := Session{
		ID:          "s1",
		RunID:       "run-1",
		Epoch:       1,
		Window:      Window{PID: 42, ID: 7, ProcessIdentity: "p"},
		ScreenDelta: true,
	}

	// 1. Keyframe
	o1, err := c.Observe(context.Background(), s)
	if err != nil {
		t.Fatalf("keyframe observe failed: %v", err)
	}
	if o1.VerifiedAtMillis != 1000 {
		t.Fatalf("expected verified_t 1000, got %d", o1.VerifiedAtMillis)
	}

	// 2. Cropped region pasted onto keyframe
	o2, err := c.Observe(context.Background(), s)
	if err != nil {
		t.Fatalf("delta observe failed: %v", err)
	}
	if o2.Screenshot.DeltaRect != nil {
		t.Fatalf("reconstructed observation should clear DeltaRect")
	}
	img2 := decodePNGBase64(t, o2.Screenshot.Base64)
	if img2.Bounds().Dx() != 32 || img2.Bounds().Dy() != 32 {
		t.Fatalf("expected 32x32 reconstructed image, got %v", img2.Bounds())
	}
	if got := img2.RGBAAt(0, 0); got != baseColor {
		t.Fatalf("outside pixel mismatch: got %v want %v", got, baseColor)
	}
	if got := img2.RGBAAt(4, 6); got != patchColor {
		t.Fatalf("inside patch pixel mismatch: got %v want %v", got, patchColor)
	}
	if got := img2.RGBAAt(11, 13); got != patchColor {
		t.Fatalf("bottom-right patch pixel mismatch: got %v want %v", got, patchColor)
	}
	if got := img2.RGBAAt(12, 14); got != baseColor {
		t.Fatalf("adjacent outside pixel mismatch: got %v want %v", got, baseColor)
	}

	// 3. Unchanged frame reuses reconstructed full PNG and advances verified_t
	o3, err := c.Observe(context.Background(), s)
	if err != nil {
		t.Fatalf("unchanged observe failed: %v", err)
	}
	if o3.Screenshot.Base64 != o2.Screenshot.Base64 {
		t.Fatalf("unchanged observation did not reuse reconstructed baseline PNG")
	}
	if o3.VerifiedAtMillis != 1500 {
		t.Fatalf("expected verified_t 1500, got %d", o3.VerifiedAtMillis)
	}
	if latest, ok := c.LatestObservation(s.ID); !ok || latest.ID != "obs-3" || latest.VerifiedAtMillis != 1500 {
		t.Fatalf("unexpected ring latest: ok=%v obs=%+v", ok, latest)
	}
}

func TestObserveRejectsOutOfBoundsDeltaRectAndMissingBaseline(t *testing.T) {
	keyframeB64 := solidPNGBase64(t, 32, 32, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	patchB64 := solidPNGBase64(t, 8, 8, color.RGBA{R: 9, G: 9, B: 9, A: 255})
	win := Window{PID: 42, ID: 7, ProcessIdentity: "p", Bounds: Bounds{Width: 32, Height: 32}, Scale: 1}
	s := Session{ID: "s1", RunID: "run-1", Epoch: 1, Surface: OSWindowSurface(win), ScreenDelta: true}

	t.Run("rejects delta without prior baseline", func(t *testing.T) {
		delta := [4]uint32{0, 0, 8, 8}
		c := scriptedBrokerClient(t, func(req request) response {
			obs := Observation{
				ID: "obs-1", Epoch: 1, Surface: OSWindowSurface(win), Complete: true,
				Screenshot: &Screenshot{MIMEType: "image/png", Base64: patchB64, Width: 32, Height: 32, DeltaRect: &delta},
			}
			raw, _ := json.Marshal(obs)
			return response{OK: true, Result: raw}
		})
		if _, err := c.Observe(context.Background(), s); err == nil || !strings.Contains(err.Error(), "missing baseline") {
			t.Fatalf("expected missing baseline error, got %v", err)
		}
	})

	t.Run("rejects out-of-bounds delta_rect", func(t *testing.T) {
		step := 0
		c := scriptedBrokerClient(t, func(req request) response {
			step++
			if step == 1 {
				obs := Observation{
					ID: "obs-1", Epoch: 1, Surface: OSWindowSurface(win), Complete: true,
					Screenshot: &Screenshot{MIMEType: "image/png", Base64: keyframeB64, Width: 32, Height: 32},
				}
				raw, _ := json.Marshal(obs)
				return response{OK: true, Result: raw}
			}
			oob := [4]uint32{28, 28, 8, 8} // 28+8 = 36 > 32
			obs := Observation{
				ID: "obs-2", Epoch: 1, Surface: OSWindowSurface(win), Complete: true,
				Screenshot: &Screenshot{MIMEType: "image/png", Base64: patchB64, Width: 32, Height: 32, DeltaRect: &oob},
			}
			raw, _ := json.Marshal(obs)
			return response{OK: true, Result: raw}
		})
		if _, err := c.Observe(context.Background(), s); err != nil {
			t.Fatalf("baseline observe failed: %v", err)
		}
		if _, err := c.Observe(context.Background(), s); err == nil || !strings.Contains(err.Error(), "exceeds frame") {
			t.Fatalf("expected out-of-bounds error, got %v", err)
		}
	})
}

func TestObserveNamesTheFrameItHolds(t *testing.T) {
	key := solidPNGBase64(t, 32, 32, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	win := Window{PID: 42, ID: 7, ProcessIdentity: "p", Bounds: Bounds{Width: 32, Height: 32}, Scale: 1}
	s := Session{ID: "s1", RunID: "run-1", Epoch: 1, Window: win, ScreenDelta: true}
	var bases []string
	c := scriptedBrokerClient(t, func(req request) response {
		var p struct {
			DeltaBase string `json:"delta_base"`
		}
		_ = json.Unmarshal(req.Payload, &p)
		bases = append(bases, p.DeltaBase)
		obs := Observation{ID: fmt.Sprintf("obs-%d", len(bases)), Epoch: 1, Surface: OSWindowSurface(win), Complete: true}
		switch len(bases) {
		case 2:
			// Refused by the client, so it must keep naming obs-1.
			obs.Screenshot = &Screenshot{MIMEType: "image/png", Base64: key, Width: 32, Height: 32, DeltaRect: &[4]uint32{30, 30, 8, 8}}
		case 3:
			empty := []uint32{}
			obs.ChangedRect = &empty
			obs.Screenshot = &Screenshot{MIMEType: "image/png", Width: 32, Height: 32}
		default:
			obs.Screenshot = &Screenshot{MIMEType: "image/png", Base64: key, Width: 32, Height: 32}
		}
		raw, _ := json.Marshal(obs)
		return response{OK: true, Result: raw}
	})
	for i := range 4 {
		if _, err := c.Observe(context.Background(), s); (err != nil) != (i == 1) {
			t.Fatalf("observe %d: %v", i+1, err)
		}
	}
	if want := []string{"", "obs-1", "obs-1", "obs-3"}; !slices.Equal(bases, want) {
		t.Fatalf("delta_base sequence = %q, want %q", bases, want)
	}
}

func TestPauseDropsHeldFrames(t *testing.T) {
	key := solidPNGBase64(t, 8, 8, color.RGBA{A: 255})
	win := Window{PID: 42, ID: 7, ProcessIdentity: "p"}
	s := Session{ID: "s1", RunID: "run-1", Epoch: 1, Window: win, ScreenDelta: true}
	c := scriptedBrokerClient(t, func(req request) response {
		if req.Op == "pause" {
			return response{OK: true, Result: json.RawMessage(`{"epoch":2}`)}
		}
		raw, _ := json.Marshal(Observation{ID: "obs-1", Epoch: 1, Surface: OSWindowSurface(win), Screenshot: &Screenshot{MIMEType: "image/png", Base64: key, Width: 8, Height: 8}})
		return response{OK: true, Result: raw}
	})
	if _, err := c.Observe(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	if len(c.ObservationRing(s.ID)) != 1 {
		t.Fatal("the frame was not held")
	}
	if _, err := c.Control(context.Background(), s, "pause"); err != nil {
		t.Fatal(err)
	}
	if ring := c.ObservationRing(s.ID); len(ring) != 0 {
		t.Fatalf("%d unmasked frames outlived the pause", len(ring))
	}
}
