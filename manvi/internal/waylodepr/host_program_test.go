package waylodepr

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunRefusesAnEmptyRoot(t *testing.T) {
	useSelfAsFake(t, "echo")
	if _, err := Run(context.Background(), "", []string{"sync"}, time.Minute); !errors.Is(err, ErrUnavailable) {
		t.Errorf("err = %v", err)
	}
}
