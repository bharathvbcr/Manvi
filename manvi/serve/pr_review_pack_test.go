package serve

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func fileDiff(path string, body string) string {
	return fmt.Sprintf("diff --git a/%s b/%s\nindex 1..2 100644\n--- a/%s\n+++ b/%s\n@@ -1 +1 @@\n%s", path, path, path, path, body)
}

func TestSplitPRDiffNamesEachFileAndItsKind(t *testing.T) {
	diff := fileDiff("a.go", "-x\n+y\n") +
		"diff --git a/img.png b/img.png\nindex 1..2 100644\nBinary files a/img.png and b/img.png differ\n" +
		"diff --git a/old.go b/old.go\ndeleted file mode 100644\nindex 1..0\n--- a/old.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-gone\n" +
		"diff --git \"a/sp ace.go\" \"b/sp ace.go\"\nindex 1..2 100644\n--- \"a/sp ace.go\"\n+++ \"b/sp ace.go\"\n@@ -1 +1 @@\n-x\n+y\n"
	files := splitPRDiff(diff)
	got := make([]string, 0, len(files))
	for _, f := range files {
		got = append(got, fmt.Sprintf("%s:%v:%v", f.path, f.binary, f.deleted))
	}
	want := []string{"a.go:false:false", "img.png:true:false", "old.go:false:true", "sp ace.go:false:false"}
	if !slices.Equal(got, want) {
		t.Fatalf("split = %v, want %v", got, want)
	}
	if strings.Join(func() []string {
		var s []string
		for _, f := range files {
			s = append(s, f.text)
		}
		return s
	}(), "") != diff {
		t.Fatal("the sections do not add back up to the diff")
	}
}

// Files that do not fit are named, not cut mid-hunk, and files_reviewed lists
// only what was shown. The old 64 KiB byte cut listed every file as reviewed.
func TestPackPRDiffNamesWhatDidNotFit(t *testing.T) {
	small := fileDiff("small.go", "-a\n+b\n")
	big := fileDiff("big.go", strings.Repeat("+line\n", 200))
	seeded := fileDiff("seeded.go", strings.Repeat("+x\n", 20))
	budget := len(small) + len(seeded) + 10
	p := packPRDiff([][]prDiffFile{splitPRDiff(big + small + seeded)}, []string{""}, map[string]int{"seeded.go": 2}, nil, budget)
	if !slices.Equal(p.shown, []string{"seeded.go", "small.go"}) {
		t.Fatalf("shown = %v", p.shown)
	}
	if !slices.Equal(p.omissions, []PRFileOmission{{Path: "big.go", Reason: PROmitBudget}}) {
		t.Fatalf("omissions = %+v", p.omissions)
	}
	if strings.Contains(p.text, "big.go") || len(p.text) > budget {
		t.Fatalf("packed text leaked an omitted file or exceeded the budget (%d > %d)", len(p.text), budget)
	}
	if prReviewIncomplete(p.omissions) != 1 {
		t.Fatal("a file the reviewers never saw does not count against completeness")
	}
}

// DevMap's changed symbols decide order: with room for one file, the one
// holding changed symbols wins over a smaller one holding none.
func TestPackPRDiffPrefersFilesHoldingChangedSymbols(t *testing.T) {
	small := fileDiff("small.go", "-a\n+b\n")
	seeded := fileDiff("seeded.go", strings.Repeat("+x\n", 20))
	p := packPRDiff([][]prDiffFile{splitPRDiff(small + seeded)}, []string{""}, map[string]int{"seeded.go": 1}, nil, len(seeded)+1)
	if !slices.Equal(p.shown, []string{"seeded.go"}) {
		t.Fatalf("shown = %v", p.shown)
	}
}

func TestPackPRDiffTruncatesOnlyALoneOversizedFileAndSaysSo(t *testing.T) {
	big := fileDiff("big.go", strings.Repeat("+line\n", 50)) + "@@ -9 +9 @@\n" + strings.Repeat("+tail\n", 50)
	p := packPRDiff([][]prDiffFile{splitPRDiff(big)}, []string{""}, nil, nil, len(big)/2)
	if !slices.Equal(p.shown, []string{"big.go"}) || !slices.Equal(p.omissions, []PRFileOmission{{Path: "big.go", Reason: PROmitTruncated}}) {
		t.Fatalf("shown=%v omissions=%+v", p.shown, p.omissions)
	}
	if strings.Contains(p.text, "+tail") || !strings.Contains(p.text, "rest of this file not shown") {
		t.Fatalf("cut is not at a hunk boundary or unlabelled:\n%s", p.text)
	}
	if !strings.Contains(p.text, "+line") {
		t.Fatalf("the truncated file shows no code:\n%s", p.text)
	}
}

// A new file is one hunk; a one-hunk file over the budget is cut at a line,
// not reduced to its header with nothing to review.
func TestPackPRDiffCutsASingleHunkFileAtALine(t *testing.T) {
	big := fileDiff("new.go", strings.Repeat("+code\n", 400))
	p := packPRDiff([][]prDiffFile{splitPRDiff(big)}, []string{""}, nil, nil, 600)
	if !strings.Contains(p.text, "+code\n") || len(p.text) > 600 {
		t.Fatalf("len=%d text:\n%s", len(p.text), p.text)
	}
	for _, line := range strings.Split(strings.TrimSuffix(strings.SplitN(p.text, "\n...", 2)[0], "\n"), "\n") {
		if strings.HasPrefix(line, "+c") && line != "+code" {
			t.Fatalf("cut mid-line: %q", line)
		}
	}
}

// One oversized, heavily weighted file must not crowd out every other file.
func TestPackPRDiffSkipsAnOversizedFileAndPacksTheRest(t *testing.T) {
	huge := fileDiff("huge.go", strings.Repeat("+x\n", 1000))
	small := fileDiff("small.go", "-a\n+b\n")
	p := packPRDiff([][]prDiffFile{splitPRDiff(huge + small)}, []string{""}, map[string]int{"huge.go": 9}, nil, len(small)+50)
	if !slices.Equal(p.shown, []string{"small.go"}) || !slices.Equal(p.omissions, []PRFileOmission{{Path: "huge.go", Reason: PROmitBudget}}) {
		t.Fatalf("shown=%v omissions=%+v", p.shown, p.omissions)
	}
}

func TestPackPRDiffNamesBinaryDeletedAndLockfiles(t *testing.T) {
	diff := fileDiff("a.go", "-x\n+y\n") + fileDiff("go.sum", "+h1:abc\n") +
		"diff --git a/img.png b/img.png\nindex 1..2 100644\nBinary files a/img.png and b/img.png differ\n" +
		"diff --git a/old.go b/old.go\ndeleted file mode 100644\n--- a/old.go\n+++ /dev/null\n@@ -1 +0,0 @@\n-gone\n"
	p := packPRDiff([][]prDiffFile{splitPRDiff(diff)}, []string{""}, nil, nil, 1<<20)
	want := []PRFileOmission{{"go.sum", PROmitLockfile}, {"img.png", PROmitBinary}, {"old.go", PROmitDeleted}}
	if !slices.Equal(p.shown, []string{"a.go"}) || !slices.Equal(p.omissions, want) {
		t.Fatalf("shown=%v omissions=%+v", p.shown, p.omissions)
	}
	if prReviewIncomplete(p.omissions) != 0 {
		t.Fatal("named binary/lockfile/deleted files count as unreviewed code")
	}
	var b strings.Builder
	writePROmissionsSection(&b, p.omissions)
	for _, w := range []string{"img.png (binary)", "old.go (deleted)", "go.sum (lockfile)"} {
		if !strings.Contains(b.String(), w) {
			t.Fatalf("omission section lacks %q:\n%s", w, b.String())
		}
	}
}

// Where redaction changed a file, a quote is placed against what the reviewer
// was sent. Here the raw diff already holds, on line 5, the very text redaction
// writes over the secret on line 3: a reviewer quoting line 3 as it saw it
// must land on 3, not be moved to 5 because the raw copy holds the quote there.
// A file redaction did not touch is still read raw.
func TestPRFindingPlacerTrustsTheRedactedCopyOfAScrubbedFile(t *testing.T) {
	header := "diff --git a/s.go b/s.go\n--- a/s.go\n+++ b/s.go\n@@ -0,0 +1,5 @@\n"
	raw := header + "+package s\n+\n+var token = \"ghp_live_secret_value_123\"\n+\n+var token = \"[REDACTED:token]\"\n" +
		"diff --git a/t.go b/t.go\n--- a/t.go\n+++ b/t.go\n@@ -0,0 +1,1 @@\n+package t\n"
	redacted := strings.Replace(raw, "ghp_live_secret_value_123", "[REDACTED:token]", 1)
	place := newPRFindingPlacer(prDiffAnchors(raw), redacted)

	if got, ok := place.locate("s.go", 3, `var token = "[REDACTED:token]"`); !ok || got != 3 {
		t.Fatalf("a quote of the redacted line 3 placed at %d (ok=%v), want 3", got, ok)
	}
	if got, ok := place.locate("t.go", 1, "package t"); !ok || got != 1 {
		t.Fatalf("an untouched file: placed at %d (ok=%v), want 1", got, ok)
	}
	// The old placement, raw first: the raw copy moves the quote to line 5.
	if got, ok := prDiffAnchors(raw).locate("s.go", 3, `var token = "[REDACTED:token]"`); !ok || got != 5 {
		t.Fatalf("fixture no longer shows the hazard: raw placed it at %d (ok=%v)", got, ok)
	}
}

// A scrub that fails after the review says nothing about which files the
// reviewers saw redacted. The raw copy would move a quote of a redacted line
// onto another line, so no finding is placed at all.
func TestPRPlacerAfterAFailedScrubPlacesNothing(t *testing.T) {
	header := "diff --git a/s.go b/s.go\n--- a/s.go\n+++ b/s.go\n@@ -0,0 +1,5 @@\n"
	raw := header + "+package s\n+\n+var token = \"ghp_live_secret_value_123\"\n+\n+var token = \"[REDACTED:token]\"\n"
	quote := `var token = "[REDACTED:token]"`
	if got, ok := prDiffAnchors(raw).locate("s.go", 3, quote); !ok || got != 5 {
		t.Fatalf("fixture no longer shows the hazard: raw placed it at %d (ok=%v)", got, ok)
	}
	place := prPlacerAfterScrub(prDiffAnchors(raw), raw, "", errors.New("scrubber timed out"))
	if got, ok := place.locate("s.go", 3, quote); ok {
		t.Fatalf("after a failed scrub a quote was placed at %d", got)
	}
	if got, ok := prPlacerAfterScrub(prDiffAnchors(raw), raw, raw, nil).locate("s.go", 1, "package s"); !ok || got != 1 {
		t.Fatalf("an unchanged scrub: placed at %d (ok=%v), want 1", got, ok)
	}
}
