package tui

import (
	"errors"
	"testing"
)

func TestARefusedPromptReturnsToTheComposer(t *testing.T) {
	a, _ := newTestApp()
	v := a.Current()
	if v == nil {
		t.Fatal("the test app has no current session")
	}
	v.Prompt.SetValue("typed since")
	a.Dispatch(ActionTurnEnded{SessionID: "S1", Err: &InputRefusedError{Text: "do not lose this", Err: errors.New("no reload")}})
	if got, want := v.Prompt.Value(), "do not lose this\ntyped since"; got != want {
		t.Fatalf("prompt = %q, want %q", got, want)
	}
}
