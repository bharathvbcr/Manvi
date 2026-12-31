//go:build !cgo

package gussetcheck

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSelfTestAndShutdownWithoutTheEngine(t *testing.T) {
	if err := SelfTest(context.Background()); !errors.Is(err, ErrNotLinked) {
		t.Fatalf("SelfTest() = %v, want ErrNotLinked", err)
	}
	if err := Shutdown(time.Second); err != nil {
		t.Fatalf("Shutdown() = %v, want nil", err)
	}
	if m := Matcher(); m != nil {
		t.Fatalf("Matcher() = %T, want nil on !cgo build", m)
	}
	if m := MatcherWithLogWriter(nil); m != nil {
		t.Fatalf("MatcherWithLogWriter(nil) = %T, want nil on !cgo build", m)
	}
}

func TestSelfTestPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := SelfTest(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SelfTest() = %v, want context.Canceled", err)
	}
}
