package tui

import (
	"strings"

	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// Source tags for OverlayCommands rows and view filters.
const (
	commandTagApproval  = "approval"
	commandTagExecuted  = "executed"
	commandTagSuggested = "suggested"
)

const commandTagAlign = len(commandTagSuggested)

// approvalCommand extracts the raw shell command from an active ApprovalCard,
// or "" when the card is a question or targets a file path rather than a command.
func approvalCommand(card *ApprovalCard) string {
	if card == nil || card.isQuestion() {
		return ""
	}
	if card.Request.Subject == "command" {
		if strings.TrimSpace(card.Request.Path) != "" {
			return card.Request.Path
		}
		return ""
	}
	// Fallback when a caller populated Request.Subject directly with a command
	// and left Path empty (not a standard "path"/"question" label).
	if strings.TrimSpace(card.Request.Path) == "" {
		s := card.Request.Subject
		if strings.TrimSpace(s) != "" && s != "path" && s != "question" {
			return s
		}
	}
	return ""
}

// toolCommand extracts the raw command string from a KindToolStart event's
// JSON arguments ("command" or "cmd").
func toolCommand(ev ui.Event) string {
	fields := callArgs(ev)
	if fields == nil {
		return ""
	}
	for _, key := range []string{"command", "cmd"} {
		if raw, ok := fields[key].(string); ok && strings.TrimSpace(raw) != "" {
			return raw
		}
	}
	return ""
}

// ran reports whether a call's command is known to have executed: its result
// is in and is either a success or the command's own exit status. A call that
// is waiting, running or refused has no such result.
func ran(call *Entry) bool {
	r := call.result
	return r != nil && (!r.Event.IsError || strings.HasPrefix(r.Event.Text, "exit code "))
}

func drawerCommandItem(tag, display, raw string, status StatusKind) Item {
	if display == "" {
		display = strings.Join(strings.Fields(raw), " ")
	}
	note := strings.ReplaceAll(raw, "\r\n", "\n")
	return Item{
		Label:  tag,
		Detail: display,
		Value:  raw,
		Note:   note,
		Status: status,
		Tags:   []string{tag},
	}
}

// sessionCommandItems aggregates shell commands for the current session
// newest-first across the active ApprovalCard, executed KindToolStart calls,
// and normalized Markdown shell snippets in KindText entries. Collection is
// bounded by maxSuggestions and the existing 128 KiB parse budget.
func sessionCommandItems(v *AgentView) []Item {
	if v == nil {
		return nil
	}
	type dedupKey struct {
		tag   string
		value string
	}
	seen := make(map[dedupKey]bool)
	var items []Item
	add := func(tag, display, raw string, status StatusKind) bool {
		if len(items) >= maxSuggestions || strings.TrimSpace(raw) == "" {
			return false
		}
		k := dedupKey{tag: tag, value: raw}
		if seen[k] {
			return true
		}
		seen[k] = true
		items = append(items, drawerCommandItem(tag, display, raw, status))
		return len(items) < maxSuggestions
	}

	if cmd := approvalCommand(v.Approval()); cmd != "" {
		if !add(commandTagApproval, "", cmd, StatusWarn) {
			return items
		}
	}

	budget := 128 << 10
	entries := v.Scroll.Entries()
	for i := len(entries) - 1; i >= 0 && len(items) < maxSuggestions; i-- {
		e := entries[i]
		switch e.Event.Kind {
		case ui.KindToolStart:
			if !ran(e) {
				continue
			}
			cmd := toolCommand(e.Event)
			if cmd == "" {
				continue
			}
			budget -= len(cmd)
			if budget < 0 {
				return items
			}
			if !add(commandTagExecuted, "", cmd, StatusPass) {
				return items
			}
		case ui.KindText:
			text := e.text()
			if text == "" || len(text) > maxPasteBytes {
				continue
			}
			remaining := maxSuggestions - len(items)
			parsed, overflow := commandsFromBlocksBudgeted(extractCodeBlocks(text), &budget, remaining)
			for _, it := range parsed {
				if !add(commandTagSuggested, it.Label, it.Value, StatusInfo) {
					return items
				}
			}
			if overflow {
				return items
			}
		}
	}
	return items
}

// CommandsOverlay builds the unified searchable shell command drawer for v,
// or nil when the session has no commands to display.
func CommandsOverlay(v *AgentView) *Overlay {
	items := sessionCommandItems(v)
	if len(items) == 0 {
		return nil
	}
	title := "Shell commands · Enter copy · Tab draft · Esc close"
	if v.Approval() != nil {
		title = "Shell commands · Enter copy · Esc close"
	} else if !v.Prompt.Empty() {
		title = "Shell commands · Enter copy · Draft kept · Esc close"
	}
	o := NewOverlay(OverlayCommands, title, items, true)
	o.Align = commandTagAlign
	o.views = []string{commandTagApproval, commandTagExecuted, commandTagSuggested}
	if o.query != nil {
		o.query.Placeholder = "filter, or: approval, executed, suggested"
	}
	return o
}

// openCommands opens OverlayCommands for v. When an ApprovalCard is active,
// card.leave() resets its quiet gate so closing the overlay requires a fresh
// paint and 400ms quiet window before the card accepts confirm or deny keys.
func (a *App) openCommands(v *AgentView) {
	if v == nil || v.Closing() {
		return
	}
	ov := CommandsOverlay(v)
	if ov == nil {
		a.setNotice("No shell commands in session", StatusInfo)
		return
	}
	if card := v.Approval(); card != nil {
		card.leave()
	}
	a.overlay = ov
}
