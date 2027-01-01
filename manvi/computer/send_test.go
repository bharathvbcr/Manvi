package computer

import (
	"context"
	"errors"
	"testing"
)

// The run answers a control before acting on it, and the act can cancel the
// sender's context or end the run. Select picks at random among ready cases, so
// each pairing is repeated.
func TestSendPrefersTheRunsAnswerOverWhatTheControlCaused(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		r := &Run{control: make(chan Control), done: make(chan struct{})}
		go func() {
			c := <-r.control
			c.reply <- nil
			cancel()
			close(r.done)
		}()
		if err := r.Send(ctx, Control{Kind: "human_act"}); err != nil {
			t.Fatalf("an admitted control was reported as %v", err)
		}
	}
	for range 200 {
		ctx, cancel := context.WithCancel(t.Context())
		r := &Run{control: make(chan Control), done: make(chan struct{})}
		go func() {
			<-r.control
			cancel()
		}()
		if err := r.Send(ctx, Control{Kind: "human_act"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("an unanswered control was reported as %v", err)
		}
	}
}
