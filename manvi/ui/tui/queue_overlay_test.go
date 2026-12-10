package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/ui"
	"github.com/bharathvbcr/Manvi/manvi/ui/render"
	"github.com/bharathvbcr/Manvi/manvi/ui/term"
)

func TestTurnEndedCanceledAndErrorNeverAutoSubmitAndRecordTranscript(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("first queued")
		v.Queue("second queued")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		if len(effects) != 0 {
			t.Fatalf("canceled turn emitted %#v, want no effects", effects)
		}
		entries := v.Scroll.Entries()
		if len(entries) == 0 {
			t.Fatal("expected a transcript entry for canceled turn")
		}
		last := entries[len(entries)-1].Event
		if last.Kind != ui.KindNotice || last.Text != "turn cancelled" {
			t.Fatalf("last entry = (%v, %q), want (KindNotice, %q)", last.Kind, last.Text, "turn cancelled")
		}
	})

	t.Run("error", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("first queued")
		v.Queue("second queued")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Err: errors.New("provider timeout")})
		if len(effects) != 0 {
			t.Fatalf("failed turn emitted %#v, want no effects", effects)
		}
		entries := v.Scroll.Entries()
		if len(entries) == 0 {
			t.Fatal("expected a transcript entry for failed turn")
		}
		last := entries[len(entries)-1].Event
		if last.Kind != ui.KindError || last.Text != "provider timeout" {
			t.Fatalf("last entry = (%v, %q), want (KindError, %q)", last.Kind, last.Text, "provider timeout")
		}
	})
}

func TestTurnEndedDraftRestoreAndQueuePause(t *testing.T) {
	t.Run("single queued with empty composer restores draft on cancel", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("revise this prompt")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		if len(effects) != 0 {
			t.Fatalf("got effects %#v, want none", effects)
		}
		if got := v.Prompt.Value(); got != "revise this prompt" {
			t.Fatalf("Prompt.Value() = %q, want %q", got, "revise this prompt")
		}
		if len(v.Queued()) != 0 {
			t.Fatalf("Queued() = %v, want empty", v.Queued())
		}
		if v.QueuePaused() {
			t.Fatal("QueuePaused() = true, want false after restoring single item")
		}
		if notice, _ := a.Notice(); notice == "" {
			t.Fatal("expected notice when restoring queued prompt")
		}
	})

	t.Run("single queued with empty composer restores draft on error", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("retry after fix")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Err: errors.New("boom")})
		if len(effects) != 0 {
			t.Fatalf("got effects %#v, want none", effects)
		}
		if got := v.Prompt.Value(); got != "retry after fix" {
			t.Fatalf("Prompt.Value() = %q, want %q", got, "retry after fix")
		}
		if len(v.Queued()) != 0 {
			t.Fatalf("Queued() = %v, want empty", v.Queued())
		}
	})

	t.Run("multiple queued pauses without modifying prompt", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("one")
		v.Queue("two")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		if len(effects) != 0 {
			t.Fatalf("got effects %#v, want none", effects)
		}
		if !v.Prompt.Empty() {
			t.Fatalf("Prompt.Value() = %q, want empty", v.Prompt.Value())
		}
		if !v.QueuePaused() {
			t.Fatal("QueuePaused() = false, want true")
		}
		if !slices.Equal(v.Queued(), []string{"one", "two"}) {
			t.Fatalf("Queued() = %v, want [one two]", v.Queued())
		}
		// A subsequent normal turn completion while paused must not auto-submit.
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		if effects := a.Dispatch(ActionTurnEnded{SessionID: "S1"}); len(effects) != 0 {
			t.Fatalf("paused queue auto-submitted %#v", effects)
		}
	})

	t.Run("single queued with existing draft pauses without overwriting draft", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("queued item")
		v.Prompt.SetValue("active draft")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
		if len(effects) != 0 {
			t.Fatalf("got effects %#v, want none", effects)
		}
		if got := v.Prompt.Value(); got != "active draft" {
			t.Fatalf("Prompt.Value() = %q, want %q", got, "active draft")
		}
		if !v.QueuePaused() {
			t.Fatal("QueuePaused() = false, want true")
		}
		if !slices.Equal(v.Queued(), []string{"queued item"}) {
			t.Fatalf("Queued() = %v, want [queued item]", v.Queued())
		}
	})
}

func TestAgentViewQueueHelpers(t *testing.T) {
	// Nil safety.
	var nilView *AgentView
	nilView.Queue("x")
	if _, ok := nilView.Dequeue(); ok {
		t.Fatal("nil Dequeue returned ok=true")
	}
	if _, ok := nilView.RemoveQueued(0); ok {
		t.Fatal("nil RemoveQueued returned ok=true")
	}
	if nilView.MoveQueued(0, 1) {
		t.Fatal("nil MoveQueued returned true")
	}
	if nilView.ClearQueue() != 0 {
		t.Fatal("nil ClearQueue returned non-zero")
	}
	nilView.SetQueuePaused(true)
	if nilView.QueuePaused() {
		t.Fatal("nil QueuePaused returned true")
	}

	v := NewAgentView("S1", "one")
	v.Queue("a")
	v.Queue("b")
	v.Queue("c")
	v.Queue("d")

	if !v.MoveQueued(3, 1) {
		t.Fatal("MoveQueued(3, 1) returned false")
	}
	if !slices.Equal(v.Queued(), []string{"a", "d", "b", "c"}) {
		t.Fatalf("after MoveQueued(3,1): %v", v.Queued())
	}
	if !v.MoveQueued(0, 2) {
		t.Fatal("MoveQueued(0, 2) returned false")
	}
	if !slices.Equal(v.Queued(), []string{"d", "b", "a", "c"}) {
		t.Fatalf("after MoveQueued(0,2): %v", v.Queued())
	}
	if v.MoveQueued(-1, 0) || v.MoveQueued(0, 9) || v.MoveQueued(1, 1) {
		t.Fatal("invalid MoveQueued returned true")
	}

	got, ok := v.RemoveQueued(1)
	if !ok || got != "b" {
		t.Fatalf("RemoveQueued(1) = (%q, %v), want (%q, true)", got, ok, "b")
	}
	if !slices.Equal(v.Queued(), []string{"d", "a", "c"}) {
		t.Fatalf("after RemoveQueued(1): %v", v.Queued())
	}
	if _, ok := v.RemoveQueued(-1); ok {
		t.Fatal("RemoveQueued(-1) returned ok=true")
	}
	if _, ok := v.RemoveQueued(99); ok {
		t.Fatal("RemoveQueued(99) returned ok=true")
	}

	v.SetQueuePaused(true)
	if !v.QueuePaused() {
		t.Fatal("QueuePaused() = false, want true")
	}
	if n := v.ClearQueue(); n != 3 {
		t.Fatalf("ClearQueue() = %d, want 3", n)
	}
	if len(v.Queued()) != 0 || v.QueuePaused() {
		t.Fatalf("after ClearQueue: queued=%v paused=%v", v.Queued(), v.QueuePaused())
	}
}

func TestOverlayQueueListRemoveReorderEditResumeAndSync(t *testing.T) {
	t.Run("lists all items and supports delete and reorder", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		for i := 1; i <= 5; i++ {
			v.Queue(fmt.Sprintf("prompt %d full body", i))
		}

		// Open via /queue while busy.
		typeText(a, "/queue")
		key(a, "enter")
		if a.overlay == nil || a.overlay.Kind != OverlayQueue {
			t.Fatalf("overlay = %#v, want OverlayQueue", a.overlay)
		}
		if a.overlay.Query() != nil {
			t.Fatal("OverlayQueue must be non-searchable so Delete/Backspace never conflict with filtering")
		}
		if len(a.overlay.items) != 5 {
			t.Fatalf("OverlayQueue items = %d, want 5", len(a.overlay.items))
		}
		for i, it := range a.overlay.items {
			wantPrefix := fmt.Sprintf("[%d] ", i+1)
			if !strings.HasPrefix(it.Label, wantPrefix) {
				t.Fatalf("item %d label = %q, want prefix %q", i, it.Label, wantPrefix)
			}
			if !strings.Contains(it.Note, fmt.Sprintf("prompt %d full body", i+1)) {
				t.Fatalf("item %d note = %q, missing full prompt body", i, it.Note)
			}
		}

		// Navigate to fourth item (index 3) and remove with Delete.
		key(a, "down")
		key(a, "down")
		key(a, "down")
		key(a, "delete")
		wantAfterDel := []string{
			"prompt 1 full body",
			"prompt 2 full body",
			"prompt 3 full body",
			"prompt 5 full body",
		}
		if !slices.Equal(v.Queued(), wantAfterDel) {
			t.Fatalf("after delete: queued = %v, want %v", v.Queued(), wantAfterDel)
		}
		if a.overlay == nil || len(a.overlay.items) != 4 {
			t.Fatalf("overlay not rebuilt after delete: %#v", a.overlay)
		}

		// Highlight is now on index 3 ("prompt 5 full body"); move it up twice with Alt+Up.
		key(a, "alt+up")
		key(a, "alt+up")
		wantAfterMoveUp := []string{
			"prompt 1 full body",
			"prompt 5 full body",
			"prompt 2 full body",
			"prompt 3 full body",
		}
		if !slices.Equal(v.Queued(), wantAfterMoveUp) {
			t.Fatalf("after alt+up x2: queued = %v, want %v", v.Queued(), wantAfterMoveUp)
		}

		// Move it back down once with Alt+Down.
		key(a, "alt+down")
		wantAfterMoveDown := []string{
			"prompt 1 full body",
			"prompt 2 full body",
			"prompt 5 full body",
			"prompt 3 full body",
		}
		if !slices.Equal(v.Queued(), wantAfterMoveDown) {
			t.Fatalf("after alt+down: queued = %v, want %v", v.Queued(), wantAfterMoveDown)
		}

		// Remove highlighted item (index 2: "prompt 5 full body") with Backspace.
		key(a, "backspace")
		wantAfterBS := []string{
			"prompt 1 full body",
			"prompt 2 full body",
			"prompt 3 full body",
		}
		if !slices.Equal(v.Queued(), wantAfterBS) {
			t.Fatalf("after backspace: queued = %v, want %v", v.Queued(), wantAfterBS)
		}
	})

	t.Run("enter edits in empty composer and refuses non-empty draft", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		v.Queue("alpha")
		v.Queue("beta")
		v.Prompt.SetValue("existing draft")

		a.overlay = QueueOverlay(v.Queued(), false)
		key(a, "down") // highlight "beta"
		key(a, "enter")
		if got := v.Prompt.Value(); got != "existing draft" {
			t.Fatalf("existing draft overwritten: %q", got)
		}
		if !slices.Equal(v.Queued(), []string{"alpha", "beta"}) {
			t.Fatalf("queue mutated despite existing draft: %v", v.Queued())
		}
		if notice, kind := a.Notice(); kind != StatusWarn || !strings.Contains(notice, "draft") {
			t.Fatalf("expected warning notice about draft, got (%q, %v)", notice, kind)
		}

		// Now clear draft and accept "beta".
		v.Prompt.Clear()
		a.overlay = QueueOverlay(v.Queued(), false)
		key(a, "down")
		key(a, "enter")
		if got := v.Prompt.Value(); got != "beta" {
			t.Fatalf("Prompt.Value() = %q, want %q", got, "beta")
		}
		if !slices.Equal(v.Queued(), []string{"alpha"}) {
			t.Fatalf("Queued() = %v, want [alpha]", v.Queued())
		}
		if a.overlay != nil {
			t.Fatal("expected overlay to close after popping item into composer")
		}
	})

	t.Run("paused overlay top action row resumes and emits EffectSubmit when idle", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		v.Queue("next up")
		v.Queue("after that")
		v.SetQueuePaused(true)

		a.overlay = QueueOverlay(v.Queued(), v.QueuePaused())
		if len(a.overlay.items) != 3 || a.overlay.items[0].Value != queueActionResume {
			t.Fatalf("expected Resume queue top row, got %#v", a.overlay.items)
		}
		// Delete on the Resume action row must be a no-op.
		key(a, "delete")
		if len(v.Queued()) != 2 {
			t.Fatalf("delete on resume row mutated queue: %v", v.Queued())
		}

		effects := key(a, "enter")
		if len(effects) != 1 {
			t.Fatalf("resume emitted %#v, want 1 EffectSubmit", effects)
		}
		sub, ok := effects[0].(EffectSubmit)
		if !ok || sub.SessionID != "S1" || sub.Text != "next up" {
			t.Fatalf("got effect %#v, want EffectSubmit(S1, next up)", effects[0])
		}
		if v.QueuePaused() {
			t.Fatal("QueuePaused() still true after resume")
		}
		if !slices.Equal(v.Queued(), []string{"after that"}) {
			t.Fatalf("remaining queue = %v, want [after that]", v.Queued())
		}
	})

	t.Run("syncs cleanly when turnEnded dequeues item 0 while open", func(t *testing.T) {
		a, _ := newTestApp()
		v := a.Current()
		a.Dispatch(ActionTurnStarted{SessionID: "S1"})
		v.Queue("first")
		v.Queue("second")
		v.Queue("third")

		a.overlay = QueueOverlay(v.Queued(), false)
		key(a, "down")
		key(a, "down") // highlight index 2 ("third")

		effects := a.Dispatch(ActionTurnEnded{SessionID: "S1"})
		if len(effects) != 1 {
			t.Fatalf("turnEnded emitted %#v, want 1 EffectSubmit", effects)
		}
		if sub := effects[0].(EffectSubmit); sub.Text != "first" {
			t.Fatalf("dequeued %q, want %q", sub.Text, "first")
		}
		if a.overlay == nil || a.overlay.Kind != OverlayQueue {
			t.Fatal("OverlayQueue closed unexpectedly while items remain")
		}
		if len(a.overlay.items) != 2 {
			t.Fatalf("overlay items = %d, want 2", len(a.overlay.items))
		}
		sel, ok := a.overlay.Selected()
		if !ok || !strings.Contains(sel.Label, "third") {
			t.Fatalf("selected item after dequeue = (%#v, %v), want %q", sel, ok, "third")
		}

		// Dequeue remaining two items -> overlay closes cleanly when queue empties.
		a.Dispatch(ActionTurnEnded{SessionID: "S1"})
		a.Dispatch(ActionTurnEnded{SessionID: "S1"})
		if a.overlay != nil {
			t.Fatalf("expected OverlayQueue to close when queue emptied, got %#v", a.overlay)
		}
	})
}

func TestSlashQueueCommands(t *testing.T) {
	found := false
	for _, spec := range uiCommands {
		if spec.Name == "queue" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("uiCommands missing /queue")
	}

	a, _ := newTestApp()
	v := a.Current()
	v.Queue("one")
	v.Queue("two")
	v.SetQueuePaused(true)

	// /queue send emits EffectSubmit when idle.
	typeText(a, "/queue send")
	effects := key(a, "enter")
	if len(effects) != 1 {
		t.Fatalf("/queue send emitted %#v, want 1 EffectSubmit", effects)
	}
	if sub := effects[0].(EffectSubmit); sub.Text != "one" {
		t.Fatalf("/queue send submitted %q, want %q", sub.Text, "one")
	}
	if v.QueuePaused() {
		t.Fatal("/queue send left queue paused")
	}

	// /queue clear drops remaining items.
	typeText(a, "/queue clear")
	if effects := key(a, "enter"); len(effects) != 0 {
		t.Fatalf("/queue clear emitted %#v", effects)
	}
	if len(v.Queued()) != 0 {
		t.Fatalf("Queued() after /queue clear = %v, want empty", v.Queued())
	}
}

func TestTermStatusCanceledOutcome(t *testing.T) {
	a := newTabApp()
	a.Dispatch(ActionTurnStarted{SessionID: "S1"})
	a.Dispatch(ActionTurnEnded{SessionID: "S1", Canceled: true})
	wantTab(t, a, "cancelled · session one", term.ProgressNone)

	// Operator input clears the cancelled outcome from the tab.
	a.Dispatch(ActionKey{Binding: "down"})
	wantTab(t, a, "session one", term.ProgressNone)
}

func TestRunnerStartTurnPreservesContextCanceled(t *testing.T) {
	r := newLoopless()
	r.startTurn(context.Background(), "S1", func(context.Context) error {
		return fmt.Errorf("aborted: %w", context.Canceled)
	})

	var ended *ActionTurnEnded
	for _, act := range drain(r) {
		if e, ok := act.(ActionTurnEnded); ok {
			ev := e
			ended = &ev
		}
	}
	if ended == nil {
		t.Fatal("expected ActionTurnEnded")
	}
	if !ended.Canceled {
		t.Fatal("ActionTurnEnded.Canceled = false, want true")
	}
	if ended.Err != nil {
		t.Fatalf("ActionTurnEnded.Err = %v, want nil for context.Canceled", ended.Err)
	}
}

func TestDrawQueueShowsOverflowAndPausedState(t *testing.T) {
	th := PickTheme(render.NoColor, false)

	t.Run("five queued prompts shows two items and +3 more (/queue)", func(t *testing.T) {
		v := NewAgentView("S1", "session one")
		v.SetBusy(true, "working")
		for i := 1; i <= 5; i++ {
			v.Queue(fmt.Sprintf("queued task %d", i))
		}
		b := render.NewBuffer(80, 24)
		v.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 24}, th, 0, nil, false)
		screen := bufferText(b)
		if !strings.Contains(screen, "queued task 1") || !strings.Contains(screen, "queued task 2") {
			t.Fatalf("expected first two queued items on screen:\n%s", screen)
		}
		if strings.Contains(screen, "queued task 3") {
			t.Fatalf("expected third item to be folded into overflow row:\n%s", screen)
		}
		if !strings.Contains(screen, "+3 more (/queue)") {
			t.Fatalf("expected '+3 more (/queue)' on screen:\n%s", screen)
		}
	})

	t.Run("paused queue renders paused header", func(t *testing.T) {
		v := NewAgentView("S1", "session one")
		v.Queue("paused task 1")
		v.Queue("paused task 2")
		v.SetQueuePaused(true)
		b := render.NewBuffer(80, 24)
		v.Draw(b, render.Rect{X: 0, Y: 0, W: 80, H: 24}, th, 0, nil, false)
		screen := bufferText(b)
		if !strings.Contains(screen, "queue paused") {
			t.Fatalf("expected 'queue paused' header on screen:\n%s", screen)
		}
		if !strings.Contains(screen, "paused task 1") || !strings.Contains(screen, "paused task 2") {
			t.Fatalf("expected queued items on screen:\n%s", screen)
		}
	})
}
