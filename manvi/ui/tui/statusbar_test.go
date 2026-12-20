package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func TestStatusWorkspaceAndGitBranch(t *testing.T) {
	v := NewAgentView("S1", "session one")
	v.Apply(ui.Event{
		Kind:          ui.KindSessionStart,
		Posture:       "strict",
		Model:         "anthropic/claude",
		WorkspaceRoot: "/home/dev/projects/manvi-repo",
		GitBranch:     "feat/scroll-chrome",
	})

	if v.Status.WorkspaceRoot != "/home/dev/projects/manvi-repo" {
		t.Fatalf("Status.WorkspaceRoot = %q, want %q", v.Status.WorkspaceRoot, "/home/dev/projects/manvi-repo")
	}
	if v.Status.GitBranch != "feat/scroll-chrome" {
		t.Fatalf("Status.GitBranch = %q, want %q", v.Status.GitBranch, "feat/scroll-chrome")
	}

	th := Dark()

	// Wide status bar renders posture, model, compact workspace name, and git branch.
	wideRect := render.Rect{X: 0, Y: 0, W: 120, H: 1}
	wide := render.NewBuffer(120, 1)
	DrawStatusBar(wide, wideRect, th, v.Status, 0, nil, false)
	wideLine := rectString(wide, wideRect)
	for _, want := range []string{"strict", "anthropic/claude", "manvi-repo", "feat/scroll-chrome"} {
		if !strings.Contains(wideLine, want) {
			t.Errorf("wide DrawStatusBar missing %q: %q", want, wideLine)
		}
	}

	// Narrow status bar drops workspace and branch before posture and grants.
	stWithGrants := v.Status
	stWithGrants.Grants = 2
	narrowRect := render.Rect{X: 0, Y: 0, W: 26, H: 1}
	narrow := render.NewBuffer(26, 1)
	DrawStatusBar(narrow, narrowRect, th, stWithGrants, 0, nil, false)
	narrowLine := rectString(narrow, narrowRect)
	if !strings.Contains(narrowLine, "strict") {
		t.Errorf("narrow DrawStatusBar dropped posture: %q", narrowLine)
	}
	if !strings.Contains(narrowLine, "2 granted") {
		t.Errorf("narrow DrawStatusBar dropped grants before workspace/branch: %q", narrowLine)
	}
	if strings.Contains(narrowLine, "feat/scroll-chrome") {
		t.Errorf("narrow DrawStatusBar kept git branch when it should have dropped: %q", narrowLine)
	}

	// KindSessionStart banner displays full workspace root and git branch.
	entries := v.Scroll.Entries()
	if len(entries) == 0 {
		t.Fatal("expected KindSessionStart entry in scrollback")
	}
	bannerLines := entries[0].Lines(th, 120)
	var bannerBuf strings.Builder
	for _, l := range bannerLines {
		for _, cell := range l {
			bannerBuf.WriteString(cell.Text)
		}
		bannerBuf.WriteByte('\n')
	}
	bannerText := bannerBuf.String()
	if !strings.Contains(bannerText, "/home/dev/projects/manvi-repo") {
		t.Errorf("KindSessionStart banner missing full workspace root:\n%s", bannerText)
	}
	if !strings.Contains(bannerText, "feat/scroll-chrome") {
		t.Errorf("KindSessionStart banner missing git branch:\n%s", bannerText)
	}

	// Inspector Info tab displays full workspace root and git branch.
	ins := NewInspector()
	ins.Open = true
	ins.Tab = TabInfo
	infoRect := render.Rect{X: 0, Y: 0, W: 60, H: 20}
	buf := render.NewBuffer(60, 20)
	ins.Draw(buf, infoRect, th, v, true)
	infoText := rectString(buf, infoRect)
	if !strings.Contains(infoText, "/home/dev/projects/manvi-repo") {
		t.Errorf("Inspector Info tab missing workspace root:\n%s", infoText)
	}
	if !strings.Contains(infoText, "feat/scroll-chrome") {
		t.Errorf("Inspector Info tab missing git branch:\n%s", infoText)
	}
}
