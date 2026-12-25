package render

import (
	"strings"
	"testing"
)

// A row ends after the '/', '-' or '?' of a word made of parts, never inside a
// flag, a signed number or the scheme of an address.
func TestWrapDoesNotSplitFlagsSignsOrScheme(t *testing.T) {
	for _, c := range []struct {
		src  string
		w    int
		want string
	}{
		{"Run it with git commit --no-verify now", 25, "Run it with git commit|--no-verify now"},
		{"the result was between 3 and -5 there", 30, "the result was between 3 and|-5 there"},
		{"Read the page https://go.dev/doc today", 21, "Read the page|https://go.dev/doc|today"},
		{"Edit the file at /etc/hosts today", 18, "Edit the file at|/etc/hosts today"},
		{`Run it with "--force" now`, 15, `Run it with|"--force" now`},
		{"Run it with (--force) now", 15, "Run it with|(--force) now"},
		{"set the value x=-5 now", 17, "set the value|x=-5 now"},
		{"voilà é--no and --é", 16, "voilà é--no and|--é"},
		{"Run it with git commit --no-verify now", 28, "Run it with git commit|--no-verify now"},
		{"Run it with git `--no-verify` now", 23, "Run it with git|`--no-verify` now"},
		{"Run it with git “--no-verify” now", 23, "Run it with git|“--no-verify” now"},
		{"see --prefix=/usr/my-dir now", 18, "see --prefix=/usr/|my-dir now"},
		{"voilà --é-no-é", 11, "voilà|--é-no-é"},
		// The breaks that were there for a reason.
		{"see some/long/path here", 14, "see some/long/|path here"},
		{"a well-known fact", 7, "a well-|known|fact"},
		{"one two--three", 9, "one two--|three"},
		{"it is é-bcd", 9, "it is é-|bcd"},
		{"--aaaaaaaaaa", 6, "--aaaa|aaaaaa"},
	} {
		var out []string
		for _, l := range Styled(c.src, Style{}).Wrap(c.w) {
			out = append(out, l.Text())
		}
		if got := strings.Join(out, "|"); got != c.want {
			t.Errorf("%q at %d: got %q want %q", c.src, c.w, got, c.want)
		}
	}
}
