package tui

import "strings"

// fenceRun reads a code fence: three or more backticks or tildes, and the info
// string after them. run is 0 for a line that is not one; backticks with
// another after them are a code span that starts a line.
func fenceRun(trimmed string) (mark byte, run int, info string) {
	if !strings.HasPrefix(trimmed, "```") && !strings.HasPrefix(trimmed, "~~~") {
		return 0, 0, ""
	}
	run = runAt(trimmed, 0)
	info = strings.ToLower(strings.TrimSpace(trimmed[run:]))
	if trimmed[0] == '`' && strings.Contains(info, "`") {
		return 0, 0, ""
	}
	return trimmed[0], run, info
}

// fenceStep is what a line does to the fence state.
type fenceStep uint8

const (
	fenceNone fenceStep = iota
	fenceOpen
	fenceClose
	// fenceNest and fenceUnnest are the fences of an example inside a Markdown
	// block. Models open such a block with three backticks though it holds
	// blocks of its own; read by the letter, the first inner close would end it
	// and turn the rest of the reply inside out.
	fenceNest
	fenceUnnest
)

// fence says what a line does, changing nothing.
func (st *mdState) fence(trimmed string) fenceStep {
	mark, run, info := fenceRun(trimmed)
	switch {
	case run == 0:
		return fenceNone
	case !st.inCode:
		return fenceOpen
	case st.mark != 0 && (mark != st.mark || run < st.run):
		return fenceNone
	case info != "":
		if st.lang == "md" || st.lang == "markdown" {
			return fenceNest
		}
		return fenceNone
	case st.nest > 0:
		return fenceUnnest
	}
	return fenceClose
}

// stepFence applies what a line does to the fence state.
func (st *mdState) stepFence(raw string) fenceStep {
	trimmed := strings.TrimSpace(raw)
	step := st.fence(trimmed)
	switch step {
	case fenceOpen:
		st.inCode, st.nest = true, 0
		st.mark, st.run, st.lang = fenceRun(trimmed)
		st.indent = len(raw) - len(strings.TrimLeft(raw, " \t"))
		st.lex = lexState{}
	case fenceClose:
		st.inCode = false
		st.lex = lexState{}
	case fenceNest:
		st.nest++
	case fenceUnnest:
		st.nest--
	}
	return step
}

// dedent takes the indentation of an open fence off a line inside it.
func (st *mdState) dedent(raw string) string {
	n := 0
	for n < st.indent && n < len(raw) && (raw[n] == ' ' || raw[n] == '\t') {
		n++
	}
	return raw[n:]
}
