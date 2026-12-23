package tui

import (
	"reflect"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
)

func findLexToken(toks []lexToken, raw, text string) (tokenKind, bool) {
	for _, tk := range toks {
		if raw[tk.start:tk.end] == text {
			return tk.kind, true
		}
	}
	return 0, false
}

func TestLexerLanguageRulesAndNoFalsePositives(t *testing.T) {
	cases := []struct {
		lang string
		line string
		want map[string]tokenKind
	}{
		{
			lang: "go",
			line: `func add(a int) int { return a + 42 } // sum`,
			want: map[string]tokenKind{
				"func":   tokKeyword,
				"return": tokKeyword,
				"add":    tokIdent,
				"42":     tokNumber,
				"// sum": tokComment,
			},
		},
		{
			lang: "python",
			line: `def fetch(url): return "ok", 3.14 # note`,
			want: map[string]tokenKind{
				"def":    tokKeyword,
				"return": tokKeyword,
				"fetch":  tokIdent,
				`"ok"`:   tokString,
				"3.14":   tokNumber,
				"# note": tokComment,
			},
		},
		{
			lang: "rust",
			line: `pub fn get<'a>(s: &'a str) -> usize { 0xff }`,
			want: map[string]tokenKind{
				"pub":  tokKeyword,
				"fn":   tokKeyword,
				"'a":   tokIdent,
				"0xff": tokNumber,
			},
		},
		{
			lang: "typescript",
			line: `export interface Config { readonly count: number; } // cfg`,
			want: map[string]tokenKind{
				"export":    tokKeyword,
				"interface": tokKeyword,
				"readonly":  tokKeyword,
				"number":    tokKeyword,
				"Config":    tokIdent,
				"// cfg":    tokComment,
			},
		},
		{
			lang: "javascript",
			line: "const msg = `hello`; // js",
			want: map[string]tokenKind{
				"const":   tokKeyword,
				"`hello`": tokString,
				"// js":   tokComment,
			},
		},
		{
			lang: "c",
			line: `#include <stdio.h>`,
			want: map[string]tokenKind{
				"#include": tokKey,
				"stdio":    tokIdent,
			},
		},
		{
			lang: "cpp",
			line: `constexpr int x = 7; /* c++ */`,
			want: map[string]tokenKind{
				"constexpr": tokKeyword,
				"int":       tokKeyword,
				"7":         tokNumber,
				"/* c++ */": tokComment,
			},
		},
		{
			lang: "java",
			line: `public final class App { return null; }`,
			want: map[string]tokenKind{
				"public": tokKeyword,
				"final":  tokKeyword,
				"class":  tokKeyword,
				"null":   tokKeyword,
				"App":    tokIdent,
			},
		},
		{
			lang: "bash",
			line: `if git commit --amend -m "fix"; then echo ok; fi # done`,
			want: map[string]tokenKind{
				"if":      tokKeyword,
				"then":    tokKeyword,
				"fi":      tokKeyword,
				"--amend": tokIdent,
				`"fix"`:   tokString,
				"# done":  tokComment,
			},
		},
		{
			lang: "sql",
			line: `select id from users where active = true -- filter`,
			want: map[string]tokenKind{
				"select":    tokKeyword,
				"from":      tokKeyword,
				"where":     tokKeyword,
				"true":      tokKeyword,
				"users":     tokIdent,
				"-- filter": tokComment,
			},
		},
		{
			lang: "json",
			line: `{"func": "select", "count": 12, "ok": true}`,
			want: map[string]tokenKind{
				`"func"`:   tokKey,
				`"select"`: tokString,
				`"count"`:  tokKey,
				"12":       tokNumber,
				"true":     tokKeyword,
			},
		},
		{
			lang: "yaml",
			line: `select: func_name # yaml comment`,
			want: map[string]tokenKind{
				"select":         tokKey,
				"func_name":      tokIdent,
				"# yaml comment": tokComment,
			},
		},
		{
			lang: "toml",
			line: `package = "manvi" # toml`,
			want: map[string]tokenKind{
				"package": tokKey,
				`"manvi"`: tokString,
				"# toml":  tokComment,
			},
		},
		{
			lang: "markdown",
			line: `# Heading with func and select`,
			want: map[string]tokenKind{
				"# Heading with func and select": tokKeyword,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			toks, _ := lexLine(tc.line, tc.lang, lexState{})
			for text, wantKind := range tc.want {
				got, ok := findLexToken(toks, tc.line, text)
				if !ok {
					t.Errorf("lang=%s line=%q: token %q not found in %+v", tc.lang, tc.line, text, toks)
					continue
				}
				if got != wantKind {
					t.Errorf("lang=%s token %q: got kind %d, want %d", tc.lang, text, got, wantKind)
				}
			}
		})
	}
}

func TestLexerNoUnconditionalCommentPrefixMisclassification(t *testing.T) {
	cases := []struct {
		name string
		lang string
		line string
	}{
		{"c_include", "c", "#include <stdlib.h>"},
		{"cpp_define", "cpp", "#define FOO 1"},
		{"rust_derive", "rust", "#[derive(Debug, Clone)]"},
		{"rust_inner_attr", "rust", "#![allow(dead_code)]"},
		{"markdown_heading", "markdown", "# Section Title"},
		{"bash_long_flag", "bash", "  --verbose --output=out.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			toks, _ := lexLine(tc.line, tc.lang, lexState{})
			for _, tk := range toks {
				if tk.kind == tokComment {
					t.Fatalf("%s (%s): %q was wrongly lexed as comment", tc.name, tc.lang, tc.line[tk.start:tk.end])
				}
			}
		})
	}
}

func TestLexerStatefulMultilineAndStreamingParity(t *testing.T) {
	t.Run("block_comment_across_lines", func(t *testing.T) {
		var st lexState
		lines := []string{
			"x := 1 /* start",
			"still comment func return",
			"end */ y := 2",
		}
		toks0, st := lexLine(lines[0], "go", st)
		if st.mode != lexBlockComment {
			t.Fatalf("after line 0, mode = %d, want lexBlockComment", st.mode)
		}
		if k, ok := findLexToken(toks0, lines[0], "/* start"); !ok || k != tokComment {
			t.Fatalf("line 0 comment token = (%v, %v), want tokComment", k, ok)
		}
		toks1, st := lexLine(lines[1], "go", st)
		if st.mode != lexBlockComment {
			t.Fatalf("after line 1, mode = %d, want lexBlockComment", st.mode)
		}
		if len(toks1) != 1 || toks1[0].kind != tokComment {
			t.Fatalf("line 1 should be a single comment token, got %+v", toks1)
		}
		toks2, st := lexLine(lines[2], "go", st)
		if st.mode != lexNormal {
			t.Fatalf("after line 2, mode = %d, want lexNormal", st.mode)
		}
		if k, ok := findLexToken(toks2, lines[2], "end */"); !ok || k != tokComment {
			t.Fatalf("line 2 closing comment = (%v, %v), want tokComment", k, ok)
		}
		if k, ok := findLexToken(toks2, lines[2], "2"); !ok || k != tokNumber {
			t.Fatalf("line 2 trailing number = (%v, %v), want tokNumber", k, ok)
		}
	})

	t.Run("python_triple_quoted_docstring", func(t *testing.T) {
		var st lexState
		lines := []string{
			`"""Start docstring`,
			`def not_a_keyword():`,
			`end"""`,
			`def real_func():`,
		}
		for idx, raw := range lines[:3] {
			toks, next := lexLine(raw, "python", st)
			st = next
			if len(toks) != 1 || toks[0].kind != tokString {
				t.Fatalf("line %d %q: expected single tokString, got %+v", idx, raw, toks)
			}
		}
		if st.mode != lexNormal {
			t.Fatalf("after closing docstring, mode = %d, want lexNormal", st.mode)
		}
		toks3, _ := lexLine(lines[3], "python", st)
		if k, ok := findLexToken(toks3, lines[3], "def"); !ok || k != tokKeyword {
			t.Fatalf("line 3 def token = (%v, %v), want tokKeyword", k, ok)
		}
	})

	t.Run("go_raw_backtick_string", func(t *testing.T) {
		var st lexState
		lines := []string{
			"s := `line one",
			"func notKeyword()",
			"line three`",
			"return s",
		}
		_, st = lexLine(lines[0], "go", st)
		if st.mode != lexRawBacktick {
			t.Fatalf("after line 0, mode = %d, want lexRawBacktick", st.mode)
		}
		toks1, st := lexLine(lines[1], "go", st)
		if len(toks1) != 1 || toks1[0].kind != tokString {
			t.Fatalf("line 1 inside raw string should be tokString, got %+v", toks1)
		}
		_, st = lexLine(lines[2], "go", st)
		if st.mode != lexNormal {
			t.Fatalf("after closing backtick, mode = %d, want lexNormal", st.mode)
		}
		toks3, _ := lexLine(lines[3], "go", st)
		if k, ok := findLexToken(toks3, lines[3], "return"); !ok || k != tokKeyword {
			t.Fatalf("line 3 return token = (%v, %v), want tokKeyword", k, ok)
		}
	})

	t.Run("fence_close_resets_lexer_state", func(t *testing.T) {
		th := unicodeDark()
		src := "```go\n/* unclosed block comment\n```\n```go\nfunc ok() {}\n```"
		rows := renderMarkdown(src, th, 60, false)
		foundFunc := false
		for _, r := range rows {
			for _, sp := range r {
				if sp.Text == "func" && sp.Style.Fg == th.Info && sp.Style.Has(render.Bold) {
					foundFunc = true
				}
			}
		}
		if !foundFunc {
			t.Fatalf("unclosed block comment leaked across fences:\n%s", lineText(rows))
		}
	})

	t.Run("streamed_multiline_parity", func(t *testing.T) {
		src := strings.Join([]string{
			"Intro text.",
			"```go",
			"/* multi-line",
			"   comment */",
			"s := `raw",
			"func still_raw()",
			"done`",
			"func after() int { return 7 }",
			"```",
			"```py",
			`"""docstring`,
			`def inside():`,
			`"""`,
			`def outside(): return 1`,
			"```",
		}, "\n")
		for _, th := range []Theme{unicodeDark(), NoColorTheme()} {
			for _, step := range []int{1, 3, 7} {
				e := &Entry{Event: ui.Event{Kind: ui.KindText}}
				for pos := 0; pos < len(src); {
					n := min(step, len(src)-pos)
					e.Body.WriteString(src[pos : pos+n])
					pos += n
					e.Invalidate()
					got := e.Lines(th, 64)
					want := wholeLines(e, th, 64)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("theme=%s step=%d byte=%d: streamed rows differ from whole render\n got:\n%s\nwant:\n%s",
							th.Name, step, pos, lineText(got), lineText(want))
					}
				}
			}
		}
	})
}

func TestFenceHeaderAlignmentAndMinimalUnlabeledChrome(t *testing.T) {
	th := unicodeDark()
	labeled := renderMarkdown("```py title=app.py\nx = 1\n```", th, 40, false)
	if len(labeled) != 2 {
		t.Fatalf("labeled fence rows = %d, want 2", len(labeled))
	}
	if got := strings.TrimSpace(labeled[0].Text()); got != "┌ python" {
		t.Fatalf("labeled fence header = %q, want %q", got, "┌ python")
	}
	for _, sp := range labeled[0] {
		if sp.Style.Bg != th.Bg {
			t.Fatalf("fence header span %q has Bg=%v, want th.Bg", sp.Text, sp.Style.Bg)
		}
	}

	unlabeled := renderMarkdown("```\nx = 1\n```", th, 40, false)
	if len(unlabeled) != 1 {
		t.Fatalf("unlabeled fence rows = %d, want 1", len(unlabeled))
	}
	if got := strings.TrimSpace(unlabeled[0].Text()); got != "│ x = 1" {
		t.Fatalf("unlabeled fence row = %q, want %q", got, "│ x = 1")
	}

	ascii := Dark()
	ascii.Unicode = false
	asciiRows := renderMarkdown("```ts\nconst x = 1\n```", ascii, 40, false)
	if len(asciiRows) != 2 || strings.TrimSpace(asciiRows[0].Text()) != "+ typescript" {
		t.Fatalf("ASCII labeled fence header = %q, want %q", strings.TrimSpace(asciiRows[0].Text()), "+ typescript")
	}
}

func TestTokenStylesStayDistinguishableAcrossProfiles(t *testing.T) {
	kinds := []struct {
		name string
		kind tokenKind
	}{
		{"ident", tokIdent},
		{"punct", tokPunct},
		{"comment", tokComment},
		{"keyword", tokKeyword},
		{"key", tokKey},
		{"string", tokString},
		{"number", tokNumber},
	}
	profiles := []struct {
		name string
		p    render.Profile
	}{
		{"truecolor", render.TrueColor},
		{"256", render.ANSI256},
		{"16", render.ANSI16},
		{"none", render.NoColor},
	}
	for _, theme := range []string{"dark", "light", "plain"} {
		for _, prof := range profiles {
			t.Run(theme+"/"+prof.name, func(t *testing.T) {
				t.Setenv("MANVI_TUI_THEME", theme)
				th := PickTheme(prof.p, true)
				seen := make(map[string]string, len(kinds))
				for _, k := range kinds {
					seq := styleSequence(t, codeTokenStyle(k.kind, th), prof.p)
					if prior, clash := seen[seq]; clash {
						t.Fatalf("%s and %s collide as %q under %s/%s", prior, k.name, seq, theme, prof.name)
					}
					seen[seq] = k.name
				}
			})
		}
	}
}

func TestIntralineDiffComputationAndFallbacks(t *testing.T) {
	t.Run("highlights_exact_changed_tokens", func(t *testing.T) {
		oldLine := `func greet(name string) { return fmt.Sprintf("hi %s", name) }`
		newLine := `func greet(user string) { return fmt.Sprintf("hello %s", user) }`
		oldSpans, newSpans := computeIntralineSpans(oldLine, newLine)
		if len(oldSpans) == 0 || len(newSpans) == 0 {
			t.Fatalf("expected non-empty intraline spans, got old=%v new=%v", oldSpans, newSpans)
		}
		var oldParts, newParts []string
		for _, sp := range oldSpans {
			oldParts = append(oldParts, oldLine[sp.start:sp.end])
		}
		for _, sp := range newSpans {
			newParts = append(newParts, newLine[sp.start:sp.end])
		}
		wantOld := []string{"name", "hi", "name"}
		wantNew := []string{"user", "hello", "user"}
		if !reflect.DeepEqual(oldParts, wantOld) || !reflect.DeepEqual(newParts, wantNew) {
			t.Fatalf("intraline spans = old:%q new:%q, want old:%q new:%q", oldParts, newParts, wantOld, wantNew)
		}
	})

	t.Run("falls_back_on_long_lines", func(t *testing.T) {
		prefix := strings.Repeat("a", maxIntralineBytes+10)
		oldSpans, newSpans := computeIntralineSpans(prefix+"1", prefix+"2")
		if oldSpans != nil || newSpans != nil {
			t.Fatalf("expected nil fallback for long lines, got old=%v new=%v", oldSpans, newSpans)
		}
	})

	t.Run("falls_back_on_low_similarity", func(t *testing.T) {
		oldSpans, newSpans := computeIntralineSpans("alphaBetaGammaDelta()", "oneTwoThreeFourFiveSixSeven(99)")
		if oldSpans != nil || newSpans != nil {
			t.Fatalf("expected nil fallback for low similarity pair, got old=%v new=%v", oldSpans, newSpans)
		}
	})
}

func TestDiffSyntaxHighlightingAndIntralineEmphasis(t *testing.T) {
	th := unicodeDark()
	ed := fileEdit{
		Path:    "pkg/service.go",
		Tool:    "patch_file",
		Added:   1,
		Removed: 1,
		Before:  "/* header\nstill comment */\nfunc run(timeout int) int { return timeout }\n",
		After:   "/* header\nstill comment */\nfunc run(deadline int) int { return deadline }\n",
	}

	hasSpan := func(lines []render.Line, text string, pred func(render.Style) bool) bool {
		for _, l := range lines {
			for _, sp := range l {
				if strings.Contains(sp.Text, text) && pred(sp.Style) {
					return true
				}
			}
		}
		return false
	}

	for _, tc := range []struct {
		name  string
		width int
	}{
		{"unified", 72},
		{"side_by_side", 130},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := renderEditDiff(ed, th, tc.width, 0)
			if !hasSpan(lines, "still comment */", func(s render.Style) bool {
				return s.Fg == th.FgSubtle && s.Has(render.Italic)
			}) {
				t.Fatalf("%s: multi-line block comment did not stay styled across lines", tc.name)
			}
			if !hasSpan(lines, "func", func(s render.Style) bool {
				return s.Fg == th.Info && s.Has(render.Bold)
			}) {
				t.Fatalf("%s: Go keyword 'func' was not syntax-highlighted", tc.name)
			}
			if !hasSpan(lines, "timeout", func(s render.Style) bool {
				return s.Fg == th.Danger && s.Has(render.Bold|render.Underline) && s.Bg == th.BgOverlay
			}) {
				t.Fatalf("%s: removed intraline token 'timeout' lacks emphasis", tc.name)
			}
			if !hasSpan(lines, "deadline", func(s render.Style) bool {
				return s.Fg == th.Success && s.Has(render.Bold|render.Underline) && s.Bg == th.BgOverlay
			}) {
				t.Fatalf("%s: added intraline token 'deadline' lacks emphasis", tc.name)
			}
		})
	}

	t.Run("emphasis_persists_across_wrapped_continuation_rows", func(t *testing.T) {
		edWrap := fileEdit{
			Path:    "pkg/wrap.go",
			Tool:    "patch_file",
			Added:   1,
			Removed: 1,
			Before:  "return computeVeryLongPrefixName(oldTokenAlphaBetaGammaDeltaEpsilonZetaEtaThetaIota)\n",
			After:   "return computeVeryLongPrefixName(newTokenAlphaBetaGammaDeltaEpsilonZetaEtaThetaIota)\n",
		}
		lines := renderEditDiff(edWrap, th, 44, 0)
		// Check that emphasized spans appear on continuation rows (after the first row of the '+' line).
		emphRows := 0
		for _, l := range lines[1:] {
			for _, sp := range l {
				if sp.Style.Fg == th.Success && sp.Style.Has(render.Bold|render.Underline) {
					emphRows++
					break
				}
			}
		}
		if emphRows < 2 {
			t.Fatalf("expected intraline emphasis to persist across wrapped continuation rows, got %d emphasized rows", emphRows)
		}
	})

	t.Run("nocolor_and_ansi16_use_reverse_bold_emphasis", func(t *testing.T) {
		for _, prof := range []render.Profile{render.ANSI16, render.NoColor} {
			pth := PickTheme(prof, true)
			lines := renderEditDiff(ed, pth, 80, 0)
			if !hasSpan(lines, "deadline", func(s render.Style) bool {
				return s.Has(render.Reverse | render.Bold)
			}) {
				t.Fatalf("profile %v: intraline changed token lacks Reverse|Bold emphasis", prof)
			}
		}
	})
}
