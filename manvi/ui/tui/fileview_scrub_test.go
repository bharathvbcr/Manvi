package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// A file is read by the host, not received as an event, so nothing has taken
// the credentials out of it before the viewer draws, searches and copies it.
func TestTheFileViewerIsScrubbed(t *testing.T) {
	const secret, mark = "sk-ant-0123456789", credentials.Redacted
	doc := func(content string) FileReadResult {
		return FileReadResult{Path: "dir/" + secret + ".txt", Content: content, Size: int64(len(content)), ArtifactMeta: "rev 1 · " + secret}
	}
	open := func(t *testing.T, res FileReadResult, artifact bool) *Runner {
		t.Helper()
		r := scrubbedRunner(t, secret)
		r.app.Host = &fileViewTestHost{files: map[string]FileReadResult{"f": res}, artifacts: map[string]FileReadResult{"f": res}}
		r.apply(context.Background(), ActionResize{W: 100, H: 30})
		if artifact {
			r.app.openArtifactView("f")
		} else {
			r.app.openFileView("f", 2)
		}
		return r
	}
	for name, body := range map[string]string{
		"plain":        secret,
		"joiner":       "sk-ant-\u200d0123456789",
		"invalid byte": "sk-ant-\xff0123456789",
	} {
		for _, eol := range []string{"\n", "\r\n"} {
			for _, artifact := range []bool{false, true} {
				r := open(t, doc("one"+eol+"KEY="+body+eol+"three"+eol), artifact)
				fv := mustFileView(t, r.app)
				if want := "one\nKEY=" + mark + "\nthree\n"; fv.FullText() != want {
					t.Errorf("%s: whole file copies as %q, want %q", name, fv.FullText(), want)
				}
				fv.JumpToLine(2)
				if line, n := fv.CurrentLineText(); line != "KEY="+mark || n != 2 {
					t.Errorf("%s: line %d copies as %q", name, n, line)
				}
				b := render.NewBuffer(100, 30)
				r.app.Draw(b)
				var screen strings.Builder
				for y := range 30 {
					for x := range 100 {
						if c := b.Cell(x, y); c.R != 0 {
							screen.WriteRune(c.R)
						}
					}
					screen.WriteString("\n")
				}
				if got := screen.String(); strings.Contains(got, secret) || !strings.Contains(got, "KEY="+mark) {
					t.Errorf("%s: drawn as\n%s", name, got)
				}
				if strings.Contains(fv.Path+fv.ArtifactMeta+r.app.overlay.Title, secret) {
					t.Errorf("%s: header is %q %q %q", name, fv.Path, fv.ArtifactMeta, r.app.overlay.Title)
				}
			}
		}
	}

	t.Run("value with a line break", func(t *testing.T) {
		const pem = "-----BEGIN KEY-----\r\nabcdef0123456789\r\n-----END KEY-----"
		r := scrubbedRunner(t, pem)
		r.app.Host = &fileViewTestHost{files: map[string]FileReadResult{"f": {Path: "f", Content: "a\r\n" + pem + "\r\nb"}}}
		r.apply(context.Background(), ActionResize{W: 100, H: 30})
		r.app.openFileView("f", 0)
		if got, want := mustFileView(t, r.app).FullText(), "a\n"+mark+"\nb"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("refusal", func(t *testing.T) {
		r := scrubbedRunner(t, secret)
		refusal := map[string]error{secret: errors.New("no such file: " + secret)}
		r.app.Host = &fileViewTestHost{fileErrs: refusal, artErrs: refusal}
		r.apply(context.Background(), ActionResize{W: 100, H: 30})
		for _, open := range []func(){
			func() { r.app.openFileView(secret, 0) },
			func() { r.app.openArtifactView(secret) },
		} {
			r.app.notice = ""
			open()
			if strings.Contains(r.app.notice, secret) || !strings.Contains(r.app.notice, mark) {
				t.Errorf("notice is %q", r.app.notice)
			}
		}
	})
}
