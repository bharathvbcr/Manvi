package serve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
)

func callerFinding(kind, path, name string, callers ...string) mapclient.DiffCheckFinding {
	line := 4
	f := mapclient.DiffCheckFinding{Kind: kind, Path: path, Line: &line, Symbol: name, QualifiedName: path + "::" + name}
	for _, c := range callers {
		file, _, _ := strings.Cut(c, "::")
		f.BrokenCallers = append(f.BrokenCallers, mapclient.DiffCheckCaller{TargetSymbol: f.QualifiedName, CallerFile: file, CallerSymbol: c, Confidence: 1})
	}
	return f
}

// callerSource answers for files at the head; added is the lines the change
// wrote, by file, and a negative one a line it left after some it removed.
func callerSource(t *testing.T, files map[string]string, added map[string][]int) *prCallerSource {
	lines := map[string]map[int]bool{}
	for p, ns := range added {
		lines[p] = map[int]bool{}
		for _, n := range ns {
			lines[p][max(n, -n)] = n > 0
		}
	}
	return &prCallerSource{ctx: t.Context(), lines: lines, files: map[string]*prCallerFile{},
		read: func(p string) ([]byte, error) {
			text, ok := files[p]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return []byte(text), nil
		}}
}

func TestPRUntouchedCallers(t *testing.T) {
	const changed, removed = "breaking_signature_changed", "breaking_symbol_removed"
	blast := &mapclient.Blast{}
	for _, s := range []string{"a.go::A", "fixed.go::F", "other/o.go::Gone", "round.ts::round", "use.ts::u", "src/r.c::area", "star/new.py::to", "moved.ts::Moved", "a_test.go::Tested", "src/disk.rs::save", "src/disk.rs::load"} {
		file, _, _ := strings.Cut(s, "::")
		blast.Seeds = append(blast.Seeds, mapclient.BlastSeed{FilePath: file, QualifiedName: s, StartLine: 1, EndLine: 2})
	}
	for _, p := range []string{"a.go", "fixed.go", "use.ts", "top.ts", "many.ts", "still.ts", "price.ts", "star/old.py", "pkg/__init__.py", "src/lib.rs", "lib/index.ts", "shop/till/__init__.py"} {
		blast.ChangedFiles = append(blast.ChangedFiles, mapclient.BlastChangedFile{Path: p})
	}
	src := callerSource(t, map[string]string{
		"a.go":                  "package a\nfunc A() {}\nfunc shifted() {}\n",
		"shop/till/__init__.py": "def pay(n):\n    return n\n",
		"app.py":                "from shop.till import pay\n",
		"listed.ts":             "import { listed } from './lib/price'\n",
		"viabarrel.ts":          "import { listed } from './lib'\n",
		"lib/index.ts":          "export { listed } from './new'\n",
		"left.ts":               "import { round, Moved } from './price'\n",
		"back.ts":               "import { round } from './round'\nexport function use() { return round(1) }\n",
		"ns.tsx":                "import * as React from 'react'\n",
		"path.ts":               "import { split } from './round'\nexport { split }\n",
		"fromback.ts":           "import { round } from './back'\n",
		"fromns.ts":             "import { round } from './ns'\n",
		"frompath.ts":           "import { round } from './path'\n",
		"json.ts":               "import { other } from './other'\nexport const j = JSON.round(1)\n",
		"shim.js":               "module.exports = require('./lib/round')\n",
		"fromshim.js":           "const { round } = require('./shim')\n",
		"wrap.go":               "package app\nfunc Gone() int { return cfg.Gone() + 1 }\n",
		"cjs.js":                "const round = require('./price').round\n",
		"src/tests.rs":          "#[cfg(test)]\nmod tests {\n    use super::*;\n}\n",
		"src/private.rs":        "use crate::disk::save;\n",
		"src/use.rs":            "use crate::tests::save;\nuse crate::private::save as s;\n",
		"src/store.rs":          "pub use crate::disk::*;\n",
		"src/direct.rs":         "fn run() { store::load(1) }\n",
		"src/crate.rs":          "use crate::load;\n",
		"dead.go":               "package dead\n/*\nfunc Gone() {}\n*/\n",
		"left.go":               "package a\nfunc L() { Gone() }\n",
		"own.go":                "package a\nfunc Gone() {}\nfunc O() { Gone() }\n",
		"price.ts":              "export const x = 1\nexport function area(w: number, h: number) { return w * h }\n",
		"barrel.ts":             "export { round } from './round'\n",
		"use.ts":                "import { round } from './price'\nexport function u() { return round(1) }\n",
		"top.ts":                "import { round } from '@/round'\nexport function t() { return round(1) }\n",
		"many.ts":               "import {\n  other,\n  round,\n} from './round'\nexport function m() { return round(1) }\n",
		"still.ts":              "import { round, other } from '../lib/price'\nexport function s() { return round(1) }\n",
		"star/old.py":           "from .new import *\n",
		"typing.py":             "from os.path import *\n",
		"meth.py":               "from price import total\nclass C:\n    def total(self): pass\ndef cart():\n    return total(1)\n",
		"pkg/__init__.py":       "from .rounding import handed\n",
		"src/lib.rs":            "pub use disk::load;\n",
	}, map[string][]int{"top.ts": {1}, "many.ts": {3}, "still.ts": {1}, "pkg/__init__.py": {1}, "lib/index.ts": {1}, "src/lib.rs": {1}})
	for name, tc := range map[string]struct {
		in           mapclient.DiffCheckFinding
		want, edited []string
	}{
		"touched callers are set apart, one left in the same file is not": {callerFinding(changed, "a.go", "A", "fixed.go::F", "left.go::L", "fixed.go::Untouched"), []string{"left.go::L", "fixed.go::Untouched"}, []string{"fixed.go::F"}},
		"a file-level call in a touched file":                             {callerFinding(changed, "a.go", "A", "fixed.go", "left.go"), []string{"left.go"}, []string{"fixed.go"}},
		"another language":                                                {callerFinding(removed, "a.go", "Gone", "tools/x.py::main"), nil, nil},
		"a removed member":                                                {callerFinding(removed, "a.go", "Resp.ID", "left.go::L"), nil, nil},
		"one of the name in another package":                              {callerFinding(removed, "a.go", "Gone", "left.go::L"), []string{"left.go::L"}, nil},
		"only shifted in its file":                                        {callerFinding(removed, "a.go", "shifted@412", "left.go::L"), nil, nil},
		"moved within its package":                                        {callerFinding(removed, "a.go", "F", "left.go::L"), nil, nil},
		"moved to another C file":                                         {callerFinding(removed, "lib/r.c", "area", "app/m.c::main"), nil, nil},
		"the caller's file has one of its":                                {callerFinding(removed, "a.go", "Gone", "own.go::O"), nil, nil},
		"a method of the name is not one":                                 {callerFinding(removed, "price.py", "total", "meth.py::cart"), []string{"meth.py::cart"}, nil},
		"moved to the next module":                                        {callerFinding(removed, "price.ts", "round", "left.ts::l"), []string{"left.ts::l"}, nil},
		"moved to the next Rust module":                                   {callerFinding(removed, "src/shop.rs", "save", "src/job.rs::run"), []string{"src/job.rs::run"}, nil},
		"a touched caller of a removed one":                               {callerFinding(removed, "price.ts", "round", "use.ts::u"), nil, []string{"use.ts::u"}},
		"moved, the old file doing sums":                                  {callerFinding(removed, "price.ts", "Moved", "left.ts::l"), []string{"left.ts::l"}, nil},
		"passed on by the old file":                                       {callerFinding(removed, "barrel.ts", "round", "left.ts::l"), nil, nil},
		"passed on by a star":                                             {callerFinding(removed, "star/old.py", "to", "app.py::f"), nil, nil},
		"a star of something else":                                        {callerFinding(removed, "typing.py", "gone", "app.py::f"), []string{"app.py::f"}, nil},
		"passed on by the package":                                        {callerFinding(removed, "pkg/old.py", "handed", "app.py::f"), nil, nil},
		"passed on by the crate":                                          {callerFinding(removed, "src/other.rs", "load", "src/crate.rs::run"), nil, nil},
		"used by its old path all the same":                               {callerFinding(removed, "lib/store.rs", "load", "src/direct.rs::run"), []string{"src/direct.rs::run"}, nil},
		"passed on by a public star":                                      {callerFinding(removed, "src/store.rs", "save", "src/job.rs::run"), nil, nil},
		"a star for a test module":                                        {callerFinding(removed, "src/tests.rs", "save", "src/use.rs::f"), []string{"src/use.rs::f"}, nil},
		"a private use":                                                   {callerFinding(removed, "src/private.rs", "save", "src/use.rs::f"), []string{"src/use.rs::f"}, nil},
		"imported back, not exported":                                     {callerFinding(removed, "back.ts", "round", "fromback.ts::f"), []string{"fromback.ts::f"}, nil},
		"a namespace import is no star":                                   {callerFinding(removed, "ns.tsx", "round", "fromns.ts::f"), []string{"fromns.ts::f"}, nil},
		"the name is only a module's path":                                {callerFinding(removed, "path.ts", "round", "frompath.ts::f"), []string{"frompath.ts::f"}, nil},
		"passed on by a CommonJS file":                                    {callerFinding(removed, "shim.js", "round", "fromshim.js::f"), nil, nil},
		"a barrel does not help the old path":                             {callerFinding(removed, "lib/price.ts", "listed", "listed.ts::l"), []string{"listed.ts::l"}, nil},
		"the barrel's own reader is helped":                               {callerFinding(removed, "lib/price.ts", "listed", "viabarrel.ts::l"), nil, nil},
		"another object's method":                                         {callerFinding(removed, "price.ts", "round", "json.ts::j"), nil, nil},
		"a wrapper of the same name":                                      {callerFinding(removed, "cfg.go", "Gone", "wrap.go::Gone"), []string{"wrap.go::Gone"}, nil},
		"a constant that holds the old one":                               {callerFinding(removed, "price.ts", "round", "cjs.js::f"), []string{"cjs.js::f"}, nil},
		"a module made a package":                                         {callerFinding(removed, "shop/till.py", "pay", "app.py::pay_all"), nil, nil},
		"moved into a test file":                                          {callerFinding(removed, "a.go", "Tested", "left.go::L"), []string{"left.go::L"}, nil},
		"left in a comment":                                               {callerFinding(removed, "dead.go", "Gone", "left.go::L"), []string{"left.go::L"}, nil},
		"imported from its new place":                                     {callerFinding(removed, "price.ts", "round", "top.ts::t"), nil, nil},
		"imported over several lines":                                     {callerFinding(removed, "price.ts", "round", "many.ts::m"), nil, nil},
		"still imported from the old place":                               {callerFinding(removed, "lib/price.ts", "round", "still.ts::s"), []string{"still.ts::s"}, nil},
	} {
		v := prUntouchedCallers(&mapclient.DiffCheck{Findings: []mapclient.DiffCheckFinding{tc.in}, Complete: true}, blast, src)
		names := func(found []mapclient.DiffCheckFinding) (got []string) {
			for _, f := range found {
				for _, c := range f.BrokenCallers {
					got = append(got, c.CallerSymbol)
				}
				if f.Kind == removed && f.Line != nil {
					t.Errorf("%s: a removed declaration kept its line in the old file", name)
				}
			}
			return got
		}
		if got := names(v.found()); !slices.Equal(got, tc.want) {
			t.Errorf("%s: callers %q, want %q", name, got, tc.want)
		}
		if got := names(v.edited); !slices.Equal(got, tc.edited) {
			t.Errorf("%s: edited %q, want %q", name, got, tc.edited)
		}
		if v.gap != "" || v.notRun != "" {
			t.Errorf("%s: gap %q, not run %q", name, v.gap, v.notRun)
		}
	}
}

func TestPRWrittenLines(t *testing.T) {
	got := prWrittenLines("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -5,4 +5,4 @@\n x\n-old\n y\n-z\n+z2\n+z3\n w\n")["a.go"]
	if want := map[int]bool{6: false, 7: true, 8: true}; !maps.Equal(got, want) {
		t.Errorf("written = %v, want %v", got, want)
	}
}

// Nothing a pull request holds may keep the filter past its time.
func TestPRUntouchedCallersStopsWithItsTime(t *testing.T) {
	big := "package a\n" + strings.Repeat("func use() { call(1, 2, 3) }\n", 17000)
	src := callerSource(t, map[string]string{"c.go": big}, nil)
	reads := 0
	src.read = func(string) ([]byte, error) { reads++; return []byte(big), nil }
	d := &mapclient.DiffCheck{Complete: true}
	for i := range 3000 {
		d.Findings = append(d.Findings, callerFinding("breaking_symbol_removed", "a.go", fmt.Sprintf("Gone%d", i), "c.go::Big"))
	}
	start := time.Now()
	v := prUntouchedCallers(d, &mapclient.Blast{ChangedFiles: []mapclient.BlastChangedFile{{Path: "c.go"}}}, src)
	if took := time.Since(start); took > 10*time.Second || reads > 2 || len(v.found()) != 3000 {
		t.Fatalf("%s and %d reads for %d finding(s)", took, reads, len(v.found()))
	}
	ctx, cancel := context.WithCancel(t.Context())
	src = callerSource(t, nil, nil)
	src.ctx, reads = ctx, 0
	src.read = func(string) ([]byte, error) { reads++; cancel(); return nil, ctx.Err() }
	for i := range d.Findings {
		d.Findings[i] = callerFinding("breaking_symbol_removed", fmt.Sprintf("%d/a.go", i), "Gone", "c.go::Big")
	}
	if v := prUntouchedCallers(d, &mapclient.Blast{}, src); v.notRun == "" || reads > 2 {
		t.Fatalf("%d file(s) read with no time left: %+v", reads, v)
	}
}

// What DevMap cannot see is a gap, not a pass.
func TestPRUntouchedCallersNamesWhatDevMapCannotSee(t *testing.T) {
	src := callerSource(t, map[string]string{"new.go": "package a\n\nfunc A(\n\tx int,\n\ty int,\n) {\n\treturn\n}\n"}, nil)
	renamed := &mapclient.Blast{
		Seeds:        []mapclient.BlastSeed{{FilePath: "new.go", QualifiedName: "new.go::A", StartLine: 3, EndLine: 8}},
		ChangedFiles: []mapclient.BlastChangedFile{{Path: "new.go", RenamedFrom: "old.go"}},
	}
	for name, c := range map[string]struct {
		written map[int]bool
		gap     string
	}{
		"its first line":        {map[int]bool{3: true}, prCallersRenamedFile},
		"a parameter":           {map[int]bool{4: true}, prCallersRenamedFile},
		"a parameter taken out": {map[int]bool{5: false}, prCallersRenamedFile},
		"its body":              {map[int]bool{7: true}, ""},
		"all of it, so new":     {map[int]bool{3: true, 4: true, 5: true, 6: true, 7: true, 8: true}, ""},
		"nothing":               {nil, ""},
	} {
		src.lines["new.go"] = c.written
		if v := prUntouchedCallers(&mapclient.DiffCheck{Complete: true}, renamed, src); v.gap != c.gap {
			t.Errorf("a renamed file, %s changed: gap %q, want %q", name, v.gap, c.gap)
		}
	}
	full := callerFinding("breaking_symbol_removed", "a.go", "Round")
	for range prDevmapRemovedSites {
		full.BrokenCallers = append(full.BrokenCallers, mapclient.DiffCheckCaller{CallerFile: "x.py", CallerSymbol: "x.py::f"})
	}
	d := &mapclient.DiffCheck{Complete: true, Findings: []mapclient.DiffCheckFinding{full}}
	if v := prUntouchedCallers(d, &mapclient.Blast{}, src); v.gap != prCallersTruncated {
		t.Errorf("all DevMap reads were another language's: %+v", v)
	}
	// Out of time, no file can be read, and none seems to define anything.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	src.ctx = gone
	d.Findings[0] = callerFinding("breaking_symbol_removed", "a.go", "Round", "b.go::B")
	if v := prUntouchedCallers(d, &mapclient.Blast{}, src); v.notRun != prgate.DiffCheckErrUnavailable || len(v.found()) != 0 {
		t.Errorf("out of time: %+v", v)
	}
}

// Any one of its files being hard to read must not make an error of the gate.
func TestPRCallerCheckGapLeavesTheGateItsOutcome(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	doc := blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "A", 0}}}.json(t)
	outcome := func(diff string) (*prgate.Report, string) {
		dm := &fakeBlastDevmap{data: doc, diff: diff}
		mod, _ := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
		res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
		return res.PRGate, res.Summary
	}
	clean := diffCheckDoc(base, head, "")
	want, _ := outcome(clean)
	got, summary := outcome(strings.NewReplacer(`"complete":true`, `"complete":false`, `"degraded":[]`, `"degraded":[{"code":"parse_failed","reason":"x","path":"a.go"}]`).Replace(clean))
	if got.Outcome != want.Outcome || got.ErrorCode != want.ErrorCode || len(got.Degraded) != len(want.Degraded) {
		t.Errorf("gate = %s %s %+v, without the gap %s %s", got.Outcome, got.ErrorCode, got.Degraded, want.Outcome, want.ErrorCode)
	}
	for _, c := range got.Checks {
		if c.Name == prCallerCheck && (c.Status != verify.CheckStatusNotRun || c.Reason != prgate.DiffCheckDegParseFailed) {
			t.Errorf("check = %+v", c)
		}
	}
	if !strings.Contains(summary, "DevMap's check covered only part of the change") {
		t.Errorf("summary: %s", summary)
	}
}

func TestPRCallerSummaryIsBoundedAndSafe(t *testing.T) {
	v := untouched(callerFinding("breaking_symbol_removed", "a.go", "Round`\n# x", "b.go::B", "c.go::C", ".env::K", "d.go::D", "e.go::E"),
		callerFinding("breaking_signature_changed", ".env", "S", "b.go::B"))
	for range 6 {
		v.diff.Findings = append(v.diff.Findings, callerFinding("breaking_signature_changed", "a.go", "T", "b.go::B"))
	}
	got := v.summarySection()
	for _, want := range []string{"was removed; the name is still used by `b.go::B`, `c.go::C`, `d.go::D` and 1 more\n", "`a.go::T` changed; called, and not touched, by `b.go::B`", "and 2 more declaration(s)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, ".env") || strings.Contains(got, "\n# x") || (prCallerView{}).summarySection() != "" {
		t.Errorf("section: %s", got)
	}
}

// Past blast's limit on changed symbols, a caller in a changed file may have
// been updated: that is neither a finding nor a pass.
func TestPRUntouchedCallersPastTheSeedCap(t *testing.T) {
	blast := &mapclient.Blast{
		Seeds:        []mapclient.BlastSeed{{FilePath: "a.go", QualifiedName: "a.go::A"}},
		ChangedFiles: []mapclient.BlastChangedFile{{Path: "a.go"}, {Path: "b.go"}},
		Unavailable:  []mapclient.BlastUnavailable{{Kind: "seeds_capped"}},
	}
	none := callerSource(t, nil, nil)
	d := &mapclient.DiffCheck{Findings: []mapclient.DiffCheckFinding{callerFinding("breaking_signature_changed", "a.go", "A", "b.go::B")}}
	if v := prUntouchedCallers(d, blast, none); v.notRun != prCallersSeedsCapped || len(v.found()) != 0 {
		t.Fatalf("view = %+v", v)
	}
	d.Findings[0].BrokenCallers = append(d.Findings[0].BrokenCallers, mapclient.DiffCheckCaller{CallerFile: "c.go", CallerSymbol: "c.go::C", Confidence: 1})
	if v := prUntouchedCallers(d, blast, none); len(v.found()) != 1 || len(v.found()[0].BrokenCallers) != 1 {
		t.Fatalf("a caller in an unchanged file was lost: %+v", v)
	}
}

func TestPRUntouchedCallersKeepsARealGap(t *testing.T) {
	none := callerSource(t, nil, nil)
	route := mapclient.DiffCheckDegraded{Code: "route_scan_incomplete"}
	v := prUntouchedCallers(&mapclient.DiffCheck{Degraded: []mapclient.DiffCheckDegraded{{Code: "parse_failed", Path: "a.go"}, route}}, &mapclient.Blast{}, none)
	if v.gap != prgate.DiffCheckDegParseFailed || !v.routesUnread {
		t.Fatalf("a file that did not parse reads as checked: %+v", v)
	}
	v = prUntouchedCallers(&mapclient.DiffCheck{Degraded: []mapclient.DiffCheckDegraded{route}}, &mapclient.Blast{}, none)
	if v.gap != "" || !v.routesUnread {
		t.Fatalf("the route scan is not told apart from the declarations: %+v", v)
	}
	if v = prUntouchedCallers(&mapclient.DiffCheck{}, &mapclient.Blast{}, none); v.gap != prgate.DiffCheckDegIncomplete {
		t.Fatalf("an incomplete check reads as a whole one: %+v", v)
	}
	if v = prUntouchedCallers(&mapclient.DiffCheck{Cancelled: true}, &mapclient.Blast{}, none); v.notRun == "" {
		t.Fatalf("a cancelled check reads as run: %+v", v)
	}
}

const emptyDiffCheck = `{"change":"","base_sha":"BASE","head_sha":"HEAD","complete":true,"cancelled":false,"files_total":1,"files_checked":1,"files_skipped_non_source":0,"findings":[],"degraded":[]}`

func diffCheckDoc(base, head, findings string) string {
	return strings.NewReplacer("BASE", base, "HEAD", head, `"findings":[]`, `"findings":[`+findings+`]`).Replace(emptyDiffCheck)
}

func TestPRCallerCheckThatDidNotRunIsNotPassedAndNotAnError(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A() int { return 2 }\n")
	doc := blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "A", 0}}}.json(t)
	clean := diffCheckDoc(base, head, "")
	for name, c := range map[string]struct {
		dm     *fakeBlastDevmap
		skip   bool
		reason string
		clean  bool
	}{
		"old binary":  {dm: &fakeBlastDevmap{data: doc, diffErr: errors.New("devmap diff-check failed: error: unrecognized subcommand 'diff-check'")}, reason: prCallersUnsupported},
		"timed out":   {dm: &fakeBlastDevmap{data: doc, diffErr: context.DeadlineExceeded}, reason: prgate.DiffCheckErrUnavailable},
		"other range": {dm: &fakeBlastDevmap{data: doc, diff: diffCheckDoc(base, base, "")}, reason: prgate.DiffCheckErrHeadMismatch},
		"cut answer":  {dm: &fakeBlastDevmap{data: doc, diff: strings.Replace(clean, "{", `{"truncated":true,`, 1)}, reason: prCallersTruncated},
		"no devmap":   {dm: &fakeBlastDevmap{data: doc}, skip: true, reason: prCallersNoBlast},
		// The route scan is of the whole repository, so it holds no review.
		"routes unread": {dm: &fakeBlastDevmap{data: doc, diff: strings.Replace(strings.Replace(clean, `"degraded":[]`, `"degraded":[{"code":"route_scan_incomplete","reason":"x"}]`, 1), `"complete":true`, `"complete":false`, 1)},
			reason: prgate.DiffCheckDegRouteScanIncomplete, clean: true},
	} {
		t.Run(name, func(t *testing.T) {
			mod, _ := reviewModuleWith(t, func(context.Context, string) DevmapClient { return c.dm })
			res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head, DisableDevMap: c.skip})
			var got verify.CheckStatus
			for _, chk := range res.PRGate.Checks {
				if chk.Name == prCallerCheck {
					got = chk
				}
			}
			if got.Status != verify.CheckStatusNotRun || got.Reason != c.reason {
				t.Fatalf("check = %+v", got)
			}
			if res.PRGate.ErrorCode == c.reason {
				t.Fatalf("the check that did not run decided the outcome: %s %s", res.PRGate.Outcome, res.PRGate.ErrorCode)
			}
			// Only the summary reaches a pull request.
			want := "Not part of this review:\n- whether callers of changed declarations were updated: DevMap's check did not run"
			if c.clean {
				want = "whether every reader of a changed API route was updated"
			}
			if strings.Contains(res.Summary, want) == c.skip {
				t.Errorf("summary: %s", res.Summary)
			}
			decided := strings.Join(res.Verdict.DecidedBy, "\n")
			if strings.Contains(decided, prCallerCheck) == c.clean {
				t.Fatalf("decided by %q", decided)
			}
			if !c.clean && !strings.Contains(decided, "("+c.reason+")") {
				t.Fatalf("the reason is lost: %q", decided)
			}
		})
	}
}

// What an untouched caller does to a review: a person or a reviewer looks, the
// reviewers see the caller's code, and nothing blocks or is posted on the line.
func TestPRUntouchedCallerIsAdvisory(t *testing.T) {
	root, base, head := linearRepo(t, "package main\n\n// A returns two.\nfunc A(opts ...int) int { return 2 }\n")
	doc := blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"a.go", "A", 0}}}.json(t)
	dm := &fakeBlastDevmap{data: doc, diff: diffCheckDoc(base, head, `{"kind":"breaking_signature_changed","path":"a.go","line":4,"symbol":"A","qualified_name":"a.go::A","broken_callers":[{"target_symbol":"a.go::A","caller_file":"left.go","caller_symbol":"left.go::L","confidence":1}]}`)}
	mod, calls := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
	res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
	found := slices.DeleteFunc(slices.Clone(res.PRGate.Findings), func(f prgate.FindingItem) bool { return !prIsCallerFinding(f) })
	if len(found) != 1 || found[0].Blocking || res.PRGate.Mode != prGateMode {
		t.Fatalf("gate = %s %+v", res.PRGate.Mode, res.PRGate.Findings)
	}
	if res.Verdict.Recommendation != PRVerdictNeedsReview || !strings.Contains(strings.Join(res.Verdict.DecidedBy, "\n"), "a changed declaration has callers the change did not touch") {
		t.Fatalf("verdict = %+v", res.Verdict)
	}
	for _, c := range res.Comments {
		if c.Source == PRCommentSourceGate {
			t.Errorf("an unproved break is posted on the line: %+v", c)
		}
	}
	if !strings.Contains(res.Summary, "`a.go::A` changed; called, and not touched, by `left.go::L`") {
		t.Errorf("the summary does not name the caller: %s", res.Summary)
	}
	if prompt := promptOf(t, calls); !strings.Contains(prompt, "left.go::L") {
		t.Errorf("the reviewers are not told which caller:\n%s", prompt)
	}
}

func TestPRTriageEscalatesOnUntouchedCallersOnly(t *testing.T) {
	policy, perr := PRTriagePolicyForMode("")
	if perr != nil {
		t.Fatal(perr)
	}
	r := &PRTriageRouter{Policy: policy}
	reasons := func(ids ...string) string {
		gate := prgate.Report{Outcome: prgate.OutcomeSuccess}
		for _, id := range ids {
			gate.Findings = append(gate.Findings, prgate.FindingItem{ID: id})
		}
		return strings.Join(r.evaluatePreconditions(gate, PRReviewVerification{}, prDiffScope{}, nil), ",")
	}
	if !strings.Contains(reasons("devmap-diff-check-001"), "untouched_callers") || strings.Contains(reasons("dcverify-001"), "untouched_callers") {
		t.Fatalf("with one: %s; without: %s", reasons("devmap-diff-check-001"), reasons("dcverify-001"))
	}
}

func TestPRUntouchedCallersFileReadErrors(t *testing.T) {
	const removed = "breaking_symbol_removed"
	readErr := errors.New("exceeds 524288 bytes")

	t.Run("unreadable JS/TS caller file is kept, cached, and records coverage gap", func(t *testing.T) {
		reads := map[string]int{}
		src := &prCallerSource{
			ctx:   t.Context(),
			lines: map[string]map[int]bool{},
			files: map[string]*prCallerFile{},
			read: func(p string) ([]byte, error) {
				reads[p]++
				if p == "big.ts" {
					return nil, readErr
				}
				return nil, fs.ErrNotExist
			},
		}
		d := &mapclient.DiffCheck{
			Complete: true,
			Findings: []mapclient.DiffCheckFinding{callerFinding(removed, "price.ts", "round", "big.ts::use")},
		}
		v := prUntouchedCallers(d, &mapclient.Blast{}, src)
		if v.notRun != "" || v.gap != prCallersFileUnreadable {
			t.Fatalf("gap = %q, notRun = %q, want gap %q", v.gap, v.notRun, prCallersFileUnreadable)
		}
		if got := v.found(); len(got) != 1 || len(got[0].BrokenCallers) != 1 || got[0].BrokenCallers[0].CallerSymbol != "big.ts::use" {
			t.Fatalf("found = %+v, want big.ts::use kept", got)
		}
		if reads["big.ts"] != 1 {
			t.Fatalf("reads[big.ts] = %d, want 1 (cached)", reads["big.ts"])
		}
	})

	t.Run("unreadable defining file records coverage gap", func(t *testing.T) {
		src := &prCallerSource{
			ctx:   t.Context(),
			lines: map[string]map[int]bool{},
			files: map[string]*prCallerFile{},
			read: func(p string) ([]byte, error) {
				if p == "price.ts" {
					return nil, readErr
				}
				if p == "use.ts" {
					return []byte("import { round } from './price'\nexport function u() { return round(1) }\n"), nil
				}
				return nil, fs.ErrNotExist
			},
		}
		d := &mapclient.DiffCheck{
			Complete: true,
			Findings: []mapclient.DiffCheckFinding{callerFinding(removed, "price.ts", "round", "use.ts::u")},
		}
		v := prUntouchedCallers(d, &mapclient.Blast{}, src)
		if v.notRun != "" || v.gap != prCallersFileUnreadable {
			t.Fatalf("gap = %q, notRun = %q, want gap %q", v.gap, v.notRun, prCallersFileUnreadable)
		}
	})

	t.Run("unreadable renamed file records coverage gap", func(t *testing.T) {
		src := &prCallerSource{
			ctx:   t.Context(),
			lines: map[string]map[int]bool{"new.go": {3: true}},
			files: map[string]*prCallerFile{},
			read: func(p string) ([]byte, error) {
				if p == "new.go" {
					return nil, readErr
				}
				return nil, fs.ErrNotExist
			},
		}
		blast := &mapclient.Blast{
			Seeds:        []mapclient.BlastSeed{{FilePath: "new.go", QualifiedName: "new.go::A", StartLine: 3, EndLine: 8}},
			ChangedFiles: []mapclient.BlastChangedFile{{Path: "new.go", RenamedFrom: "old.go"}},
		}
		v := prUntouchedCallers(&mapclient.DiffCheck{Complete: true}, blast, src)
		if v.notRun != "" || v.gap != prCallersFileUnreadable {
			t.Fatalf("gap = %q, notRun = %q, want gap %q", v.gap, v.notRun, prCallersFileUnreadable)
		}
	})

	t.Run("deleted file returning fs.ErrNotExist records no coverage gap", func(t *testing.T) {
		src := callerSource(t, map[string]string{
			"use.ts": "import { round } from './price'\nexport function u() { return round(1) }\n",
		}, nil)
		d := &mapclient.DiffCheck{
			Complete: true,
			Findings: []mapclient.DiffCheckFinding{callerFinding(removed, "price.ts", "round", "use.ts::u")},
		}
		v := prUntouchedCallers(d, &mapclient.Blast{}, src)
		if v.notRun != "" || v.gap != "" {
			t.Fatalf("deleted file produced gap = %q, notRun = %q", v.gap, v.notRun)
		}
		if got := v.found(); len(got) != 1 || len(got[0].BrokenCallers) != 1 || got[0].BrokenCallers[0].CallerSymbol != "use.ts::u" {
			t.Fatalf("found = %+v, want use.ts::u", got)
		}
	})

	t.Run("oversized blob over maxPRHeadFileBytes keeps JS/TS caller and records gap", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		gitIn(t, root, "init", "--quiet", "--initial-branch=main")
		bigTS := "import { round } from './price'\nexport function use() { return round(1) }\n// " + strings.Repeat("x", maxPRHeadFileBytes) + "\n"
		if err := os.WriteFile(filepath.Join(root, "price.ts"), []byte("export function round(n: number) { return n }\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "big.ts"), []byte(bigTS), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, root, "add", ".")
		gitIn(t, root, "commit", "-qm", "base")
		base := gitIn(t, root, "rev-parse", "HEAD")

		if err := os.WriteFile(filepath.Join(root, "price.ts"), []byte("export const other = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, root, "commit", "-qam", "head")
		head := gitIn(t, root, "rev-parse", "HEAD")

		doc := blastFixture{root: root, since: base, head: head, complete: true, seeds: []blastSym{{"price.ts", "round", 0}}}.json(t)
		diff := diffCheckDoc(base, head, `{"kind":"breaking_symbol_removed","path":"price.ts","line":1,"symbol":"round","qualified_name":"price.ts::round","broken_callers":[{"target_symbol":"price.ts::round","caller_file":"big.ts","caller_symbol":"big.ts::use","confidence":1}]}`)
		dm := &fakeBlastDevmap{data: doc, diff: diff}
		mod, _ := reviewModuleWith(t, func(context.Context, string) DevmapClient { return dm })
		res := runReview(t, mod, PRReviewParams{CheckoutPath: root, BaseSHA: base, HeadSHA: head})
		found := slices.DeleteFunc(slices.Clone(res.PRGate.Findings), func(f prgate.FindingItem) bool { return !prIsCallerFinding(f) })
		if len(found) != 1 {
			t.Fatalf("oversized caller was dropped: findings = %+v", res.PRGate.Findings)
		}
		if !strings.Contains(res.Summary, "`price.ts::round` was removed; the name is still used by `big.ts::use`") {
			t.Errorf("summary missing oversized caller: %s", res.Summary)
		}
		if !strings.Contains(res.Summary, "DevMap's check covered only part of the change") {
			t.Errorf("summary missing coverage gap notice: %s", res.Summary)
		}
	})
}
