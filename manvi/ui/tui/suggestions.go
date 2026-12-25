package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"mvdan.cc/sh/v3/syntax"
)

// Prefer the highlighted answer when revisiting the transcript. Never mine
// tool output, reasoning or a previous answer when the newest has no commands.
func suggestionSource(v *AgentView) *Entry {
	if v.Focus == CtxScrollback {
		if e := v.Scroll.Selected(); e != nil && e.Event.Kind == ui.KindText {
			return e
		}
	}
	return latestAnswer(v)
}

func latestAnswer(v *AgentView) *Entry {
	entries := v.Scroll.Entries()
	for i := len(entries) - 1; i >= 0; i-- {
		switch entries[i].Event.Kind {
		case ui.KindTurnStart:
			return nil
		case ui.KindText:
			return entries[i]
		}
	}
	return nil
}

// Only consider a complete SSH paragraph. Markdown exports can encode
// indentation as a space entity and the continuation as three backslashes.
// Decode those markers only when the export signature is present.
func standaloneSSH(lines []string) string {
	if len(lines) == 0 || len(lines) > 64 {
		return ""
	}
	escaped := len(lines) > 1 && strings.HasSuffix(strings.TrimSuffix(lines[0], "\r"), strings.Repeat("\\", 3)) && strings.HasPrefix(lines[1], "&#x20;")
	var b strings.Builder
	for i, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		if escaped {
			if i > 0 && !strings.HasPrefix(line, "&#x20;") {
				return ""
			}
			line = strings.TrimPrefix(line, "&#x20;")
			line = strings.ReplaceAll(line, "\\~", "~")
		}
		line = strings.TrimLeft(line, " \t")
		if i < len(lines)-1 {
			suffix := " \\"
			if escaped {
				suffix += "\\\\"
			}
			if !strings.HasSuffix(line, suffix) {
				return ""
			}
			line = strings.TrimSuffix(line, suffix)
			// A continued quoted argument or escape is not a word boundary.
			if strings.ContainsAny(line, "'\x22\\`") {
				return ""
			}
		} else if strings.HasSuffix(line, "\\") {
			return ""
		}
		if line == "" || b.Len()+len(line) > 32<<10 {
			return ""
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(line)
	}
	return b.String()
}

// Bound parsing and filtering on the UI thread. Oversized replies can
// still be copied through the existing whole-block menu.
const maxSuggestions = 256

func suggestionItems(e *Entry) []Item {
	if e == nil || len(e.text()) > maxPasteBytes {
		return nil
	}
	return commandsFromBlocks(extractCodeBlocks(e.text()))
}

func commandsFromBlocks(blocks []codeBlock) []Item {
	budget := 128 << 10
	items, overflow := commandsFromBlocksBudgeted(blocks, &budget, maxSuggestions)
	if overflow {
		return nil
	}
	return items
}

// fenceLangToken extracts the leading lowercase language token from a fenced
// code block's info string (e.g. `bash title="deploy"` -> `bash`).
func fenceLangToken(info string) string {
	info = strings.TrimSpace(info)
	if i := strings.IndexAny(info, " \t"); i >= 0 {
		info = info[:i]
	}
	return strings.ToLower(info)
}

// heredocDelimiter returns the delimiter word if line opens a heredoc
// (`<<EOF`, `<<'EOF'`, `<<"EOF"`, `<<-EOF`), ignoring here-strings (`<<<`).
func heredocDelimiter(line string) (delim string, stripTabs bool) {
	for i := 0; i < len(line); i++ {
		if line[i] != '<' {
			continue
		}
		if i+1 >= len(line) || line[i+1] != '<' {
			continue
		}
		// Ignore here-strings (`<<<`).
		if i+2 < len(line) && line[i+2] == '<' {
			for i < len(line) && line[i] == '<' {
				i++
			}
			continue
		}
		j := i + 2
		if j < len(line) && line[j] == '-' {
			stripTabs = true
			j++
		}
		for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j >= len(line) {
			return "", false
		}
		switch line[j] {
		case '\'', '"':
			quote := line[j]
			j++
			start := j
			for j < len(line) && line[j] != quote {
				j++
			}
			if j > start && j < len(line) {
				return line[start:j], stripTabs
			}
		case '\\':
			j++
			start := j
			for j < len(line) && !strings.ContainsRune(" \t;&|<>()", rune(line[j])) {
				j++
			}
			if j > start {
				return line[start:j], stripTabs
			}
		default:
			start := j
			for j < len(line) && !strings.ContainsRune(" \t;&|<>()'\"", rune(line[j])) {
				j++
			}
			if j > start {
				return line[start:j], stripTabs
			}
		}
		return "", false
	}
	return "", false
}

// stripShellPrompts removes leading "$ " prompts (and "# " root prompts when
// stripRoot is true) from command lines while leaving heredoc bodies and shell
// variables ($HOME, ${VAR}, $(cmd)) intact.
func stripShellPrompts(code string, stripRoot bool) string {
	lines := strings.Split(code, "\n")
	var heredocDelim string
	var heredocStripTabs bool
	changed := false
	for i, line := range lines {
		if heredocDelim != "" {
			check := line
			if heredocStripTabs {
				check = strings.TrimLeft(check, "\t")
			}
			if check == heredocDelim {
				heredocDelim = ""
				heredocStripTabs = false
			}
			continue
		}
		trimmed := strings.TrimLeft(line, " \t")
		if rest, ok := strings.CutPrefix(trimmed, "$ "); ok {
			lines[i] = rest
			changed = true
		} else if stripRoot {
			if rest, ok := strings.CutPrefix(trimmed, "# "); ok {
				lines[i] = rest
				changed = true
			}
		}
		if delim, stripTabs := heredocDelimiter(lines[i]); delim != "" {
			heredocDelim = delim
			heredocStripTabs = stripTabs
		}
	}
	if !changed {
		return code
	}
	return strings.Join(lines, "\n")
}

// sessionCommands keeps what was typed in a terminal transcript: each
// prompted line with the lines that continue it. Every other line is something
// the terminal printed. It reports false when no line carries a prompt. A "# "
// line is a prompt only when stripRoot is true, and a comment otherwise. Such a
// block is a transcript only if a prompt opens it, comments aside: it may as
// well be a script, and a "$ " further down part of what that prints. A
// here-document before the first prompt is not read for prompts.
func sessionCommands(code string, stripRoot bool) (string, bool) {
	var typed, open []string
	var delim string
	var stripTabs, continued, found bool
	for _, line := range strings.Split(code, "\n") {
		text, prompted := strings.CutPrefix(strings.TrimLeft(line, " \t"), "$ ")
		if !prompted && stripRoot {
			text, prompted = strings.CutPrefix(strings.TrimLeft(line, " \t"), "# ")
		}
		switch {
		case delim != "":
			text = strings.TrimPrefix(line, "> ")
			end := text
			if stripTabs {
				end = strings.TrimLeft(end, "\t")
			}
			if end == delim {
				delim = ""
			}
			if !found {
				continue
			}
		case continued:
			text = strings.TrimPrefix(line, "> ")
		case !prompted:
			first := strings.TrimSpace(line)
			switch {
			case found:
			case stripRoot:
				delim, stripTabs = heredocDelimiter(line)
			case first != "" && first[0] != '#':
				return "", false
			}
			continue
		default:
			found = true
			open = open[:0]
		}
		typed = append(typed, text)
		if delim == "" {
			open = append(open, text)
			if d, tabs := heredocDelimiter(text); d != "" {
				delim, stripTabs, continued = d, tabs, false
				continue
			}
			_, err := syntax.NewParser().Parse(strings.NewReader(strings.Join(open, "\n")), "")
			slashes := len(text) - len(strings.TrimRight(text, "\\"))
			continued = slashes%2 == 1 || syntax.IsIncomplete(err)
		}
	}
	return strings.Join(typed, "\n"), found
}

func commandsFromBlocksBudgeted(blocks []codeBlock, budget *int, limit int) (items []Item, overflow bool) {
	for _, block := range blocks {
		if block.Open {
			continue // it may end in half a command
		}
		lang := syntax.LangBash
		stripRoot := false
		switch fenceLangToken(block.Lang) {
		case "bash", "shell":
		case "console", "shell-session":
			stripRoot = true
		case "sh":
			lang = syntax.LangPOSIX
		case "zsh":
			lang = syntax.LangZsh
		default:
			continue
		}
		*budget -= len(block.Code)
		if *budget < 0 {
			return items, true
		}
		code := strings.ReplaceAll(block.Code, "\r\n", "\n")
		if len(code) > 32<<10 || !utf8.ValidString(code) || render.StripFormatRunes(code) != code ||
			strings.ContainsFunc(code, func(r rune) bool { return r != '\n' && r != '\t' && unicode.IsControl(r) }) {
			continue
		}
		if block.Index > 0 {
			if session, ok := sessionCommands(code, stripRoot); ok {
				code = session
			} else {
				code = stripShellPrompts(code, stripRoot)
			}
		}
		file, err := syntax.NewParser(syntax.Variant(lang)).Parse(strings.NewReader(code), "")
		if err != nil {
			continue
		}
		if block.Index == 0 {
			if item, ok := sshItem(file, code); ok {
				if len(items) >= limit {
					return items, true
				}
				items = append(items, item)
			}
			continue
		}
		// Slice original bytes, never pretty-print shell syntax. Keep here-docs
		// together even when a terminator falls beyond the statement's End.
		if len(file.Stmts) == 0 {
			continue
		}
		// Semicolons and background operators can join dependent steps on a line.
		grouped := strings.Contains(code, "<<")
		for _, stmt := range file.Stmts {
			if stmt.Semicolon.IsValid() {
				grouped = true
				break
			}
		}
		if len(items) >= limit {
			return items, true
		}
		if grouped {
			items = append(items, commandItem(code))
			continue
		}
		if len(file.Stmts) > limit-len(items) {
			return items, true
		}
		for _, stmt := range file.Stmts {
			start, end := stmt.Pos().Offset(), stmt.End().Offset()
			if start >= end || end > uint(len(code)) {
				continue
			}
			items = append(items, commandItem(code[start:end]))
		}
	}
	return items, false
}

// In prose require one complete invocation with an explicit user@host.
// Show the destination and remote action first. The preview, clipboard
// and run draft retain every option and the original shell quoting.
func sshItem(file *syntax.File, code string) (Item, bool) {
	if len(file.Stmts) != 1 {
		return Item{}, false
	}
	stmt := file.Stmts[0]
	if stmt.Semicolon.IsValid() || len(stmt.Redirs) > 0 || int(stmt.End().Offset()) != len(code) {
		return Item{}, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) < 2 || call.Args[0].Lit() != "ssh" {
		return Item{}, false
	}
	for _, arg := range call.Args[1:] {
		user, host, found := strings.Cut(arg.Lit(), "@")
		if found && user != "" && host != "" && !strings.HasPrefix(user, "-") {
			item := commandItem(code)
			if offset := int(arg.Pos().Offset()); offset > 4 && offset < len(code) {
				item.Label = "ssh " + code[offset:]
			}
			return item, true
		}
	}
	return Item{}, false
}

func commandItem(command string) Item {
	return Item{Label: strings.Join(strings.Fields(command), " "), Value: command, Note: command, Status: StatusInfo}
}

// Long SSH invocations often differ only after a shared host and path.
// Shorten only the list label. Search, preview, copy and draft keep the source.
func (o *Overlay) suggestionLabel(index, width int, ellipsis string) string {
	label := o.filtered[index].Label
	if len(o.filtered) < 2 || render.StringWidth(label) <= width {
		return label
	}
	cut := 0
	for _, other := range []int{index - 1, index + 1} {
		if other < 0 || other >= len(o.filtered) {
			continue
		}
		peer := o.filtered[other].Label
		for i := 0; i < len(label) && i < len(peer); i++ {
			if peer[i] != label[i] {
				break
			}
			if label[i] == ' ' || label[i] == '/' {
				cut = max(cut, i+1)
			}
		}
	}
	if cut < 12 || cut >= len(label) {
		return label
	}
	return ellipsis + " " + label[cut:]
}

// Short commands already visible in full need no duplicate below the
// list. A multiline command keeps its original spacing in the preview.
func (o *Overlay) commandPreviewHeight(width int) int {
	item, ok := o.Selected()
	if !ok {
		return 0
	}
	shown, room := item.Label, width-5
	if o.Kind == OverlayCommands {
		// The command is the row's detail, after the source tag's column.
		shown, room = item.Detail, room-commandTagAlign-2
	}
	if shown == item.Value && render.StringWidth(shown) <= room {
		return 0
	}
	return min(noteRows, len(render.WrapText(item.Value, max(8, width-4), render.Style{})))
}

func (a *App) openSuggestions(v *AgentView) {
	items := suggestionItems(suggestionSource(v))
	if len(items) == 0 {
		a.setNotice("No shell commands · /copy for blocks", StatusInfo)
		return
	}
	title := "Enter draft · Tab copy · Esc close"
	if !v.Prompt.Empty() {
		title = "Tab copy · Draft kept · Esc close"
	}
	a.overlay = NewOverlay(OverlaySuggestions, title, items, true)
	a.overlay.query.Placeholder = "Filter commands"
}

func (a *App) draftSuggestion(command string) {
	v := a.Current()
	if v == nil || v.Closing() || v.Approval() != nil || a.mode != ModeSession {
		a.setNotice("Cannot draft a command here", StatusWarn)
		return
	}
	if !v.Prompt.Empty() {
		a.setNotice("Draft kept · Alt+R then Tab to copy", StatusWarn)
		return
	}
	v.Focus = CtxPrompt
	v.Prompt.InsertString("Run this command:\n" + command)
	send := "Enter"
	if v.Prompt.Multiline {
		send = "Ctrl+J"
	}
	a.setNotice("Review draft · "+send+" sends · Esc clears", StatusInfo)
}
