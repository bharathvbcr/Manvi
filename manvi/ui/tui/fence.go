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

// markerLen is the length of a list marker opening s with the blanks after it,
// or 0.
func markerLen(s string) int {
	n := orderedMarker(s)
	if n == 0 && (strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "* ")) {
		n = 2
	}
	if n == 0 {
		return 0
	}
	return len(s) - len(strings.TrimLeft(s[n:], " \t"))
}

// pastMarker is a trimmed line without the list marker a fence can open beside.
// Inside a block a marker is code, so no close is looked for past one.
func (st *mdState) pastMarker(trimmed string) string {
	if st.inCode {
		return trimmed
	}
	return trimmed[markerLen(trimmed):]
}

// fence says what a line does, changing nothing.
func (st *mdState) fence(trimmed string) fenceStep {
	mark, run, info := fenceRun(st.pastMarker(trimmed))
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
		body := st.pastMarker(trimmed)
		st.inCode, st.nest = true, 0
		st.mark, st.run, st.lang = fenceRun(body)
		st.indent = len(raw) - len(strings.TrimLeft(raw, " \t"))
		st.beside = len(body) < len(trimmed)
		if st.beside {
			st.indent = indentCols(raw) + len(trimmed) - len(body)
		}
		st.strip = st.indent
		st.lex = lexState{}
	case fenceClose:
		st.inCode = false
		st.lex = lexState{}
	case fenceNest:
		st.nest++
	case fenceUnnest:
		st.nest--
	}
	if st.beside && step != fenceOpen && trimmed != "" {
		// Code under a marker is not always set in as far as the marker is. Its
		// first line says how far, so that no later one loses its own blanks.
		st.beside, st.strip = false, 0
		cols := indentCols(raw)
		if cols >= st.indent || st.lang != "diff" && st.lang != "patch" || signsPast(trimmed, cols) {
			for indentCols(raw[:st.strip]) < min(cols, st.indent) {
				st.strip++
			}
		}
	}
	return step
}

// signsPast reports whether the blanks ahead of a diff's first line, short of
// the marker's text, are indentation. Else they are kept, as a context line
// opens with the blank of the sign column. That line can hold a sign of its own
// after its blank, so one blank ahead of a plus or a minus is not enough.
func signsPast(trimmed string, cols int) bool {
	switch {
	case trimmed == "@@", strings.HasPrefix(trimmed, "@@ "), strings.HasPrefix(trimmed, "diff --git "):
		return true
	case trimmed[0] == '+', trimmed[0] == '-':
		return cols > 1
	}
	return false
}

// dedent takes the indentation of an open fence off a line inside it.
func (st *mdState) dedent(raw string) string {
	n := 0
	for n < st.strip && n < len(raw) && (raw[n] == ' ' || raw[n] == '\t') {
		n++
	}
	return raw[n:]
}

// fenceTrack is the fences of a text that grows, so that drawing can start in
// the middle of it knowing whether a block is open there. Reading a stretch
// ahead of that place could not tell: it might start inside a block itself.
type fenceTrack struct {
	// src is the part of the text read so far, whole lines only, and st the
	// state after it.
	src string
	st  mdState
	// steps is the state after each line that changed it, and where that line
	// ends.
	steps []fenceAt
}

type fenceAt struct {
	end int
	st  mdState
}

// at is the fence state at byte off of text. It reads only the lines text has
// gained since the last call, unless what was read has changed.
func (t *fenceTrack) at(text string, off int) mdState {
	if !strings.HasPrefix(text, t.src) {
		*t = fenceTrack{}
	}
	done := len(t.src)
	for {
		n := strings.IndexByte(text[done:], '\n')
		if n < 0 {
			break
		}
		beside := t.st.beside
		step := t.st.stepFence(text[done : done+n])
		done += n + 1
		if step != fenceNone || t.st.beside != beside {
			t.steps = append(t.steps, fenceAt{end: done, st: t.st})
		}
	}
	t.src = text[:done]
	for i := len(t.steps) - 1; i >= 0; i-- {
		if t.steps[i].end <= off {
			return t.steps[i].st
		}
	}
	return mdState{}
}
