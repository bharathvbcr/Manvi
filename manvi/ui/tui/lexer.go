package tui

import (
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

// lexMode tracks multi-line lexical constructs across code block and diff lines.
type lexMode uint8

const (
	lexNormal lexMode = iota
	lexBlockComment
	lexRawBacktick
	lexTripleDouble
	lexTripleSingle
)

// lexState is a small, copyable value struct stored inside mdState so
// incremental streaming checkpoints stay O(line length) with zero heap sharing.
type lexState struct {
	mode  lexMode
	depth uint8
}

// tokenKind classifies a lexical token for restrained Theme palette mapping.
type tokenKind uint8

const (
	tokSpace tokenKind = iota
	tokIdent
	tokKeyword
	tokKey
	tokString
	tokNumber
	tokComment
	tokPunct
)

// lexToken is one contiguous byte range [start, end) of a line with its tokenKind.
type lexToken struct {
	start int
	end   int
	kind  tokenKind
}

type langSpec struct {
	keywords           map[string]bool
	caseInsensitive    bool
	slashComment       bool
	hashComment        bool
	hashAtBoundary     bool
	dashComment        bool
	blockComment       bool
	nestedBlockComment bool
	backtickRaw        bool
	backtickEscape     bool
	tripleQuotes       bool
	singleQuoteStr     bool
	charLiteral        bool
	rustLifetimes      bool
	preprocessor       bool
	rustAttr           bool
	isJSON             bool
	isYAML             bool
	isTOML             bool
	isMarkdown         bool
}

func wordSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// langSpecs is built the first time code is highlighted, so that starting the
// program does not pay for it.
var langSpecs = sync.OnceValue(buildLangSpecs)

func buildLangSpecs() map[string]*langSpec {
	return map[string]*langSpec{
		"go": {
			keywords: wordSet(
				"break", "case", "chan", "const", "continue", "default", "defer",
				"else", "fallthrough", "for", "func", "go", "goto", "if", "import",
				"interface", "map", "package", "range", "return", "select", "struct",
				"switch", "type", "var", "true", "false", "nil", "iota",
			),
			slashComment: true,
			blockComment: true,
			backtickRaw:  true,
			charLiteral:  true,
		},
		"python": {
			keywords: wordSet(
				"False", "None", "True", "and", "as", "assert", "async", "await",
				"break", "class", "continue", "def", "del", "elif", "else", "except",
				"finally", "for", "from", "global", "if", "import", "in", "is",
				"lambda", "nonlocal", "not", "or", "pass", "raise", "return", "try",
				"while", "with", "yield", "match", "case",
			),
			hashComment:    true,
			tripleQuotes:   true,
			singleQuoteStr: true,
		},
		"rust": {
			keywords: wordSet(
				"as", "async", "await", "break", "const", "continue", "crate", "dyn",
				"else", "enum", "extern", "false", "fn", "for", "if", "impl", "in",
				"let", "loop", "match", "mod", "move", "mut", "pub", "ref", "return",
				"self", "Self", "static", "struct", "super", "trait", "true", "type",
				"unsafe", "use", "where", "while",
			),
			slashComment:       true,
			blockComment:       true,
			nestedBlockComment: true,
			charLiteral:        true,
			rustLifetimes:      true,
			rustAttr:           true,
		},
		"javascript": {
			keywords: wordSet(
				"async", "await", "break", "case", "catch", "class", "const", "continue",
				"debugger", "default", "delete", "do", "else", "export", "extends",
				"false", "finally", "for", "from", "function", "if", "import", "in",
				"instanceof", "let", "new", "null", "of", "return", "static", "super",
				"switch", "this", "throw", "true", "try", "typeof", "undefined", "var",
				"void", "while", "with", "yield",
			),
			slashComment:   true,
			blockComment:   true,
			backtickRaw:    true,
			backtickEscape: true,
			singleQuoteStr: true,
		},
		"typescript": {
			keywords: wordSet(
				"abstract", "any", "as", "async", "await", "boolean", "break", "case",
				"catch", "class", "const", "continue", "debugger", "declare", "default",
				"delete", "do", "else", "enum", "export", "extends", "false", "finally",
				"for", "from", "function", "if", "implements", "import", "in", "infer",
				"instanceof", "interface", "is", "keyof", "let", "module", "namespace",
				"never", "new", "null", "number", "object", "of", "override", "private",
				"protected", "public", "readonly", "return", "satisfies", "static",
				"string", "super", "switch", "symbol", "this", "throw", "true", "try",
				"type", "typeof", "undefined", "unique", "unknown", "var", "void",
				"while", "with", "yield",
			),
			slashComment:   true,
			blockComment:   true,
			backtickRaw:    true,
			backtickEscape: true,
			singleQuoteStr: true,
		},
		"c": {
			keywords: wordSet(
				"auto", "break", "case", "char", "const", "continue", "default", "do",
				"double", "else", "enum", "extern", "float", "for", "goto", "if",
				"inline", "int", "long", "register", "restrict", "return", "short",
				"signed", "sizeof", "static", "struct", "switch", "typedef", "union",
				"unsigned", "void", "volatile", "while", "bool", "true", "false", "NULL",
			),
			slashComment: true,
			blockComment: true,
			charLiteral:  true,
			preprocessor: true,
		},
		"cpp": {
			keywords: wordSet(
				"alignas", "alignof", "auto", "bool", "break", "case", "catch", "char",
				"class", "concept", "const", "consteval", "constexpr", "constinit",
				"continue", "co_await", "co_return", "co_yield", "decltype", "default",
				"delete", "do", "double", "else", "enum", "explicit", "export", "extern",
				"false", "float", "for", "friend", "goto", "if", "inline", "int", "long",
				"mutable", "namespace", "new", "noexcept", "nullptr", "operator",
				"override", "private", "protected", "public", "requires", "return",
				"short", "signed", "sizeof", "static", "static_assert", "struct",
				"switch", "template", "this", "throw", "true", "try", "typedef",
				"typename", "union", "unsigned", "using", "virtual", "void", "volatile",
				"while",
			),
			slashComment: true,
			blockComment: true,
			charLiteral:  true,
			preprocessor: true,
		},
		"java": {
			keywords: wordSet(
				"abstract", "assert", "boolean", "break", "byte", "case", "catch",
				"char", "class", "continue", "default", "do", "double", "else", "enum",
				"extends", "false", "final", "finally", "float", "for", "if",
				"implements", "import", "instanceof", "int", "interface", "long",
				"native", "new", "null", "package", "private", "protected", "public",
				"record", "return", "sealed", "short", "static", "super", "switch",
				"synchronized", "this", "throw", "throws", "transient", "true", "try",
				"var", "void", "volatile", "while", "yield",
			),
			slashComment: true,
			blockComment: true,
			charLiteral:  true,
		},
		"bash": {
			keywords: wordSet(
				"if", "then", "else", "elif", "fi", "for", "in", "do", "done", "while",
				"until", "case", "esac", "function", "select", "return", "exit", "break",
				"continue", "export", "local", "readonly", "declare", "typeset", "unset",
				"shift", "trap", "set", "source", "true", "false",
			),
			hashComment:    true,
			hashAtBoundary: true,
			singleQuoteStr: true,
		},
		"sql": {
			keywords: wordSet(
				"select", "from", "where", "insert", "into", "values", "update", "set",
				"delete", "create", "alter", "drop", "table", "index", "view", "join",
				"inner", "left", "right", "full", "outer", "cross", "on", "as", "and",
				"or", "not", "in", "is", "null", "true", "false", "group", "by", "order",
				"having", "limit", "offset", "distinct", "union", "all", "case", "when",
				"then", "else", "end", "exists", "between", "like", "primary", "key",
				"foreign", "references", "default", "constraint", "begin", "commit",
				"rollback", "transaction", "with", "returning", "asc", "desc",
			),
			caseInsensitive: true,
			dashComment:     true,
			blockComment:    true,
			singleQuoteStr:  true,
		},
		"json": {
			keywords: wordSet("true", "false", "null"),
			isJSON:   true,
		},
		"yaml": {
			keywords:       wordSet("true", "false", "null", "yes", "no"),
			hashComment:    true,
			hashAtBoundary: true,
			singleQuoteStr: true,
			isYAML:         true,
		},
		"toml": {
			keywords:       wordSet("true", "false"),
			hashComment:    true,
			tripleQuotes:   true,
			singleQuoteStr: true,
			isTOML:         true,
		},
		"markdown": {
			isMarkdown: true,
		},
	}
}

// normalizeLang extracts the primary language identifier from a code fence info
// string and maps common aliases to canonical language names. Unknown non-empty
// tags are returned lowercased for fence header display.
func normalizeLang(info string) string {
	info = strings.TrimSpace(info)
	if info == "" {
		return ""
	}
	// Fence info strings may carry metadata after whitespace, comma, or brace
	// (e.g. "go title=main.go" or "python,linenos").
	end := strings.IndexAny(info, " \t,{")
	if end >= 0 {
		info = info[:end]
	}
	tag := strings.ToLower(strings.TrimSpace(info))
	switch tag {
	case "go", "golang":
		return "go"
	case "python", "py", "python3":
		return "python"
	case "rust", "rs":
		return "rust"
	case "javascript", "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "typescript", "ts", "tsx", "mts", "cts":
		return "typescript"
	case "c", "h":
		return "c"
	case "cpp", "c++", "cc", "cxx", "hpp", "hh", "hxx":
		return "cpp"
	case "java":
		return "java"
	case "bash", "sh", "shell", "zsh":
		return "bash"
	case "sql", "psql", "sqlite", "mysql", "postgres":
		return "sql"
	case "json", "jsonc":
		return "json"
	case "yaml", "yml":
		return "yaml"
	case "toml":
		return "toml"
	case "markdown", "md":
		return "markdown"
	case "diff", "patch":
		return "diff"
	default:
		return tag
	}
}

// langFromPath infers a canonical lexer language from a file path's extension.
func langFromPath(path string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	if ext != "" {
		if norm := normalizeLang(ext); norm != "" {
			if _, ok := langSpecs()[norm]; ok {
				return norm
			}
		}
		if ext == "pyi" {
			return "python"
		}
	}
	switch strings.ToLower(filepath.Base(path)) {
	case "makefile", "gnumakefile":
		return "bash"
	}
	return ""
}

// codeTokenStyle maps a lexical token kind onto the restrained Theme semantic
// palette. Every span sits on th.Bg so code blocks remain ground-neutral, and
// every token kind stays distinguishable across TrueColor, 256, 16, and NoColor.
func codeTokenStyle(kind tokenKind, th Theme) render.Style {
	if th.monochrome() {
		switch kind {
		case tokKeyword:
			return render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold}
		case tokKey:
			return render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Underline}
		case tokString:
			return render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Italic}
		case tokNumber:
			return render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Bold | render.Underline}
		case tokComment:
			return render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Italic | render.Dim}
		case tokPunct:
			return render.Style{Fg: th.Fg, Bg: th.Bg, Attrs: render.Dim}
		default:
			return render.Style{Fg: th.Fg, Bg: th.Bg}
		}
	}
	switch kind {
	case tokKeyword:
		return render.Style{Fg: th.Info, Bg: th.Bg, Attrs: render.Bold}
	case tokKey:
		return render.Style{Fg: th.Info, Bg: th.Bg}
	case tokString:
		s := render.Style{Fg: th.Accent, Bg: th.Bg}
		if th.reducedPalette() {
			s.Attrs |= render.Underline
		}
		return s
	case tokNumber:
		return render.Style{Fg: th.Accent, Bg: th.Bg, Attrs: render.Bold}
	case tokComment:
		return render.Style{Fg: th.FgSubtle, Bg: th.Bg, Attrs: render.Italic}
	case tokPunct:
		s := render.Style{Fg: th.FgMuted, Bg: th.Bg}
		if th.reducedPalette() {
			s.Attrs |= render.Dim
		}
		return s
	default:
		return render.Style{Fg: th.Fg, Bg: th.Bg}
	}
}

// highlightCodeLine performs a stateless lexical highlight over a single line.
func highlightCodeLine(raw string, th Theme, lang string) render.Line {
	var st lexState
	return highlightCodeLineState(raw, th, lang, &st)
}

// highlightCodeLineState highlights raw using the language rules for lang while
// advancing *st across multi-line comments, docstrings, and raw strings.
func highlightCodeLineState(raw string, th Theme, lang string, st *lexState) render.Line {
	if raw == "" {
		return nil
	}
	var cur lexState
	if st != nil {
		cur = *st
	}
	toks, next := lexLine(raw, lang, cur)
	if st != nil {
		*st = next
	}
	line := make(render.Line, 0, len(toks))
	for _, tk := range toks {
		if tk.end <= tk.start {
			continue
		}
		line = line.Append(raw[tk.start:tk.end], codeTokenStyle(tk.kind, th))
	}
	return line
}

func appendTok(toks []lexToken, start, end int, kind tokenKind) []lexToken {
	if end <= start {
		return toks
	}
	if n := len(toks); n > 0 && toks[n-1].kind == kind && toks[n-1].end == start {
		toks[n-1].end = end
		return toks
	}
	return append(toks, lexToken{start: start, end: end, kind: kind})
}

func isASCIIIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isASCIIIdentPart(b byte) bool {
	return isASCIIIdentStart(b) || (b >= '0' && b <= '9')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isHexDigit(b byte) bool {
	return isASCIIDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// lexLine tokenizes raw according to the normalized language specification and
// incoming lexState, returning contiguous non-overlapping tokens covering raw
// and the updated lexState for the next line.
func lexLine(raw string, lang string, st lexState) ([]lexToken, lexState) {
	if raw == "" {
		return nil, st
	}
	spec := langSpecs()[normalizeLang(lang)]
	if spec == nil {
		// Unknown or unlabeled fence: render safely with no cross-language
		// keyword or comment assumptions.
		return []lexToken{{start: 0, end: len(raw), kind: tokIdent}}, lexState{}
	}
	if spec.isMarkdown {
		return lexMarkdownLine(raw), lexState{}
	}

	toks := make([]lexToken, 0, 16)
	i := 0
	n := len(raw)

	// Resume multi-line construct carried from a previous line.
	if st.mode != lexNormal {
		entryMode := st.mode
		var end int
		end, st = scanContinued(raw, i, spec, st)
		tkKind := tokString
		if entryMode == lexBlockComment {
			tkKind = tokComment
		}
		toks = appendTok(toks, i, end, tkKind)
		i = end
	}

	// Leading whitespace.
	leadStart := i
	for i < n && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	if i > leadStart {
		toks = appendTok(toks, leadStart, i, tokSpace)
	}

	// Line-start constructs that only apply in normal mode at the first non-space token.
	if st.mode == lexNormal && i < n {
		// C/C++ preprocessor directives (#include, #define, #ifdef, etc.).
		if spec.preprocessor && raw[i] == '#' {
			j := i + 1
			for j < n && (raw[j] == ' ' || raw[j] == '\t') {
				j++
			}
			for j < n && isASCIIIdentPart(raw[j]) {
				j++
			}
			toks = appendTok(toks, i, j, tokKey)
			i = j
		} else if spec.isYAML {
			if kEnd, ok := scanYAMLKey(raw, i); ok {
				toks = appendTok(toks, i, kEnd, tokKey)
				i = kEnd
			}
		} else if spec.isTOML {
			if raw[i] == '[' {
				if end := scanTOMLSection(raw, i); end > i {
					toks = appendTok(toks, i, end, tokKey)
					i = end
				}
			} else if kEnd, ok := scanTOMLKey(raw, i); ok {
				toks = appendTok(toks, i, kEnd, tokKey)
				i = kEnd
			}
		}
	}

	for i < n {
		b := raw[i]

		// Whitespace runs.
		if b == ' ' || b == '\t' {
			j := i + 1
			for j < n && (raw[j] == ' ' || raw[j] == '\t') {
				j++
			}
			toks = appendTok(toks, i, j, tokSpace)
			i = j
			continue
		}

		// Block comment open: /* ... */
		if spec.blockComment && b == '/' && i+1 < n && raw[i+1] == '*' {
			st = lexState{mode: lexBlockComment, depth: 1}
			end, nextSt := scanContinued(raw, i+2, spec, st)
			toks = appendTok(toks, i, end, tokComment)
			st = nextSt
			i = end
			continue
		}

		// Line comment: //
		if spec.slashComment && b == '/' && i+1 < n && raw[i+1] == '/' {
			toks = appendTok(toks, i, n, tokComment)
			break
		}

		// Line comment: -- (SQL only)
		if spec.dashComment && b == '-' && i+1 < n && raw[i+1] == '-' {
			toks = appendTok(toks, i, n, tokComment)
			break
		}

		// Rust attribute: #[...] or #![...]
		if spec.rustAttr && b == '#' && (i+1 < n && (raw[i+1] == '[' || (raw[i+1] == '!' && i+2 < n && raw[i+2] == '['))) {
			j := i + 1
			if j < n && raw[j] == '!' {
				j++
			}
			depth := 0
			for j < n {
				if raw[j] == '[' {
					depth++
				} else if raw[j] == ']' {
					depth--
					if depth == 0 {
						j++
						break
					}
				}
				j++
			}
			toks = appendTok(toks, i, j, tokKey)
			i = j
			continue
		}

		// Line comment: # (Python, Bash, YAML, TOML)
		if spec.hashComment && b == '#' {
			if !spec.hashAtBoundary || isHashCommentBoundary(raw, i) {
				toks = appendTok(toks, i, n, tokComment)
				break
			}
		}

		// Triple-quoted strings (Python, TOML).
		if spec.tripleQuotes && (b == '"' || b == '\'') && i+2 < n && raw[i+1] == b && raw[i+2] == b {
			mode := lexTripleDouble
			if b == '\'' {
				mode = lexTripleSingle
			}
			end, nextSt := scanContinued(raw, i+3, spec, lexState{mode: mode})
			toks = appendTok(toks, i, end, tokString)
			st = nextSt
			i = end
			continue
		}

		// Raw backtick strings / template literals (Go, JS, TS).
		if spec.backtickRaw && b == '`' {
			end, nextSt := scanContinued(raw, i+1, spec, lexState{mode: lexRawBacktick})
			toks = appendTok(toks, i, end, tokString)
			st = nextSt
			i = end
			continue
		}

		// Double-quoted strings.
		if b == '"' {
			j := scanQuotedString(raw, i, '"', true)
			tkKind := tokString
			if spec.isJSON && followedByColon(raw, j) {
				tkKind = tokKey
			}
			toks = appendTok(toks, i, j, tkKind)
			i = j
			continue
		}

		// Single-quoted strings or char literals.
		if b == '\'' {
			if spec.singleQuoteStr {
				// In TOML, single-quoted literal strings do not process backslash escapes.
				escape := !spec.isTOML
				j := scanQuotedString(raw, i, '\'', escape)
				toks = appendTok(toks, i, j, tokString)
				i = j
				continue
			}
			if spec.charLiteral {
				if j, ok := scanCharLiteral(raw, i); ok {
					toks = appendTok(toks, i, j, tokString)
					i = j
					continue
				}
				if spec.rustLifetimes && i+1 < n && isASCIIIdentStart(raw[i+1]) {
					j := i + 2
					for j < n && isASCIIIdentPart(raw[j]) {
						j++
					}
					toks = appendTok(toks, i, j, tokIdent)
					i = j
					continue
				}
			}
		}

		// CLI flags in Bash (e.g. --flag or -v) should not be treated as comments or keywords.
		if b == '-' && spec.hashAtBoundary && i+1 < n && (raw[i+1] == '-' || isASCIIIdentStart(raw[i+1])) && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
			j := i + 1
			for j < n && (isASCIIIdentPart(raw[j]) || raw[j] == '-') {
				j++
			}
			toks = appendTok(toks, i, j, tokIdent)
			i = j
			continue
		}

		// Identifiers and keywords.
		if isASCIIIdentStart(b) {
			j := i + 1
			for j < n && isASCIIIdentPart(raw[j]) {
				j++
			}
			word := raw[i:j]
			lookup := word
			if spec.caseInsensitive {
				lookup = strings.ToLower(word)
			}
			if spec.keywords[lookup] {
				toks = appendTok(toks, i, j, tokKeyword)
			} else {
				toks = appendTok(toks, i, j, tokIdent)
			}
			i = j
			continue
		}

		// Numeric literals.
		if isASCIIDigit(b) {
			j := scanNumber(raw, i)
			toks = appendTok(toks, i, j, tokNumber)
			i = j
			continue
		}

		// Single UTF-8 rune of punctuation / operator / non-ASCII text.
		_, size := utf8.DecodeRuneInString(raw[i:])
		if size <= 0 {
			size = 1
		}
		if b >= 0x80 {
			toks = appendTok(toks, i, i+size, tokIdent)
		} else {
			toks = appendTok(toks, i, i+size, tokPunct)
		}
		i += size
	}

	return toks, st
}

// scanContinued advances from pos inside an active multi-line construct until
// its closing delimiter or end of line.
func scanContinued(raw string, pos int, spec *langSpec, st lexState) (int, lexState) {
	n := len(raw)
	switch st.mode {
	case lexBlockComment:
		depth := st.depth
		if depth == 0 {
			depth = 1
		}
		for i := pos; i < n; i++ {
			if spec.nestedBlockComment && raw[i] == '/' && i+1 < n && raw[i+1] == '*' {
				if depth < 255 {
					depth++
				}
				i++
				continue
			}
			if raw[i] == '*' && i+1 < n && raw[i+1] == '/' {
				depth--
				i++
				if depth == 0 {
					return i + 1, lexState{mode: lexNormal}
				}
			}
		}
		return n, lexState{mode: lexBlockComment, depth: depth}

	case lexRawBacktick:
		for i := pos; i < n; i++ {
			if spec.backtickEscape && raw[i] == '\\' && i+1 < n {
				i++
				continue
			}
			if raw[i] == '`' {
				return i + 1, lexState{mode: lexNormal}
			}
		}
		return n, lexState{mode: lexRawBacktick}

	case lexTripleDouble, lexTripleSingle:
		quote := byte('"')
		if st.mode == lexTripleSingle {
			quote = '\''
		}
		escape := !spec.isTOML || quote != '\''
		for i := pos; i < n; i++ {
			if escape && raw[i] == '\\' && i+1 < n {
				i++
				continue
			}
			if raw[i] == quote && i+2 < n && raw[i+1] == quote && raw[i+2] == quote {
				return i + 3, lexState{mode: lexNormal}
			}
		}
		return n, st
	}
	return pos, lexState{mode: lexNormal}
}

func scanQuotedString(raw string, start int, quote byte, escape bool) int {
	n := len(raw)
	j := start + 1
	for j < n {
		if escape && raw[j] == '\\' && j+1 < n {
			j += 2
			continue
		}
		if raw[j] == quote {
			return j + 1
		}
		j++
	}
	return n
}

// scanCharLiteral recognizes a single-line character literal like 'a', '\n',
// '\x7f', or '\u{1f600}' without mistaking Rust lifetimes ('a, 'static) for strings.
func scanCharLiteral(raw string, start int) (int, bool) {
	n := len(raw)
	j := start + 1
	if j >= n || raw[j] == '\'' {
		return start, false
	}
	if raw[j] == '\\' {
		j += 2
		for j < n && j-start <= 12 {
			if raw[j] == '\'' {
				return j + 1, true
			}
			if raw[j] == ' ' || raw[j] == '\t' {
				return start, false
			}
			j++
		}
		return start, false
	}
	_, size := utf8.DecodeRuneInString(raw[j:])
	if size <= 0 {
		return start, false
	}
	j += size
	if j < n && raw[j] == '\'' {
		return j + 1, true
	}
	return start, false
}

func scanNumber(raw string, start int) int {
	n := len(raw)
	j := start + 1
	if raw[start] == '0' && j < n && (raw[j] == 'x' || raw[j] == 'X' || raw[j] == 'b' || raw[j] == 'B' || raw[j] == 'o' || raw[j] == 'O') {
		j++
		for j < n && (isHexDigit(raw[j]) || raw[j] == '_') {
			j++
		}
		return j
	}
	for j < n && (isASCIIDigit(raw[j]) || raw[j] == '_') {
		j++
	}
	if j < n && raw[j] == '.' && j+1 < n && isASCIIDigit(raw[j+1]) {
		j++
		for j < n && (isASCIIDigit(raw[j]) || raw[j] == '_') {
			j++
		}
	}
	if j < n && (raw[j] == 'e' || raw[j] == 'E') {
		k := j + 1
		if k < n && (raw[k] == '+' || raw[k] == '-') {
			k++
		}
		if k < n && isASCIIDigit(raw[k]) {
			j = k + 1
			for j < n && (isASCIIDigit(raw[j]) || raw[j] == '_') {
				j++
			}
		}
	}
	// Optional numeric suffix (e.g. u64, f32, i32, UL).
	for j < n && isASCIIIdentPart(raw[j]) {
		j++
	}
	return j
}

func isHashCommentBoundary(raw string, pos int) bool {
	if pos == 0 {
		return true
	}
	switch raw[pos-1] {
	case ' ', '\t', ';', '|', '&', '(', ')':
		return true
	}
	return false
}

func followedByColon(raw string, pos int) bool {
	for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t') {
		pos++
	}
	return pos < len(raw) && raw[pos] == ':'
}

func scanYAMLKey(raw string, start int) (int, bool) {
	i := start
	n := len(raw)
	// Skip leading list dash ("- key: value").
	if i+1 < n && raw[i] == '-' && (raw[i+1] == ' ' || raw[i+1] == '\t') {
		return start, false
	}
	if i >= n || raw[i] == '#' || raw[i] == '-' || raw[i] == '"' || raw[i] == '\'' {
		return start, false
	}
	for j := i; j < n; j++ {
		if raw[j] == ':' && (j+1 == n || raw[j+1] == ' ' || raw[j+1] == '\t') {
			if j > i {
				return j, true
			}
			return start, false
		}
		if raw[j] == '#' && isHashCommentBoundary(raw, j) {
			return start, false
		}
	}
	return start, false
}

func scanTOMLSection(raw string, start int) int {
	n := len(raw)
	for j := start + 1; j < n; j++ {
		if raw[j] == ']' {
			if j+1 < n && raw[j+1] == ']' {
				return j + 2
			}
			return j + 1
		}
		if raw[j] == '#' {
			return start
		}
	}
	return start
}

func scanTOMLKey(raw string, start int) (int, bool) {
	n := len(raw)
	if start >= n || raw[start] == '#' || raw[start] == '[' {
		return start, false
	}
	for j := start; j < n; j++ {
		if raw[j] == '=' {
			end := j
			for end > start && (raw[end-1] == ' ' || raw[end-1] == '\t') {
				end--
			}
			if end > start {
				return end, true
			}
			return start, false
		}
		if raw[j] == '#' {
			return start, false
		}
	}
	return start, false
}

// lexMarkdownLine highlights Markdown code blocks without mistaking headings
// ("# Heading") for comments or prose words for programming keywords.
func lexMarkdownLine(raw string) []lexToken {
	n := len(raw)
	i := 0
	for i < n && (raw[i] == ' ' || raw[i] == '\t') {
		i++
	}
	toks := make([]lexToken, 0, 8)
	if i > 0 {
		toks = appendTok(toks, 0, i, tokSpace)
	}
	if i >= n {
		return toks
	}
	// ATX headings: # Heading .. ###### Heading
	if raw[i] == '#' {
		j := i
		for j < n && raw[j] == '#' && j-i < 6 {
			j++
		}
		if j < n && (raw[j] == ' ' || raw[j] == '\t') {
			toks = appendTok(toks, i, n, tokKeyword)
			return toks
		}
	}
	// Nested fence markers inside markdown examples.
	if strings.HasPrefix(raw[i:], "```") || strings.HasPrefix(raw[i:], "~~~") {
		toks = appendTok(toks, i, n, tokKey)
		return toks
	}
	// Inline code spans inside markdown lines; everything else stays plain text.
	for i < n {
		if raw[i] == '`' {
			j := i + 1
			for j < n && raw[j] != '`' {
				j++
			}
			if j < n {
				j++
				toks = appendTok(toks, i, j, tokString)
				i = j
				continue
			}
		}
		_, size := utf8.DecodeRuneInString(raw[i:])
		if size <= 0 {
			size = 1
		}
		toks = appendTok(toks, i, i+size, tokIdent)
		i += size
	}
	return toks
}
