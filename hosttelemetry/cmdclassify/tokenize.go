// Package cmdclassify implements pure-Go, quote-aware shell command
// tokenization, offload eligibility classification, local lease sizing, and
// top-level compound chain phase splitting for Manvi and for forge-route, which
// keeps a copy in its internal/cmdclassify.
package cmdclassify

import (
	"errors"
	"fmt"
	"strings"
)

// TokenKind distinguishes word tokens from unquoted shell operator tokens.
type TokenKind int

const (
	TokenWord TokenKind = iota
	TokenOp
)

// Token is a single lexical element from a shell command string.
type Token struct {
	Kind   TokenKind
	Raw    string // original slice from input
	Value  string // unquoted/unescaped text for words, operator text for ops
	Quoted bool   // true if any part of a word was quoted or backslash-escaped
	FD     string // optional leading file descriptor digits on a redirect op (e.g. "2" in "2>&1")
	Start  int    // byte offset in input
	End    int    // byte offset (exclusive) in input
}

// Statement is one top-level command separated by `&&` or `;`.
type Statement struct {
	Raw       string  // original trimmed substring for this statement
	Tokens    []Token // tokens belonging to this statement (excluding chain separator)
	SepBefore string  // "", "&&", or ";"
}

var (
	// ErrUnbalancedQuote is returned when a single quote, double quote, or
	// trailing backslash is left unclosed.
	ErrUnbalancedQuote = errors.New("unbalanced quote or trailing escape")
	// ErrUnsupportedConstruct is returned when the command uses shell syntax
	// that cannot be safely classified or split (heredocs, subshells, process
	// substitutions, command substitutions, pipes, ||, background &, newlines).
	ErrUnsupportedConstruct = errors.New("unsupported shell construct")
)

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r'
}

// TokenizeStatements tokenizes a shell command string in pure Go, respecting
// single quotes, double quotes, and backslash escapes, and splits it into
// top-level statements separated by `&&` or `;`.
//
// It fails closed (returns a non-nil error) on unbalanced quotes, trailing
// escapes, heredocs, subshells, process/command substitutions, pipes, `||`,
// background `&`, unquoted newlines, and malformed chain operators. The one pipe
// it accepts is into filters that only read (`cargo test 2>&1 | tail -50`).
func TokenizeStatements(input string) ([]Statement, error) {
	tokens, err := tokenize(input)
	if err != nil {
		return nil, err
	}
	if len(tokens) == 0 {
		return nil, nil
	}

	var stmts []Statement
	stmtTokStart := 0
	stmtRawStart := tokens[0].Start
	sepBefore := ""

	for i, tok := range tokens {
		if tok.Kind == TokenOp && (tok.Value == "&&" || tok.Value == ";") {
			if i == stmtTokStart {
				return nil, fmt.Errorf("%w: unexpected %q", ErrUnsupportedConstruct, tok.Value)
			}
			raw := strings.TrimSpace(input[stmtRawStart:tok.Start])
			stmts = append(stmts, Statement{
				Raw:       raw,
				Tokens:    tokens[stmtTokStart:i],
				SepBefore: sepBefore,
			})
			sepBefore = tok.Value
			stmtTokStart = i + 1
			if stmtTokStart < len(tokens) {
				stmtRawStart = tokens[stmtTokStart].Start
			}
		}
	}

	if stmtTokStart < len(tokens) {
		lastEnd := tokens[len(tokens)-1].End
		raw := strings.TrimSpace(input[stmtRawStart:lastEnd])
		stmts = append(stmts, Statement{
			Raw:       raw,
			Tokens:    tokens[stmtTokStart:],
			SepBefore: sepBefore,
		})
	} else if sepBefore == "&&" {
		return nil, fmt.Errorf("%w: trailing &&", ErrUnsupportedConstruct)
	}
	for _, s := range stmts {
		if err := checkPipes(s.Tokens); err != nil {
			return nil, err
		}
	}
	return stmts, nil
}

// readOnlyFilters are commands that, without the flags checkPipes refuses,
// only turn their input into output.
var readOnlyFilters = map[string]bool{
	"tail": true, "head": true, "grep": true, "egrep": true, "fgrep": true, "rg": true,
	"cat": true, "wc": true, "sort": true, "uniq": true, "cut": true, "tr": true, "jq": true,
}

func checkPipes(toks []Token) error {
	for i, t := range toks {
		if t.Kind != TokenOp || t.Value != "|" {
			continue
		}
		if i == 0 || i+1 >= len(toks) || toks[i+1].Kind != TokenWord || !readOnlyFilters[toks[i+1].Value] {
			return fmt.Errorf("%w: pipe (|)", ErrUnsupportedConstruct)
		}
		for _, a := range toks[i+2:] {
			if a.Kind == TokenOp {
				if a.Value == "|" {
					break
				}
				continue
			}
			// sort -o FILE and uniq IN OUT write files.
			switch cmd := toks[i+1].Value; {
			case cmd == "sort" && (strings.HasPrefix(a.Value, "--output") || (strings.HasPrefix(a.Value, "-") && !strings.HasPrefix(a.Value, "--") && strings.Contains(a.Value, "o"))),
				cmd == "uniq" && !strings.HasPrefix(a.Value, "-"):
				return fmt.Errorf("%w: pipe into a file (%s)", ErrUnsupportedConstruct, cmd)
			}
		}
	}
	return nil
}

func tokenize(input string) ([]Token, error) {
	var tokens []Token
	n := len(input)
	i := 0

	for i < n {
		// Skip horizontal whitespace.
		for i < n && isSpace(input[i]) {
			i++
		}
		if i >= n {
			break
		}

		// Unquoted newline fails closed (multiline scripts are not split).
		if input[i] == '\n' {
			return nil, fmt.Errorf("%w: newline", ErrUnsupportedConstruct)
		}

		// Unquoted comment starting at word boundary.
		if input[i] == '#' {
			// Skip until newline or EOF; if a newline follows, fail closed on next iter.
			for i < n && input[i] != '\n' {
				i++
			}
			continue
		}

		// Check for unquoted operators that do not start with a digit.
		if op, opLen, opErr, isOp := matchOperator(input, i); isOp {
			if opErr != nil {
				return nil, opErr
			}
			tokens = append(tokens, Token{
				Kind:  TokenOp,
				Raw:   input[i : i+opLen],
				Value: op,
				Start: i,
				End:   i + opLen,
			})
			i += opLen
			continue
		}

		// Scan a word (possibly containing quotes, escapes, or becoming an fd-prefixed redirect).
		wordStart := i
		var val strings.Builder
		quoted := false

		for i < n {
			ch := input[i]
			if isSpace(ch) || ch == '\n' {
				break
			}
			// Check for unquoted operator boundary.
			if ch == '&' || ch == '|' || ch == ';' || ch == '(' || ch == ')' || ch == '<' || ch == '>' {
				// If we have accumulated only unquoted digits and hit '<' or '>',
				// treat this as an fd-prefixed redirect (e.g. 2>&1, 1>/dev/null).
				if (ch == '>' || ch == '<') && !quoted && isAllDigits(val.String()) {
					fd := val.String()
					op, opLen, opErr, _ := matchOperator(input, i)
					if opErr != nil {
						return nil, opErr
					}
					tokens = append(tokens, Token{
						Kind:  TokenOp,
						Raw:   input[wordStart : i+opLen],
						Value: op,
						FD:    fd,
						Start: wordStart,
						End:   i + opLen,
					})
					i += opLen
					wordStart = -1 // signal already emitted
					break
				}
				break
			}

			switch ch {
			case '\'':
				quoted = true
				i++ // skip opening '
				closed := false
				for i < n {
					if input[i] == '\'' {
						i++
						closed = true
						break
					}
					val.WriteByte(input[i])
					i++
				}
				if !closed {
					return nil, fmt.Errorf("%w: unclosed single quote", ErrUnbalancedQuote)
				}

			case '"':
				quoted = true
				i++ // skip opening "
				closed := false
				for i < n {
					c := input[i]
					if c == '"' {
						i++
						closed = true
						break
					}
					if c == '\\' {
						if i+1 >= n {
							return nil, fmt.Errorf("%w: trailing backslash in double quotes", ErrUnbalancedQuote)
						}
						next := input[i+1]
						if next == '"' || next == '\\' || next == '$' || next == '`' || next == '\n' {
							val.WriteByte(next)
							i += 2
							continue
						}
						val.WriteByte('\\')
						i++
						continue
					}
					if c == '$' && i+1 < n && input[i+1] == '(' {
						return nil, fmt.Errorf("%w: command substitution", ErrUnsupportedConstruct)
					}
					if c == '`' {
						return nil, fmt.Errorf("%w: command substitution", ErrUnsupportedConstruct)
					}
					val.WriteByte(c)
					i++
				}
				if !closed {
					return nil, fmt.Errorf("%w: unclosed double quote", ErrUnbalancedQuote)
				}

			case '\\':
				quoted = true
				if i+1 >= n {
					return nil, fmt.Errorf("%w: trailing backslash", ErrUnbalancedQuote)
				}
				val.WriteByte(input[i+1])
				i += 2

			case '`':
				return nil, fmt.Errorf("%w: command substitution", ErrUnsupportedConstruct)

			case '$':
				if i+1 < n && input[i+1] == '(' {
					return nil, fmt.Errorf("%w: command substitution", ErrUnsupportedConstruct)
				}
				val.WriteByte(ch)
				i++

			default:
				val.WriteByte(ch)
				i++
			}
		}

		if wordStart >= 0 {
			w := val.String()
			if !quoted && (w == "{" || w == "}") {
				return nil, fmt.Errorf("%w: brace group %q", ErrUnsupportedConstruct, w)
			}
			tokens = append(tokens, Token{
				Kind:   TokenWord,
				Raw:    input[wordStart:i],
				Value:  w,
				Quoted: quoted,
				Start:  wordStart,
				End:    i,
			})
		}
	}

	return tokens, nil
}

// matchOperator inspects input[i:] for an unquoted shell operator.
// Returns (op, length, err, matched).
func matchOperator(input string, i int) (string, int, error, bool) {
	rem := input[i:]
	if len(rem) == 0 {
		return "", 0, nil, false
	}
	switch rem[0] {
	case ';':
		if len(rem) >= 2 && rem[1] == ';' {
			return "", 0, fmt.Errorf("%w: ;;", ErrUnsupportedConstruct), true
		}
		return ";", 1, nil, true
	case '&':
		if len(rem) >= 2 && rem[1] == '&' {
			return "&&", 2, nil, true
		}
		if len(rem) >= 3 && rem[1] == '>' && rem[2] == '>' {
			return "&>>", 3, nil, true
		}
		if len(rem) >= 2 && rem[1] == '>' {
			return "&>", 2, nil, true
		}
		return "", 0, fmt.Errorf("%w: background operator (&)", ErrUnsupportedConstruct), true
	case '|':
		if len(rem) >= 2 && rem[1] == '|' {
			return "", 0, fmt.Errorf("%w: or-chain (||)", ErrUnsupportedConstruct), true
		}
		if len(rem) >= 2 && rem[1] == '&' {
			return "", 0, fmt.Errorf("%w: pipe (|&)", ErrUnsupportedConstruct), true
		}
		return "|", 1, nil, true // TokenizeStatements accepts only read-only filters after it
	case '(', ')':
		return "", 0, fmt.Errorf("%w: subshell (%c)", ErrUnsupportedConstruct, rem[0]), true
	case '<':
		if len(rem) >= 2 && rem[1] == '(' {
			return "", 0, fmt.Errorf("%w: process substitution (<()", ErrUnsupportedConstruct), true
		}
		if len(rem) >= 3 && rem[1] == '<' && (rem[2] == '<' || rem[2] == '-') {
			return "", 0, fmt.Errorf("%w: heredoc (%s)", ErrUnsupportedConstruct, rem[:3]), true
		}
		if len(rem) >= 2 && rem[1] == '<' {
			return "", 0, fmt.Errorf("%w: heredoc (<<)", ErrUnsupportedConstruct), true
		}
		if len(rem) >= 2 && (rem[1] == '&' || rem[1] == '>') {
			return rem[:2], 2, nil, true
		}
		return "<", 1, nil, true
	case '>':
		if len(rem) >= 2 && rem[1] == '(' {
			return "", 0, fmt.Errorf("%w: process substitution (>())", ErrUnsupportedConstruct), true
		}
		if len(rem) >= 2 && (rem[1] == '>' || rem[1] == '&' || rem[1] == '|') {
			return rem[:2], 2, nil, true
		}
		return ">", 1, nil, true
	default:
		return "", 0, nil, false
	}
}
