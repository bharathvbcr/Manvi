package shell

import (
	"slices"
	"testing"
)

// Windows paths are plain strings here, so every platform runs these.
func TestWindowsPathsAreShownWithSlashes(t *testing.T) {
	const root = `C:\Users\ada\Temp\manvi-demo-1`
	r := newRewriter(slices.Concat(
		spellings(`C:\Users\ada`, "~"),
		spellings(root, "~/.demo"),
		spellings(root+`\home`, "~"),
		spellings(root+`\lantern`, "~/lantern"),
	))
	for _, c := range []struct{ name, in, want string }{
		{"file", root + `\lantern\.devcouncil\config.yaml`, "~/lantern/.devcouncil/config.yaml"},
		{"the directory itself", root + `\lantern`, "~/lantern"},
		{"trailing separator", root + `\lantern\ next`, `~/lantern\ next`},
		{"home", root + `\home\AppData\Local (7 days)`, "~/AppData/Local (7 days)"},
		{"real home", `C:\Users\ada\secret\x`, "~/secret/x"},
		{"scratch", root + `\tmp\b`, "~/.demo/tmp/b"},
		{"slash form", "C:/Users/ada/Temp/manvi-demo-1/lantern/go.mod", "~/lantern/go.mod"},
		{"json path", `{"p":"C:\\Users\\ada\\Temp\\manvi-demo-1\\lantern\\go.mod"}`, `{"p":"~/lantern/go.mod"}`},
		{"json newline", `"C:\\Users\\ada\\Temp\\manvi-demo-1\\lantern\nnext\\n"`, `"~/lantern\nnext\\n"`},
		{"list", root + `\home\a;` + root + `\lantern\b`, "~/a;~/lantern/b"},
		{"other backslashes", `a\b D:\work\x \d+`, `a\b D:\work\x \d+`},
		{"empty", "", ""},
	} {
		if got := r.Replace(c.in); got != c.want {
			t.Errorf("%s: Replace(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	if want := len(`C:\\Users\\ada\\Temp\\manvi-demo-1\\lantern`); r.longest() != want {
		t.Errorf("longest = %d, want %d", r.longest(), want)
	}
}

func TestPosixPathsKeepWhatFollows(t *testing.T) {
	r := newRewriter(spellings("/home/ada", "~"))
	if got, want := r.Replace(`/home/ada\n /home/ada/x ü`), `~\n ~/x ü`; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := rewriter(nil).Replace("/home/ada"); got != "/home/ada" {
		t.Errorf("no rules changed the text to %q", got)
	}
}
