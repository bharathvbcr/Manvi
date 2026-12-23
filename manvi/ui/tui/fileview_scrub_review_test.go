package tui

import (
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
)

// What the viewer shows and copies comes from disk, past the event scrubber.
func TestTheFileViewerScrubsContentAndArtifactMetadata(t *testing.T) {
	const secret = "sk-ant-Abcdefgh1234567890"
	scrubber := credentials.NewScrubber()
	scrubber.Watch(credentials.NewSecret(secret, "TEST_KEY"))
	t.Cleanup(scrubber.Close)
	a := NewApp(unicodeTheme(), &stubHost{})
	a.secrets = scrubber

	o := FileViewOverlay(FileReadResult{
		Path: "plan.md", Content: "one\r\nkey " + secret + "\n", IsArtifact: true,
		ArtifactMeta: "rev 1 " + secret,
	}, 1, a.secrets)
	fv := o.FileView()
	shown := strings.Join(fv.lines, "\n") + fv.ArtifactMeta
	if strings.Contains(shown, secret) || !strings.Contains(shown, "key ") {
		t.Fatalf("viewer holds %q", shown)
	}
	if copied := fv.FullText(); strings.Contains(copied, secret) || !strings.Contains(copied, "one\nkey ") {
		t.Fatalf("Y copies %q", copied)
	}
}
