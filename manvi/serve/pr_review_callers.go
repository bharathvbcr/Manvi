package serve

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	mapclient "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/prgate"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/Manvi/manvi/internal/devmapext"
)

// The gate check DevMap's diff-check answers, how its findings' ids start, and
// why it can be not_run besides DevCouncil's own reasons.
const (
	prCallerCheck         = "devmap_diff_check"
	prCallerFindingPrefix = "devmap-diff-check-"

	prCallersNoBlast        = "devmap_blast_not_used"
	prCallersUnsupported    = "devmap_unsupported"
	prCallersOtherIndex     = "devmap_generation_moved"
	prCallersTruncated      = "diff_check_truncated"
	prCallersSeedsCapped    = "devmap_seeds_capped"
	prCallersRenamedFile    = "diff_check_renamed_file"
	prCallersFileUnreadable = "diff_check_file_unreadable"

	// prDevmapRemovedSites is how many uses of a removed name DevMap reads. It
	// filters them after that and does not say when there were more.
	prDevmapRemovedSites = 32

	// prCallerCheckMode keeps DevMap's findings advisory. That a caller was not
	// touched is a fact; that it no longer works is not: a new optional
	// parameter, or a removed name another symbol shares, reads the same.
	prCallerCheckMode    = "advisory"
	prCallerCheckTimeout = 30 * time.Second
)

// prCallerView is DevMap's range check of the pull request, cut to the callers
// the change did not touch. diff is nil when it did not run, and notRun
// says why.
type prCallerView struct {
	diff   *mapclient.DiffCheck
	notRun string
	// edited is the declarations whose callers the change also edited, with
	// those callers. Whether the call itself was updated is not judged: that
	// takes reading it, so the reviewers are asked to.
	edited []mapclient.DiffCheckFinding
	// gap is why the check covered only part of the change, "" when it covered
	// all of it. It is kept out of diff: the gate would make an error of its
	// whole report of it, and this check is advisory.
	gap string
	// routesUnread is set when DevMap's route scan was incomplete. The scan is
	// of the whole repository, and one whose client URLs are built at run time
	// always leaves it so: it says nothing about this change.
	routesUnread bool
}

// found is what the check left standing, nothing when it did not run.
func (v prCallerView) found() []mapclient.DiffCheckFinding {
	if v.diff == nil {
		return nil
	}
	return v.diff.Findings
}

// callerCheck starts the check and returns the function that waits for it, so
// it runs while dcverify does. It covers the whole pull request whatever part
// of it this review reads: a break an earlier push made is still there.
func (m *PRReviewModule) callerCheck(ctx context.Context, root, mergeBase, headSHA string, impact prImpactView) func() prCallerView {
	ch := make(chan prCallerView, 1)
	go func() { ch <- m.runCallerCheck(ctx, root, mergeBase, headSHA, impact) }()
	return func() prCallerView { return <-ch }
}

func (m *PRReviewModule) runCallerCheck(ctx context.Context, root, mergeBase, headSHA string, impact prImpactView) prCallerView {
	// The blast is what proved the index describes the reviewed head.
	if blast, _ := gateBlast(impact, mergeBase); blast == nil {
		return prCallerView{notRun: prCallersNoBlast}
	}
	// Without every changed symbol, a caller the pull request updated would
	// read as one it left alone.
	if t := impact.blast.Truncation; t.Cut("/seeds") || t.Cut("/changed_files") {
		return prCallerView{notRun: prCallersSeedsCapped}
	}
	client, ok := m.Deps.Devmap(ctx, root).(prReviewBlaster)
	if !ok {
		return prCallerView{notRun: prCallersUnsupported}
	}
	ctx, cancel := context.WithTimeout(ctx, prCallerCheckTimeout)
	defer cancel()
	q, err := devmapext.Validate(devmapext.Query{Kind: devmapext.QueryDiffCheck, Since: mergeBase}, devmapext.Bounds{})
	var res mapclient.AdvancedResult
	if err == nil {
		res, err = client.Extended(ctx, q)
	}
	switch {
	case err != nil && (errors.Is(err, devmapext.ErrSubcommandUnsupported) || strings.Contains(err.Error(), "unrecognized subcommand")):
		return prCallerView{notRun: prCallersUnsupported}
	case err != nil:
		return prCallerView{notRun: prgate.DiffCheckErrUnavailable}
	case prSameSnapshot(impact.index, res.Index) != "":
		return prCallerView{notRun: prCallersOtherIndex}
	}
	diff, err := mapclient.DecodeDiffCheck(res.Data)
	if err != nil {
		return prCallerView{notRun: prgate.DiffCheckErrUnavailable}
	}
	if diff.HeadSHA != headSHA || diff.BaseSHA != mergeBase {
		return prCallerView{notRun: prgate.DiffCheckErrHeadMismatch}
	}
	// An answer cut to its byte cap can drop findings and still say it is
	// complete.
	var cut struct {
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(res.Data, &cut); err != nil || cut.Truncated {
		return prCallerView{notRun: prCallersTruncated}
	}
	change, err := prReviewDiff(ctx, root, mergeBase, mergeBase, headSHA, nil)
	if err != nil {
		return prCallerView{notRun: prgate.DiffCheckErrUnavailable}
	}
	return prUntouchedCallers(diff, impact.blast, &prCallerSource{ctx: ctx, lines: prWrittenLines(string(change)), files: map[string]*prCallerFile{},
		read: func(p string) ([]byte, error) {
			return readPRFileAtCommit(ctx, root, headSHA, p, "path", maxPRHeadFileBytes)
		}})
}

// prCallerSource is what the caller check reads of the pull request: files at
// the head, and the lines it wrote. The check stops with ctx, because a file it
// could not read would look like one that defines nothing.
type prCallerSource struct {
	ctx        context.Context
	read       func(path string) ([]byte, error) // fs.ErrNotExist when the head has no such file
	lines      map[string]map[int]bool           // prWrittenLines of the change
	files      map[string]*prCallerFile
	unreadable bool
	// passed is what the change wrote of the changed files' imports and
	// exports, once asked for.
	passed []prImport
	asked  bool
}

// prCallerFile is what a file at the head declares and imports.
type prCallerFile struct {
	lines      []string
	names      map[string]bool
	imports    []prImport
	unreadable bool
}

// prImport is one import, export or use statement on one line, and whether the
// change wrote any of it.
type prImport struct {
	file, text string
	added      bool
}

func (s *prCallerSource) file(p string) *prCallerFile {
	if f := s.files[p]; f != nil {
		return f
	}
	raw, err := s.read(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		f := &prCallerFile{unreadable: true}
		s.unreadable = true
		s.files[p] = f
		return f
	}
	text := string(raw)
	f := &prCallerFile{lines: strings.Split(text, "\n"), names: prTopLevelNames(text)}
	for i := 0; i < len(f.lines); i++ {
		if !prImportWord.get().MatchString(f.lines[i]) {
			continue
		}
		// One import can go on for lines, each with a name or two.
		im, first := prImport{file: p}, i
		for depth := 0; ; i++ {
			line := f.lines[i]
			im.text += strings.TrimSpace(line) + " "
			im.added = im.added || s.lines[p][i+1]
			depth += strings.Count(line, "{") + strings.Count(line, "(") - strings.Count(line, "}") - strings.Count(line, ")")
			if depth <= 0 || i+1 == len(f.lines) || i-first == maxPRImportLines {
				break
			}
		}
		f.imports = append(f.imports, im)
	}
	s.files[p] = f
	return f
}

// maxPRImportLines is how far one import statement is followed.
const maxPRImportLines = 80

var prImportWord = lazyRegexp{expr: `^\s*(?:(?:import|from|(?:pub(?:\([^)]*\))?\s+)?use)\b|export\s*(?:type\s*)?[{*]|(?:module\.)?exports\b)|\brequire\(`}

// clause is the statement without its quoted module: the names it is about.
func (im prImport) clause() string { return prQuoted.get().ReplaceAllString(im.text, "") }

var prQuoted = lazyRegexp{expr: "\"[^\"]*\"|'[^']*'|`[^`]*`"}

// handsOn reports that the statement lets other files have name from its own.
// Importing a name back is not that, except in Python, where every name a
// module has can be imported from it. moved is whether the change put a
// declaration of name elsewhere, which is all a "*" can stand for.
func (im prImport) handsOn(name string, moved bool) bool {
	clause := im.clause()
	named := prUsesName(clause, name, false)
	switch prLanguageFamily(im.file) {
	case ".rs":
		return strings.HasPrefix(clause, "pub") && (named || moved && strings.Contains(clause, "::*"))
	case ".py":
		return named || moved && strings.Contains(clause, "import *")
	default:
		return prJSExport.get().MatchString(clause) && (named || moved && prJSExportAll.get().MatchString(clause)) || moved && strings.Contains(clause, "...require(")
	}
}

var (
	prJSExport = lazyRegexp{expr: `^(?:export\b|(?:module\.)?exports\b)`}
	// "export * as ns" gives out one name, ns.
	prJSExportAll = lazyRegexp{expr: `^export\s*(?:type\s*)?\*\s*from\b|^(?:module\.)?exports\s*=\s*require\(`}
)

// passedOn reports that a name old no longer declares can still be had there,
// or in the file that took its place: store/__init__.py for store.py.
func (s *prCallerSource) passedOn(old, name string, changed []mapclient.BlastChangedFile, moved bool) bool {
	hands := func(im prImport) bool { return im.handsOn(name, moved) }
	if slices.ContainsFunc(s.file(old).imports, hands) {
		return true
	}
	module := prModulePath(old)
	return slices.ContainsFunc(changed, func(f mapclient.BlastChangedFile) bool {
		if f.Path == old || prModulePath(f.Path) != module || prLanguageFamily(f.Path) != prLanguageFamily(old) {
			return false
		}
		now := s.file(f.Path)
		return now.names[name] || slices.ContainsFunc(now.imports, hands)
	})
}

// reached reports that a use of name in p is, for all its text says, of the
// declaration old had, and that no other file hands the name to it. DevMap
// matches a removed name by its spelling alone.
func (s *prCallerSource) reached(p, name, old string, changed []mapclient.BlastChangedFile, moved bool) bool {
	f := s.file(p)
	if f.unreadable {
		return true
	}
	named, fromOld, anyOld := false, false, false
	for _, im := range f.imports {
		old := prImportsFrom(im.text, old)
		anyOld = anyOld || old
		if prUsesName(im.clause(), name, false) {
			named, fromOld = true, fromOld || old
		}
	}
	if fromOld || !named && anyOld {
		return true
	}
	// store::save(…) with no import of either.
	module := prModuleName(old)
	if !named && prLanguageFamily(p) == ".rs" && slices.ContainsFunc(f.lines, func(line string) bool { return strings.Contains(line, module+"::"+name) }) {
		return true
	}
	if !named && prLanguageFamily(p) == "js" {
		return false // JSON.parse beside a removed parse
	}
	if !s.asked {
		s.asked = true
		for _, f := range changed {
			if s.ctx.Err() != nil || !prFileScoped(prLanguageFamily(f.Path)) {
				continue
			}
			for _, im := range s.file(f.Path).imports {
				if im.added && (prLanguageFamily(f.Path) != ".py" || path.Base(f.Path) == "__init__.py") {
					s.passed = append(s.passed, im)
				}
			}
		}
	}
	return !slices.ContainsFunc(s.passed, func(im prImport) bool {
		return prLanguageFamily(im.file) == prLanguageFamily(old) && im.handsOn(name, moved)
	})
}

// ownName reports that p declares name for itself and does not also use one of
// another module, as a wrapper of the same name does.
func (s *prCallerSource) ownName(p, name string) bool {
	f := s.file(p)
	return f.names[name] && !prUsesQualified(f.lines, name)
}

func prUsesQualified(lines []string, name string) bool {
	return slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, name) && !prCommentLine(line) && prQualified(line, name)
	})
}

// prQualified reports a use of name through a module or a value: cfg.Parse(…),
// store::save(…).
func prQualified(line, name string) bool {
	for off := 0; ; {
		i := strings.Index(line[off:], name)
		if i < 0 {
			return false
		}
		start, end := off+i, off+i+len(name)
		off = end
		after, _ := utf8.DecodeRuneInString(line[end:])
		if !prIdentRune(after) && (strings.HasSuffix(line[:start], ".") || strings.HasSuffix(line[:start], "::")) {
			return true
		}
	}
}

// importsElsewhere reports that the change made p import name from somewhere
// other than old.
func (s *prCallerSource) importsElsewhere(p, name, old string) bool {
	return slices.ContainsFunc(s.file(p).imports, func(im prImport) bool {
		return im.added && prUsesName(im.clause(), name, false) && !prImportsFrom(im.text, old)
	})
}

// prImportsFrom reports that an import statement names file as its module.
func prImportsFrom(text, file string) bool {
	stem := prModuleName(file)
	follows := []string{`"`, "'", "::", " import"}
	if path.Ext(file) == ".py" {
		follows = []string{" ", ","}
	}
	for off := 0; ; {
		i := strings.Index(text[off:], stem)
		if i < 0 || stem == "" {
			return false
		}
		start, end := off+i, off+i+len(stem)
		off = end
		if before, _ := utf8.DecodeLastRuneInString(text[:start]); prIdentRune(before) {
			continue
		}
		rest := strings.TrimPrefix(text[end:], path.Ext(file))
		for _, after := range follows {
			if strings.HasPrefix(rest, after) {
				return true
			}
		}
	}
}

// prModuleName is what an import calls a file: its name, or for the file that
// stands for a directory the directory's.
func prModuleName(file string) string {
	stem := strings.TrimSuffix(path.Base(file), path.Ext(file))
	if slices.Contains([]string{"index", "__init__", "mod", "lib"}, stem) {
		return path.Base(path.Dir(file))
	}
	return stem
}

// prModulePath is a file as an import finds it, by its folder and module name.
func prModulePath(file string) string {
	if name := prModuleName(file); name == strings.TrimSuffix(path.Base(file), path.Ext(file)) {
		return path.Join(path.Dir(file), name)
	}
	return path.Dir(file)
}

// headerWritten reports that the change wrote part of a symbol's header: its
// first line to the one that opens its body. A symbol it wrote whole is new,
// unless it is one line, which cannot be told.
func (s *prCallerSource) headerWritten(sym mapclient.BlastSeed) bool {
	written, lines := s.lines[sym.FilePath], s.file(sym.FilePath).lines
	whole := sym.EndLine > sym.StartLine
	for n := sym.StartLine; whole && n <= sym.EndLine; n++ {
		whole = written[n]
	}
	if whole {
		return false
	}
	for n := max(1, sym.StartLine); n <= min(sym.EndLine, sym.StartLine+maxPRImportLines, len(lines)); n++ {
		if _, in := written[n]; in {
			return true
		}
		if t := strings.TrimSpace(lines[n-1]); strings.Contains(t, "{") || strings.HasSuffix(t, ":") {
			break
		}
	}
	return false
}

// prWrittenLines is the lines of each new file a diff wrote: true for one it
// added, false for one it left that stands right after lines it removed.
func prWrittenLines(diff string) map[string]map[int]bool {
	out := map[string]map[int]bool{}
	for _, f := range splitPRDiff(diff) {
		written := map[int]bool{}
		next := 0
		for line := range strings.Lines(f.text) {
			switch {
			case strings.HasPrefix(line, "@@"):
				next = prHunkNewStart(line)
			case next <= 0:
			case strings.HasPrefix(line, "+"):
				written[next] = true
				next++
			case strings.HasPrefix(line, "-"):
				written[next] = false
			case strings.HasPrefix(line, " "):
				next++
			}
		}
		out[f.path] = written
	}
	return out
}

// prFileScoped reports a language whose names are imported by file, so that a
// declaration moved to the next file is gone for whoever does not follow it.
func prFileScoped(lang string) bool { return lang == "js" || lang == ".py" || lang == ".rs" }

// prUntouchedCallers cuts a diff-check to the callers the change did not touch.
// DevMap reports every caller of a changed declaration, those the same pull
// request updated included, and matches a removed declaration by bare name in
// any language. A caller the change edited is set apart in edited: whether its
// call was updated is not something its lines tell.
//
// It does not see everything. DevMap leaves out callers in the changed
// declaration's own file, a function held in a constant, a constructor, a
// removed constant, and a declaration that moved and changed at once. A removed
// method, field or C++ namespace member is not judged here.
func prUntouchedCallers(d *mapclient.DiffCheck, blast *mapclient.Blast, src *prCallerSource) prCallerView {
	if d.Cancelled {
		return prCallerView{notRun: prgate.DiffCheckErrUnavailable}
	}
	touched, changedFile := map[string]bool{}, map[string]bool{}
	// Where a removed declaration may have moved with its callers none the
	// wiser: the same package, or for C whatever file its header names.
	// A Go test file's declarations are for its package's tests alone.
	type place struct {
		lang, dir, name string
		test            bool
	}
	where := func(file, name string) place {
		lang, dir := prLanguageFamily(file), path.Dir(file)
		if lang == "c" {
			dir = ""
		}
		return place{lang, dir, name, strings.HasSuffix(file, "_test.go")}
	}
	defined := map[place]bool{}
	moved := map[string]bool{} // names a touched file defines, wherever it is
	renamed := map[string]bool{}
	for _, f := range blast.ChangedFiles {
		changedFile[f.Path] = true
		renamed[f.Path] = f.RenamedFrom != "" && f.RenamedFrom != f.Path
	}
	var v prCallerView
	for _, s := range blast.Seeds {
		touched[s.QualifiedName] = true
		if _, name, ok := strings.Cut(s.QualifiedName, "::"); ok {
			defined[where(s.FilePath, name)] = true
			moved[prLanguageFamily(s.FilePath)+":"+name] = true
		}
		// DevMap names a symbol by its file, so in a renamed one it sees a
		// declaration removed and another added, never one whose signature
		// changed.
		if renamed[s.FilePath] && src.ctx.Err() == nil && src.headerWritten(s) {
			v.gap = prCallersRenamedFile
		}
	}
	// Blast keeps so many changed symbols and no more. Past that, a caller in a
	// changed file that is not among them may have been updated all the same.
	capped := slices.ContainsFunc(blast.Unavailable, func(u mapclient.BlastUnavailable) bool { return u.Kind == "seeds_capped" })
	unknown := false

	out := *d
	out.Findings, out.Degraded, out.Complete = nil, nil, true
	for _, g := range d.Degraded {
		if g.Code == "route_scan_incomplete" || g.Code == "route_graph_unavailable" {
			v.routesUnread = true
			continue
		}
		v.gap = cmp.Or(v.gap, "diff_check_"+strings.TrimPrefix(g.Code, "diff_check_"))
	}
	if !d.Complete && len(d.Degraded) == 0 {
		v.gap = cmp.Or(v.gap, prgate.DiffCheckDegIncomplete)
	}
	for _, f := range d.Findings {
		if src.ctx.Err() != nil {
			break
		}
		if f.Route != "" { // already scoped to the changed files
			out.Findings = append(out.Findings, f)
			continue
		}
		removed := f.Kind == "breaking_symbol_removed"
		file, _, _ := strings.Cut(f.QualifiedName, "::")
		name := prBareName(f.QualifiedName)
		lang := prLanguageFamily(f.Path)
		if removed {
			// A removed field `ID` finds every unresolved `.ID` there is, so for a
			// member the match says nothing. A function that is still in its file
			// only moved (DevMap tells two of one name apart by byte offset).
			_, local, _ := strings.Cut(f.QualifiedName, "::")
			if strings.ContainsAny(local, ".:") {
				continue
			}
			if !prFileScoped(lang) {
				if defined[where(f.Path, name)] || src.file(f.Path).names[name] {
					continue
				}
			} else if src.file(file).names[name] || src.passedOn(file, name, blast.ChangedFiles, moved[lang+":"+name]) {
				continue // still there, or passed on from where it went
			}
			// Its line is in the old file; read as the new one's it would name
			// unrelated code.
			f.Line = nil
		}
		var left, edited []mapclient.DiffCheckCaller
		for _, c := range f.BrokenCallers {
			if src.ctx.Err() != nil {
				break
			}
			switch {
			case prLanguageFamily(c.CallerFile) != lang:
			case removed && (src.ownName(c.CallerFile, name) || changedFile[c.CallerFile] && src.importsElsewhere(c.CallerFile, name, file)):
			case removed && prFileScoped(lang) && !src.reached(c.CallerFile, name, file, blast.ChangedFiles, moved[lang+":"+name]):
			case touched[c.CallerSymbol], changedFile[c.CallerFile] && c.CallerSymbol == c.CallerFile:
				// A call at file level names the file as its caller.
				edited = append(edited, c)
			case capped && changedFile[c.CallerFile]:
				unknown = true
			default:
				left = append(left, c)
			}
		}
		if len(edited) > 0 {
			e := f
			e.BrokenCallers = edited
			v.edited = append(v.edited, e)
		}
		if removed && len(left) == 0 && len(f.BrokenCallers) >= prDevmapRemovedSites {
			v.gap = cmp.Or(v.gap, prCallersTruncated)
		}
		if f.BrokenCallers = left; len(left) > 0 {
			out.Findings = append(out.Findings, f)
		}
	}
	if src.ctx.Err() != nil {
		return prCallerView{notRun: prgate.DiffCheckErrUnavailable}
	}
	if unknown && len(out.Findings) == 0 {
		return prCallerView{notRun: prCallersSeedsCapped}
	}
	if src.unreadable {
		v.gap = cmp.Or(v.gap, prCallersFileUnreadable)
	}
	v.diff = &out
	return v
}

func prLanguageFamily(p string) string {
	switch ext := strings.ToLower(path.Ext(p)); ext {
	case ".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts", ".svelte", ".vue", ".astro":
		return "js"
	case ".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".m", ".mm":
		return "c"
	case ".java", ".kt", ".kts", ".scala":
		return "jvm"
	default:
		return ext
	}
}

// markCallerCheck writes a check that did not run, or not all of it, into the
// gate's report, where Evaluate, told nothing, says it was not configured. It is
// neither a pass nor the error a failed diff-check would make of the whole
// report, which would hide what the rest of the gate found.
func markCallerCheck(r *prgate.Report, v prCallerView) {
	for i := range r.Checks {
		c := &r.Checks[i]
		switch {
		case c.Name != prCallerCheck:
		case v.notRun != "":
			c.Status, c.Reason = verify.CheckStatusNotRun, v.notRun
		case c.Status != verify.CheckStatusPassed: // it found something, gap or not
		case v.gap != "":
			c.Status, c.Reason = verify.CheckStatusNotRun, v.gap
		case v.routesUnread:
			c.Status, c.Reason = verify.CheckStatusNotRun, prgate.DiffCheckDegRouteScanIncomplete
		}
	}
}

// prIsCallerFinding reports a gate finding of the caller check.
func prIsCallerFinding(f prgate.FindingItem) bool {
	return strings.HasPrefix(f.ID, prCallerFindingPrefix)
}

// Bounds on the callers the summary names.
const (
	maxPRSummaryDecls   = 5
	maxPRSummaryCallers = 3
)

// summarySection names the callers the change did not touch. The gate's
// own finding says only where the declaration is, and a review that asks no
// model shows them nowhere else.
func (v prCallerView) summarySection() string {
	var b strings.Builder
	found := v.found()
	quote := func(s string) string { return "`" + prGateText(s, 160) + "`" }
	shown := 0
	for _, f := range found {
		if policy.SecretPathSpelling(f.Path) || policy.SecretPathSpelling(f.QualifiedName) {
			continue
		}
		if shown++; shown > maxPRSummaryDecls {
			continue
		}
		if f.Route != "" {
			fmt.Fprintf(&b, "- %s no longer returns: %s\n", quote(f.Verb+" "+f.Route), quote(strings.Join(capStrings(f.MissingInHandler, maxPRSummaryCallers), ", ")))
			continue
		}
		var names []string
		more := 0
		for _, c := range f.BrokenCallers {
			switch {
			case policy.SecretPathSpelling(c.CallerFile) || policy.SecretPathSpelling(c.CallerSymbol):
			case len(names) == maxPRSummaryCallers:
				more++
			default:
				names = append(names, quote(c.CallerSymbol))
			}
		}
		if len(names) == 0 {
			continue
		}
		what := " changed; called, and not touched, by "
		if f.Kind == "breaking_symbol_removed" {
			what = " was removed; the name is still used by "
		}
		b.WriteString("- " + quote(f.QualifiedName) + what + strings.Join(names, ", "))
		if more > 0 {
			fmt.Fprintf(&b, " and %d more", more)
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return ""
	}
	if n := shown - maxPRSummaryDecls; n > 0 {
		fmt.Fprintf(&b, "- and %d more declaration(s)\n", n)
	}
	return "\n\nUses this change did not touch, and worth a check:\n" + strings.TrimSuffix(b.String(), "\n")
}
