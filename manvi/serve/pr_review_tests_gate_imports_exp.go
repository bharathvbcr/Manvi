package serve

import (
	"fmt"
	"go/scanner"
	"go/token"
	"strconv"
)

// goFileImports returns the import paths of a Go file, or an error where
// go/parser reports one up to the first declaration that is not an import.
// go/parser itself is not used because it and go/ast weigh more than the rest
// of this gate, in a binary with a size ceiling.
func goFileImports(content []byte) ([]string, error) {
	var (
		s      scanner.Scanner
		failed error
		tok    token.Token
		lit    string
		names  []string
	)
	files := token.NewFileSet()
	s.Init(files.AddFile("", -1, len(content)), content, func(at token.Position, msg string) {
		if failed == nil {
			failed = fmt.Errorf("line %d: %s", at.Line, msg)
		}
	}, 0)
	next := func() { _, tok, lit = s.Scan() }
	expect := func(want token.Token) {
		if tok != want && failed == nil {
			failed = fmt.Errorf("found %s %q, not %s", tok, lit, want)
		}
		next()
	}
	// As in go/parser, a closing bracket makes the semicolon optional.
	semicolon := func() {
		if tok != token.RPAREN && tok != token.RBRACE {
			expect(token.SEMICOLON)
		}
	}
	spec := func() {
		if tok == token.IDENT || tok == token.PERIOD {
			next()
		}
		if name, err := strconv.Unquote(lit); tok == token.STRING && err == nil {
			names = append(names, name)
		} else if failed == nil {
			failed = fmt.Errorf("found %s %q, not an import path", tok, lit)
		}
		next()
		semicolon()
	}

	next()
	expect(token.PACKAGE)
	expect(token.IDENT)
	semicolon()
	for tok == token.IMPORT && failed == nil {
		next()
		if tok != token.LPAREN {
			spec()
			continue
		}
		next()
		for tok != token.RPAREN && failed == nil {
			spec()
		}
		next()
		semicolon()
	}
	if failed != nil {
		return nil, failed
	}
	return names, nil
}
