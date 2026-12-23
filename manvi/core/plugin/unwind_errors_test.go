package plugin

import (
	"errors"
	"testing"
)

// A plugin that fails to start is unwound. An effect that cannot be undone is
// left installed, so the boot error has to say so as well as why it failed.
func TestAFailedApplyReportsWhatCouldNotBeUndone(t *testing.T) {
	stuck := errors.New("listener is still registered")
	refused := errors.New("no such device")
	for name, tc := range map[string]struct {
		provides []string
		apply    error
	}{
		"apply fails":            {apply: refused},
		"service never provided": {provides: []string{"clock"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := New().Boot(pluginFunc{
				name:     "p",
				provides: tc.provides,
				apply: func(cx *Ctx) (Dispose, error) {
					cx.Effect(func() error { return stuck })
					return nil, tc.apply
				},
			})
			if !errors.Is(err, stuck) {
				t.Errorf("Boot = %v; it does not report the effect left installed", err)
			}
			if tc.apply != nil && !errors.Is(err, tc.apply) {
				t.Errorf("Boot = %v; it lost the reason Apply failed", err)
			}
		})
	}
}
