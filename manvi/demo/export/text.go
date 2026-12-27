package export

import (
	"fmt"
	"io"
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/demo/spec"
)

// Text writes every mark's frame as plain text, so an agent can read a demo
// without images. A recording with no marks shows its last frame.
func Text(w io.Writer, rec spec.Recording) error {
	if err := Check(rec); err != nil {
		return err
	}
	out := &limited{w: w}
	marks := rec.Marks
	if len(marks) == 0 {
		marks = []spec.Mark{{Name: "end", At: rec.Frames[len(rec.Frames)-1].At, Frame: len(rec.Frames) - 1}}
	}
	if _, err := fmt.Fprintf(out, "# %s\n", label(rec.Tour.Title)); err != nil {
		return fmt.Errorf("export: text: %w", err)
	}
	for _, m := range marks {
		var b strings.Builder
		f := rec.Frames[m.Frame]
		fmt.Fprintf(&b, "\n== %s (%.2fs, %dx%d) ==\n", label(m.Name), m.At.Seconds(), f.Buffer.W, f.Buffer.H)
		if c := label(f.Caption); c != "" {
			fmt.Fprintf(&b, "caption: %s\n", c)
		}
		b.WriteString(spec.PlainText(f.Buffer))
		b.WriteByte('\n')
		if _, err := io.WriteString(out, b.String()); err != nil {
			return fmt.Errorf("export: text: %w", err)
		}
	}
	return nil
}
