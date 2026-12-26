package serve

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// attrRepo commits base, then head on top of it, and returns both.
func attrRepo(t *testing.T, base, head map[string]string) (root, baseSHA, headSHA string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	commit := func(files map[string]string) string {
		t.Helper()
		for name, body := range files {
			full := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-qm", "c")
		return gitIn(t, dir, "rev-parse", "HEAD")
	}
	gitIn(t, dir, "init", "--quiet", "--initial-branch=main")
	baseSHA = commit(base)
	return dir, baseSHA, commit(head)
}

func omissionOf(oms []PRFileOmission, path string) string {
	for _, o := range oms {
		if o.Path == path {
			return o.Reason
		}
	}
	return ""
}

// Only the merge base's word counts, and never for a file a pull request can do
// harm with.
func TestPRGeneratedPathsReadsTheMergeBase(t *testing.T) {
	attrs := strings.Join([]string{
		"gen/** linguist-generated",
		"gen/kept.go -linguist-generated",
		"gen/off.go linguist-generated=false",
		"gen/odd.go linguist-generated=perhaps",
		"third/** linguist-vendored=true",
		".github/** linguist-generated",
		"go.mod linguist-generated",
		".gitattributes linguist-generated",
		"",
	}, "\n")
	root, base, _ := attrRepo(t,
		map[string]string{".gitattributes": attrs},
		map[string]string{".gitattributes": "src/** linguist-generated\ngen/** -linguist-generated\n"})
	odd := "gen/a b\n\"é.go"
	paths := []string{
		"gen/a.go", "gen/kept.go", "gen/off.go", "gen/odd.go", odd, "third/lib.js", "src/a.go",
		".github/workflows/ci.yml", "go.mod", ".gitattributes", "-gen.go",
	}
	got, err := prGeneratedPaths(context.Background(), root, base, paths)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"gen/a.go": true, odd: true, "third/lib.js": true}; !maps.Equal(got, want) {
		t.Fatalf("marked = %v, want %v", got, want)
	}

	var many []string
	for i := range 2*maxPRAttrPathsPerCall + 3 {
		many = append(many, fmt.Sprintf("gen/%d.go", i))
	}
	if got, err := prGeneratedPaths(context.Background(), root, base, many); err != nil || len(got) != len(many) {
		t.Fatalf("marked %d of %d (%v)", len(got), len(many), err)
	}
	for _, bad := range []string{"", "HEAD", strings.Repeat("0", 40)} {
		if got, err := prGeneratedPaths(context.Background(), root, bad, paths); err == nil || len(got) != 0 {
			t.Fatalf("merge base %q marked %v (%v)", bad, got, err)
		}
	}
	// git says nothing about a commit it does not have; the head's own
	// attributes must not stand in for it.
	if got, _ := prGeneratedPaths(context.Background(), root, strings.Repeat("9", 40), paths); len(got) != 0 {
		t.Fatalf("a merge base that is not there marked %v", got)
	}
}

func TestParsePRGeneratedAttrsRefusesOutputItDidNotAskFor(t *testing.T) {
	row := func(path, attr, value string) string { return path + "\x00" + attr + "\x00" + value + "\x00" }
	good := row("a", "linguist-generated", "set") + row("a", "linguist-vendored", "unspecified")
	marked := map[string]bool{}
	if err := parsePRGeneratedAttrs([]byte(good), []string{"a"}, marked); err != nil || !marked["a"] {
		t.Fatalf("marked=%v err=%v", marked, err)
	}
	for name, out := range map[string]string{
		"empty":           "",
		"cut short":       good[:len(good)-1],
		"trailing text":   good + "x",
		"another path":    strings.ReplaceAll(good, "a\x00", "b\x00"),
		"attrs reordered": row("a", "linguist-vendored", "set") + row("a", "linguist-generated", "set"),
	} {
		if err := parsePRGeneratedAttrs([]byte(out), []string{"a"}, map[string]bool{}); err == nil {
			t.Errorf("%s: accepted %q", name, out)
		}
	}
}

func TestPackPRDiffGivesGeneratedFilesWhatIsLeft(t *testing.T) {
	src := fileDiff("src.go", "-a\n+b\n")
	other := fileDiff("other.go", "-a\n+b\n+c\n")
	gen := fileDiff("gen.go", strings.Repeat("+x\n", 20))
	bigGen := fileDiff("big_gen.go", strings.Repeat("+line\n", maxPRGeneratedDiffBytes/6+1))
	marked := map[string]bool{"gen.go": true, "big_gen.go": true}
	weight := map[string]int{"gen.go": 90, "big_gen.go": 99}

	t.Run("after source, however many symbols it changes", func(t *testing.T) {
		p := packPRDiff([][]prDiffFile{splitPRDiff(gen + src)}, []string{""}, weight, marked, 1<<20)
		if strings.Index(p.text, "src.go") > strings.Index(p.text, "gen.go") || len(p.omissions) != 0 {
			t.Fatalf("omissions=%+v text:\n%s", p.omissions, p.text)
		}
	})
	t.Run("source of every section is chosen first", func(t *testing.T) {
		budget := len(src) + len(other) + len("\nrest\n")
		p := packPRDiff([][]prDiffFile{splitPRDiff(gen + src), splitPRDiff(other)}, []string{"", "rest"}, weight, marked, budget)
		if !slices.Equal(p.shown, []string{"other.go", "src.go"}) || omissionOf(p.omissions, "gen.go") != PROmitGenerated {
			t.Fatalf("shown=%v omissions=%+v", p.shown, p.omissions)
		}
	})
	t.Run("over the cap with budget to spare", func(t *testing.T) {
		p := packPRDiff([][]prDiffFile{splitPRDiff(bigGen + gen + src)}, []string{""}, weight, marked, 1<<20)
		if !slices.Equal(p.shown, []string{"gen.go", "src.go"}) || omissionOf(p.omissions, "big_gen.go") != PROmitGenerated {
			t.Fatalf("shown=%v omissions=%+v", p.shown, p.omissions)
		}
		if prReviewIncomplete(p.omissions) != 1 {
			t.Fatal("an unread generated file does not count against completeness")
		}
	})
	t.Run("nothing else changed", func(t *testing.T) {
		p := packPRDiff([][]prDiffFile{splitPRDiff(bigGen)}, []string{""}, nil, marked, 1<<20)
		if len(p.text) > maxPRGeneratedDiffBytes || !strings.Contains(p.text, "+line\n") || omissionOf(p.omissions, "big_gen.go") != PROmitTruncated {
			t.Fatalf("%d bytes shown, omissions=%+v", len(p.text), p.omissions)
		}
	})
	t.Run("source that does not fit is cut before generated files are considered", func(t *testing.T) {
		big := fileDiff("big.go", strings.Repeat("+line\n", 400))
		p := packPRDiff([][]prDiffFile{splitPRDiff(gen + big)}, []string{""}, weight, marked, 1000)
		if !slices.Contains(p.shown, "big.go") || omissionOf(p.omissions, "big.go") != PROmitTruncated || len(p.text) > 1000 {
			t.Fatalf("%d bytes, shown=%v omissions=%+v", len(p.text), p.shown, p.omissions)
		}
	})
	t.Run("no smaller repack passes over what was left out", func(t *testing.T) {
		s := prDiffScope{packSections: [][]prDiffFile{splitPRDiff(bigGen + gen + src)}, packHeadings: []string{""}, packWeights: weight, packGenerated: marked}
		for budget := 1 << 20; budget > 150; budget /= 2 {
			s = s.repacked(budget)
			if prReviewIncomplete(s.FilesOmitted) == 0 || slices.Contains(s.FilesReviewed, "big_gen.go") {
				t.Fatalf("budget %d: reviewed=%v omitted=%+v", budget, s.FilesReviewed, s.FilesOmitted)
			}
		}
	})
	t.Run("sections without a marked file pack as before", func(t *testing.T) {
		in := [][]prDiffFile{splitPRDiff(gen + src), splitPRDiff(other)}
		p := packPRDiff(in, []string{"", "rest"}, map[string]int{"gen.go": 1}, nil, 1<<20)
		if p.text != gen+src+"\nrest\n"+other {
			t.Fatalf("text:\n%s", p.text)
		}
	})
}

// The mark is on a path the base chose, and new code can be put there: past the
// cap it is unread, and a review that did not read it cannot be clean.
func TestPRReviewOfCodeUnderAGeneratedPath(t *testing.T) {
	code := func(body string) string {
		return "package main\n\n// F is filler.\nfunc F() int {\n\treturn " + body + "\n}\n"
	}
	filler := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "\n// G%d returns its own number.\nfunc G%d() int { return %d }\n", i, i, i)
		}
		return b.String()
	}
	tooBig := filler(maxPRGeneratedDiffBytes / 40)
	const marked = "g_gen.go linguist-generated\n"
	cases := []struct {
		name               string
		baseAttrs          string
		gen                string
		withSource         bool // a.go changes too
		wantReason         string
		wantRecommendation string // "" where the file's size alone decides it
	}{
		{"past the cap", marked, code("2") + tooBig, true, PROmitGenerated, PRVerdictNeedsReview},
		{"small enough to read", marked, code("2"), false, "", PRVerdictNoConcerns},
		{"not marked by the base", "", code("2") + tooBig, true, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("MANVI_VERIFY_BINARY", testsupport.DCVerify(t))
			changed := map[string]string{"g_gen.go": c.gen}
			seeds := []blastSym{{"g_gen.go", "F", 0}}
			if c.withSource {
				changed["a.go"] = "package main\n\n// A returns two.\nfunc A() int { return 2 }\n"
				seeds = append(seeds, blastSym{"a.go", "A", 0})
			}
			root, base, head := attrRepo(t,
				map[string]string{".gitattributes": c.baseAttrs, "a.go": "package main\n\n// A returns one.\nfunc A() int { return 1 }\n", "g_gen.go": code("1")},
				changed)
			dm := &fakeBlastDevmap{
				data: blastFixture{
					root: root, since: base, head: head, complete: true,
					seeds: seeds,
				}.json(t),
				byKind: map[mapclient.QueryKind]string{
					devmapext.QueryClones:   `{"groups":{"hidden":0,"items":[]},"resolution":"Available"}`,
					devmapext.QuerySuspects: `{"complete":true,"suspects":[]}`,
				},
			}
			mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
			mod.noGateRigor = false
			res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, CoveragePath: writeCover(t, "g_gen.go", "a.go")})
			if got := omissionOf(res.FilesOmitted, "g_gen.go"); got != c.wantReason {
				t.Fatalf("g_gen.go omitted as %q, want %q (%+v)", got, c.wantReason, res.FilesOmitted)
			}
			if got := strings.Contains(promptOf(t, calls), "g_gen.go (generated)"); got != (c.wantReason != "") {
				t.Fatalf("the reviewers were told of an omission: %v", got)
			}
			if c.wantRecommendation != "" && res.Verdict.Recommendation != c.wantRecommendation {
				t.Fatalf("verdict = %+v, want %s", res.Verdict, c.wantRecommendation)
			}
			unread := slices.Contains(res.Verdict.DecidedBy, "1 changed file(s) were not shown to the reviewers")
			if unread != (c.wantReason != "") {
				t.Fatalf("decided_by = %v", res.Verdict.DecidedBy)
			}
			if a := omissionOf(res.Attestation.FilesOmitted, "g_gen.go"); a != c.wantReason {
				t.Fatalf("attested omission = %q, want %q", a, c.wantReason)
			}
		})
	}
}

// The gate reads the whole range, not the packed diff, so what the reviewers
// were not shown is still checked.
func TestPRReviewReportsAStubInAnOmittedGeneratedFile(t *testing.T) {
	bin := testsupport.DCVerify(t)
	t.Setenv("MANVI_VERIFY_BINARY", bin)
	var b strings.Builder
	b.WriteString("package gen\n\n// F is not written yet.\nfunc F() int {\n\tpanic(\"not implemented\")\n}\n")
	for i := range maxPRGeneratedDiffBytes / 40 {
		fmt.Fprintf(&b, "\n// G%d returns its own number.\nfunc G%d() int { return %d }\n", i, i, i)
	}
	root, base, head := attrRepo(t,
		map[string]string{".gitattributes": "gen/** linguist-generated\n", "a.go": "package main\n\nfunc A() int { return 1 }\n"},
		map[string]string{"a.go": "package main\n\nfunc A() int { return 2 }\n", "gen/g.go": b.String()})
	if verify.RigorClient(root) == nil {
		t.Fatal("the gate found no dcverify")
	}
	mod, _ := newFakeBedrockModule(t, `{"summary":"ok","findings":[]}`, nil)
	mod.noGateRigor = false
	res, rpcErr := mod.RunPRReview(context.Background(), PRReviewParams{
		CheckoutPath: root, BaseSHA: base, HeadSHA: head, DisableDevMap: true,
		LappiMode: PRTriageModeLocalOnly, BudgetEnvelope: PRReviewBudgetEnvelope{MaxSpendNanoUSD: 1},
	})
	if rpcErr != nil {
		t.Fatalf("%+v", rpcErr)
	}
	if got := omissionOf(res.FilesOmitted, "gen/g.go"); got != PROmitGenerated {
		t.Fatalf("gen/g.go omitted as %q", got)
	}
	if !strings.Contains(res.Summary, "`gen/g.go:5`") || res.Verdict.Recommendation != PRVerdictChangesRequired {
		t.Fatalf("the stub is not reported: verdict %+v\n%s", res.Verdict, res.Summary)
	}
	for _, c := range res.Comments {
		if c.Path == "gen/g.go" {
			t.Fatalf("a comment was placed on a line the packed diff does not have: %+v", c)
		}
	}
}

func writeCover(t *testing.T, files ...string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("mode: set\n")
	for _, f := range files {
		fmt.Fprintf(&b, "%s:1.1,99999.1 1 1\n", f)
	}
	path := filepath.Join(t.TempDir(), "cover.out")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
