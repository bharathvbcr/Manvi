//go:build cgo

package gussetcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/gussetfn"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/policy"
	"github.com/bharathvbcr/gusset"
)

const defaultMatchTimeout = 30 * time.Second

func newMatcher(w io.Writer) policy.Matcher {
	if runtime.GOOS == "windows" {
		return nil
	}
	return &engineMatcher{
		logWriter: w,
		timeout:   defaultMatchTimeout,
	}
}

type engineMatcher struct {
	logWriter io.Writer
	timeout   time.Duration
}

func (m *engineMatcher) MatchAny(patterns []string, name string) (bool, error) {
	ctx, cancel := m.context()
	defer cancel()
	ok, err := gussetfn.MatchAny(ctx, patterns, name)
	if err != nil {
		m.drainOnError()
		return false, classify(err)
	}
	return ok, nil
}

func (m *engineMatcher) MatchAnyFold(patterns []string, name string) (bool, error) {
	ctx, cancel := m.context()
	defer cancel()
	ok, err := gussetfn.MatchAnyFold(ctx, patterns, name)
	if err != nil {
		m.drainOnError()
		return false, classify(err)
	}
	return ok, nil
}

func (m *engineMatcher) context() (context.Context, context.CancelFunc) {
	d := m.timeout
	if d <= 0 {
		d = defaultMatchTimeout
	}
	return context.WithTimeout(context.Background(), d)
}

func (m *engineMatcher) drainOnError() {
	dst := m.logWriter
	if dst == nil {
		dst = os.Stderr
	}
	_, _ = drainLogs(dst) //nolint:errcheck // the failure whose log this is has already been returned to the caller
}

func selfTest(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if gusset.MaxPoolSize < 4 {
		return fmt.Errorf("gusset: MaxPoolSize %d is below the bridge pool of 4", gusset.MaxPoolSize)
	}
	return classify(gussetfn.SelfTest(ctx))
}

func shutdownEngine(drain time.Duration) error {
	return gussetfn.Shutdown(drain)
}

func drainLogs(w io.Writer) (int, error) {
	return gussetfn.DrainLogs(w)
}

func classify(err error) error {
	if errors.Is(err, gusset.ErrPanic) || errors.Is(err, gusset.ErrPoisoned) {
		return fmt.Errorf("manvi: gusset engine poisoned the handle: %w", err)
	}
	return err
}
