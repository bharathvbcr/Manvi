package tui

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestImagePlacementsFollowTranscriptOrder(t *testing.T) {
	th := PickThemeFor(render.TrueColor, true, false)
	th.Graphics = render.GraphicsKitty
	a := NewApp(th, &stubHost{})
	a.AddSession("S1", "main")
	v := a.Current()
	if v == nil {
		t.Fatal("no current session")
	}
	for i := range 4 {
		data := makeMultimodalTestPNG(t, 6+i, 2)
		v.Apply(ui.Event{Kind: ui.KindToolResult, Text: "shot", Images: []ui.ImageAttachment{
			{MediaType: "image/png", Width: 6 + i, Height: 2, ByteSize: len(data), Data: data},
		}})
	}
	for range 40 {
		buf := render.NewBuffer(80, 40)
		a.Draw(buf)
		placed := buf.Images()
		if len(placed) != 4 {
			t.Fatalf("placed %d images, want 4", len(placed))
		}
		for i := 1; i < len(placed); i++ {
			if placed[i].Y <= placed[i-1].Y {
				t.Fatalf("placements out of entry order: row %d after row %d", placed[i].Y, placed[i-1].Y)
			}
		}
	}
}

func TestQueueEditKeepsTheImages(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("no current session")
	}
	data := makeMultimodalTestPNG(t, 8, 8)
	v.QueueContent("look at this", []llm.ImageBlock{{MediaType: "image/png", Data: data}})
	a.runQueueCommand(v, "edit")
	text, images := v.Prompt.SubmitContent()
	if text != "look at this" || len(images) != 1 || len(images[0].Data) != len(data) {
		t.Fatalf("after /queue edit: text %q, %d images", text, len(images))
	}
}

func TestChangingThemeKeepsTerminalAndWorkspace(t *testing.T) {
	a, _ := newTestApp()
	a.Theme.Graphics, a.Theme.WorkspaceRoot = render.GraphicsKitty, "/ws"
	a.overlay = ThemeOverlay("light")
	a.overlay.sel = 1 // the "light" row
	a.acceptOverlay()
	if a.Theme.Name != "light" {
		t.Fatalf("theme = %q, want light", a.Theme.Name)
	}
	if a.Theme.Graphics != render.GraphicsKitty || a.Theme.WorkspaceRoot != "/ws" {
		t.Fatalf("theme change left graphics=%v root=%q", a.Theme.Graphics, a.Theme.WorkspaceRoot)
	}
}
