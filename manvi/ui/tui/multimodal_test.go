package tui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func makeMultimodalTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 220, G: 80, B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestPromptImageChipsValidationAndSubmit(t *testing.T) {
	pngBytes := makeMultimodalTestPNG(t, 20, 10)
	p := NewPrompt()

	// Insert up to 4 images.
	for i := 0; i < ui.MaxImagesPerTurn; i++ {
		label, err := p.InsertImage(ui.ImageAttachment{
			MediaType: "image/png",
			Source:    "shot.png",
			Data:      pngBytes,
		})
		if err != nil {
			t.Fatalf("InsertImage #%d failed: %v", i+1, err)
		}
		if !strings.HasPrefix(label, "[image: shot.png") {
			t.Fatalf("unexpected chip label: %q", label)
		}
	}
	if len(p.InspectImages()) != 4 {
		t.Fatalf("got %d active image chips, want 4", len(p.InspectImages()))
	}

	// 5th image must be refused.
	if _, err := p.InsertImage(ui.ImageAttachment{Data: pngBytes}); err == nil {
		t.Fatal("expected 5th image to be rejected")
	}

	// Removing one chip allows adding another.
	firstLabel := p.InspectImages()[0].Label
	if !p.RemoveImage(firstLabel) {
		t.Fatal("RemoveImage returned false")
	}
	if len(p.InspectImages()) != 3 {
		t.Fatalf("got %d chips after remove, want 3", len(p.InspectImages()))
	}

	p.InsertString("explain this")
	text, imgs := p.SubmitContent()
	if text != "explain this" {
		t.Fatalf("submitted text = %q, want %q", text, "explain this")
	}
	if len(imgs) != 3 {
		t.Fatalf("submitted %d images, want 3", len(imgs))
	}
	for i, img := range imgs {
		if img.MediaType != "image/png" || !bytes.Equal(img.Data, pngBytes) {
			t.Fatalf("submitted image %d mismatch", i)
		}
	}
	if len(p.InspectImages()) != 0 {
		t.Fatal("prompt still holds images after SubmitContent")
	}
}

func TestAttachCommandAndActionPasteImageSubmit(t *testing.T) {
	dir := t.TempDir()
	pngBytes := makeMultimodalTestPNG(t, 16, 16)
	pngPath := filepath.Join(dir, "bug.png")
	if err := os.WriteFile(pngPath, pngBytes, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}
	badPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(badPath, []byte("hello world"), 0o600); err != nil {
		t.Fatalf("write txt: %v", err)
	}

	host := &stubHost{}
	a := NewApp(PickThemeFor(render.TrueColor, true, false), host)
	a.Theme.WorkspaceRoot = dir
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("expected session view")
	}

	// /attach with a non-image file shows a clear warning without crashing.
	v.Prompt.SetValue("/attach notes.txt")
	a.Dispatch(ActionKey{Binding: "enter"})
	if len(v.Prompt.InspectImages()) != 0 {
		t.Fatal("non-image file was unexpectedly attached")
	}
	if !strings.Contains(a.notice, "cannot attach image") {
		t.Fatalf("expected error notice for non-image, got %q", a.notice)
	}

	// /attach with a valid PNG adds an image chip.
	v.Prompt.SetValue("/attach bug.png")
	a.Dispatch(ActionKey{Binding: "enter"})
	if len(v.Prompt.InspectImages()) != 1 {
		t.Fatalf("expected 1 image chip after /attach, got %d", len(v.Prompt.InspectImages()))
	}

	// Pasting another PNG via ActionPasteImage adds a second chip.
	a.Dispatch(ActionPasteImage{Image: ui.ImageAttachment{
		MediaType: "image/png",
		Width:     16,
		Height:    16,
		ByteSize:  len(pngBytes),
		Source:    "clipboard.png",
		Data:      pngBytes,
	}})
	if len(v.Prompt.InspectImages()) != 2 {
		t.Fatalf("expected 2 image chips after clipboard paste, got %d", len(v.Prompt.InspectImages()))
	}

	// Submitting sends both llm.ImageBlock items in EffectSubmit.
	v.Prompt.InsertString("analyze these")
	effects := a.Dispatch(ActionKey{Binding: "enter"})
	if len(effects) != 1 {
		t.Fatalf("got %d effects, want 1", len(effects))
	}
	sub, ok := effects[0].(EffectSubmit)
	if !ok {
		t.Fatalf("got %T, want EffectSubmit", effects[0])
	}
	if sub.Text != "analyze these" {
		t.Fatalf("sub.Text = %q, want %q", sub.Text, "analyze these")
	}
	if len(sub.ImageBlocks()) != 2 {
		t.Fatalf("sub.ImageBlocks() = %d, want 2", len(sub.ImageBlocks()))
	}
}

func TestClipboardImageHelpers(t *testing.T) {
	if got := selectClipboardImageType("text/plain\nimage/png\n"); got != "image/png" {
		t.Fatalf("selectClipboardImageType = %q, want image/png", got)
	}
	if got := selectClipboardImageType("text/plain\n"); got != "" {
		t.Fatalf("selectClipboardImageType = %q, want empty", got)
	}
	pngBytes := makeMultimodalTestPNG(t, 10, 10)
	att, err := parseClipboardImageBytes(pngBytes, false)
	if err != nil || att == nil || att.MediaType != "image/png" || att.Width != 10 || att.Height != 10 {
		t.Fatalf("parseClipboardImageBytes valid failed: att=%+v err=%v", att, err)
	}
	if _, err := parseClipboardImageBytes(pngBytes, true); err == nil {
		t.Fatal("expected error for truncated (>8 MiB) clipboard image")
	}
	if _, err := parseClipboardImageBytes([]byte("plain text"), false); err == nil {
		t.Fatal("expected error for non-image clipboard bytes")
	}
}

func TestTranscriptMultimodalAndLocalMarkdownImages(t *testing.T) {
	dir := t.TempDir()
	pngBytes := makeMultimodalTestPNG(t, 12, 8)
	if err := os.WriteFile(filepath.Join(dir, "diagram.png"), pngBytes, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}

	th := PickThemeFor(render.TrueColor, true, false)
	th.WorkspaceRoot = dir
	th.Graphics = render.GraphicsKitty

	host := &stubHost{}
	a := NewApp(th, host)
	v := a.AddSession("S1", "main")
	if v == nil {
		t.Fatal("expected session view")
	}

	// Multimodal tool result displays text + metadata header + half-block + Kitty placement.
	v.Apply(ui.Event{
		Kind: ui.KindToolResult,
		At:   time.Now().UTC(),
		Text: "screenshot captured",
		Images: []ui.ImageAttachment{
			{MediaType: "image/png", Width: 12, Height: 8, ByteSize: len(pngBytes), Data: pngBytes},
		},
	})
	// Local markdown image renders inline preview, remote URL stays a plain link.
	v.Apply(ui.Event{
		Kind: ui.KindText,
		At:   time.Now().UTC(),
		Text: "Local: ![arch](diagram.png)\nRemote: ![remote](https://example.com/pic.png)",
	})

	buf := render.NewBuffer(80, 30)
	a.Draw(buf)

	if len(buf.Images()) == 0 {
		t.Fatal("expected native Kitty image placement in buffer for multimodal tool result")
	}

	// Verify rendered text contains metadata header, half-block glyph, and non-fetched remote link label.
	var screen strings.Builder
	for y := 0; y < buf.H; y++ {
		for x := 0; x < buf.W; x++ {
			r := buf.Cell(x, y).R
			if r == 0 {
				continue
			}
			screen.WriteRune(r)
		}
		screen.WriteByte('\n')
	}
	rendered := screen.String()
	if !strings.Contains(rendered, "screenshot captured") {
		t.Fatalf("missing tool result text in rendered frame")
	}
	if !strings.Contains(rendered, "PNG") || !strings.Contains(rendered, "12×8") {
		t.Fatalf("missing image metadata header in rendered frame")
	}
	if !strings.Contains(rendered, "▀") {
		t.Fatalf("missing half-block preview in rendered frame")
	}
	if !strings.Contains(rendered, "[image: remote]") {
		t.Fatalf("remote markdown image did not remain a non-fetched link label")
	}
}

func TestCompactImageChipLabelAndSingleMetadataStrip(t *testing.T) {
	pngBytes := makeMultimodalTestPNG(t, 20, 10)
	a, _ := newTestApp()
	v := currentView(t, a)
	v.Status.Posture = "strict"

	label, err := v.Prompt.InsertImage(ui.ImageAttachment{
		MediaType: "image/png",
		Source:    "shot.png",
		Data:      pngBytes,
	})
	if err != nil {
		t.Fatalf("InsertImage: %v", err)
	}
	wantLabel := "[image: shot.png #1]"
	if label != wantLabel {
		t.Fatalf("InsertImage label = %q, want %q", label, wantLabel)
	}
	if strings.Contains(label, "20x10") || strings.Contains(label, ui.FormatByteSize(len(pngBytes))) {
		t.Fatalf("inline chip repeated metadata: %q", label)
	}
	v.Prompt.InsertString("check layout")

	frame := bufferString(drawAt(a, 100, 24))
	if !strings.Contains(frame, wantLabel) {
		t.Fatalf("expected compact chip %q in rendered frame:\n%s", wantLabel, frame)
	}
	if !strings.Contains(frame, "1/4 attached:") {
		t.Fatalf("expected preview strip header in rendered frame:\n%s", frame)
	}
	if count := strings.Count(frame, "20x10"); count != 1 {
		t.Fatalf("expected image dimensions '20x10' exactly once (in strip), got %d:\n%s", count, frame)
	}
	sizeStr := ui.FormatByteSize(len(pngBytes))
	if count := strings.Count(frame, sizeStr); count != 1 {
		t.Fatalf("expected image byte size %q exactly once (in strip), got %d:\n%s", sizeStr, count, frame)
	}
}

func TestPromptHistoryPreservesDraftImagesAndPastesAndClearWipesDraft(t *testing.T) {
	pngBytes := makeMultimodalTestPNG(t, 16, 12)
	p := NewPrompt()
	p.SetValue("first prompt")
	p.Submit()
	p.SetValue("second prompt")
	p.Submit()

	label, err := p.InsertImage(ui.ImageAttachment{
		MediaType: "image/png",
		Source:    "screen.png",
		Data:      pngBytes,
	})
	if err != nil {
		t.Fatalf("InsertImage: %v", err)
	}
	bigPaste := strings.Repeat("p", 250)
	p.InsertPaste(bigPaste)
	p.InsertString(" analyze this")

	// Browse back through history: older entries must not inherit draft images.
	if !p.HistoryPrev() {
		t.Fatal("HistoryPrev #1 returned false")
	}
	if p.Value() != "second prompt" {
		t.Fatalf("after HistoryPrev #1: Value() = %q, want %q", p.Value(), "second prompt")
	}
	if got := len(p.InspectImages()); got != 0 {
		t.Fatalf("older history entry inherited %d images, want 0", got)
	}

	if !p.HistoryPrev() {
		t.Fatal("HistoryPrev #2 returned false")
	}
	if p.Value() != "first prompt" {
		t.Fatalf("after HistoryPrev #2: Value() = %q, want %q", p.Value(), "first prompt")
	}
	if got := len(p.InspectImages()); got != 0 {
		t.Fatalf("oldest history entry inherited %d images, want 0", got)
	}

	// Walk forward back to the draft.
	if !p.HistoryNext() {
		t.Fatal("HistoryNext #1 returned false")
	}
	if p.Value() != "second prompt" {
		t.Fatalf("after HistoryNext #1: Value() = %q, want %q", p.Value(), "second prompt")
	}
	if !p.HistoryNext() {
		t.Fatal("HistoryNext #2 returned false")
	}
	if !strings.Contains(p.RawValue(), label) {
		t.Fatalf("restored draft missing image chip %q: %q", label, p.RawValue())
	}
	imgs := p.InspectImages()
	if len(imgs) != 1 || imgs[0].Label != label || !bytes.Equal(imgs[0].Data, pngBytes) {
		t.Fatalf("restored InspectImages() = %+v, want 1 chip matching original image", imgs)
	}
	if len(p.InspectPastes()) != 1 {
		t.Fatalf("restored InspectPastes() = %d, want 1", len(p.InspectPastes()))
	}

	// Clear while browsing history must wipe saved draft attachments so they cannot return.
	if !p.HistoryPrev() {
		t.Fatal("HistoryPrev before Clear returned false")
	}
	p.Clear()
	if len(p.InspectImages()) != 0 {
		t.Fatalf("Clear left %d active images", len(p.InspectImages()))
	}
	if p.HistoryNext() {
		t.Fatal("HistoryNext returned true after Clear")
	}
	// Typing the old chip label after Clear must not resurrect the cleared image.
	p.InsertString(label)
	if len(p.InspectImages()) != 0 {
		t.Fatalf("cleared image resurrected when label was retyped: %+v", p.InspectImages())
	}
	p.Clear()

	// Re-attach, browse history, return, and verify SubmitContent delivers original bytes.
	if _, err := p.InsertImage(ui.ImageAttachment{
		MediaType: "image/png",
		Source:    "screen2.png",
		Data:      pngBytes,
	}); err != nil {
		t.Fatalf("InsertImage #2: %v", err)
	}
	p.InsertString("ship it")
	if !p.HistoryPrev() || !p.HistoryNext() {
		t.Fatal("expected HistoryPrev + HistoryNext round-trip to succeed")
	}
	text, submitted := p.SubmitContent()
	if text != "ship it" {
		t.Fatalf("SubmitContent text = %q, want %q", text, "ship it")
	}
	if len(submitted) != 1 || submitted[0].MediaType != "image/png" || !bytes.Equal(submitted[0].Data, pngBytes) {
		t.Fatalf("SubmitContent images = %+v, want original PNG bytes", submitted)
	}
}
