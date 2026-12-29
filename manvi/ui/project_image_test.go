package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 0x33, G: 0x99, B: 0xcc, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestProjectUserMessagePreservesImages(t *testing.T) {
	pngBytes := makeTestPNG(t, 16, 12)
	msg := session.MessageData{
		Message: llm.Message{
			Role: llm.RoleUser,
			Content: []llm.ContentBlock{
				llm.TextBlock{Text: "check this screenshot"},
				llm.ImageBlock{MediaType: "image/png", Data: pngBytes},
			},
		},
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	events := Project(session.Event{
		Type: session.UserMessage,
		At:   time.Now().UTC(),
		Data: raw,
	})
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.Kind != KindTurnStart {
		t.Fatalf("kind = %q, want %q", ev.Kind, KindTurnStart)
	}
	if ev.Text != "check this screenshot" {
		t.Fatalf("text = %q, want %q", ev.Text, "check this screenshot")
	}
	if len(ev.Images) != 1 {
		t.Fatalf("got %d images, want 1", len(ev.Images))
	}
	got := ev.Images[0]
	if got.MediaType != "image/png" || got.Width != 16 || got.Height != 12 || got.ByteSize != len(pngBytes) {
		t.Fatalf("unexpected image metadata: %+v", got)
	}
	if !bytes.Equal(got.Data, pngBytes) {
		t.Fatalf("image bytes mismatch")
	}
}

func TestProjectToolResultContentPreservesTextAndImages(t *testing.T) {
	pngBytes := makeTestPNG(t, 32, 24)
	data := session.ToolResultData{
		ToolCallID: "call-1",
		Content: llm.Content{
			llm.TextBlock{Text: "captured screenshot"},
			llm.ImageBlock{MediaType: "image/png", Data: pngBytes},
		},
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	events := Project(session.Event{
		Type: session.ToolResult,
		At:   time.Now().UTC(),
		Data: raw,
	})
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	ev := events[0]
	if ev.Kind != KindToolResult {
		t.Fatalf("kind = %q, want %q", ev.Kind, KindToolResult)
	}
	if ev.Text != "captured screenshot" {
		t.Fatalf("text = %q, want %q", ev.Text, "captured screenshot")
	}
	if len(ev.Images) != 1 {
		t.Fatalf("got %d images, want 1", len(ev.Images))
	}
	if ev.Images[0].Width != 32 || ev.Images[0].Height != 24 || ev.Images[0].MediaType != "image/png" {
		t.Fatalf("unexpected image metadata: %+v", ev.Images[0])
	}
}

func TestEventImagesJSONOmitEmptyAndCleanEvent(t *testing.T) {
	plain, err := json.Marshal(Event{Kind: KindTurnStart, Text: "hello"})
	if err != nil {
		t.Fatalf("marshal plain: %v", err)
	}
	if strings.Contains(string(plain), `"images"`) {
		t.Fatalf("plain event unexpectedly serialized images field: %s", plain)
	}

	ev := Event{
		Kind: KindToolResult,
		Images: []ImageAttachment{
			{
				MediaType: "image/png\x1b[31m",
				Alt:       "bad\x1b[2Jalt",
				Source:    "path/\x1b[1Himg.png",
			},
		},
	}
	cleaned := CleanEvent(ev, Sanitize)
	if strings.Contains(cleaned.Images[0].Alt, "\x1b") ||
		strings.Contains(cleaned.Images[0].Source, "\x1b") ||
		strings.Contains(cleaned.Images[0].MediaType, "\x1b") {
		t.Fatalf("CleanEvent left escape sequence in ImageAttachment: %+v", cleaned.Images[0])
	}
	// Original slice must not be mutated.
	if !strings.Contains(ev.Images[0].Alt, "\x1b") {
		t.Fatalf("CleanEvent mutated caller's ImageAttachment slice")
	}
}

func TestValidateImagesAndWorkspaceLoading(t *testing.T) {
	pngBytes := makeTestPNG(t, 8, 8)

	// 5 images rejected.
	five := make([]llm.ImageBlock, 5)
	for i := range five {
		five[i] = llm.ImageBlock{MediaType: "image/png", Data: pngBytes}
	}
	if err := ValidateImages(five); err == nil {
		t.Fatal("expected error for 5 images, got nil")
	}

	// Non-image rejected.
	if err := ValidateImages([]llm.ImageBlock{{MediaType: "image/png", Data: []byte("not an image")}}); err == nil {
		t.Fatal("expected error for non-image bytes, got nil")
	}

	// Oversized image rejected.
	big := make([]byte, MaxImageBytes+1)
	copy(big, pngBytes)
	if err := ValidateImages([]llm.ImageBlock{{MediaType: "image/png", Data: big}}); err == nil {
		t.Fatal("expected error for oversized image, got nil")
	}

	// Workspace image verification: valid local succeeds, remote & traversal fail.
	root := t.TempDir()
	imgPath := filepath.Join(root, "shot.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
		t.Fatalf("write png: %v", err)
	}
	att, err := LoadWorkspaceImage(root, "shot.png")
	if err != nil {
		t.Fatalf("LoadWorkspaceImage local failed: %v", err)
	}
	if att.Width != 8 || att.Height != 8 || att.MediaType != "image/png" {
		t.Fatalf("unexpected attachment: %+v", att)
	}
	if _, err := LoadWorkspaceImage(root, "https://example.com/a.png"); err == nil {
		t.Fatal("expected remote URL to be refused")
	}
	if _, err := LoadWorkspaceImage(root, "../etc/passwd"); err == nil {
		t.Fatal("expected traversal path to be refused")
	}
}

func TestLoadWorkspaceImageAndLoadImageFileSecurityGuards(t *testing.T) {
	pngBytes := makeTestPNG(t, 8, 8)
	root := t.TempDir()
	outside := t.TempDir()

	inWorkspace := filepath.Join(root, "nested", "ok.png")
	if err := os.MkdirAll(filepath.Dir(inWorkspace), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inWorkspace, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	outsideImg := filepath.Join(outside, "secret.png")
	if err := os.WriteFile(outsideImg, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid nested workspace image loads via treefile.
	att, err := LoadWorkspaceImage(root, "nested/ok.png#anchor")
	if err != nil {
		t.Fatalf("LoadWorkspaceImage(nested/ok.png#anchor): %v", err)
	}
	if att.Source != "nested/ok.png" || att.Width != 8 || att.Height != 8 {
		t.Fatalf("unexpected attachment: %+v", att)
	}

	// LoadImageFile still permits regular local files outside the workspace (for /attach).
	if _, err := LoadImageFile(outsideImg); err != nil {
		t.Fatalf("LoadImageFile(outsideImg): %v", err)
	}

	// UNC, mixed-slash, Win32 device, NT namespace, and four-slash file://
	// targets are rejected lexically by both LoadImageFile and
	// LoadWorkspaceImage, as are reserved DOS device names on Windows.
	hazardous := []string{
		"//attacker.example/share/img.png",
		`\\attacker.example\share\img.png`,
		`/\attacker.example/share/img.png`,
		`\/attacker.example\share\img.png`,
		`\\?\UNC\attacker.example\share\img.png`,
		`\\.\pipe\img.png`,
		`\??\C:\img.png`,
		"file:////attacker.example/share/img.png",
		"file://localhost//attacker.example/share/img.png",
	}
	deviceNamed := []string{"CON.png", "nested/NUL.png"}
	if runtime.GOOS == "windows" {
		hazardous = append(hazardous, deviceNamed...)
	} else {
		for _, name := range deviceNamed {
			full := filepath.Join(root, filepath.FromSlash(name))
			if err := os.WriteFile(full, pngBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadImageFile(full); err != nil {
				t.Errorf("LoadImageFile(%q): %v", full, err)
			}
			if _, rel, err := ResolveWorkspaceImage(root, name); err != nil || rel != name {
				t.Errorf("ResolveWorkspaceImage(%q) = %q, %v", name, rel, err)
			}
			if att, err := LoadWorkspaceImage(root, name); err != nil || att.Source != name || att.Width != 8 {
				t.Errorf("LoadWorkspaceImage(%q) = %q, %d wide, %v", name, att.Source, att.Width, err)
			}
		}
	}
	for _, bad := range hazardous {
		if _, err := LoadImageFile(bad); err == nil {
			t.Errorf("LoadImageFile(%q) succeeded, want refusal", bad)
		}
		if _, _, err := ResolveWorkspaceImage(root, bad); err == nil {
			t.Errorf("ResolveWorkspaceImage(%q) succeeded, want refusal", bad)
		}
		if _, err := LoadWorkspaceImage(root, bad); err == nil {
			t.Errorf("LoadWorkspaceImage(%q) succeeded, want refusal", bad)
		}
	}

	// Symlink escape, in-workspace symlink, symlinked directory, and hardlink trap
	// are all refused by treefile (*os.Root) with treefile.ErrRefused.
	if err := os.Symlink(outsideImg, filepath.Join(root, "escape.png")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(inWorkspace, filepath.Join(root, "inlink.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escapedir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outsideImg, filepath.Join(root, "hardlink.png")); err != nil {
		t.Fatal(err)
	}
	for _, trap := range []string{"escape.png", "inlink.png", "escapedir/secret.png", "hardlink.png"} {
		if _, err := LoadWorkspaceImage(root, trap); !errors.Is(err, treefile.ErrRefused) {
			t.Errorf("LoadWorkspaceImage(%q) err = %v, want treefile.ErrRefused", trap, err)
		}
	}
}
