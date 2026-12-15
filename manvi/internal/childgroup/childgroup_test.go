package childgroup

import (
	"context"
	"testing"
)

func TestHooksAreScopedToTheContextTheyWereAttachedTo(t *testing.T) {
	if From(context.Background()) != nil {
		t.Fatal("a context without hooks reported some")
	}
	if ctx := With(context.Background(), nil, nil); From(ctx) != nil {
		t.Fatal("attaching no hooks attached some")
	}
	var started []int
	ctx := With(context.Background(), func(pgid int) { started = append(started, pgid) }, nil)
	h := From(ctx)
	if h == nil || h.OnStart == nil || h.OnExit != nil {
		t.Fatalf("hooks = %+v, want OnStart only", h)
	}
	h.OnStart(42)
	if len(started) != 1 || started[0] != 42 {
		t.Fatalf("OnStart saw %v", started)
	}
	if From(context.WithValue(context.Background(), hooksKey{}, "x")) != nil {
		t.Fatal("a foreign value under the key was read as hooks")
	}
}
