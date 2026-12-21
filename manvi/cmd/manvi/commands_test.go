package main

import (
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/internal/clidocs"
)

func TestCommandRegistryCoversEveryCLICommand(t *testing.T) {
	seen := make(map[string]bool)
	for _, spec := range clidocs.Commands() {
		seen[spec.Name] = true
		if spec.PreDispatch {
			continue
		}
		if cliCommandHandlers[spec.Name] == nil {
			t.Errorf("clidocs command %q has no handler in cliCommandHandlers", spec.Name)
		}
	}
	for name := range cliCommandHandlers {
		if !seen[name] {
			t.Errorf("cliCommandHandlers registers %q, which is absent from clidocs.Commands()", name)
		}
	}
}

func TestStateKeepingCommandsDeclareValidationStage(t *testing.T) {
	for _, spec := range clidocs.Commands() {
		if spec.Prepare == clidocs.PrepareNever {
			continue
		}
		h := cliCommandHandlers[spec.Name]
		if h == nil {
			t.Errorf("state-keeping command %q has no lifecycle handler", spec.Name)
			continue
		}
		if h.validate == nil {
			t.Errorf("state-keeping command %q must declare a validate stage before repository preparation", spec.Name)
		}
	}
}
