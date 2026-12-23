package main

import (
	"strings"
	"testing"
)

func TestStateOfNamesAMismatchedCommandState(t *testing.T) {
	if got, err := stateOf[runOptions](runOptions{maxSteps: 3}); err != nil || got.maxSteps != 3 {
		t.Errorf("stateOf = %+v, %v; want the state handed in", got, err)
	}
	for _, state := range []any{nil, "run", &runOptions{}} {
		if _, err := stateOf[runOptions](state); err == nil || !strings.Contains(err.Error(), "runOptions") {
			t.Errorf("stateOf(%T) error = %v, want one naming runOptions", state, err)
		}
	}
}
