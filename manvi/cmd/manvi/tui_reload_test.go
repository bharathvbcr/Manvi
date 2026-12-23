package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/tui"
)

// A daemon wake-up writes the session from another process. The terminal that
// still has it open must run its next turn on that copy, and save it.
func TestSubmitReloadsASessionAnotherProcessAdvanced(t *testing.T) {
	p := compactReplay()
	h := tuiTurnHostWithProvider(t, p, "m", nil)
	sink := &capturingSink{}
	h.sinks = func(string) ui.Sink { return sink }
	if err := h.Submit(t.Context(), "S1", "port the parser"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	h.Flush()
	id := h.sessions["S1"].storeID

	daemon := session.NewStore(sessionsDir())
	t.Cleanup(func() { _ = daemon.Close() })
	woken, _, err := daemon.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := woken.Append(session.UserMessage, session.MessageData{Message: llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{llm.TextBlock{Text: "added by the wake-up"}},
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Save(id, woken); err != nil {
		t.Fatalf("Save: %v", err)
	}

	if err := h.Submit(t.Context(), "S1", "go on"); err != nil {
		t.Fatalf("Submit after the wake-up: %v", err)
	}
	h.Flush()

	reqs := p.Requests()
	var sent strings.Builder
	for _, m := range reqs[len(reqs)-1].Messages {
		sent.WriteString(m.Text() + "\n")
	}
	if !strings.Contains(sent.String(), "added by the wake-up") {
		t.Errorf("the model was not sent the wake-up's turn:\n%s", sent.String())
	}
	shown := transcript(sink)
	if strings.Contains(shown, "not being saved") {
		t.Errorf("the turn after the wake-up was not saved:\n%s", shown)
	}
	if !strings.Contains(shown, "added by the wake-up") {
		t.Errorf("the transcript does not show what the wake-up added:\n%s", shown)
	}
	saved, _, err := daemon.Load(id)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	msgs, err := saved.DeriveMessages()
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	for _, m := range msgs {
		all.WriteString(m.Text() + "\n")
	}
	for _, want := range []string{"port the parser", "added by the wake-up", "go on"} {
		if !strings.Contains(all.String(), want) {
			t.Errorf("the saved session lost %q:\n%s", want, all.String())
		}
	}
}

// A changed session that cannot be reloaded refuses the input and hands it back
// without asking the model.
func TestSubmitRefusesInputWhenTheChangedSessionCannotBeLoaded(t *testing.T) {
	p := compactReplay()
	h := tuiTurnHostWithProvider(t, p, "m", nil)
	sink := &capturingSink{}
	h.sinks = func(string) ui.Sink { return sink }
	if err := h.Submit(t.Context(), "S1", "port the parser"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	h.Flush()

	db, err := sql.Open("sqlite", filepath.Join(sessionsDir(), "sessions.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	res, err := db.Exec(`DELETE FROM sessions WHERE id = ?`, h.sessions["S1"].storeID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("removed %d session row(s) (%v), want 1", n, err)
	}

	asked := len(p.Requests())
	err = h.Submit(t.Context(), "S1", "do not lose this")
	var refused *tui.InputRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("Submit = %v, want the input refused", err)
	}
	if refused.Text != "do not lose this" || !strings.Contains(refused.Error(), "cannot be reloaded") {
		t.Fatalf("refusal = %q with text %q", refused.Error(), refused.Text)
	}
	if len(p.Requests()) != asked {
		t.Fatal("a refused input still reached the model")
	}
}
