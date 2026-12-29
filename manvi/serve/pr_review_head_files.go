package serve

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/devcouncil/verify"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
)

// maxPRHeadFileBytes is the largest file a review shows any lines of: the whole
// of it is redacted first.
const maxPRHeadFileBytes = 512 << 10

// prHeadFiles reads files as the reviewed commit holds them, for everything in
// a review that shows code the diff does not: dependent code, the reviewers'
// tools, the second check. Nothing comes from the working tree, so no
// uncommitted edit and no symbolic link's target can answer for a file.
//
// One is shared by all reviewers of a review. It carries only the text of a
// fixed commit between them, never anything one of them said.
type prHeadFiles struct {
	root, headSHA string
	scrub         func(context.Context, string) (string, error)

	mu    sync.Mutex
	files map[string]*prHeadFile
}

type prHeadFile struct {
	mu    sync.Mutex
	done  bool
	lines []string
	err   error
}

func newPRHeadFiles(root, headSHA string, scrub func(context.Context, string) (string, error)) *prHeadFiles {
	return &prHeadFiles{root: root, headSHA: headSHA, scrub: scrub, files: map[string]*prHeadFile{}}
}

// lines is rel's redacted lines, or why none may be shown. The error names no
// path of the host's.
func (h *prHeadFiles) lines(ctx context.Context, rel string) ([]string, error) {
	h.mu.Lock()
	f := h.files[rel]
	if f == nil {
		f = &prHeadFile{}
		h.files[rel] = f
	}
	h.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done {
		return f.lines, f.err
	}
	lines, err := h.read(ctx, rel)
	if ctx.Err() != nil {
		// One reader's deadline is not the file's answer to the next.
		return nil, ctx.Err()
	}
	f.done, f.lines, f.err = true, lines, err
	return lines, err
}

func (h *prHeadFiles) read(ctx context.Context, rel string) ([]string, error) {
	if err := checkPRReviewRepoPath(rel); err != nil {
		return nil, fmt.Errorf("invalid path %q: %w", rel, err)
	}
	if policy.SecretPathSpelling(rel) {
		return nil, fmt.Errorf("refused: path %q matches secret-path policy", rel)
	}
	blob, err := readPRFileAtCommit(ctx, h.root, h.headSHA, rel, "path", maxPRHeadFileBytes)
	if err != nil {
		return nil, fmt.Errorf("%q at the reviewed head: %w", rel, err)
	}
	if bytes.IndexByte(blob, 0) >= 0 || !utf8.Valid(blob) {
		return nil, fmt.Errorf("%q is not text", rel)
	}
	// The whole file is redacted, then cut: a range can hold the middle of a
	// key whose first line, the part redaction recognises, it does not hold.
	text, err := h.scrub(ctx, string(blob))
	if err != nil {
		return nil, fmt.Errorf("%q could not be redacted", rel)
	}
	if strings.Count(text, "\n") != bytes.Count(blob, []byte("\n")) {
		return nil, fmt.Errorf("%q holds a credential that spans lines, so its text is withheld", rel)
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n"), nil
}

// writePRLines writes lines[start-1:end] numbered, each cut at lineMax, and
// returns the last line that fits limit bytes. The number ahead of each line
// keeps repository text off the start of a line, where the prompt's own
// headings are.
func writePRLines(b *strings.Builder, lines []string, start, end, lineMax, limit int) int {
	last := start - 1
	for i := start; i <= end; i++ {
		line := prNumberedLine(lines, i, lineMax)
		if len(line) > limit {
			break
		}
		b.WriteString(line)
		limit -= len(line)
		last = i
	}
	return last
}

func prNumberedLine(lines []string, n, lineMax int) string {
	text := strings.ReplaceAll(strings.TrimRight(lines[n-1], "\r"), "\r", " ")
	if len(text) > lineMax {
		text = truncateUTF8Bytes(text, lineMax) + fmt.Sprintf(" …(+%d bytes)", len(text)-lineMax)
	}
	return fmt.Sprintf("%d| %s\n", n, text)
}

// prBareName is the last part of a name as DevMap or a language spells it:
// "a.go::T.m", "pkg.F" and "T::m()" are m, F and m. It drops the byte offset
// DevMap adds to tell two symbols of one name in a file apart.
func prBareName(name string) string {
	name = strings.TrimSuffix(strings.TrimSpace(name), "()")
	if i := strings.LastIndexByte(name, '@'); i > 0 && strings.Trim(name[i+1:], "0123456789") == "" {
		name = name[:i]
	}
	if i := strings.LastIndexAny(name, ":.#) "); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// prTestCode reports that a symbol is a test or lives with the tests: a test
// file, or a Rust tests module beside the code.
func prTestCode(path, name string) bool {
	return verify.IsTestPath(path) || strings.Contains(name, "::tests::") || strings.Contains(name, "::test::") || strings.Contains(name, "::tests.")
}

func prCompareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// prCommentLine reports a line that is only a comment, by its first characters.
// A line taken for one wrongly ("#define") is only left out of an excerpt or of
// what may carry a doubt.
func prCommentLine(line string) bool {
	t := strings.TrimSpace(line)
	for _, p := range []string{"//", "/*", "*/", "<!--", `"""`, "'''", ";;"} {
		if strings.HasPrefix(t, p) {
			return true
		}
	}
	// "*out = x" and "--left" are code, and so are "#[serde(…)]" and "#define".
	for _, p := range []string{"*", "--"} {
		if rest, ok := strings.CutPrefix(t, p); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			return true
		}
	}
	return strings.HasPrefix(t, "#") && !prHashCode.get().MatchString(t)
}

// prCallLines is the lines of body, whose first is line first of its file, that
// use one of names. A line where the name is followed by "(" is a call; other
// uses count only when there is no call.
func prCallLines(body []string, first int, own string, names []string) (at []int) {
	for _, call := range []bool{true, false} {
		for i, line := range body {
			// A method that shares the changed symbol's name declares it here.
			if slices.ContainsFunc(names, func(name string) bool { return (i > 0 || name != own) && prUsesName(line, name, call) }) && !prCommentLine(line) {
				at = append(at, first+i)
			}
		}
		if len(at) > 0 {
			break
		}
	}
	return at
}

func prUsesName(line, name string, call bool) bool {
	for off := 0; name != ""; {
		i := strings.Index(line[off:], name)
		if i < 0 {
			return false
		}
		start, end := off+i, off+i+len(name)
		before, _ := utf8.DecodeLastRuneInString(line[:start])
		after, _ := utf8.DecodeRuneInString(line[end:])
		if !prIdentRune(before) && !prIdentRune(after) {
			rest := strings.TrimLeft(line[end:], " ")
			// f(…), f[T](…), f::<T>(…), f<T>(…), f!(…), T{…}
			if !call || rest != "" && strings.ContainsRune("([<!{", rune(rest[0])) || strings.HasPrefix(rest, "::") {
				return true
			}
		}
		off = end
	}
	return false
}

func prIdentRune(r rune) bool {
	return r != utf8.RuneError && (r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r))
}

// prDeclares reports that body declares name itself, a local or a parameter
// included, so its uses are not of another file's symbol. A typed parameter is
// looked for only in the header: further on, "name:" is a key of a literal.
func prDeclares(body []string, name string) bool {
	n := regexp.QuoteMeta(name)
	own := regexp.MustCompile(`\b(?:func|fn|function|def|let|const|var|val)\s+(?:mut\s+)?` + n + `\b|\b` + n + `\s*:=|\b` + n + `\s+func\b`)
	param := regexp.MustCompile(`(?:[(,]|^)\s*` + n + `\s*\??:[^:]`)
	header := true
	for _, line := range body {
		if own.MatchString(line) {
			return true
		}
		if header {
			head, _, opens := strings.Cut(line, "{")
			if param.MatchString(head) {
				return true
			}
			header = !opens && !strings.HasSuffix(strings.TrimSpace(line), ":")
		}
	}
	return false
}

// prTopLevel matches a declaration at the start of a line, where one that the
// rest of the file sees is written. An indented one is a method or a local.
var prTopLevel = lazyRegexp{expr: `(?m)^(?:(?:pub(?:\([^)]*\))?|export|default|declare|async|static|abstract|final|unsafe|const|inline|extern(?:\s+"[^"]*")?|public|internal|open|data|sealed|partial)\s+)*` +
	`(?:func|fn|function\*?|def|class|struct|enum|trait|interface|type|macro_rules!|const|let|var|val|static)\s+(?:mut\s+)?([\p{L}_$][\p{L}\p{N}_$]*)`}

// prHashCode matches a line that starts with "#" and is not a comment.
var prHashCode = lazyRegexp{expr: `^#(?:!?\[|\s*(?:define|include|pragma|undef|ifdef|ifndef|endif)\b)`}

// prBlockComment is a comment that starts its line: code left out that way
// defines nothing.
var prBlockComment = lazyRegexp{expr: `(?ms)^[ \t]*/\*.*?\*/`}

// prTopLevelNames is the names a file's text defines for the rest of the file.
func prTopLevelNames(text string) map[string]bool {
	names := map[string]bool{}
	text = prBlockComment.get().ReplaceAllString(text, "")
	for _, m := range prTopLevel.get().FindAllStringSubmatch(text, -1) {
		names[m[1]] = true
	}
	return names
}
