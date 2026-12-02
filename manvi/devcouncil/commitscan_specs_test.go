package devcouncil

import (
	"slices"
	"testing"
	"unicode/utf8"
)

// Every pathspec the index and HEAD listings are given must survive a Windows
// command line, which is UTF-16: a non-UTF-8 byte reaches git as U+FFFD, and
// git then looks up a name nobody has. On windows-latest the index copy of a
// tracked .env under "bad\xff\xfe/" was never read
// (TestAdvB31StreamedListingNonUTF8TrackedName). A path that cannot be spelled
// is asked for by its longest valid leading directories instead, and the
// listing's records are matched exactly afterwards.
func TestRecordSpecsSurviveAUTF16CommandLine(t *testing.T) {
	paths := []string{"a/.env", "bad\xff\xfe/.env", "sub/in\xff/.env", "dir/deeper/f\xff", "we*rd/.env"}
	got := recordSpecs(paths)
	want := []string{":(literal)a/.env", ":(literal).", ":(literal)sub", ":(literal)dir/deeper", ":(literal)we*rd/.env"}
	if !slices.Equal(got, want) {
		t.Fatalf("recordSpecs = %q, want %q", got, want)
	}
	for _, s := range got {
		if !utf8.ValidString(s) {
			t.Errorf("pathspec %q is not UTF-8, so Windows hands git a different name", s)
		}
	}
}
